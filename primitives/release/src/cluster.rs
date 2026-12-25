//! Kubernetes implementation of `Cluster`.

use std::collections::{BTreeMap, HashMap};
use std::time::Duration;

use anyhow::{Context, anyhow, bail};
use k8s_openapi::api::apps::v1::{Deployment, ReplicaSet};
use k8s_openapi::api::core::v1::{Pod, Secret};
use kube::api::{Api, ApiResource, DeleteParams, DynamicObject, GroupVersionKind, ListParams, LogParams, Patch, PatchParams, PostParams};
use serde_json::Value;
use tokio::time::{Instant, sleep};

use crate::config::TargetConfig;
use crate::controller::{Cluster, Guard};
use crate::render::{FIELD_MANAGER, ObjRef, obj_ref, plural};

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
    /// of the render over. The fields of other managers stay.
    async fn apply_object(&self, obj: &Value) -> anyhow::Result<()> {
        let r = obj_ref(obj);
        self.objects(&r.api_version, &r.kind, &r.namespace)?
            .patch(&r.name, &PatchParams::apply(FIELD_MANAGER).force(), &Patch::Apply(obj)).await?;
        Ok(())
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
