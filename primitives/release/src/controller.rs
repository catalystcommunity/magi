//! Release state machine. `App` accepts calls; `Worker` runs one release at a
//! time against a `Cluster`.
//!
//! Release status: pending -> rolling -> verifying -> succeeded. On a failure:
//! rolling-back -> rolled-back, or failed if the restore fails too.
//!
//! The item of the controller itself (the target with `controller`) goes
//! last. The old process records it as `rolling-itself` and patches its own
//! Deployment. The new process finishes the release at its start. A guard
//! pod with the old image restores the Deployment when the new process
//! cannot do it (it does not start). When the rollout fails, the process
//! with the old image finishes the release: it restores the other items.

use std::collections::HashMap;
use std::future::Future;
use std::pin::Pin;
use std::sync::Arc;
use std::time::Duration;

use base64::Engine;
use serde_json::Value;
use tokio::sync::mpsc::{UnboundedReceiver, UnboundedSender};

use crate::api::{self, Release, ReleaseItem, ServiceError};
use crate::auth::Principal;
use crate::config::{TargetConfig, TargetMap, Targets, target_map};
use crate::now_ms;
use crate::render::{self, Action, ObjRef, Plan};
use crate::store::{Record, Store};

pub const PENDING: &str = "pending";
pub const ROLLING: &str = "rolling";
pub const VERIFYING: &str = "verifying";
pub const SUCCEEDED: &str = "succeeded";
pub const ROLLING_BACK: &str = "rolling-back";
pub const ROLLED_BACK: &str = "rolled-back";
pub const FAILED: &str = "failed";
/// Item status: the old process patched its own Deployment. The new
/// process records the result.
pub const ROLLING_ITSELF: &str = "rolling-itself";
/// The message of an item `rolling-itself` before the new process wrote
/// a result.
const ROLLING_ITSELF_NOTE: &str = "the controller rolls out itself; the new controller records the result";
/// The time limit of the rollout of an applied Deployment that has no
/// target. A Deployment with a ReadWriteOnce volume (strategy Recreate)
/// stops its old pod before the new pod starts.
const NO_TARGET_ROLLOUT: Duration = Duration::from_secs(300);

pub fn is_terminal(status: &str) -> bool {
    matches!(status, SUCCEEDED | ROLLED_BACK | FAILED)
}

/// Operations on the workload. Errors carry a short human-readable cause.
pub trait Cluster: Send + Sync + 'static {
    fn current_image(&self, t: &TargetConfig) -> impl Future<Output = anyhow::Result<String>> + Send;
    fn set_image(&self, t: &TargetConfig, image: &str, release: &str, previous: &str) -> impl Future<Output = anyhow::Result<()>> + Send;
    fn wait_rollout(&self, t: &TargetConfig, timeout: Duration) -> impl Future<Output = anyhow::Result<()>> + Send;
    fn verify(&self, t: &TargetConfig, window: Duration) -> impl Future<Output = anyhow::Result<()>> + Send;
    /// Runs `image` once with the preflight arguments of `t`, before any
    /// change. A target without `preflight_args` passes.
    fn preflight(&self, t: &TargetConfig, image: &str, release: &str) -> impl Future<Output = anyhow::Result<()>> + Send;
    /// The image of container `t.container` in the pod of this process.
    fn own_image(&self, t: &TargetConfig) -> impl Future<Output = anyhow::Result<String>> + Send;
    /// Starts the guard of a rollout of the controller itself: a pod with
    /// the `previous` image that waits for the rollout to `image`, and
    /// restores `previous` when the new pods do not get ready.
    fn start_guard(&self, t: &TargetConfig, image: &str, previous: &str, release: &str, guard: Guard) -> impl Future<Output = anyhow::Result<()>> + Send;
    /// Removes the guard pods of `t`.
    fn end_guard(&self, t: &TargetConfig) -> impl Future<Output = anyhow::Result<()>> + Send;
    /// The live object, or `None` when the API server tells that it does
    /// not exist. Each other failure is an error.
    fn get_object(&self, r: &ObjRef) -> impl Future<Output = anyhow::Result<Option<Value>>> + Send;
    /// Server-side apply of `obj` with the field manager magi-release. The
    /// fields of a client-side kubectl apply become the fields of
    /// magi-release first, so that the apply removes the fields that the
    /// render dropped. It returns the object that the API server returns
    /// for the apply.
    fn apply_object(&self, obj: &Value) -> impl Future<Output = anyhow::Result<Value>> + Send;
    /// Whether the Secret exists. Only the metadata is read. A failed read
    /// is an error, not a missing Secret.
    fn secret_exists(&self, namespace: &str, name: &str) -> impl Future<Output = anyhow::Result<bool>> + Send;
    /// The objects of a kind in a namespace with the label `selector`, with
    /// their managedFields.
    fn list_objects(&self, api_version: &str, kind: &str, namespace: &str, selector: &str) -> impl Future<Output = anyhow::Result<Vec<Value>>> + Send;
}

/// The time limits of a guard, in seconds.
#[derive(Debug, Clone, Copy, PartialEq)]
pub struct Guard {
    pub timeout: u64,
    pub stabilize: u64,
}

fn err(code: i32, message: impl Into<String>) -> ServiceError {
    ServiceError { code, message: message.into() }
}

pub fn new_id() -> String {
    format!("rel_{}", base64::engine::general_purpose::URL_SAFE_NO_PAD.encode(rand::random::<[u8; 12]>()))
}

/// Accepts this image reference form: `[registry/]repo[:tag][@sha256:digest]`.
pub fn valid_image(s: &str) -> bool {
    !s.is_empty()
        && s.len() <= 512
        && s.chars().all(|c| c.is_ascii_alphanumeric() || "._-/:@".contains(c))
        && !s.ends_with([':', '@', '/'])
        && !s.starts_with(['/', ':', '@', '-', '.'])
}

pub struct App {
    pub store: Arc<Store>,
    /// The targets file; a release with a render uses the targets of the
    /// render (`Record::targets`).
    pub targets: Arc<Targets>,
    pub queue: UnboundedSender<String>,
    /// The records of the watch.
    pub incidents: Arc<crate::watch::Incidents>,
    /// The calls that act on the cluster. `None` with no watch.
    pub operator: Option<Arc<dyn crate::watch::Operator>>,
    /// The image of this process, or "unknown" (`KubeCluster::running_image`).
    pub controller_image: String,
    /// Reads the image of a target for list-targets with a name. `None`
    /// gives no image.
    pub images: Option<Arc<dyn Images>>,
}

/// Reads the image that the container of a target has now. Magi takes the
/// plugins of the egress proxy from that image when it rolls out a new
/// proxy binary (magi/compose/release.go).
pub trait Images: Send + Sync {
    fn current_image<'a>(&'a self, t: &'a TargetConfig) -> Pin<Box<dyn Future<Output = anyhow::Result<String>> + Send + 'a>>;
}

/// `Images` from a `Cluster`.
pub struct ClusterImages<C>(pub C);

impl<C: Cluster> Images for ClusterImages<C> {
    fn current_image<'a>(&'a self, t: &'a TargetConfig) -> Pin<Box<dyn Future<Output = anyhow::Result<String>> + Send + 'a>> {
        Box::pin(self.0.current_image(t))
    }
}

fn can_operate(p: &Principal) -> bool {
    p.has("release:operate") || p.has("release:admin")
}
fn can_read_all(p: &Principal) -> bool {
    can_operate(p) || p.has("release:read")
}

impl App {
    fn enqueue(&self, rec: Record) -> Result<Release, ServiceError> {
        self.store.put(rec.clone()).map_err(|e| {
            tracing::error!(error = %e, "store write");
            err(500, "internal error")
        })?;
        self.queue.send(rec.release.id.clone()).map_err(|_| err(503, "release worker stopped"))?;
        Ok(rec.release)
    }

    fn new_release(&self, owner: &str, mut images: Vec<(String, String)>, reason: Option<String>, rollback_of: Option<String>,
        manifests: Option<String>, targets: Option<Vec<TargetConfig>>) -> Record {
        let ts = targets.clone().map(target_map).unwrap_or_else(|| (*self.targets.get()).clone());
        // The controller goes last: its rollout replaces this process.
        images.sort_by_key(|(t, _)| ts.get(t).is_some_and(|t| t.controller));
        let now = now_ms();
        Record {
            release: Release {
                id: new_id(),
                owner: owner.to_string(),
                status: PENDING.into(),
                reason,
                items: images.into_iter().map(|(target, image)| ReleaseItem {
                    target, image, previous_image: String::new(), status: PENDING.into(), message: None,
                }).collect(),
                created_ms: now,
                updated_ms: now,
                applied: None,
                not_rendered: None,
            },
            rollback_of,
            manifests,
            targets,
        }
    }

    fn readable(&self, p: &Principal, id: &str) -> Result<Record, ServiceError> {
        let r = self.store.get(id).ok_or_else(|| err(404, format!("release {id} not found")))?;
        if r.release.owner != p.sub && !can_read_all(p) {
            return Err(err(404, format!("release {id} not found")));
        }
        Ok(r)
    }
}

impl api::ReleaseService for App {
    type Context = Principal;

    fn create(&self, p: &Principal, input: api::CreateReleaseRequest) -> Result<Release, ServiceError> {
        if !can_operate(p) {
            return Err(err(403, "scope release:operate required"));
        }
        if input.images.is_empty() {
            return Err(err(400, "images is empty"));
        }
        // With a render, the targets of the release are the targets of the
        // released commit: a new primitive has a target there before the
        // ConfigMap release-targets has it.
        let rendered = match &input.manifests {
            Some(m) => {
                let objs = render::parse(m).map_err(|e| err(400, format!("{e:#}")))?;
                render::targets(&objs).transpose().map_err(|e| err(400, format!("{e:#}")))?
            }
            None => None,
        };
        let targets = rendered.clone().map(target_map).map(Arc::new).unwrap_or_else(|| self.targets.get());
        let mut seen = std::collections::HashSet::new();
        for ti in &input.images {
            if !targets.contains_key(&ti.target) {
                return Err(err(400, format!("unknown target {:?}", ti.target)));
            }
            if !seen.insert(ti.target.as_str()) {
                return Err(err(400, format!("target {:?} is listed twice", ti.target)));
            }
            if !valid_image(&ti.image) {
                return Err(err(400, format!("invalid image {:?}", ti.image)));
            }
        }
        if input.reason.as_ref().is_some_and(|r| r.len() > 4096) {
            return Err(err(400, "reason is too long"));
        }
        let images = input.images.into_iter().map(|t| (t.target, t.image)).collect();
        self.enqueue(self.new_release(&p.sub, images, input.reason, None, input.manifests, rendered))
    }

    fn get(&self, p: &Principal, input: api::GetReleaseRequest) -> Result<Release, ServiceError> {
        Ok(self.readable(p, &input.id)?.release)
    }

    fn list(&self, p: &Principal, input: api::ListReleasesRequest) -> Result<api::ListReleasesResponse, ServiceError> {
        let limit = input.limit.unwrap_or(50).clamp(1, 500) as usize;
        let all = can_read_all(p);
        Ok(api::ListReleasesResponse { releases: self.store.list(|r| all || r.owner == p.sub, limit) })
    }

    /// Starts a new release that restores the previous images of a succeeded release.
    fn rollback(&self, p: &Principal, input: api::RollbackRequest) -> Result<Release, ServiceError> {
        if !can_operate(p) {
            return Err(err(403, "scope release:operate required"));
        }
        let r = self.readable(p, &input.id)?;
        if r.release.status != SUCCEEDED {
            return Err(err(409, format!("release {} is {}, not succeeded", input.id, r.release.status)));
        }
        // A Deployment that the release created has no previous image. The
        // rollback leaves it: a release does not delete objects.
        let images: Vec<_> = r.release.items.iter().filter(|i| !i.previous_image.is_empty())
            .map(|i| (i.target.clone(), i.previous_image.clone())).collect();
        if images.is_empty() {
            return Err(err(409, format!("release {} has no previous image to restore", input.id)));
        }
        self.enqueue(self.new_release(&p.sub, images, Some(format!("rollback of {}", input.id)), Some(input.id), None, r.targets))
    }

    fn list_targets(&self, p: &Principal, input: api::ListTargetsRequest) -> Result<api::ListTargetsResponse, ServiceError> {
        if !can_read_all(p) {
            return Err(err(403, "scope release:read required"));
        }
        let mut targets: Vec<_> = self.targets.get().values()
            .filter(|t| input.name.as_ref().is_none_or(|n| *n == t.name))
            .map(TargetConfig::to_api).collect();
        targets.sort_by(|a, b| a.name.cmp(&b.name));
        Ok(api::ListTargetsResponse { targets })
    }

    fn health_status(&self, p: &Principal, input: api::HealthStatusRequest) -> Result<api::HealthStatusResponse, ServiceError> {
        if !can_read_all(p) {
            return Err(err(403, "scope release:read required"));
        }
        let st = self.incidents.status();
        let workloads = st.clone().unwrap_or_default().into_iter().filter(|w| input.kind.as_ref().is_none_or(|k| *k == w.kind)).collect();
        Ok(api::HealthStatusResponse { watched: st.is_some(), workloads, controller_image: Some(self.controller_image.clone()) })
    }

    fn list_incidents(&self, p: &Principal, input: api::ListIncidentsRequest) -> Result<api::ListIncidentsResponse, ServiceError> {
        if !can_read_all(p) {
            return Err(err(403, "scope release:read required"));
        }
        let limit = input.limit.unwrap_or(100).clamp(1, 500) as usize;
        Ok(api::ListIncidentsResponse { incidents: self.incidents.after(input.after.unwrap_or(0), limit) })
    }

    fn diagnose(&self, p: &Principal, input: api::DiagnoseRequest) -> Result<api::Diagnosis, ServiceError> {
        if !can_read_all(p) {
            return Err(err(403, "scope release:read required"));
        }
        let op = self.watched(&input.subject)?;
        op.diagnose(&input.subject).map_err(|e| err(502, format!("diagnose {}: {e}", input.subject)))
    }

    fn restart_workload(&self, p: &Principal, input: api::RestartWorkloadRequest) -> Result<api::RestartWorkloadResponse, ServiceError> {
        if !can_operate(p) {
            return Err(err(403, "scope release:operate required"));
        }
        let op = self.watched(&input.subject)?;
        let restarted = op.restart(&input.subject).map_err(|e| err(502, format!("restart {}: {e}", input.subject)))?;
        if !restarted.is_empty() {
            let why = input.reason.as_deref().map(str::trim).filter(|r| !r.is_empty()).map(|r| r.chars().take(300).collect::<String>());
            let m = format!("{} was restarted on request of {}{}.", input.subject, p.sub, why.map(|w| format!(": {w}")).unwrap_or_default());
            tracing::warn!(subject = %input.subject, by = %p.sub, "restart on request");
            self.incidents.add("restarted", &input.subject, &m, now_ms());
        }
        Ok(api::RestartWorkloadResponse { restarted })
    }
}

impl App {
    /// list-targets: the targets, and for a request with a name, the image
    /// that the target has now. The read of the Deployment is the reason
    /// that a list of all targets has no image: Magi lists them each minute.
    pub async fn targets_now(&self, p: &Principal, input: api::ListTargetsRequest) -> Result<api::ListTargetsResponse, ServiceError> {
        let named = input.name.is_some();
        let mut res = api::ReleaseService::list_targets(self, p, input)?;
        let (true, Some(images)) = (named, &self.images) else { return Ok(res) };
        let targets = self.targets.get();
        for t in &mut res.targets {
            let Some(cfg) = targets.get(&t.name) else { continue };
            let image = images.current_image(cfg).await
                .map_err(|e| err(502, format!("read the image of target {}: {e:#}", t.name)))?;
            t.image = Some(image);
        }
        Ok(res)
    }

    /// The operator, when `subject` is a workload that the watch saw. A
    /// caller cannot name another pod of the cluster.
    fn watched(&self, subject: &str) -> Result<&Arc<dyn crate::watch::Operator>, ServiceError> {
        let op = self.operator.as_ref().ok_or_else(|| err(404, "the controller watches nothing"))?;
        let known = self.incidents.status().unwrap_or_default().iter().any(|w| crate::watch::subject(w) == subject);
        if !known {
            return Err(err(404, format!("workload {subject} not found")));
        }
        Ok(op)
    }
}

pub struct Worker<C> {
    pub store: Arc<Store>,
    pub targets: Arc<Targets>,
    pub cluster: C,
    pub timeout: Duration,
    pub stabilize: Duration,
}

impl<C: Cluster> Worker<C> {
    /// Recovers unfinished releases, then runs queued releases one at a time.
    pub async fn run(self, mut rx: UnboundedReceiver<String>) {
        for rec in self.store.all() {
            match rec.release.status.as_str() {
                PENDING => self.process(&rec.release.id).await,
                s if !is_terminal(s) && rec.release.items.iter().any(|i| i.status == ROLLING_ITSELF) => {
                    tracing::info!(id = %rec.release.id, "the release rolled out this controller; finishing it");
                    let i = rec.release.items.iter().position(|i| i.status == ROLLING_ITSELF).unwrap_or_default();
                    let mut rec = rec;
                    self.finish_self(&mut rec, i).await;
                }
                s if !is_terminal(s) => {
                    tracing::warn!(id = %rec.release.id, status = s, "release was interrupted; restoring previous images");
                    let mut rec = rec;
                    self.restore(&mut rec, "controller restarted during the release", None).await;
                }
                _ => {}
            }
        }
        while let Some(id) = rx.recv().await {
            self.process(&id).await;
        }
    }

    /// A write of the store waits for the disk. It runs on a thread for
    /// blocking work: on a thread of the runtime it stops the answers to
    /// /healthz and to the calls (dev, 2026-12-13: the readiness probe
    /// timed out during each release).
    async fn save(&self, rec: &mut Record) {
        rec.release.updated_ms = now_ms();
        // The render is large, and a release at its end needs it no more.
        if is_terminal(&rec.release.status) {
            rec.manifests = None;
        }
        let (store, snapshot) = (self.store.clone(), rec.clone());
        let res = tokio::task::spawn_blocking(move || store.put(snapshot)).await.map_err(anyhow::Error::from).and_then(|r| r);
        if let Err(e) = res {
            tracing::error!(id = %rec.release.id, error = %e, "store write");
        }
    }

    /// The targets of a release: those of its render, else the targets
    /// file.
    fn targets_of(&self, rec: &Record) -> Arc<TargetMap> {
        match &rec.targets {
            Some(ts) => Arc::new(target_map(ts.clone())),
            None => self.targets.get(),
        }
    }

    fn target(&self, rec: &Record, name: &str) -> anyhow::Result<TargetConfig> {
        self.targets_of(rec).get(name).cloned().ok_or_else(|| anyhow::anyhow!("target {name} is no longer configured"))
    }

    fn timeout_of(&self, t: &TargetConfig) -> Duration {
        Duration::from_secs(t.timeout_seconds.unwrap_or(self.timeout.as_secs()))
    }

    fn stabilize_of(&self, t: &TargetConfig) -> Duration {
        Duration::from_secs(t.stabilize_seconds.unwrap_or(self.stabilize.as_secs()))
    }

    /// Ends a release that changed no image: each item gets the message.
    async fn fail_before_change(&self, rec: &mut Record, msg: String) {
        tracing::warn!(id = %rec.release.id, error = %msg, "release failed before any image change");
        for it in &mut rec.release.items {
            it.status = FAILED.into();
            it.message = Some(format!("not applied: {msg}"));
        }
        rec.release.status = FAILED.into();
        self.save(rec).await;
    }

    /// The plan of the render of a release (`render::plan`).
    async fn plan(&self, rec: &Record, text: &str) -> anyhow::Result<Plan> {
        let objs = render::parse(text)?;
        let targets = self.targets_of(rec);
        let mut images = HashMap::new();
        for it in &rec.release.items {
            if let Some(t) = targets.get(&it.target) {
                images.insert((t.deployment.clone(), t.container.clone()), it.image.clone());
            }
        }
        render::plan(&self.cluster, &objs, &images).await
    }

    /// Applies the new and changed steps of a plan in their order and
    /// records each one. The Deployment of this controller is not here
    /// (`own_step`). A step that stays the same is not applied: it gets
    /// nothing new, and a forced apply of it removes the fields that the
    /// render dropped (an atomic list such as the rules of a
    /// NetworkPolicy). The guards of a Deployment skip it.
    /// It returns each Deployment whose generation the apply changed: its
    /// pod template changed, and it started a rollout.
    async fn apply(&self, rec: &mut Record, steps: &[render::Step]) -> Result<Vec<ObjRef>, String> {
        let mut rolling = vec![];
        for s in steps.iter().filter(|s| s.action != Action::Same) {
            let after = match self.cluster.apply_object(&s.body).await {
                Ok(after) => after,
                Err(e) => {
                    let done = rec.release.applied.clone().unwrap_or_default();
                    let before = if done.is_empty() { String::new() } else { format!("; the release applied before: {}", done.join(", ")) };
                    return Err(format!("apply {}: {e:#}{before}", s.obj));
                }
            };
            let generation = after.pointer("/metadata/generation").and_then(Value::as_i64);
            if s.obj.kind == "Deployment" && generation.is_some_and(|g| Some(g) != s.generation) {
                rolling.push(s.obj.clone());
            }
            rec.release.applied.get_or_insert_with(Vec::new).extend(s.lines());
            self.save(rec).await;
        }
        Ok(rolling)
    }

    /// Waits for the rollout of each Deployment of `rolling` that is not
    /// the Deployment of an item. The preflight of an item can call such a
    /// Deployment, and with the strategy Recreate it has no pod for some
    /// seconds (rel_d8ZXz9qw7F9_LoMy: the preflight of magi could not
    /// connect to artifacts, and the release rolled back). The Deployment
    /// of an item gets its rollout as the item. Only the rollout: the
    /// health probes and the stabilization window are for the items. The
    /// error has each Deployment that failed, and its state.
    async fn wait_applied(&self, rec: &Record, rolling: &[ObjRef]) -> Result<(), String> {
        let targets = self.targets_of(rec);
        let items: Vec<&TargetConfig> = rec.release.items.iter().filter_map(|it| targets.get(&it.target)).collect();
        let waits = rolling.iter()
            .filter(|r| !items.iter().any(|t| t.namespace == r.namespace && t.deployment == r.name))
            .map(|r| {
                let (t, timeout) = match targets.values().find(|t| t.namespace == r.namespace && t.deployment == r.name) {
                    Some(t) => (t.clone(), self.timeout_of(t)),
                    None => (TargetConfig {
                        name: r.name.clone(), namespace: r.namespace.clone(), deployment: r.name.clone(), container: String::new(),
                        health_path: None, health_port: None, timeout_seconds: None, stabilize_seconds: None,
                        health_timeout_seconds: None, preflight_args: None, preflight_timeout_seconds: None, controller: false,
                    }, NO_TARGET_ROLLOUT),
                };
                async move {
                    let start = tokio::time::Instant::now();
                    let res = self.cluster.wait_rollout(&t, timeout).await;
                    let seconds = format!("{:.1}", start.elapsed().as_secs_f64());
                    match &res {
                        Ok(()) => tracing::info!(id = %rec.release.id, object = %r, namespace = %r.namespace, seconds = %seconds, "waited for the rollout that the apply of the render started"),
                        Err(e) => tracing::warn!(id = %rec.release.id, object = %r, namespace = %r.namespace, seconds = %seconds, error = %format!("{e:#}"),
                            "waited for the rollout that the apply of the render started"),
                    }
                    res.map_err(|e| format!("{r} in namespace {}: {e:#}", r.namespace))
                }
            });
        let failed: Vec<String> = futures::future::join_all(waits).await.into_iter().filter_map(Result::err).collect();
        if failed.is_empty() {
            return Ok(());
        }
        Err(format!("the rollout that the apply of the render started failed: {}", failed.join("; ")))
    }

    /// The Deployment of this controller, when the plan changes it. Its new
    /// pod template restarts this process, so it is applied only after the
    /// other items: with the rollout of the controller itself, or after the
    /// release succeeded.
    fn own_step(&self, rec: &Record, plan: &mut Plan) -> Option<render::Step> {
        let targets = self.targets_of(rec);
        let me = targets.values().find(|t| t.controller)?;
        let i = plan.steps.iter().position(|s| s.action == Action::Change && s.obj.kind == "Deployment"
            && s.obj.namespace == me.namespace && s.obj.name == me.deployment)?;
        Some(plan.steps.remove(i))
    }

    /// Applies the deferred Deployment of this controller with `image` in
    /// its container, and records it.
    async fn apply_own(&self, rec: &mut Record, step: &render::Step, t: &TargetConfig, image: &str) -> anyhow::Result<()> {
        let mut body = step.body.clone();
        for c in body.pointer_mut("/spec/template/spec/containers").and_then(Value::as_array_mut).into_iter().flatten() {
            if c.get("name").and_then(Value::as_str) == Some(t.container.as_str()) {
                c["image"] = Value::String(image.to_string());
            }
        }
        self.cluster.apply_object(&body).await?;
        rec.release.applied.get_or_insert_with(Vec::new).extend(step.lines());
        self.save(rec).await;
        Ok(())
    }

    /// Applies the deferred Deployment of this controller after a release
    /// that succeeded, with the image that it runs. The new pod template
    /// restarts this process; the record is at its end.
    async fn apply_own_after(&self, rec: &mut Record, step: &render::Step) {
        let targets = self.targets_of(rec);
        let Some(t) = targets.values().find(|t| t.controller) else { return };
        let res = match self.cluster.current_image(t).await {
            Ok(image) => self.apply_own(rec, step, t, &image).await,
            Err(e) => Err(e),
        };
        if let Err(e) = res {
            tracing::warn!(id = %rec.release.id, error = %format!("{e:#}"), "apply the Deployment of this controller");
            rec.release.applied.get_or_insert_with(Vec::new).push(format!("not applied: {}: {e:#}", step.obj));
            self.save(rec).await;
        }
    }

    pub async fn process(&self, id: &str) {
        let Some(mut rec) = self.store.get(id) else { return };
        if rec.release.status != PENDING {
            return;
        }
        tracing::info!(id, "release start");
        rec.release.status = ROLLING.into();
        // The render first: its plan changes nothing, and a missing Secret
        // stops the release here.
        let mut plan = None;
        if let Some(text) = rec.manifests.clone() {
            match self.plan(&rec, &text).await {
                Ok(p) => {
                    rec.release.not_rendered = Some(p.not_rendered.clone()).filter(|n| !n.is_empty());
                    plan = Some(p);
                }
                Err(e) => return self.fail_before_change(&mut rec, format!("{e:#}")).await,
            }
        }
        let targets = self.targets_of(&rec);
        // Record previous images before any change. A Deployment that the
        // render makes has none.
        for i in 0..rec.release.items.len() {
            let res = match targets.get(&rec.release.items[i].target) {
                Some(t) if plan.as_ref().is_some_and(|p| p.created_deployment(&t.namespace, &t.deployment)) => Ok(String::new()),
                Some(t) => self.cluster.current_image(t).await,
                None => Err(anyhow::anyhow!("target {} is no longer configured", rec.release.items[i].target)),
            };
            match res {
                Ok(img) => rec.release.items[i].previous_image = img,
                Err(e) => {
                    let item = &mut rec.release.items[i];
                    item.status = FAILED.into();
                    item.message = Some(format!("read current image: {e:#}"));
                    rec.release.status = FAILED.into();
                    self.save(&mut rec).await;
                    tracing::warn!(id, "release failed before any change");
                    return;
                }
            }
        }
        self.save(&mut rec).await;

        // The rendered objects go before the images: a new Deployment, a
        // new env, a new route rule, a new target. The release never
        // deletes an object.
        let mut own = None;
        if let Some(mut p) = plan.filter(Plan::changes) {
            own = self.own_step(&rec, &mut p);
            let rolling = match self.apply(&mut rec, &p.steps).await {
                Ok(rolling) => rolling,
                Err(msg) => return self.fail_before_change(&mut rec, msg).await,
            };
            // Before the first preflight. The restore does not undo the
            // apply: it puts back only the images of items.
            if let Err(cause) = self.wait_applied(&rec, &rolling).await {
                return self.restore(&mut rec, &cause, None).await;
            }
        }

        // In the order of the items: preflight, apply, and wait for the
        // rollout. An item thus runs its preflight against the items before
        // it (a server before its clients). A preflight failure of the
        // first item changes nothing.
        // The item of the controller itself goes after all others passed.
        let me = rec.release.items.iter().position(|it| targets.get(&it.target).is_some_and(|t| t.controller));
        let mut failure = None;
        let mut not_applied = None;
        for i in 0..rec.release.items.len() {
            if Some(i) == me {
                continue;
            }
            let item = rec.release.items[i].clone();
            rec.release.items[i].status = ROLLING.into();
            self.save(&mut rec).await;
            let t = match self.target(&rec, &item.target) { Ok(t) => t, Err(e) => { failure = Some((i, format!("{e:#}"))); break } };
            if let Err(e) = self.cluster.preflight(&t, &item.image, &rec.release.id).await {
                failure = Some((i, format!("preflight: {e:#}")));
                not_applied = Some(i);
                break;
            }
            if let Err(e) = self.cluster.set_image(&t, &item.image, &rec.release.id, &item.previous_image).await {
                failure = Some((i, format!("apply image: {e:#}")));
                break;
            }
            if let Err(e) = self.cluster.wait_rollout(&t, self.timeout_of(&t)).await {
                failure = Some((i, format!("rollout: {e:#}")));
                break;
            }
        }
        if failure.is_none() {
            rec.release.status = VERIFYING.into();
            let others: Vec<usize> = (0..rec.release.items.len()).filter(|i| Some(*i) != me).collect();
            for &i in &others {
                rec.release.items[i].status = VERIFYING.into();
            }
            self.save(&mut rec).await;
            let checks = others.iter().map(|&i| {
                let item = &rec.release.items[i];
                let rec = &rec;
                async move {
                    let t = self.target(rec, &item.target)?;
                    self.cluster.verify(&t, self.stabilize_of(&t)).await
                }
            });
            let results = futures::future::join_all(checks).await;
            failure = others.iter().zip(results).find_map(|(&i, r)| r.err().map(|e| (i, format!("health: {e:#}"))));
        }
        match failure {
            None => match me {
                Some(i) => self.roll_self(&mut rec, i, own).await,
                None => {
                    self.succeed(&mut rec).await;
                    if let Some(step) = own {
                        self.apply_own_after(&mut rec, &step).await;
                    }
                }
            },
            Some((i, msg)) => {
                tracing::warn!(id, target = %rec.release.items[i].target, error = %msg, "release item failed");
                rec.release.items[i].status = FAILED.into();
                rec.release.items[i].message = Some(msg.clone());
                let cause = format!("{} failed: {msg}", rec.release.items[i].target);
                self.restore(&mut rec, &cause, not_applied).await;
            }
        }
    }

    async fn succeed(&self, rec: &mut Record) {
        // Mark the original first: a client that sees the rollback succeed
        // must also see the original rolled back.
        if let Some(orig) = rec.rollback_of.as_deref().and_then(|o| self.store.get(o)) {
            let mut orig = orig;
            orig.release.status = ROLLED_BACK.into();
            for item in &mut orig.release.items {
                item.status = ROLLED_BACK.into();
                item.message = Some(format!("restored by {}", rec.release.id));
            }
            self.save(&mut orig).await;
        }
        rec.release.status = SUCCEEDED.into();
        for item in &mut rec.release.items {
            item.status = SUCCEEDED.into();
            item.message = None;
        }
        self.save(rec).await;
        tracing::info!(id = %rec.release.id, "release succeeded");
    }

    /// Rolls out item `i`, the controller itself, after all other items
    /// passed. The rollout replaces this process: the record tells the new
    /// process to finish the release (`finish_self`).
    /// `own` is the rendered Deployment of this controller, when the
    /// render changes it: it goes with the new image.
    async fn roll_self(&self, rec: &mut Record, i: usize, own: Option<render::Step>) {
        let item = rec.release.items[i].clone();
        for (j, it) in rec.release.items.iter_mut().enumerate() {
            if j != i {
                it.status = SUCCEEDED.into();
            }
        }
        rec.release.status = ROLLING.into();
        rec.release.items[i].status = ROLLING.into();
        self.save(rec).await;
        let t = match self.target(rec, &item.target) {
            Ok(t) => t,
            Err(e) => return self.fail_unapplied(rec, i, format!("{e:#}")).await,
        };
        if item.image == item.previous_image {
            // Nothing changes, and no new process comes.
            self.succeed(rec).await;
            if let Some(step) = own {
                self.apply_own_after(rec, &step).await;
            }
            return;
        }
        if let Err(e) = self.cluster.preflight(&t, &item.image, &rec.release.id).await {
            return self.fail_unapplied(rec, i, format!("preflight: {e:#}")).await;
        }
        // A guard of an earlier release can still be there: a failed
        // rollout of the controller does not remove it.
        self.end_guard(&t).await;
        let guard = Guard { timeout: self.timeout_of(&t).as_secs(), stabilize: self.stabilize_of(&t).as_secs() };
        if let Err(e) = self.cluster.start_guard(&t, &item.image, &item.previous_image, &rec.release.id, guard).await {
            return self.fail_unapplied(rec, i, format!("start the guard: {e:#}")).await;
        }
        // The record goes first: the patch can stop this process at once.
        rec.release.items[i].status = ROLLING_ITSELF.into();
        rec.release.items[i].message = Some(ROLLING_ITSELF_NOTE.into());
        self.save(rec).await;
        // The new pod template and the new image make one revision. The
        // guard restores only the image.
        let applied = match &own {
            Some(step) => self.apply_own(rec, step, &t, &item.image).await,
            None => Ok(()),
        };
        if let Err(e) = applied.and(self.cluster.set_image(&t, &item.image, &rec.release.id, &item.previous_image).await) {
            if let Err(e) = self.cluster.end_guard(&t).await {
                tracing::warn!(error = %e, "remove the guard");
            }
            return self.fail_unapplied(rec, i, format!("apply image: {e:#}")).await;
        }
        tracing::info!(id = %rec.release.id, image = %item.image, "patched the Deployment of this controller; waiting for the new controller");
        // The platform stops this process now. A process that still runs
        // after the time of the guard was not replaced: it finishes the
        // release itself.
        tokio::time::sleep(self.timeout_of(&t) * 2 + self.stabilize_of(&t) + Duration::from_secs(60)).await;
        let mut rec = self.store.get(&rec.release.id).unwrap_or_else(|| rec.clone());
        if rec.release.items.get(i).is_some_and(|it| it.status == ROLLING_ITSELF) {
            self.finish_self(&mut rec, i).await;
        }
    }

    /// Item `i` failed before the release changed it: the release restores
    /// the other items.
    async fn fail_unapplied(&self, rec: &mut Record, i: usize, msg: String) {
        tracing::warn!(id = %rec.release.id, target = %rec.release.items[i].target, error = %msg, "release item failed");
        rec.release.items[i].status = FAILED.into();
        rec.release.items[i].message = Some(msg.clone());
        let cause = format!("{} failed: {msg}", rec.release.items[i].target);
        self.restore(rec, &cause, Some(i)).await;
    }

    /// Finishes a release whose item `i` rolled out this controller. The
    /// process checks that it runs the new image, and waits for the
    /// rollout and the stabilization window of its Deployment. The process
    /// sees only a status that the Deployment made after the patch
    /// (`wait_rollout` checks `observedGeneration`), thus not the ready
    /// pod of the old process. When the new process does not get ready, it
    /// restores the previous image, and the old image finishes the
    /// release. When this process runs the old image, the new process did
    /// not get ready: the release failed.
    pub async fn finish_self(&self, rec: &mut Record, i: usize) {
        let item = rec.release.items[i].clone();
        let t = match self.target(rec, &item.target) {
            Ok(t) => t,
            Err(e) => return self.fail_self(rec, i, format!("{e:#}")).await,
        };
        // The API server can be away for some seconds: try again until the
        // time of the rollout ends.
        let deadline = tokio::time::Instant::now() + self.timeout_of(&t);
        let own = loop {
            match self.cluster.own_image(&t).await {
                Ok(img) => break img,
                Err(e) if tokio::time::Instant::now() >= deadline => {
                    return self.fail_self(rec, i, format!("read the image of this controller: {e:#}")).await;
                }
                Err(e) => {
                    tracing::warn!(error = %e, "read the image of this controller");
                    tokio::time::sleep(Duration::from_secs(2)).await;
                }
            }
        };
        if own != item.image {
            // The new process can have written the cause before it put
            // the previous image back.
            let cause = item.message.as_deref().filter(|m| *m != ROLLING_ITSELF_NOTE).map(|m| format!("{m}; ")).unwrap_or_default();
            let mut msg = format!("{cause}the new controller did not get ready; the controller runs {own} again");
            // The Deployment must stay on the image that runs.
            match self.cluster.current_image(&t).await {
                Ok(cur) if cur == own => {}
                Ok(_) => match self.cluster.set_image(&t, &own, &rec.release.id, &own).await {
                    Ok(()) => msg.push_str(&format!("; the Deployment is back on {own}")),
                    Err(e) => msg.push_str(&format!("; restore of the Deployment failed: {e:#}")),
                },
                Err(e) => msg.push_str(&format!("; read the Deployment: {e:#}")),
            }
            self.end_guard(&t).await;
            return self.fail_self(rec, i, msg).await;
        }
        let res = async {
            self.cluster.wait_rollout(&t, self.timeout_of(&t)).await.map_err(|e| anyhow::anyhow!("rollout: {e:#}"))?;
            self.cluster.verify(&t, self.stabilize_of(&t)).await.map_err(|e| anyhow::anyhow!("health: {e:#}"))
        }.await;
        match res {
            Ok(()) => {
                self.end_guard(&t).await;
                self.succeed(rec).await;
            }
            Err(e) => {
                // The restore stops this process, and the old image
                // finishes the release: the item stays `rolling-itself`.
                // The record goes first.
                let msg = format!("{e:#}; restoring {}", item.previous_image);
                tracing::warn!(id = %rec.release.id, error = %msg, "this controller did not get ready");
                rec.release.items[i].message = Some(msg.clone());
                self.save(rec).await;
                if let Err(e) = self.cluster.set_image(&t, &item.previous_image, &rec.release.id, &item.previous_image).await {
                    return self.fail_self(rec, i, format!("{msg}; restore failed: {e:#}")).await;
                }
                // A process that is still there after the time of the
                // guard was not replaced: it finishes the release itself.
                tokio::time::sleep(self.timeout_of(&t) * 2 + self.stabilize_of(&t) + Duration::from_secs(60)).await;
                if self.store.get(&rec.release.id).is_some_and(|r| r.release.items.get(i).is_some_and(|it| it.status == ROLLING_ITSELF)) {
                    self.fail_self(rec, i, format!("{msg}; the controller was not replaced")).await;
                }
            }
        }
    }

    /// Records that the rollout of this controller failed, and restores
    /// the other items, as for each failed release. They passed their
    /// checks, but the change is not live as one: the person decides
    /// again. The status of the release is `failed`.
    async fn fail_self(&self, rec: &mut Record, i: usize, msg: String) {
        tracing::warn!(id = %rec.release.id, error = %msg, "the rollout of this controller failed");
        let it = &mut rec.release.items[i];
        it.status = FAILED.into();
        it.message = Some(msg.clone());
        let cause = format!("{} failed: {msg}", it.target);
        self.restore(rec, &cause, Some(i)).await;
        rec.release.status = FAILED.into();
        self.save(rec).await;
    }

    async fn end_guard(&self, t: &TargetConfig) {
        if let Err(e) = self.cluster.end_guard(t).await {
            tracing::warn!(error = %e, "remove the guard");
        }
    }

    /// Restores the previous image of every item that the release applied,
    /// then waits for each rollout. `skip` is an item that failed before it
    /// was applied.
    async fn restore(&self, rec: &mut Record, cause: &str, skip: Option<usize>) {
        rec.release.status = ROLLING_BACK.into();
        self.save(rec).await;
        let mut ok = true;
        for i in 0..rec.release.items.len() {
            let item = rec.release.items[i].clone();
            if item.previous_image.is_empty() {
                // The render of the release made this Deployment, with this
                // image. A release does not delete objects: it stays.
                if item.status != FAILED && skip != Some(i) {
                    let it = &mut rec.release.items[i];
                    it.status = ROLLED_BACK.into();
                    it.message = Some(format!("not restored: the release created this Deployment, and a release does not delete objects; after: {cause}"));
                }
                continue;
            }
            // Items are applied in order: an item that the release did not
            // reach has nothing to restore.
            if skip == Some(i) {
                continue;
            }
            if item.status == PENDING {
                let it = &mut rec.release.items[i];
                it.status = ROLLED_BACK.into();
                it.message = Some(format!("not applied: {cause}"));
                continue;
            }
            let res = async {
                let t = self.target(rec, &item.target)?;
                self.cluster.set_image(&t, &item.previous_image, &rec.release.id, &item.previous_image).await?;
                self.cluster.wait_rollout(&t, self.timeout_of(&t)).await
            }.await;
            let it = &mut rec.release.items[i];
            match res {
                Ok(()) => {
                    if it.status != FAILED {
                        it.message = Some(format!("restored after: {cause}"));
                    }
                    it.status = ROLLED_BACK.into();
                }
                Err(e) => {
                    ok = false;
                    let prior = it.message.take().map(|m| format!("{m}; ")).unwrap_or_default();
                    it.status = FAILED.into();
                    it.message = Some(format!("{prior}restore failed: {e:#}"));
                }
            }
        }
        rec.release.status = if ok { ROLLED_BACK } else { FAILED }.into();
        self.save(rec).await;
        tracing::warn!(id = %rec.release.id, status = %rec.release.status, cause, "release ended");
    }
}
