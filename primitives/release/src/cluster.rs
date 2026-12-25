//! Kubernetes implementation of `Cluster`.

use std::collections::{BTreeMap, HashMap};
use std::time::Duration;

use anyhow::{Context, anyhow, bail};
use k8s_openapi::api::apps::v1::{Deployment, ReplicaSet};
use k8s_openapi::api::core::v1::{Pod, Secret};
use k8s_openapi::apimachinery::pkg::apis::meta::v1::{FieldsV1, ManagedFieldsEntry};
use kube::api::{Api, ApiResource, DeleteParams, DynamicObject, GroupVersionKind, ListParams, LogParams, Patch, PatchParams, PostParams};
use serde_json::{Map, Value};
use tokio::time::{Instant, sleep};

use crate::config::TargetConfig;
use crate::controller::{Cluster, Guard};
use crate::render::{CLIENT_SIDE_APPLY, FIELD_MANAGER, ObjRef, obj_ref, plural};

pub const ANN_ID: &str = "magi.release/id";
pub const ANN_PREVIOUS: &str = "magi.release/previous-image";
/// Label of preflight pods. It is not a label of the Deployment, so no
/// Service sends requests to a preflight pod.
pub const LABEL_PREFLIGHT: &str = "magi.release/preflight";
/// Label of the guard pod of a rollout of the controller itself.
pub const LABEL_GUARD: &str = "magi.release/guard";
/// The guard waits this long for the patch of the old controller.
const GUARD_START: Duration = Duration::from_secs(120);
pub const REVISION: &str = "deployment.kubernetes.io/revision";
const POLL: Duration = Duration::from_secs(2);
/// Waiting reasons that do not recover without a change.
const FATAL: &[&str] = &["ImagePullBackOff", "InvalidImageName", "CrashLoopBackOff", "CreateContainerConfigError", "ErrImageNeverPull"];
/// The start waits this long for the image of this process.
const START_IMAGE: Duration = Duration::from_secs(5);
/// The default time limit of one health probe. It must be longer than the
/// longest health answer of a target: `/healthz/deps` of magi-server gives
/// each dependency check up to 5 s.
const HEALTH_TIMEOUT: Duration = Duration::from_secs(10);
/// The stabilization window fails when the probes of a pod fail in this
/// many polls in a row. One slow moment of a dependency must not roll a
/// release back.
const FAILED_POLLS: u32 = 3;
/// The annotation of a client-side apply.
const LAST_APPLIED: &str = "kubectl.kubernetes.io/last-applied-configuration";
/// The take-over reads the object again after a conflict: an other client
/// changed it between the read and the patch. kubectl tries 5 times too.
const TAKE_OVER_TRIES: usize = 5;

#[derive(Clone)]
pub struct KubeCluster {
    pub client: kube::Client,
    /// Probe pods through the API server pod proxy instead of the pod IP.
    pub via_proxy: bool,
    /// The name of the pod of this process (`own_image`).
    pub pod_name: Option<String>,
    http: reqwest::Client,
}

impl KubeCluster {
    pub fn new(client: kube::Client, via_proxy: bool) -> Self {
        // The health probe is the only call of this client. It sets the
        // time limit of the target on each request.
        let http = reqwest::Client::builder().build().expect("http client");
        KubeCluster { client, via_proxy, pod_name: None, http }
    }

    /// In-cluster configuration, else the kubeconfig (optionally a named context).
    pub async fn connect(context: Option<String>, via_proxy: bool) -> anyhow::Result<Self> {
        let cfg = match context {
            Some(c) => kube::Config::from_kubeconfig(&kube::config::KubeConfigOptions { context: Some(c), ..Default::default() }).await?,
            None => kube::Config::infer().await?,
        };
        Ok(Self::new(kube::Client::try_from(cfg)?, via_proxy))
    }

    /// The image of this process for the start log and health-status,
    /// read like `own_image` with the target `controller`. It is "unknown"
    /// when the controller cannot read it: the controller also runs
    /// outside a pod, and a slow API server must not stop the start.
    pub async fn running_image(&self, controller: Option<&TargetConfig>) -> String {
        let res = match controller {
            Some(t) => tokio::time::timeout(START_IMAGE, self.own_image(t)).await
                .unwrap_or_else(|_| Err(anyhow!("no answer in {}s", START_IMAGE.as_secs()))),
            None => Err(anyhow!("no target is the controller")),
        };
        res.unwrap_or_else(|e| {
            tracing::warn!(error = format!("{e:#}"), "read the image of this controller");
            "unknown".into()
        })
    }

    fn deployments(&self, ns: &str) -> Api<Deployment> {
        Api::namespaced(self.client.clone(), ns)
    }

    /// The API of a kind of `render::KINDS`.
    fn objects(&self, api_version: &str, kind: &str, ns: &str) -> anyhow::Result<Api<DynamicObject>> {
        let p = plural(api_version, kind).ok_or_else(|| anyhow!("a release does not apply the kind {api_version} {kind}"))?;
        let (group, version) = api_version.split_once('/').unwrap_or(("", api_version));
        let ar = ApiResource::from_gvk_with_plural(&GroupVersionKind::gvk(group, version, kind), p);
        Ok(Api::namespaced_with(self.client.clone(), ns, &ar))
    }

    /// The ReplicaSet of the current Deployment revision and its pods.
    async fn current_pods(&self, t: &TargetConfig) -> anyhow::Result<(Deployment, Vec<Pod>)> {
        let d = self.deployments(&t.namespace).get(&t.deployment).await?;
        let uid = d.metadata.uid.clone().unwrap_or_default();
        let rev = d.metadata.annotations.as_ref().and_then(|a| a.get(REVISION)).cloned().unwrap_or_default();
        let sel = selector(d.spec.as_ref().and_then(|s| s.selector.match_labels.as_ref()));
        let lp = ListParams::default().labels(&sel);
        let rss: Api<ReplicaSet> = Api::namespaced(self.client.clone(), &t.namespace);
        let rs = rss.list(&lp).await?.items.into_iter().find(|rs| {
            owned_by(&rs.metadata, &uid)
                && rs.metadata.annotations.as_ref().and_then(|a| a.get(REVISION)) == Some(&rev)
        });
        let Some(rs) = rs else { return Ok((d, vec![])) };
        let rs_uid = rs.metadata.uid.clone().unwrap_or_default();
        let pods: Api<Pod> = Api::namespaced(self.client.clone(), &t.namespace);
        let pods = pods.list(&lp).await?.items.into_iter().filter(|p| owned_by(&p.metadata, &rs_uid)).collect();
        Ok((d, pods))
    }

    /// Moves the fields of a client-side apply to the Apply entry of
    /// magi-release (`take_over`), and removes its annotation. One merge
    /// patch with the resourceVersion of the read: when an other client
    /// changed the object in between, the API server refuses the patch with
    /// 409, and the take-over reads the object again. An object with no
    /// entry of a client-side apply gets no patch.
    async fn take_over_client_side_apply(&self, api: &Api<DynamicObject>, r: &ObjRef) -> anyhow::Result<()> {
        for _ in 0..TAKE_OVER_TRIES {
            let Some(live) = api.get_opt(&r.name).await? else { return Ok(()) };
            let Some((entries, managers)) = take_over(live.metadata.managed_fields.as_deref().unwrap_or_default()) else { return Ok(()) };
            let patch = serde_json::json!({"metadata": {
                "resourceVersion": live.metadata.resource_version,
                "managedFields": entries,
                "annotations": {LAST_APPLIED: null},
            }});
            let pp = PatchParams { field_manager: Some(FIELD_MANAGER.into()), ..Default::default() };
            match api.patch(&r.name, &pp, &Patch::Merge(&patch)).await {
                Ok(_) => {
                    tracing::info!(object = %r, namespace = %r.namespace, managers = %managers.join(","), "took over the fields of a client-side kubectl apply");
                    return Ok(());
                }
                Err(kube::Error::Api(s)) if s.code == 409 => continue,
                Err(e) => return Err(e.into()),
            }
        }
        bail!("an other client changed the object during each of {TAKE_OVER_TRIES} tries")
    }

    /// The errors keep their source chain: the top message of reqwest
    /// ("error sending request") does not tell of a timeout.
    async fn probe(&self, t: &TargetConfig, pod: &Pod, path: &str, port: u64) -> anyhow::Result<()> {
        let name = pod.metadata.name.clone().unwrap_or_default();
        let limit = t.health_timeout_seconds.map_or(HEALTH_TIMEOUT, Duration::from_secs);
        if self.via_proxy {
            let req = http::Request::get(format!("/api/v1/namespaces/{}/pods/{name}:{port}/proxy{path}", t.namespace)).body(vec![])?;
            tokio::time::timeout(limit, self.client.request_text(req)).await
                .map_err(|_| anyhow!("pod {name}: GET {path}: no answer in {}s", limit.as_secs()))?
                .map_err(|e| match e {
                    kube::Error::Api(s) => anyhow!("pod {name}: GET {path}: status {}", s.code),
                    e => anyhow::Error::new(e).context(format!("pod {name}: GET {path}")),
                })?;
            return Ok(());
        }
        let ip = pod.status.as_ref().and_then(|s| s.pod_ip.clone()).ok_or_else(|| anyhow!("pod {name} has no IP"))?;
        let host = if ip.contains(':') { format!("[{ip}]") } else { ip };
        let resp = self.http.get(format!("http://{host}:{port}{path}")).timeout(limit).send().await
            .with_context(|| format!("pod {name}: GET {path}"))?;
        if !resp.status().is_success() {
            bail!("pod {name}: GET {path}: status {}", resp.status().as_u16());
        }
        Ok(())
    }
}

pub fn selector(labels: Option<&BTreeMap<String, String>>) -> String {
    labels.into_iter().flatten().map(|(k, v)| format!("{k}={v}")).collect::<Vec<_>>().join(",")
}

pub fn owned_by(m: &k8s_openapi::apimachinery::pkg::apis::meta::v1::ObjectMeta, uid: &str) -> bool {
    m.owner_references.iter().flatten().any(|o| o.uid == uid)
}

/// Adds the fieldsV1 set `from` to `into`. A field that one set has as a
/// leaf (`{}`) and the other with children gets ".": the set has the field
/// itself and its children.
fn union_fields(into: &mut Map<String, Value>, from: &Map<String, Value>) {
    for (k, v) in from {
        let Some(v) = v.as_object() else { continue };
        match into.get_mut(k).and_then(Value::as_object_mut) {
            Some(x) => {
                if x.is_empty() != v.is_empty() {
                    x.insert(".".into(), Value::Object(Map::new()));
                }
                union_fields(x, v);
            }
            None => {
                into.insert(k.clone(), Value::Object(v.clone()));
            }
        }
    }
}

/// Removes `path` from a fieldsV1 set. It returns true when the removal
/// left the node empty, and the parent removes it too: a node with "." is
/// in the set itself and stays.
fn remove_field(node: &mut Map<String, Value>, path: &[&str]) -> bool {
    let Some((first, rest)) = path.split_first() else { return false };
    let gone = rest.is_empty() || node.get_mut(*first).and_then(Value::as_object_mut).is_some_and(|c| remove_field(c, rest));
    gone && node.remove(*first).is_some() && node.is_empty()
}

/// The managedFields after the take-over of a client-side apply, as
/// `csaupgrade` of client-go does it for `kubectl apply --server-side`: the
/// fields of each Update entry of `CLIENT_SIDE_APPLY` go into the Apply
/// entry of magi-release, a new one in the place of the first old entry
/// when there is none, and the old entries go. The annotation of the
/// client-side apply is not in the result: the take-over removes it. The
/// entries of the other managers stay as they are. It also returns the
/// names of the old managers. `None`: no entry to take over.
fn take_over(entries: &[ManagedFieldsEntry]) -> Option<(Vec<ManagedFieldsEntry>, Vec<String>)> {
    let main = |e: &ManagedFieldsEntry| e.subresource.as_deref().unwrap_or_default().is_empty();
    let client_side = |e: &ManagedFieldsEntry| main(e) && e.operation.as_deref() == Some("Update")
        && CLIENT_SIDE_APPLY.contains(&e.manager.as_deref().unwrap_or_default());
    let ours = |e: &ManagedFieldsEntry| main(e) && e.operation.as_deref() == Some("Apply") && e.manager.as_deref() == Some(FIELD_MANAGER);
    let first = entries.iter().position(client_side)?;
    let mut fields = Map::new();
    let mut managers: Vec<String> = vec![];
    for e in entries.iter().filter(|e| ours(e) || client_side(e)) {
        if let Some(Value::Object(f)) = e.fields_v1.as_ref().map(|f| &f.0) {
            union_fields(&mut fields, f);
        }
        let name = e.manager.clone().unwrap_or_default();
        if client_side(e) && !managers.contains(&name) {
            managers.push(name);
        }
    }
    remove_field(&mut fields, &["f:metadata", "f:annotations", &format!("f:{LAST_APPLIED}")]);
    let fields = Some(FieldsV1(Value::Object(fields)));
    let has_ours = entries.iter().any(ours);
    let mut out = vec![];
    for (i, e) in entries.iter().enumerate() {
        if ours(e) {
            out.push(ManagedFieldsEntry { fields_v1: fields.clone(), fields_type: Some("FieldsV1".into()), ..e.clone() });
        } else if !client_side(e) {
            out.push(e.clone());
        } else if i == first && !has_ours {
            out.push(ManagedFieldsEntry {
                manager: Some(FIELD_MANAGER.into()), operation: Some("Apply".into()), fields_type: Some("FieldsV1".into()),
                fields_v1: fields.clone(), ..e.clone()
            });
        }
    }
    Some((out, managers))
}

fn ready(p: &Pod) -> bool {
    p.metadata.deletion_timestamp.is_none()
        && p.status.as_ref().and_then(|s| s.conditions.as_ref()).into_iter().flatten().any(|c| c.type_ == "Ready" && c.status == "True")
}

fn restarts(p: &Pod) -> i32 {
    p.status.as_ref().and_then(|s| s.container_statuses.as_ref()).into_iter().flatten().map(|c| c.restart_count).sum()
}

/// A fatal waiting reason of a container in the pod, if any.
fn fatal_reason(p: &Pod) -> Option<String> {
    let st = p.status.as_ref()?;
    st.init_container_statuses.iter().flatten().chain(st.container_statuses.iter().flatten()).find_map(|c| {
        let w = c.state.as_ref()?.waiting.as_ref()?;
        let r = w.reason.as_deref()?;
        FATAL.contains(&r).then(|| format!("container {}: {r}: {}", c.name, w.message.clone().unwrap_or_default()))
    })
}

/// The pod of a preflight run: the pod spec of the Deployment, only the
/// target container, the new image and the preflight arguments, no probes,
/// no restart, and a time limit.
fn preflight_pod(d: &Deployment, t: &TargetConfig, image: &str, release: &str, args: &[String], limit: Duration) -> anyhow::Result<Pod> {
    let mut spec = d.spec.as_ref().and_then(|s| s.template.spec.clone())
        .ok_or_else(|| anyhow!("deployment {}/{} has no pod spec", t.namespace, t.deployment))?;
    let mut c = spec.containers.iter().find(|c| c.name == t.container).cloned()
        .ok_or_else(|| anyhow!("deployment {}/{} has no container {}", t.namespace, t.deployment, t.container))?;
    c.image = Some(image.into());
    c.args = Some(args.to_vec());
    c.readiness_probe = None;
    c.liveness_probe = None;
    c.startup_probe = None;
    c.ports = None;
    spec.containers = vec![c];
    spec.restart_policy = Some("Never".into());
    spec.active_deadline_seconds = Some(limit.as_secs() as i64);
    let mut pod = Pod::default();
    pod.metadata.generate_name = Some(format!("{}-preflight-", t.deployment));
    pod.metadata.namespace = Some(t.namespace.clone());
    pod.metadata.labels = Some(BTreeMap::from([(LABEL_PREFLIGHT.to_string(), t.deployment.clone())]));
    pod.metadata.annotations = Some(BTreeMap::from([(ANN_ID.to_string(), release.to_string())]));
    pod.spec = Some(spec);
    Ok(pod)
}

/// The task of a guard pod: the arguments `guard <JSON>`.
#[derive(Debug, Clone, PartialEq, serde::Serialize, serde::Deserialize)]
pub struct GuardSpec {
    pub target: TargetConfig,
    pub image: String,
    pub previous: String,
    pub release: String,
    pub timeout_seconds: u64,
    pub stabilize_seconds: u64,
    pub via_proxy: bool,
}

/// The guard pod: like a preflight pod, with the previous image and the
/// arguments of the guard. It has no volumes: the volume of the controller
/// can be ReadWriteOnce, and the guard needs only the API.
fn guard_pod(d: &Deployment, spec: &GuardSpec) -> anyhow::Result<Pod> {
    let t = &spec.target;
    let limit = GUARD_START + Duration::from_secs(2 * spec.timeout_seconds + spec.stabilize_seconds + 60);
    let args = vec!["guard".to_string(), serde_json::to_string(spec)?];
    let mut pod = preflight_pod(d, t, &spec.previous, &spec.release, &args, limit)?;
    pod.metadata.generate_name = Some(format!("{}-guard-", t.deployment));
    pod.metadata.labels = Some(BTreeMap::from([(LABEL_GUARD.to_string(), t.deployment.clone())]));
    if let Some(s) = pod.spec.as_mut() {
        s.volumes = None;
        for c in &mut s.containers {
            c.volume_mounts = None;
        }
    }
    Ok(pod)
}

/// Runs the guard of a rollout of the controller itself, in the guard pod.
/// It waits for the patch of the old controller, then for the rollout and
/// the stabilization window. When the new pods do not get ready, it
/// restores the previous image, and the old controller records the release
/// as failed at its start. Thus a new image that does not start does not
/// leave the installation without a release controller.
pub async fn run_guard(c: &KubeCluster, spec: &GuardSpec) -> anyhow::Result<()> {
    let t = &spec.target;
    let start = Instant::now() + GUARD_START;
    loop {
        match c.current_image(t).await {
            Ok(img) if img == spec.image => break,
            Ok(img) if Instant::now() >= start => {
                tracing::warn!(image = %img, "the Deployment did not get the new image; nothing to guard");
                return Ok(());
            }
            Err(e) if Instant::now() >= start => return Err(e),
            _ => sleep(POLL).await,
        }
    }
    let res = async {
        c.wait_rollout(t, Duration::from_secs(spec.timeout_seconds)).await?;
        c.verify(t, Duration::from_secs(spec.stabilize_seconds)).await
    }.await;
    let Err(e) = res else {
        tracing::info!(image = %spec.image, "the new controller is ready");
        return Ok(());
    };
    // The new controller can have restored the Deployment itself.
    if c.current_image(t).await? != spec.image {
        return Ok(());
    }
    tracing::warn!(error = %format!("{e:#}"), previous = %spec.previous, "the new controller did not get ready; restoring the previous image");
    c.set_image(t, &spec.previous, &spec.release, &spec.previous).await?;
    c.wait_rollout(t, Duration::from_secs(spec.timeout_seconds)).await
}

fn container_port(d: &Deployment, container: &str) -> Option<u64> {
    let c = d.spec.as_ref()?.template.spec.as_ref()?.containers.iter().find(|c| c.name == container)?;
    Some(c.ports.as_ref()?.first()?.container_port as u64)
}

impl Cluster for KubeCluster {
    async fn current_image(&self, t: &TargetConfig) -> anyhow::Result<String> {
        let d = self.deployments(&t.namespace).get(&t.deployment).await
            .with_context(|| format!("deployment {}/{}", t.namespace, t.deployment))?;
        d.spec.and_then(|s| s.template.spec)
            .and_then(|s| s.containers.into_iter().find(|c| c.name == t.container))
            .and_then(|c| c.image)
            .ok_or_else(|| anyhow!("deployment {}/{} has no container {}", t.namespace, t.deployment, t.container))
    }

    async fn set_image(&self, t: &TargetConfig, image: &str, release: &str, previous: &str) -> anyhow::Result<()> {
        let patch = serde_json::json!({
            "metadata": {"annotations": {ANN_ID: release, ANN_PREVIOUS: previous}},
            "spec": {"template": {"spec": {"containers": [{"name": t.container, "image": image}]}}},
        });
        self.deployments(&t.namespace)
            .patch(&t.deployment, &PatchParams { field_manager: Some(FIELD_MANAGER.into()), ..Default::default() }, &Patch::Strategic(&patch))
            .await?;
        Ok(())
    }

    async fn wait_rollout(&self, t: &TargetConfig, timeout: Duration) -> anyhow::Result<()> {
        let deadline = Instant::now() + timeout;
        loop {
            let (d, pods) = self.current_pods(t).await?;
            let want = d.spec.as_ref().and_then(|s| s.replicas).unwrap_or(1);
            let st = d.status.clone().unwrap_or_default();
            let observed = st.observed_generation.unwrap_or(0) >= d.metadata.generation.unwrap_or(0);
            if observed {
                if let Some(c) = st.conditions.iter().flatten().find(|c| c.type_ == "Progressing" && c.reason.as_deref() == Some("ProgressDeadlineExceeded")) {
                    bail!("progress deadline exceeded: {}", c.message.clone().unwrap_or_default());
                }
                if let Some(r) = pods.iter().find_map(fatal_reason) {
                    bail!("{r}");
                }
                let updated = st.updated_replicas.unwrap_or(0);
                if updated == want && st.replicas.unwrap_or(0) == want && st.available_replicas.unwrap_or(0) >= want {
                    return Ok(());
                }
            }
            if Instant::now() >= deadline {
                bail!("timed out after {}s: updated {}/{want}, available {}/{want}",
                    timeout.as_secs(), st.updated_replicas.unwrap_or(0), st.available_replicas.unwrap_or(0));
            }
            sleep(POLL).await;
        }
    }

    async fn preflight(&self, t: &TargetConfig, image: &str, release: &str) -> anyhow::Result<()> {
        let Some(args) = &t.preflight_args else { return Ok(()) };
        let limit = Duration::from_secs(t.preflight_timeout_seconds.unwrap_or(120));
        let d = self.deployments(&t.namespace).get(&t.deployment).await
            .with_context(|| format!("deployment {}/{}", t.namespace, t.deployment))?;
        let pods: Api<Pod> = Api::namespaced(self.client.clone(), &t.namespace);
        let pod = pods.create(&PostParams::default(), &preflight_pod(&d, t, image, release, args, limit)?).await
            .context("create preflight pod")?;
        let name = pod.metadata.name.clone().unwrap_or_default();
        let res = async {
            // The image pull counts too: wait a little longer than the
            // deadline of the pod.
            let deadline = Instant::now() + limit + Duration::from_secs(30);
            loop {
                let p = pods.get(&name).await?;
                match p.status.as_ref().and_then(|s| s.phase.as_deref()) {
                    Some("Succeeded") => return Ok(()),
                    Some("Failed") => {
                        let reason = p.status.as_ref().and_then(|s| s.reason.clone()).unwrap_or_else(|| "exit code not 0".into());
                        let tail = pods.logs(&name, &LogParams { tail_lines: Some(5), ..Default::default() }).await.unwrap_or_default();
                        bail!("pod {name}: {reason}: {}", tail.trim());
                    }
                    _ => {}
                }
                if let Some(r) = fatal_reason(&p) {
                    bail!("pod {name}: {r}");
                }
                if Instant::now() >= deadline {
                    bail!("pod {name}: no result after {}s", limit.as_secs());
                }
                sleep(POLL).await;
            }
        }.await;
        if let Err(e) = pods.delete(&name, &DeleteParams::background()).await {
            tracing::warn!(pod = %name, error = %e, "delete preflight pod");
        }
        res
    }

    async fn own_image(&self, t: &TargetConfig) -> anyhow::Result<String> {
        let name = self.pod_name.as_deref().ok_or_else(|| anyhow!("the name of the pod of this process is not known (MAGI_RELEASE_POD)"))?;
        let pods: Api<Pod> = Api::namespaced(self.client.clone(), &t.namespace);
        let p = pods.get(name).await.with_context(|| format!("pod {}/{name}", t.namespace))?;
        p.spec.and_then(|s| s.containers.into_iter().find(|c| c.name == t.container))
            .and_then(|c| c.image)
            .ok_or_else(|| anyhow!("pod {}/{name} has no container {}", t.namespace, t.container))
    }

    async fn start_guard(&self, t: &TargetConfig, image: &str, previous: &str, release: &str, guard: Guard) -> anyhow::Result<()> {
        let d = self.deployments(&t.namespace).get(&t.deployment).await
            .with_context(|| format!("deployment {}/{}", t.namespace, t.deployment))?;
        let spec = GuardSpec {
            target: t.clone(), image: image.into(), previous: previous.into(), release: release.into(),
            timeout_seconds: guard.timeout, stabilize_seconds: guard.stabilize, via_proxy: self.via_proxy,
        };
        let pods: Api<Pod> = Api::namespaced(self.client.clone(), &t.namespace);
        pods.create(&PostParams::default(), &guard_pod(&d, &spec)?).await.context("create guard pod")?;
        Ok(())
    }

    async fn end_guard(&self, t: &TargetConfig) -> anyhow::Result<()> {
        let pods: Api<Pod> = Api::namespaced(self.client.clone(), &t.namespace);
        // The Role has no deletecollection: delete each pod.
        let lp = ListParams::default().labels(&format!("{LABEL_GUARD}={}", t.deployment));
        for p in pods.list(&lp).await?.items {
            let name = p.metadata.name.unwrap_or_default();
            pods.delete(&name, &DeleteParams::background()).await.with_context(|| format!("delete guard pod {name}"))?;
        }
        Ok(())
    }

    async fn get_object(&self, r: &ObjRef) -> anyhow::Result<Option<Value>> {
        let o = self.objects(&r.api_version, &r.kind, &r.namespace)?.get_opt(&r.name).await?;
        Ok(o.map(serde_json::to_value).transpose()?)
    }

    /// Server-side apply with force: the objects of a manual render belong
    /// to the field manager of kubectl, and the release takes the fields
    /// of the render over. The fields of other managers stay. The fields
    /// of a client-side kubectl apply become the fields of the release
    /// first: else the apply cannot remove a field that the render dropped.
    async fn apply_object(&self, obj: &Value) -> anyhow::Result<Value> {
        let r = obj_ref(obj);
        let api = self.objects(&r.api_version, &r.kind, &r.namespace)?;
        self.take_over_client_side_apply(&api, &r).await
            .with_context(|| format!("take over the fields of kubectl client-side apply of {r}"))?;
        let after = api.patch(&r.name, &PatchParams::apply(FIELD_MANAGER).force(), &Patch::Apply(obj)).await?;
        Ok(serde_json::to_value(after)?)
    }

    /// Only the metadata: the controller does not read the values of a
    /// Secret.
    async fn secret_exists(&self, namespace: &str, name: &str) -> anyhow::Result<bool> {
        let secrets: Api<Secret> = Api::namespaced(self.client.clone(), namespace);
        Ok(secrets.get_metadata_opt(name).await?.is_some())
    }

    async fn list_objects(&self, api_version: &str, kind: &str, namespace: &str, selector: &str) -> anyhow::Result<Vec<Value>> {
        let items = self.objects(api_version, kind, namespace)?.list(&ListParams::default().labels(selector)).await?.items;
        items.into_iter().map(|o| serde_json::to_value(o).map_err(Into::into)).collect()
    }

    async fn verify(&self, t: &TargetConfig, window: Duration) -> anyhow::Result<()> {
        let deadline = Instant::now() + window;
        let mut first: HashMap<String, i32> = HashMap::new();
        // The failed probes in a row of each pod.
        let mut failed: HashMap<String, u32> = HashMap::new();
        loop {
            let (d, pods) = self.current_pods(t).await?;
            let want = d.spec.as_ref().and_then(|s| s.replicas).unwrap_or(1) as usize;
            let ready_pods: Vec<&Pod> = pods.iter().filter(|p| ready(p)).collect();
            if ready_pods.len() < want {
                bail!("{} of {want} new pods are ready", ready_pods.len());
            }
            let mut last_failure: Option<anyhow::Error> = None;
            for p in &ready_pods {
                let name = p.metadata.name.clone().unwrap_or_default();
                let n = restarts(p);
                if *first.entry(name.clone()).or_insert(n) < n {
                    bail!("pod {name} restarted during the stabilization window");
                }
                if let Some(path) = &t.health_path {
                    let port = t.health_port.or_else(|| container_port(&d, &t.container)).unwrap_or(8080);
                    match self.probe(t, p, path, port).await {
                        Ok(()) => {
                            failed.remove(&name);
                        }
                        Err(e) => {
                            let n = failed.entry(name.clone()).or_insert(0);
                            *n += 1;
                            tracing::warn!(pod = %name, failed_polls = *n, error = %format!("{e:#}"), "health probe failed");
                            if *n >= FAILED_POLLS {
                                return Err(e.context(format!("the health probe failed in {n} polls in a row")));
                            }
                            if last_failure.is_none() {
                                last_failure = Some(e);
                            }
                        }
                    }
                }
            }
            if Instant::now() >= deadline {
                return match last_failure {
                    Some(e) => Err(e.context("the last health probe of the stabilization window failed")),
                    None => Ok(()),
                };
            }
            sleep(POLL).await;
        }
    }
}

#[cfg(test)]
mod tests {
    use std::collections::HashMap;
    use std::sync::{Arc, Mutex};

    use axum::body::Bytes;
    use axum::extract::{Path, Query, State};
    use axum::routing::get;
    use serde_json::{Value, json};

    use super::*;
    use crate::api::{Release, ReleaseItem};
    use crate::controller::{ROLLING_ITSELF, Worker};
    use crate::store::{Record, Store};

    /// The Deployment "release" of the controller in a fake API server. A
    /// patch makes a new revision with one pod of the new image. The pod
    /// gets ready when its image is in `good`; else it crash-loops. The
    /// status of the Deployment tells of the new generation only when
    /// `observe` is set: before that, it is the status of the old pod.
    #[derive(Default)]
    struct Dep {
        image: String,
        generation: i64,
        observed: i64,
        observe: bool,
        good: Vec<String>,
        /// The body of each patch.
        patches: Vec<String>,
        guards: Vec<String>,
        deleted: Vec<String>,
        /// The IP of the pod, for a direct health probe.
        pod_ip: Option<String>,
    }

    type S = State<Arc<Mutex<Dep>>>;

    fn deployment(d: &mut Dep) -> Value {
        if d.observe {
            d.observed = d.generation;
        }
        let ready = d.observed == d.generation && d.good.contains(&d.image);
        // Before the generation is observed, the status is that of the old
        // pod, which was ready.
        let available = if d.observed < d.generation || ready { 1 } else { 0 };
        json!({"apiVersion": "apps/v1", "kind": "Deployment",
            "metadata": {"name": "release", "namespace": "magi", "uid": "uid-release", "generation": d.generation,
                "annotations": {REVISION: d.generation.to_string()}},
            "spec": {"replicas": 1, "selector": {"matchLabels": {"app": "release"}},
                "template": {"metadata": {"labels": {"app": "release"}}, "spec": {"containers": [{"name": "release", "image": d.image}]}}},
            "status": {"observedGeneration": d.observed, "replicas": 1, "updatedReplicas": 1, "availableReplicas": available}})
    }

    /// The pod of the current revision.
    fn pod(d: &Dep) -> Value {
        let ok = d.good.contains(&d.image);
        let state = if ok { json!({"running": {}}) } else { json!({"waiting": {"reason": "CrashLoopBackOff", "message": "back-off 40s"}}) };
        let mut p = json!({"apiVersion": "v1", "kind": "Pod",
            "metadata": {"name": format!("release-{}", d.generation), "namespace": "magi", "labels": {"app": "release"},
                "ownerReferences": [{"apiVersion": "apps/v1", "kind": "ReplicaSet", "name": format!("release-{}", d.generation), "uid": format!("uid-rs-{}", d.generation)}]},
            "spec": {"containers": [{"name": "release", "image": d.image}]},
            "status": {"phase": "Running", "conditions": [{"type": "Ready", "status": if ok { "True" } else { "False" }}],
                "containerStatuses": [{"name": "release", "ready": ok, "restartCount": if ok { 0 } else { 4 }, "image": d.image, "imageID": "", "state": state}]}});
        if let Some(ip) = &d.pod_ip {
            p["status"]["podIP"] = json!(ip);
        }
        p
    }

    fn list(api_version: &str, kind: &str, items: Vec<Value>) -> axum::Json<Value> {
        axum::Json(json!({"apiVersion": api_version, "kind": kind, "metadata": {}, "items": items}))
    }

    async fn serve(dep: Arc<Mutex<Dep>>) -> KubeCluster {
        let pods = |State(a): S, Query(q): Query<HashMap<String, String>>| async move {
            let d = a.lock().unwrap();
            if q.get("labelSelector").map(String::as_str) == Some(format!("{LABEL_GUARD}=release").as_str()) {
                return list("v1", "PodList", d.guards.iter().map(|n| json!({"metadata": {"name": n}})).collect());
            }
            list("v1", "PodList", vec![pod(&d)])
        };
        let one_pod = |State(a): S, Path(name): Path<String>| async move {
            let d = a.lock().unwrap();
            let p = pod(&d);
            if p["metadata"]["name"] == name.as_str() { Ok(axum::Json(p)) } else { Err(axum::http::StatusCode::NOT_FOUND) }
        };
        let create_pod = |State(a): S, body: Bytes| async move {
            let mut p: Value = serde_json::from_slice(&body).unwrap();
            let name = format!("{}1", p["metadata"]["generateName"].as_str().unwrap());
            p["metadata"]["name"] = json!(name.clone());
            a.lock().unwrap().guards.push(name);
            axum::Json(p)
        };
        let delete_pod = |State(a): S, Path(name): Path<String>| async move {
            let mut d = a.lock().unwrap();
            d.guards.retain(|g| *g != name);
            d.deleted.push(name.clone());
            axum::Json(json!({"apiVersion": "v1", "kind": "Pod", "metadata": {"name": name}}))
        };
        let get_dep = |State(a): S| async move { axum::Json(deployment(&mut a.lock().unwrap())) };
        let patch_dep = |State(a): S, body: Bytes| async move {
            let p: Value = serde_json::from_slice(&body).unwrap();
            let mut d = a.lock().unwrap();
            d.image = p["spec"]["template"]["spec"]["containers"][0]["image"].as_str().unwrap().to_string();
            d.generation += 1;
            d.patches.push(String::from_utf8_lossy(&body).into_owned());
            axum::Json(deployment(&mut d))
        };
        let rss = |State(a): S| async move {
            let g = a.lock().unwrap().generation;
            list("apps/v1", "ReplicaSetList", vec![json!({
                "metadata": {"name": format!("release-{g}"), "uid": format!("uid-rs-{g}"), "annotations": {REVISION: g.to_string()},
                    "ownerReferences": [{"apiVersion": "apps/v1", "kind": "Deployment", "name": "release", "uid": "uid-release"}]},
                "spec": {"selector": {"matchLabels": {"app": "release"}}}})])
        };
        let app = axum::Router::new()
            .route("/api/v1/namespaces/magi/pods", get(pods).post(create_pod))
            .route("/api/v1/namespaces/magi/pods/{name}", get(one_pod).delete(delete_pod))
            .route("/apis/apps/v1/namespaces/magi/deployments/release", get(get_dep).patch(patch_dep))
            .route("/apis/apps/v1/namespaces/magi/replicasets", get(rss))
            .with_state(dep);
        let l = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let url = format!("http://{}", l.local_addr().unwrap());
        tokio::spawn(async move { axum::serve(l, app).await.unwrap() });
        KubeCluster::new(kube::Client::try_from(kube::Config::new(url.parse().unwrap())).unwrap(), false)
    }

    fn me() -> TargetConfig {
        TargetConfig {
            name: "release".into(), namespace: "magi".into(), deployment: "release".into(), container: "release".into(),
            health_path: None, health_port: None, timeout_seconds: None, stabilize_seconds: None,
            health_timeout_seconds: None, preflight_args: None, preflight_timeout_seconds: None, controller: true,
        }
    }

    /// The data of the controller after the old process patched its own
    /// Deployment from release:1 to release:2.
    fn store_with_record(dir: &std::path::Path) -> Arc<Store> {
        let store = Arc::new(Store::open(dir).unwrap());
        store.put(Record {
            release: Release {
                id: "rel_self".into(), owner: "service:magi".into(), status: "rolling".into(), reason: None,
                items: vec![ReleaseItem { target: "release".into(), image: "release:2".into(), previous_image: "release:1".into(),
                    status: ROLLING_ITSELF.into(), message: None }],
                created_ms: 1, updated_ms: 1, applied: None, not_rendered: None,
            },
            rollback_of: None,
            manifests: None, targets: None,
        }).unwrap();
        store
    }

    fn worker(store: Arc<Store>, cluster: KubeCluster) -> Worker<KubeCluster> {
        Worker { store, targets: Arc::new(crate::config::Targets::fixed(vec![me()])), cluster,
            timeout: Duration::from_secs(20), stabilize: Duration::ZERO }
    }

    /// The new pod never gets ready. The guard puts the previous image
    /// back, and the old image starts again: it finds the record, records
    /// "failed", and removes the guard.
    #[tokio::test]
    async fn a_new_controller_that_does_not_get_ready_is_rolled_back() {
        let dep = Arc::new(Mutex::new(Dep {
            image: "release:2".into(), generation: 2, observed: 2, observe: true, good: vec!["release:1".into()],
            guards: vec!["release-guard-1".into()], ..Default::default()
        }));
        let mut c = serve(dep.clone()).await;
        let spec = GuardSpec { target: me(), image: "release:2".into(), previous: "release:1".into(), release: "rel_self".into(),
            timeout_seconds: 20, stabilize_seconds: 0, via_proxy: false };
        run_guard(&c, &spec).await.unwrap();
        {
            let d = dep.lock().unwrap();
            assert_eq!(d.image, "release:1");
            assert_eq!(d.patches.len(), 1);
            assert!(d.patches[0].contains("\"magi.release/id\":\"rel_self\""), "{}", d.patches[0]);
        }

        let dir = tempfile::tempdir().unwrap();
        let store = store_with_record(dir.path());
        c.pod_name = Some("release-3".into());
        let (tx, rx) = tokio::sync::mpsc::unbounded_channel();
        drop(tx);
        worker(store.clone(), c).run(rx).await;
        let r = store.get("rel_self").unwrap().release;
        assert_eq!((r.status.as_str(), r.items[0].status.as_str()), ("failed", "failed"));
        assert_eq!(r.items[0].message.as_deref(), Some("the new controller did not get ready; the controller runs release:1 again"));
        let d = dep.lock().unwrap();
        assert_eq!((d.patches.len(), d.deleted.clone()), (1, vec!["release-guard-1".to_string()]));
    }

    /// The new process waits for the rollout of its own revision. The
    /// status of the old pod (ready, but of the old generation) does not
    /// finish the release. When the new revision is ready, the release
    /// succeeded, and the guard goes away.
    #[tokio::test]
    async fn the_new_controller_waits_for_its_own_rollout() {
        let dep = Arc::new(Mutex::new(Dep {
            image: "release:2".into(), generation: 2, observed: 1, good: vec!["release:1".into(), "release:2".into()],
            guards: vec!["release-guard-1".into()], ..Default::default()
        }));
        let mut c = serve(dep.clone()).await;
        c.pod_name = Some("release-2".into());
        let dir = tempfile::tempdir().unwrap();
        let store = store_with_record(dir.path());
        let (tx, rx) = tokio::sync::mpsc::unbounded_channel();
        drop(tx);
        let run = tokio::spawn(worker(store.clone(), c).run(rx));
        sleep(Duration::from_secs(3)).await;
        assert_eq!(store.get("rel_self").unwrap().release.items[0].status, ROLLING_ITSELF);
        assert!(dep.lock().unwrap().deleted.is_empty());

        dep.lock().unwrap().observe = true;
        tokio::time::timeout(Duration::from_secs(10), run).await.unwrap().unwrap();
        let r = store.get("rel_self").unwrap().release;
        assert_eq!((r.status.as_str(), r.items[0].status.as_str()), ("succeeded", "succeeded"));
        let d = dep.lock().unwrap();
        assert!(d.patches.is_empty());
        assert_eq!(d.deleted, ["release-guard-1"]);
    }

    /// The guard pod runs the previous image with the arguments of the
    /// guard. It has no volume: the volume of the controller can be
    /// ReadWriteOnce.
    #[test]
    fn the_guard_pod_has_the_previous_image_and_no_volume() {
        let d: Deployment = serde_json::from_value(json!({
            "apiVersion": "apps/v1", "kind": "Deployment", "metadata": {"name": "release"},
            "spec": {"selector": {"matchLabels": {"app": "release"}}, "template": {"metadata": {"labels": {"app": "release"}}, "spec": {
                "serviceAccountName": "release",
                "containers": [{"name": "release", "image": "release:2", "volumeMounts": [{"name": "data", "mountPath": "/var/lib/magi-release"}],
                    "readinessProbe": {"httpGet": {"path": "/healthz", "port": 8080}}}],
                "volumes": [{"name": "data", "persistentVolumeClaim": {"claimName": "release-data"}}]}}},
        })).unwrap();
        let spec = GuardSpec { target: me(), image: "release:2".into(), previous: "release:1".into(), release: "rel_self".into(),
            timeout_seconds: 20, stabilize_seconds: 5, via_proxy: false };
        let p = guard_pod(&d, &spec).unwrap();
        let s = p.spec.unwrap();
        let c = &s.containers[0];
        assert_eq!(c.image.as_deref(), Some("release:1"));
        let args = c.args.clone().unwrap();
        assert_eq!(args[0], "guard");
        assert_eq!(serde_json::from_str::<GuardSpec>(&args[1]).unwrap(), spec);
        assert!(s.volumes.is_none() && c.volume_mounts.is_none() && c.readiness_probe.is_none());
        assert_eq!(s.service_account_name.as_deref(), Some("release"));
        assert_eq!(p.metadata.labels.unwrap()[LABEL_GUARD], "release");
    }

    /// The start reads the image of its own pod. With no pod name, no
    /// controller target, or a pod that the API server does not know, the
    /// image is "unknown".
    #[tokio::test]
    async fn the_start_reads_the_image_of_this_pod() {
        let dep = Arc::new(Mutex::new(Dep { image: "release:2".into(), generation: 2, ..Default::default() }));
        let mut c = serve(dep).await;
        assert_eq!(c.running_image(Some(&me())).await, "unknown");
        c.pod_name = Some("release-2".into());
        assert_eq!(c.running_image(Some(&me())).await, "release:2");
        assert_eq!(c.running_image(None).await, "unknown");
        c.pod_name = Some("release-9".into());
        assert_eq!(c.running_image(Some(&me())).await, "unknown");
    }

    /// A health endpoint of the pod. Call n gets answer n (a delay and a
    /// status); the calls after the last answer get the last answer. It
    /// returns the port and the count of calls.
    async fn health(answers: Vec<(Duration, u16)>) -> (u64, Arc<Mutex<usize>>) {
        let calls = Arc::new(Mutex::new(0usize));
        let state = (Arc::new(answers), calls.clone());
        let h = |State((answers, calls)): State<(Arc<Vec<(Duration, u16)>>, Arc<Mutex<usize>>)>| async move {
            let n = {
                let mut c = calls.lock().unwrap();
                *c += 1;
                *c - 1
            };
            let (delay, status) = answers[n.min(answers.len() - 1)];
            sleep(delay).await;
            axum::http::StatusCode::from_u16(status).unwrap()
        };
        let app = axum::Router::new().route("/healthz/deps", get(h)).with_state(state);
        let l = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let port = l.local_addr().unwrap().port() as u64;
        tokio::spawn(async move { axum::serve(l, app).await.unwrap() });
        (port, calls)
    }

    /// A ready new pod of release:2 at 127.0.0.1 and a target that probes
    /// the health endpoint with these answers.
    async fn probed(answers: Vec<(Duration, u16)>) -> (KubeCluster, TargetConfig, Arc<Mutex<usize>>) {
        let dep = Arc::new(Mutex::new(Dep {
            image: "release:2".into(), generation: 2, observed: 2, good: vec!["release:2".into()],
            pod_ip: Some("127.0.0.1".into()), ..Default::default()
        }));
        let c = serve(dep).await;
        let (port, calls) = health(answers).await;
        let t = TargetConfig { health_path: Some("/healthz/deps".into()), health_port: Some(port), ..me() };
        (c, t, calls)
    }

    const OK: (Duration, u16) = (Duration::ZERO, 200);
    const FAIL: (Duration, u16) = (Duration::ZERO, 503);

    /// The dependency checks of magi-server take up to 5 s. An answer in
    /// 4 s passes with the default time limit.
    #[tokio::test]
    async fn a_slow_health_answer_passes() {
        let (c, t, calls) = probed(vec![(Duration::from_secs(4), 200)]).await;
        c.verify(&t, Duration::ZERO).await.unwrap();
        assert_eq!(*calls.lock().unwrap(), 1);
    }

    /// A probe longer than the time limit of the target fails. The error
    /// tells the cause from the source chain of reqwest, not only "error
    /// sending request".
    #[tokio::test]
    async fn a_probe_over_the_time_limit_of_the_target_fails_with_its_cause() {
        let (c, mut t, _) = probed(vec![(Duration::from_secs(3), 200)]).await;
        t.health_timeout_seconds = Some(1);
        let e = format!("{:#}", c.verify(&t, Duration::ZERO).await.unwrap_err());
        assert!(e.starts_with("the last health probe of the stabilization window failed: pod release-2: GET /healthz/deps: "), "{e}");
        assert!(e.contains("timed out"), "{e}");
    }

    /// One failed probe in the window does not end the release.
    #[tokio::test]
    async fn one_failed_probe_then_passed_probes_pass() {
        let (c, t, calls) = probed(vec![FAIL, OK]).await;
        c.verify(&t, Duration::from_secs(3)).await.unwrap();
        assert!(*calls.lock().unwrap() >= 2);
    }

    /// Three failed polls in a row fail the release before the end of the
    /// window.
    #[tokio::test]
    async fn three_failed_probes_in_a_row_fail() {
        let (c, t, calls) = probed(vec![FAIL]).await;
        let start = Instant::now();
        let e = format!("{:#}", c.verify(&t, Duration::from_secs(60)).await.unwrap_err());
        assert_eq!(e, "the health probe failed in 3 polls in a row: pod release-2: GET /healthz/deps: status 503");
        assert_eq!(*calls.lock().unwrap(), 3);
        assert!(start.elapsed() < Duration::from_secs(30), "took {:?}", start.elapsed());
    }

    /// A passed probe resets the count: fail, fail, pass, fail, fail
    /// passes a window that ends with passed probes.
    #[tokio::test]
    async fn a_passed_probe_resets_the_failed_polls() {
        let (c, t, calls) = probed(vec![FAIL, FAIL, OK, FAIL, FAIL, OK]).await;
        c.verify(&t, Duration::from_secs(11)).await.unwrap();
        assert!(*calls.lock().unwrap() >= 6);
    }

    /// The last probe of the window must pass.
    #[tokio::test]
    async fn a_failed_last_probe_fails() {
        let (c, t, calls) = probed(vec![OK, OK, FAIL]).await;
        let e = format!("{:#}", c.verify(&t, Duration::from_secs(3)).await.unwrap_err());
        assert_eq!(e, "the last health probe of the stabilization window failed: pod release-2: GET /healthz/deps: status 503");
        assert_eq!(*calls.lock().unwrap(), 3);
    }

    /// A pod that is not ready still fails at once.
    #[tokio::test]
    async fn a_pod_that_is_not_ready_fails_at_once() {
        let dep = Arc::new(Mutex::new(Dep {
            image: "release:2".into(), generation: 2, observed: 2, pod_ip: Some("127.0.0.1".into()), ..Default::default()
        }));
        let c = serve(dep).await;
        let (port, calls) = health(vec![OK]).await;
        let t = TargetConfig { health_path: Some("/healthz/deps".into()), health_port: Some(port), ..me() };
        let start = Instant::now();
        let e = c.verify(&t, Duration::from_secs(60)).await.unwrap_err();
        assert_eq!(e.to_string(), "0 of 1 new pods are ready");
        assert!(start.elapsed() < Duration::from_secs(5));
        assert_eq!(*calls.lock().unwrap(), 0);
    }

    /// Objects in a fake API server with a small model of server-side
    /// apply: an apply removes each field that its manager had and the new
    /// applied object does not have, except the fields of other entries.
    /// A change of the spec increments `metadata.generation`. The rollout
    /// of a Deployment is done at once, except for a Deployment in `held`.
    /// The lists of ReplicaSets and pods come from the Deployments: one
    /// ReplicaSet of the generation, and one ready pod when the rollout is
    /// done.
    #[derive(Default)]
    struct Objects {
        /// The live objects by URL path.
        live: HashMap<String, Value>,
        /// The body of each merge patch.
        merges: Vec<Value>,
        /// The count of applies.
        applies: usize,
        /// The count of merge patches that get 409: an other client
        /// changes the object before each.
        conflicts: usize,
        /// The names of the Deployments whose rollout has no new pod until
        /// the test ends it (`end_rollout`), as with the strategy Recreate.
        held: Vec<String>,
        /// The applies, the image patches, and the end of each held
        /// rollout, in their order.
        events: Vec<String>,
    }

    /// The status of a Deployment at its generation: the rollout is done,
    /// or it has no new pod yet.
    fn rollout_status(d: &mut Value, done: bool) {
        let want = d["spec"]["replicas"].as_i64().unwrap_or(1);
        let n = if done { want } else { 0 };
        d["status"] = json!({"observedGeneration": d["metadata"]["generation"], "replicas": n, "updatedReplicas": n, "availableReplicas": n});
    }

    fn rolled_out(d: &Value) -> bool {
        d["status"]["observedGeneration"] == d["metadata"]["generation"] && d["status"]["availableReplicas"] == d["spec"]["replicas"]
    }

    /// Ends the held rollout of the Deployment `name` of namespace magi.
    fn end_rollout(s: &mut Objects, name: &str) {
        s.held.retain(|h| h != name);
        rollout_status(s.live.get_mut(&format!("/apis/apps/v1/namespaces/magi/deployments/{name}")).unwrap(), true);
        s.events.push(format!("rolled out {name}"));
    }

    /// The ReplicaSets (`ReplicaSetList`) or the pods (`PodList`) of the
    /// Deployments of namespace `ns`.
    fn workload_list(s: &Objects, ns: &str, kind: &str) -> Value {
        let prefix = format!("/apis/apps/v1/namespaces/{ns}/deployments/");
        let items: Vec<Value> = s.live.iter().filter(|(k, _)| k.starts_with(&prefix)).filter_map(|(_, d)| {
            let name = d["metadata"]["name"].as_str().unwrap();
            let rs = format!("{name}-{}", d["metadata"]["generation"]);
            let labels = d["spec"]["selector"]["matchLabels"].clone();
            if kind == "ReplicaSetList" {
                let rev = d["metadata"]["annotations"][REVISION].as_str().unwrap_or_default();
                return Some(json!({"metadata": {"name": rs, "uid": format!("uid-{rs}"), "annotations": {REVISION: rev},
                    "ownerReferences": [{"apiVersion": "apps/v1", "kind": "Deployment", "name": name, "uid": d["metadata"]["uid"]}]},
                    "spec": {"selector": {"matchLabels": labels}}}));
            }
            rolled_out(d).then(|| json!({"metadata": {"name": format!("{rs}-1"), "labels": labels,
                    "ownerReferences": [{"apiVersion": "apps/v1", "kind": "ReplicaSet", "name": rs, "uid": format!("uid-{rs}")}]},
                "spec": {"containers": d["spec"]["template"]["spec"]["containers"]},
                "status": {"phase": "Running", "conditions": [{"type": "Ready", "status": "True"}]}}))
        }).collect();
        let api_version = if kind == "PodList" { "v1" } else { "apps/v1" };
        json!({"apiVersion": api_version, "kind": kind, "metadata": {}, "items": items})
    }

    type O = State<Arc<Mutex<Objects>>>;

    fn status(code: u16, reason: &str) -> (axum::http::StatusCode, axum::Json<Value>) {
        (axum::http::StatusCode::from_u16(code).unwrap(),
            axum::Json(json!({"apiVersion": "v1", "kind": "Status", "status": "Failure", "reason": reason, "code": code, "message": reason})))
    }

    fn bump(o: &mut Value) {
        let rv: u64 = o["metadata"]["resourceVersion"].as_str().unwrap().parse().unwrap();
        o["metadata"]["resourceVersion"] = json!((rv + 1).to_string());
    }

    /// RFC 7386: null removes a field, a list replaces the list.
    fn merge_patch(live: &mut Value, patch: &Value) {
        let Value::Object(p) = patch else { *live = patch.clone(); return };
        if !live.is_object() {
            *live = json!({});
        }
        let l = live.as_object_mut().unwrap();
        for (k, v) in p {
            if v.is_null() {
                l.remove(k);
            } else {
                merge_patch(l.entry(k.clone()).or_insert(Value::Null), v);
            }
        }
    }

    fn named(a: &[Value]) -> bool {
        a.iter().all(|i| i.get("name").is_some())
    }

    /// The fieldsV1 set of an applied object: maps by key, lists of items
    /// with a name by name, each other value as a leaf.
    fn fields_of(v: &Value) -> Value {
        match v {
            Value::Object(m) if !m.is_empty() => Value::Object(m.iter().map(|(k, v)| (format!("f:{k}"), fields_of(v))).collect()),
            Value::Array(a) if !a.is_empty() && named(a) => {
                let mut s = Map::from_iter([(".".to_string(), json!({}))]);
                for i in a {
                    let mut f = fields_of(i);
                    f["."] = json!({});
                    s.insert(format!("k:{}", json!({"name": i["name"]})), f);
                }
                Value::Object(s)
            }
            _ => json!({}),
        }
    }

    /// The fields of set `a` that set `b` does not have.
    fn minus(a: &Value, b: &Value) -> Value {
        let (Some(a), Some(b)) = (a.as_object(), b.as_object()) else { return a.clone() };
        Value::Object(a.iter().filter_map(|(k, v)| match b.get(k) {
            None => Some((k.clone(), v.clone())),
            Some(_) if v.as_object().is_none_or(Map::is_empty) => None,
            Some(bv) => Some((k.clone(), minus(v, bv))).filter(|(_, d)| d.as_object().is_some_and(|d| !d.is_empty())),
        }).collect())
    }

    /// Removes the fields of `set` from `live`.
    fn prune(live: &mut Value, set: &Map<String, Value>) {
        for (k, sub) in set {
            let sub = sub.as_object().unwrap();
            if let Some(name) = k.strip_prefix("f:") {
                let Some(m) = live.as_object_mut() else { continue };
                if m.get_mut(name).is_some_and(|c| gone(c, sub)) {
                    m.remove(name);
                }
            } else if let Some(key) = k.strip_prefix("k:") {
                let key: Value = serde_json::from_str(key).unwrap();
                let Some(a) = live.as_array_mut() else { continue };
                if let Some(i) = a.iter().position(|x| x["name"] == key["name"]) {
                    if gone(&mut a[i], sub) {
                        a.remove(i);
                    }
                }
            }
        }
    }

    /// Whether a field goes: the set has it as a leaf, or nothing of it
    /// stays.
    fn gone(live: &mut Value, sub: &Map<String, Value>) -> bool {
        if sub.is_empty() {
            return true;
        }
        prune(live, sub);
        live.as_object().is_some_and(Map::is_empty) || live.as_array().is_some_and(Vec::is_empty)
    }

    /// Merges an applied object into the live object: lists of named items
    /// by name.
    fn merge_applied(live: &mut Value, applied: &Value) {
        match (live, applied) {
            (Value::Object(l), Value::Object(a)) => {
                for (k, v) in a {
                    match l.get_mut(k) {
                        Some(x) => merge_applied(x, v),
                        None => {
                            l.insert(k.clone(), v.clone());
                        }
                    }
                }
            }
            (Value::Array(l), Value::Array(a)) if named(l) && named(a) => {
                for item in a {
                    match l.iter_mut().find(|x| x["name"] == item["name"]) {
                        Some(x) => merge_applied(x, item),
                        None => l.push(item.clone()),
                    }
                }
            }
            (l, a) => *l = a.clone(),
        }
    }

    fn server_side_apply(live: &mut Value, body: &Value, manager: &str) {
        let mut config = body.clone();
        for k in ["apiVersion", "kind"] {
            config.as_object_mut().unwrap().remove(k);
        }
        for k in ["name", "namespace"] {
            config["metadata"].as_object_mut().unwrap().remove(k);
        }
        let new = fields_of(&config);
        let mut entries = live["metadata"]["managedFields"].as_array().cloned().unwrap_or_default();
        let mine = |e: &Value| e["manager"] == manager && e["operation"] == "Apply";
        let mut removed = minus(&entries.iter().find(|e| mine(e)).map_or(json!({}), |e| e["fieldsV1"].clone()), &new);
        for e in entries.iter().filter(|e| !mine(e)) {
            removed = minus(&removed, &e["fieldsV1"]);
        }
        prune(live, removed.as_object().unwrap());
        merge_applied(live, &config);
        let entry = json!({"manager": manager, "operation": "Apply", "apiVersion": body["apiVersion"], "fieldsType": "FieldsV1", "fieldsV1": new});
        match entries.iter_mut().find(|e| mine(e)) {
            Some(e) => *e = entry,
            None => entries.push(entry),
        }
        live["metadata"]["managedFields"] = json!(entries);
    }

    async fn serve_objects(objs: Arc<Mutex<Objects>>) -> KubeCluster {
        let api = |State(a): O, method: axum::http::Method, uri: axum::http::Uri, headers: axum::http::HeaderMap, body: Bytes| async move {
            let mut s = a.lock().unwrap();
            let path = uri.path().to_string();
            if method == axum::http::Method::GET {
                if let Some(ns) = path.strip_prefix("/apis/apps/v1/namespaces/").and_then(|p| p.strip_suffix("/replicasets")) {
                    return (axum::http::StatusCode::OK, axum::Json(workload_list(&s, ns, "ReplicaSetList")));
                }
                if let Some(ns) = path.strip_prefix("/api/v1/namespaces/").and_then(|p| p.strip_suffix("/pods")) {
                    return (axum::http::StatusCode::OK, axum::Json(workload_list(&s, ns, "PodList")));
                }
                return match s.live.get(&path) {
                    Some(o) => (axum::http::StatusCode::OK, axum::Json(o.clone())),
                    None => status(404, "NotFound"),
                };
            }
            if method != axum::http::Method::PATCH {
                return status(405, "MethodNotAllowed");
            }
            let patch: Value = serde_json::from_slice(&body).unwrap();
            let kind = headers.get("content-type").and_then(|v| v.to_str().ok()).unwrap_or_default().to_string();
            let query: HashMap<String, String> = uri.query().map(|q| q.split('&').filter_map(|p| p.split_once('='))
                .map(|(k, v)| (k.to_string(), v.to_string())).collect()).unwrap_or_default();
            let s = &mut *s;
            let Some(live) = s.live.get_mut(&path) else { return status(404, "NotFound") };
            let spec = live["spec"].clone();
            let name = live["metadata"]["name"].as_str().unwrap_or_default().to_string();
            match kind.as_str() {
                "application/merge-patch+json" => {
                    s.merges.push(patch.clone());
                    if s.conflicts > 0 {
                        s.conflicts -= 1;
                        bump(live);
                        return status(409, "Conflict");
                    }
                    if patch["metadata"]["resourceVersion"] != live["metadata"]["resourceVersion"] {
                        return status(409, "Conflict");
                    }
                    merge_patch(live, &patch);
                }
                "application/apply-patch+yaml" => {
                    assert_eq!(query.get("force").map(String::as_str), Some("true"));
                    s.applies += 1;
                    server_side_apply(live, &patch, &query["fieldManager"]);
                    s.events.push(format!("apply {name}"));
                }
                // The image patch of an item (`set_image`).
                "application/strategic-merge-patch+json" => {
                    for c in patch["spec"]["template"]["spec"]["containers"].as_array().unwrap() {
                        let containers = live["spec"]["template"]["spec"]["containers"].as_array_mut().unwrap();
                        containers.iter_mut().find(|l| l["name"] == c["name"]).unwrap()["image"] = c["image"].clone();
                        s.events.push(format!("image {name}={}", c["image"].as_str().unwrap()));
                    }
                    merge_patch(&mut live["metadata"]["annotations"], &patch["metadata"]["annotations"]);
                }
                k => panic!("patch type {k}"),
            }
            if live["spec"] != spec {
                live["metadata"]["generation"] = json!(live["metadata"]["generation"].as_i64().unwrap_or(0) + 1);
                if live["kind"] == "Deployment" {
                    rollout_status(live, !s.held.contains(&name));
                }
            }
            bump(live);
            (axum::http::StatusCode::OK, axum::Json(live.clone()))
        };
        let app = axum::Router::new().fallback(api).with_state(objs);
        let l = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let url = format!("http://{}", l.local_addr().unwrap());
        tokio::spawn(async move { axum::serve(l, app).await.unwrap() });
        KubeCluster::new(kube::Client::try_from(kube::Config::new(url.parse().unwrap())).unwrap(), false)
    }

    const DEPLOYMENT: &str = "/apis/apps/v1/namespaces/magi/deployments/magi";
    const PVC: &str = "/api/v1/namespaces/magi/persistentvolumeclaims/magi-data";

    /// The fieldsV1 of the env `name` of a container.
    fn env_item(name: &str) -> Map<String, Value> {
        Map::from_iter([(format!("k:{}", json!({"name": name})), json!({".": {}, "f:name": {}, "f:value": {}}))])
    }

    /// The fieldsV1 of the env list with these names.
    fn env_fields(names: &[&str]) -> Value {
        let mut env = Map::from_iter([(".".to_string(), json!({}))]);
        for n in names {
            env.extend(env_item(n));
        }
        Value::Object(env)
    }

    /// The entries of the managers that are not a client-side apply: the
    /// status of k3s, an env of `kubectl set env`, and the image patch of a
    /// release.
    fn other_entries() -> Vec<Value> {
        vec![
            json!({"manager": "k3s", "operation": "Update", "apiVersion": "apps/v1", "time": "2026-12-01T00:00:00Z", "subresource": "status",
                "fieldsType": "FieldsV1", "fieldsV1": {"f:status": {"f:replicas": {}}}}),
            json!({"manager": "k3s", "operation": "Update", "apiVersion": "apps/v1", "time": "2026-12-01T00:00:00Z",
                "fieldsType": "FieldsV1", "fieldsV1": {"f:metadata": {"f:annotations": {"f:deployment.kubernetes.io/revision": {}}}}}),
            json!({"manager": "kubectl-set", "operation": "Update", "apiVersion": "apps/v1", "time": "2026-12-02T00:00:00Z",
                "fieldsType": "FieldsV1", "fieldsV1": {"f:spec": {"f:template": {"f:spec": {"f:containers": {
                    "k:{\"name\":\"magi\"}": {"f:env": env_item("MAGI_DEBUG")}}}}}}}),
            json!({"manager": FIELD_MANAGER, "operation": "Update", "apiVersion": "apps/v1", "time": "2026-12-03T00:00:00Z",
                "fieldsType": "FieldsV1", "fieldsV1": {"f:metadata": {"f:annotations": {"f:magi.release/id": {}}},
                    "f:spec": {"f:template": {"f:spec": {"f:containers": {"k:{\"name\":\"magi\"}": {"f:image": {}}}}}}}}),
        ]
    }

    /// The fields of the client-side apply of the first install: the env
    /// MAGI_AUTH_KEYS and the volume auth-public, which the new render
    /// does not have.
    fn client_side_fields() -> Value {
        let env = env_fields(&["MAGI_AUTH_KEYS", "MAGI_LISTEN"]);
        json!({
            "f:metadata": {"f:annotations": {".": {}, format!("f:{LAST_APPLIED}"): {}}, "f:labels": {".": {}, "f:app": {}}},
            "f:spec": {"f:replicas": {}, "f:template": {"f:spec": {
                "f:containers": {"k:{\"name\":\"magi\"}": {".": {}, "f:name": {}, "f:image": {}, "f:env": env}},
                "f:volumes": {".": {}, "k:{\"name\":\"auth-public\"}": {".": {}, "f:name": {}, "f:secret": {"f:secretName": {}}}},
            }}},
        })
    }

    /// The Deployment magi with the given entries in managedFields.
    fn live_magi(entries: Vec<Value>) -> Value {
        json!({"apiVersion": "apps/v1", "kind": "Deployment",
            "metadata": {"name": "magi", "namespace": "magi", "resourceVersion": "7", "labels": {"app": "magi"},
                "annotations": {LAST_APPLIED: "{\"kind\":\"Deployment\"}", "deployment.kubernetes.io/revision": "4", "magi.release/id": "rel_1"},
                "managedFields": entries},
            "spec": {"replicas": 1, "template": {"spec": {
                "containers": [{"name": "magi", "image": "magi:1", "env": [
                    {"name": "MAGI_AUTH_KEYS", "value": "k1"}, {"name": "MAGI_LISTEN", "value": ":8080"}, {"name": "MAGI_DEBUG", "value": "1"}]}],
                "volumes": [{"name": "auth-public", "secret": {"secretName": "magi-auth-public"}}]}}},
            "status": {"replicas": 1}})
    }

    /// The render of commit 8d88a57f: no MAGI_AUTH_KEYS, no volume
    /// auth-public.
    fn rendered_magi() -> Value {
        json!({"apiVersion": "apps/v1", "kind": "Deployment", "metadata": {"name": "magi", "namespace": "magi", "labels": {"app": "magi"}},
            "spec": {"replicas": 1, "template": {"spec": {"containers": [{"name": "magi", "image": "magi:1",
                "env": [{"name": "MAGI_LISTEN", "value": ":8080"}]}]}}}})
    }

    fn env_names(o: &Value) -> Vec<&str> {
        o["spec"]["template"]["spec"]["containers"][0]["env"].as_array().unwrap().iter().map(|e| e["name"].as_str().unwrap()).collect()
    }

    fn entries_of<'a>(o: &'a Value, manager: &str, operation: &str) -> Vec<&'a Value> {
        o["metadata"]["managedFields"].as_array().unwrap().iter().filter(|e| e["manager"] == manager && e["operation"] == operation).collect()
    }

    /// A buffer of the log lines.
    #[derive(Clone, Default)]
    struct Log(Arc<Mutex<Vec<u8>>>);

    impl std::io::Write for Log {
        fn write(&mut self, b: &[u8]) -> std::io::Result<usize> {
            self.0.lock().unwrap().extend_from_slice(b);
            Ok(b.len())
        }
        fn flush(&mut self) -> std::io::Result<()> {
            Ok(())
        }
    }

    /// The first install was a client-side `kubectl apply`. The release
    /// takes its fields over with one patch of the managedFields with the
    /// resourceVersion of the read, and removes its annotation. Then the
    /// apply removes the env and the volume that the render no longer has.
    /// The entries of the other managers and their fields stay.
    #[tokio::test]
    async fn the_apply_removes_a_field_of_a_client_side_apply() {
        let mut entries = vec![json!({"manager": "kubectl-client-side-apply", "operation": "Update", "apiVersion": "apps/v1",
            "time": "2026-11-23T10:00:00Z", "fieldsType": "FieldsV1", "fieldsV1": client_side_fields()})];
        entries.extend(other_entries());
        let objs = Arc::new(Mutex::new(Objects::default()));
        objs.lock().unwrap().live.insert(DEPLOYMENT.into(), live_magi(entries));
        let c = serve_objects(objs.clone()).await;
        let log = Log::default();
        let w = log.clone();
        // With one dispatcher, tracing asks only the dispatcher of the
        // thread that reaches a log call first, and an other test thread
        // has none. With two, it asks each dispatcher.
        let _second = tracing::Dispatch::new(tracing::subscriber::NoSubscriber::default());
        let _g = tracing::subscriber::set_default(tracing_subscriber::fmt().with_ansi(false).with_writer(move || w.clone()).finish());

        c.apply_object(&rendered_magi()).await.unwrap();

        let s = objs.lock().unwrap();
        assert_eq!(s.merges.len(), 1);
        assert_eq!(s.applies, 1);
        let m = &s.merges[0]["metadata"];
        assert_eq!(s.merges[0].as_object().unwrap().keys().collect::<Vec<_>>(), ["metadata"]);
        assert_eq!(m["resourceVersion"], "7");
        assert_eq!(m["annotations"], json!({LAST_APPLIED: null}));
        // The take-over: the entry of kubectl-client-side-apply is now the
        // Apply entry of magi-release, without the annotation.
        let mut want = client_side_fields();
        want["f:metadata"]["f:annotations"] = json!({".": {}});
        let mut sent = vec![json!({"manager": FIELD_MANAGER, "operation": "Apply", "apiVersion": "apps/v1",
            "time": "2026-11-23T10:00:00Z", "fieldsType": "FieldsV1", "fieldsV1": want})];
        sent.extend(other_entries());
        assert_eq!(m["managedFields"], json!(sent));

        let live = &s.live[DEPLOYMENT];
        assert_eq!(env_names(live), ["MAGI_LISTEN", "MAGI_DEBUG"]);
        assert_eq!(live["spec"]["template"]["spec"].get("volumes"), None, "{live}");
        assert_eq!(live["metadata"]["annotations"], json!({"deployment.kubernetes.io/revision": "4", "magi.release/id": "rel_1"}));
        assert!(entries_of(live, "kubectl-client-side-apply", "Update").is_empty());
        assert_eq!(entries_of(live, FIELD_MANAGER, "Apply").len(), 1);
        let others: Vec<&Value> = live["metadata"]["managedFields"].as_array().unwrap().iter()
            .filter(|e| !(e["manager"] == FIELD_MANAGER && e["operation"] == "Apply")).collect();
        assert_eq!(others, other_entries().iter().collect::<Vec<_>>());

        let lines = String::from_utf8(log.0.lock().unwrap().clone()).unwrap();
        let took: Vec<&str> = lines.lines().filter(|l| l.contains("took over the fields of a client-side kubectl apply")).collect();
        assert_eq!(took.len(), 1, "{lines}");
        assert!(took[0].contains("object=Deployment/magi") && took[0].contains("managers=kubectl-client-side-apply"), "{}", took[0]);
    }

    /// An object with no entry of a client-side apply gets no take-over
    /// patch. The apply removes a field of the release as before, and the
    /// annotation and the other entries stay.
    #[tokio::test]
    async fn an_object_without_a_client_side_apply_is_applied_as_before() {
        let env = env_fields(&["MAGI_AUTH_KEYS", "MAGI_LISTEN"]);
        let mut entries = vec![json!({"manager": FIELD_MANAGER, "operation": "Apply", "apiVersion": "apps/v1", "time": "2026-12-04T00:00:00Z",
            "fieldsType": "FieldsV1", "fieldsV1": {"f:spec": {"f:template": {"f:spec": {"f:containers": {
                "k:{\"name\":\"magi\"}": {".": {}, "f:name": {}, "f:env": env}}}}}}})];
        entries.extend(other_entries());
        let objs = Arc::new(Mutex::new(Objects::default()));
        objs.lock().unwrap().live.insert(DEPLOYMENT.into(), live_magi(entries));
        let c = serve_objects(objs.clone()).await;

        c.apply_object(&rendered_magi()).await.unwrap();

        let s = objs.lock().unwrap();
        assert!(s.merges.is_empty(), "{:?}", s.merges);
        assert_eq!(s.applies, 1);
        let live = &s.live[DEPLOYMENT];
        assert_eq!(env_names(live), ["MAGI_LISTEN", "MAGI_DEBUG"]);
        // Nobody of the entries has the volume: it stays.
        assert_eq!(live["spec"]["template"]["spec"]["volumes"][0]["name"], "auth-public");
        assert_eq!(live["metadata"]["annotations"][LAST_APPLIED], "{\"kind\":\"Deployment\"}");
        let others: Vec<&Value> = live["metadata"]["managedFields"].as_array().unwrap().iter()
            .filter(|e| !(e["manager"] == FIELD_MANAGER && e["operation"] == "Apply")).collect();
        assert_eq!(others, other_entries().iter().collect::<Vec<_>>());
    }

    /// A PVC of an older kubectl (manager `kubectl`) with an Apply entry of
    /// the release: the fields go into that entry. The render still sets
    /// the spec, so the PVC keeps it.
    #[tokio::test]
    async fn a_pvc_keeps_its_spec_after_the_take_over() {
        let spec = json!({"accessModes": ["ReadWriteOnce"], "resources": {"requests": {"storage": "1Gi"}}});
        let k3s = json!({"manager": "k3s", "operation": "Update", "apiVersion": "v1", "time": "2026-11-23T10:00:01Z",
            "fieldsType": "FieldsV1", "fieldsV1": {"f:spec": {"f:volumeName": {}}}});
        let ours = json!({"manager": FIELD_MANAGER, "operation": "Apply", "apiVersion": "v1", "time": "2026-12-04T00:00:00Z",
            "fieldsType": "FieldsV1", "fieldsV1": {"f:metadata": {"f:labels": {"f:app.kubernetes.io/part-of": {}}}}});
        let kubectl = json!({"manager": "kubectl", "operation": "Update", "apiVersion": "v1", "time": "2026-11-23T10:00:00Z",
            "fieldsType": "FieldsV1", "fieldsV1": {
                "f:metadata": {"f:annotations": {".": {}, format!("f:{LAST_APPLIED}"): {}}},
                "f:spec": {"f:accessModes": {}, "f:resources": {"f:requests": {".": {}, "f:storage": {}}}}}});
        let objs = Arc::new(Mutex::new(Objects::default()));
        objs.lock().unwrap().live.insert(PVC.into(), json!({"apiVersion": "v1", "kind": "PersistentVolumeClaim",
            "metadata": {"name": "magi-data", "namespace": "magi", "resourceVersion": "3", "labels": {"app.kubernetes.io/part-of": "magi"},
                "annotations": {LAST_APPLIED: "{}"}, "managedFields": [kubectl, ours, k3s.clone()]},
            "spec": {"accessModes": ["ReadWriteOnce"], "resources": {"requests": {"storage": "1Gi"}}, "volumeName": "pv-1"}}));
        let c = serve_objects(objs.clone()).await;

        c.apply_object(&json!({"apiVersion": "v1", "kind": "PersistentVolumeClaim",
            "metadata": {"name": "magi-data", "namespace": "magi", "labels": {"app.kubernetes.io/part-of": "magi"}}, "spec": spec})).await.unwrap();

        let s = objs.lock().unwrap();
        assert_eq!(s.merges.len(), 1);
        assert_eq!(s.merges[0]["metadata"]["managedFields"], json!([
            {"manager": FIELD_MANAGER, "operation": "Apply", "apiVersion": "v1", "time": "2026-12-04T00:00:00Z", "fieldsType": "FieldsV1",
                "fieldsV1": {"f:metadata": {"f:labels": {"f:app.kubernetes.io/part-of": {}}, "f:annotations": {".": {}}},
                    "f:spec": {"f:accessModes": {}, "f:resources": {"f:requests": {".": {}, "f:storage": {}}}}}},
            k3s,
        ]));
        let live = &s.live[PVC];
        assert_eq!(live["spec"], json!({"accessModes": ["ReadWriteOnce"], "resources": {"requests": {"storage": "1Gi"}}, "volumeName": "pv-1"}));
        assert_eq!(live["metadata"]["annotations"].get(LAST_APPLIED), None, "{live}");
        assert!(entries_of(live, "kubectl", "Update").is_empty());
    }

    /// An other client changes the object between the read and the patch:
    /// the API server refuses the patch, and the take-over reads the object
    /// again and patches with the new resourceVersion.
    #[tokio::test]
    async fn the_take_over_reads_again_after_a_conflict() {
        let entries = vec![json!({"manager": "kubectl-client-side-apply", "operation": "Update", "apiVersion": "apps/v1",
            "time": "2026-11-23T10:00:00Z", "fieldsType": "FieldsV1", "fieldsV1": client_side_fields()})];
        let objs = Arc::new(Mutex::new(Objects { conflicts: 1, ..Default::default() }));
        objs.lock().unwrap().live.insert(DEPLOYMENT.into(), live_magi(entries));
        let c = serve_objects(objs.clone()).await;

        c.apply_object(&rendered_magi()).await.unwrap();

        let s = objs.lock().unwrap();
        let versions: Vec<&Value> = s.merges.iter().map(|m| &m["metadata"]["resourceVersion"]).collect();
        assert_eq!(versions, [&json!("7"), &json!("8")]);
        assert_eq!(env_names(&s.live[DEPLOYMENT]), ["MAGI_LISTEN", "MAGI_DEBUG"]);
    }

    /// The take-over stops after 5 conflicts, and the release does not
    /// apply the object.
    #[tokio::test]
    async fn the_take_over_stops_after_five_conflicts() {
        let entries = vec![json!({"manager": "kubectl-client-side-apply", "operation": "Update", "apiVersion": "apps/v1",
            "time": "2026-11-23T10:00:00Z", "fieldsType": "FieldsV1", "fieldsV1": client_side_fields()})];
        let objs = Arc::new(Mutex::new(Objects { conflicts: 9, ..Default::default() }));
        objs.lock().unwrap().live.insert(DEPLOYMENT.into(), live_magi(entries));
        let c = serve_objects(objs.clone()).await;

        let e = format!("{:#}", c.apply_object(&rendered_magi()).await.unwrap_err());
        assert_eq!(e, "take over the fields of kubectl client-side apply of Deployment/magi: an other client changed the object during each of 5 tries");
        let s = objs.lock().unwrap();
        assert_eq!((s.merges.len(), s.applies), (5, 0));
    }

    /// The live objects of a plan: the Deployment magi with `entries`, and
    /// no NetworkPolicy (the plan lists them for its guard).
    fn plan_objects(entries: Vec<Value>) -> Arc<Mutex<Objects>> {
        let objs = Arc::new(Mutex::new(Objects::default()));
        let mut s = objs.lock().unwrap();
        let mut live = live_magi(entries);
        live["spec"]["template"]["spec"]["containers"][0]["securityContext"] = json!({"allowPrivilegeEscalation": false});
        s.live.insert(DEPLOYMENT.into(), live);
        s.live.insert("/apis/networking.k8s.io/v1/namespaces/magi/networkpolicies".into(),
            json!({"apiVersion": "networking.k8s.io/v1", "kind": "NetworkPolicyList", "metadata": {}, "items": []}));
        drop(s);
        objs
    }

    /// The render of 8d88a57f for a Deployment whose container had only
    /// the env MAGI_AUTH_KEYS (and MAGI_LISTEN of an other manager), and
    /// whose pod had only the volume auth-public: the container has no env,
    /// and the pod has no volumes. Each rendered field is in the live
    /// object, so the comparison of the fields sees no change. The guard
    /// of a Deployment needs `allowPrivilegeEscalation: false`, as each
    /// Deployment of render.py has it.
    fn rendered_without_env() -> Value {
        let mut o = rendered_magi();
        let c = &mut o["spec"]["template"]["spec"]["containers"][0];
        c.as_object_mut().unwrap().remove("env");
        c["securityContext"] = json!({"allowPrivilegeEscalation": false});
        o
    }

    /// The lines of the log with `text`.
    fn lines_with(log: &Log, text: &str) -> Vec<String> {
        let all = String::from_utf8(log.0.lock().unwrap().clone()).unwrap();
        all.lines().filter(|l| l.contains(text)).map(String::from).collect()
    }

    /// The first release after a client-side `kubectl apply`: the render
    /// changes no field, but the object has the fields of the client-side
    /// apply. The plan applies it and logs why. The apply removes the env
    /// and the volume that the render does not have; the env of the
    /// manager kubectl-set and the entries of the other managers stay. The
    /// next plan applies nothing.
    #[tokio::test]
    async fn the_plan_applies_an_object_of_a_client_side_apply_once() {
        let mut entries = vec![json!({"manager": "kubectl-client-side-apply", "operation": "Update", "apiVersion": "apps/v1",
            "time": "2026-11-23T10:00:00Z", "fieldsType": "FieldsV1", "fieldsV1": client_side_fields()})];
        entries.extend(other_entries());
        let objs = plan_objects(entries);
        let c = serve_objects(objs.clone()).await;
        let log = Log::default();
        let w = log.clone();
        let _second = tracing::Dispatch::new(tracing::subscriber::NoSubscriber::default());
        let _g = tracing::subscriber::set_default(tracing_subscriber::fmt().with_ansi(false).with_writer(move || w.clone()).finish());
        let render = [rendered_without_env()];

        let p = crate::render::plan(&c, &render, &HashMap::new()).await.unwrap();
        assert_eq!(p.steps.len(), 1);
        assert_eq!(p.steps[0].action, crate::render::Action::Change);
        c.apply_object(&p.steps[0].body).await.unwrap();
        {
            let s = objs.lock().unwrap();
            let live = &s.live[DEPLOYMENT];
            assert_eq!(env_names(live), ["MAGI_DEBUG"]);
            assert_eq!(live["spec"]["template"]["spec"].get("volumes"), None, "{live}");
            assert!(entries_of(live, "kubectl-client-side-apply", "Update").is_empty());
            let others: Vec<&Value> = live["metadata"]["managedFields"].as_array().unwrap().iter()
                .filter(|e| !(e["manager"] == FIELD_MANAGER && e["operation"] == "Apply")).collect();
            assert_eq!(others, other_entries().iter().collect::<Vec<_>>());
        }
        let why = lines_with(&log, "the object counts as changed");
        assert_eq!(why.len(), 1, "{why:?}");
        assert!(why[0].contains("object=Deployment/magi")
            && why[0].contains("why=it has the fields of a client-side kubectl apply (kubectl-client-side-apply)"), "{}", why[0]);

        let p = crate::render::plan(&c, &render, &HashMap::new()).await.unwrap();
        assert_eq!(p.steps[0].action, crate::render::Action::Same);
        assert_eq!(lines_with(&log, "the object counts as changed").len(), 1);
        assert_eq!(objs.lock().unwrap().applies, 1);
    }

    /// The Apply entry of magi-release has the env MAGI_AUTH_KEYS, and the
    /// render drops it. The comparison of the fields sees no change, but
    /// the plan applies the object and logs the dropped field. The apply
    /// removes the env; the envs of the other managers stay. The next plan
    /// applies nothing.
    #[tokio::test]
    async fn the_plan_applies_a_render_that_only_drops_a_field() {
        let mut entries = vec![json!({"manager": FIELD_MANAGER, "operation": "Apply", "apiVersion": "apps/v1", "time": "2026-12-04T00:00:00Z",
            "fieldsType": "FieldsV1", "fieldsV1": {"f:spec": {"f:template": {"f:spec": {"f:containers": {
                "k:{\"name\":\"magi\"}": {".": {}, "f:name": {}, "f:image": {}, "f:env": env_fields(&["MAGI_AUTH_KEYS"])}}}}}}})];
        entries.extend(other_entries());
        let objs = plan_objects(entries);
        let c = serve_objects(objs.clone()).await;
        let log = Log::default();
        let w = log.clone();
        let _second = tracing::Dispatch::new(tracing::subscriber::NoSubscriber::default());
        let _g = tracing::subscriber::set_default(tracing_subscriber::fmt().with_ansi(false).with_writer(move || w.clone()).finish());
        let render = [rendered_without_env()];

        let p = crate::render::plan(&c, &render, &HashMap::new()).await.unwrap();
        assert_eq!(p.steps[0].action, crate::render::Action::Change);
        c.apply_object(&p.steps[0].body).await.unwrap();
        {
            let s = objs.lock().unwrap();
            assert!(s.merges.is_empty(), "{:?}", s.merges);
            assert_eq!(env_names(&s.live[DEPLOYMENT]), ["MAGI_LISTEN", "MAGI_DEBUG"]);
        }
        let why = lines_with(&log, "the object counts as changed");
        assert_eq!(why.len(), 1, "{why:?}");
        assert!(why[0].contains("why=spec.template.spec.containers[name=magi].env is a field of magi-release, and the render no longer has it"), "{}", why[0]);

        let p = crate::render::plan(&c, &render, &HashMap::new()).await.unwrap();
        assert_eq!(p.steps[0].action, crate::render::Action::Same);
        assert_eq!(objs.lock().unwrap().applies, 1);
    }

    /// A rendered Deployment of namespace magi with one container and the
    /// env MAGI_MODE.
    fn rendered_dep(name: &str, mode: &str) -> Value {
        json!({"apiVersion": "apps/v1", "kind": "Deployment", "metadata": {"name": name, "namespace": "magi", "labels": {"app": name}},
            "spec": {"replicas": 1, "selector": {"matchLabels": {"app": name}}, "template": {"metadata": {"labels": {"app": name}}, "spec": {
                "automountServiceAccountToken": false,
                "containers": [{"name": name, "image": format!("magi-release-image/{name}"), "env": [{"name": "MAGI_MODE", "value": mode}],
                    "securityContext": {"allowPrivilegeEscalation": false}}]}}}})
    }

    /// The live object of `rendered_dep`: the image `<name>:1`, the
    /// generation 3, and a rollout that is done when `done`.
    fn live_dep(name: &str, mode: &str, done: bool) -> Value {
        let mut d = rendered_dep(name, mode);
        d["spec"]["template"]["spec"]["containers"][0]["image"] = json!(format!("{name}:1"));
        let m = &mut d["metadata"];
        m["uid"] = json!(format!("uid-{name}"));
        m["generation"] = json!(3);
        m["resourceVersion"] = json!("10");
        m["annotations"] = json!({REVISION: "3"});
        rollout_status(&mut d, done);
        d
    }

    /// The installation of the release tests: the Deployments magi and
    /// artifacts, and no NetworkPolicy. The rollout of artifacts is done
    /// when `done`.
    fn release_objects(done: bool) -> Arc<Mutex<Objects>> {
        let objs = Arc::new(Mutex::new(Objects::default()));
        let mut s = objs.lock().unwrap();
        s.live.insert("/apis/apps/v1/namespaces/magi/deployments/magi".into(), live_dep("magi", "a", true));
        s.live.insert("/apis/apps/v1/namespaces/magi/deployments/artifacts".into(), live_dep("artifacts", "a", done));
        s.live.insert("/apis/networking.k8s.io/v1/namespaces/magi/networkpolicies".into(),
            json!({"apiVersion": "networking.k8s.io/v1", "kind": "NetworkPolicyList", "metadata": {}, "items": []}));
        drop(s);
        objs
    }

    /// Runs a release of the item magi:2 with the render `render` and the
    /// targets `targets` to its end, and gives the release.
    async fn release_with_render(c: KubeCluster, render: Vec<Value>, targets: Vec<TargetConfig>) -> Release {
        let dir = tempfile::tempdir().unwrap();
        let store = Arc::new(Store::open(dir.path()).unwrap());
        store.put(Record {
            release: Release {
                id: "rel_render".into(), owner: "service:magi".into(), status: "pending".into(), reason: None,
                items: vec![ReleaseItem { target: "magi".into(), image: "magi:2".into(), previous_image: String::new(),
                    status: "pending".into(), message: None }],
                created_ms: 1, updated_ms: 1, applied: None, not_rendered: None,
            },
            rollback_of: None,
            manifests: Some(json!({"apiVersion": "v1", "kind": "List", "items": render}).to_string()),
            targets: Some(targets),
        }).unwrap();
        worker(store.clone(), c).process("rel_render").await;
        store.get("rel_render").unwrap().release
    }

    fn magi_target() -> TargetConfig {
        TargetConfig { name: "magi".into(), deployment: "magi".into(), container: "magi".into(), controller: false, ..me() }
    }

    const WAITED: &str = "waited for the rollout that the apply of the render started";

    /// The apply changes the pod template of artifacts, which is not an
    /// item and has no target (rel_d8ZXz9qw7F9_LoMy). The release waits
    /// until its new pod is ready, and only then patches the image of the
    /// item magi. It logs the wait with its time.
    #[tokio::test]
    async fn the_release_waits_for_the_rollout_that_the_apply_started() {
        let objs = release_objects(true);
        objs.lock().unwrap().held.push("artifacts".into());
        let c = serve_objects(objs.clone()).await;
        let log = Log::default();
        let w = log.clone();
        let _second = tracing::Dispatch::new(tracing::subscriber::NoSubscriber::default());
        let _g = tracing::subscriber::set_default(tracing_subscriber::fmt().with_ansi(false).with_writer(move || w.clone()).finish());
        let o = objs.clone();
        let end = tokio::spawn(async move {
            sleep(Duration::from_secs(3)).await;
            end_rollout(&mut o.lock().unwrap(), "artifacts");
        });

        let r = release_with_render(c, vec![rendered_dep("magi", "a"), rendered_dep("artifacts", "b")], vec![magi_target()]).await;

        assert_eq!(r.status, "succeeded", "{r:?}");
        assert_eq!(r.applied.as_deref().unwrap(), ["changed Deployment/artifacts"]);
        end.await.unwrap();
        let s = objs.lock().unwrap();
        assert_eq!(s.events, ["apply artifacts", "rolled out artifacts", "image magi=magi:2"]);
        assert_eq!(s.live["/apis/apps/v1/namespaces/magi/deployments/artifacts"]["metadata"]["generation"], 4);
        let waited = lines_with(&log, WAITED);
        assert_eq!(waited.len(), 1, "{waited:?}");
        assert!(waited[0].contains("INFO") && waited[0].contains("object=Deployment/artifacts") && waited[0].contains("namespace=magi"), "{}", waited[0]);
        let seconds: f64 = waited[0].split("seconds=").nth(1).unwrap().split_whitespace().next().unwrap().parse().unwrap();
        assert!((3.0..30.0).contains(&seconds), "{}", waited[0]);
    }

    /// The apply changes only a label of artifacts: the generation stays,
    /// and no rollout starts. The release does not wait for it, also when
    /// its pods are not ready: a wait would fail after the 2 s of its
    /// target.
    #[tokio::test]
    async fn an_apply_that_does_not_change_the_pod_template_does_not_wait() {
        let objs = release_objects(false);
        let c = serve_objects(objs.clone()).await;
        let log = Log::default();
        let w = log.clone();
        let _second = tracing::Dispatch::new(tracing::subscriber::NoSubscriber::default());
        let _g = tracing::subscriber::set_default(tracing_subscriber::fmt().with_ansi(false).with_writer(move || w.clone()).finish());
        let mut artifacts = rendered_dep("artifacts", "a");
        artifacts["metadata"]["labels"]["tier"] = json!("data");
        let at = TargetConfig { name: "artifacts".into(), deployment: "artifacts".into(), container: "artifacts".into(),
            timeout_seconds: Some(2), controller: false, ..me() };

        let r = release_with_render(c, vec![rendered_dep("magi", "a"), artifacts], vec![magi_target(), at]).await;

        assert_eq!(r.status, "succeeded", "{r:?}");
        assert_eq!(r.applied.as_deref().unwrap(), ["changed Deployment/artifacts"]);
        let s = objs.lock().unwrap();
        assert_eq!(s.events, ["apply artifacts", "image magi=magi:2"]);
        assert_eq!(s.live["/apis/apps/v1/namespaces/magi/deployments/artifacts"]["metadata"]["generation"], 3);
        assert!(lines_with(&log, WAITED).is_empty());
    }

    /// The new pod of artifacts does not come in the 2 s of its target.
    /// The release fails before its items: it patches no image, each item
    /// tells the Deployment and its state, and the release is rolled back.
    #[tokio::test]
    async fn a_rollout_of_the_apply_that_times_out_fails_the_release_before_its_items() {
        let objs = release_objects(true);
        objs.lock().unwrap().held.push("artifacts".into());
        let c = serve_objects(objs.clone()).await;
        let log = Log::default();
        let w = log.clone();
        let _second = tracing::Dispatch::new(tracing::subscriber::NoSubscriber::default());
        let _g = tracing::subscriber::set_default(tracing_subscriber::fmt().with_ansi(false).with_writer(move || w.clone()).finish());
        let at = TargetConfig { name: "artifacts".into(), deployment: "artifacts".into(), container: "artifacts".into(),
            timeout_seconds: Some(2), controller: false, ..me() };

        let r = release_with_render(c, vec![rendered_dep("magi", "a"), rendered_dep("artifacts", "b")], vec![magi_target(), at]).await;

        assert_eq!(r.status, "rolled-back", "{r:?}");
        assert_eq!((r.items[0].status.as_str(), r.items[0].message.as_deref()), ("rolled-back", Some(
            "not applied: the rollout that the apply of the render started failed: Deployment/artifacts in namespace magi: \
            timed out after 2s: updated 0/1, available 0/1")));
        assert_eq!(r.items[0].previous_image, "magi:1");
        let s = objs.lock().unwrap();
        assert_eq!(s.events, ["apply artifacts"]);
        assert_eq!(s.live["/apis/apps/v1/namespaces/magi/deployments/magi"]["spec"]["template"]["spec"]["containers"][0]["image"], "magi:1");
        let waited = lines_with(&log, WAITED);
        assert_eq!(waited.len(), 1, "{waited:?}");
        assert!(waited[0].contains("WARN") && waited[0].contains("object=Deployment/artifacts") && waited[0].contains("timed out after 2s"), "{}", waited[0]);
    }

    /// An API server that does not answer delays the start by 5 seconds
    /// at most.
    #[tokio::test]
    async fn the_start_does_not_wait_for_a_silent_api_server() {
        let l = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let url = format!("http://{}", l.local_addr().unwrap());
        // Accept the connections, and never answer.
        let silent = tokio::spawn(async move {
            let mut held = vec![];
            while let Ok((s, _)) = l.accept().await {
                held.push(s);
            }
        });
        let mut c = KubeCluster::new(kube::Client::try_from(kube::Config::new(url.parse().unwrap())).unwrap(), false);
        c.pod_name = Some("release-2".into());
        let start = Instant::now();
        assert_eq!(c.running_image(Some(&me())).await, "unknown");
        let took = start.elapsed();
        assert!(took >= Duration::from_secs(4) && took < Duration::from_secs(6), "took {took:?}");
        silent.abort();
    }
}
