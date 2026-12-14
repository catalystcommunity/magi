//! The watch. The controller looks at the workloads of the installation:
//! the instances of the database, and the pods and the Deployments and
//! StatefulSets of the services. It records a change of the primary of the
//! database, and it restarts a workload that stays not ready
//! (docs/decisions/0015-health.md).
//!
//! The watch is in this controller because the controller has the access to
//! the cluster, and because it keeps its records in a file. Thus the watch
//! works while the database does not.

use std::collections::{BTreeMap, HashMap};
use std::fs::{File, OpenOptions};
use std::future::Future;
use std::io::{BufRead, BufReader, Write};
use std::path::Path;
use std::sync::{Arc, Mutex};
use std::time::Duration;

use k8s_openapi::api::apps::v1::{Deployment, ReplicaSet, StatefulSet};
use k8s_openapi::api::core::v1::{Event, Pod};
use k8s_openapi::apimachinery::pkg::apis::meta::v1::ObjectMeta;
use kube::api::{Api, DeleteParams, ListParams, LogParams};
use serde::{Deserialize, Serialize};

use crate::api::{Diagnosis, Incident, PodFacts, Workload};
use crate::cluster::{LABEL_PREFLIGHT, REVISION, owned_by, selector};

pub const DATABASE: &str = "database";
pub const SERVICE: &str = "service";
const APP: &str = "app.kubernetes.io/name";
/// A pod that the watch deletes gets this many seconds to stop. The
/// default of a database pod is 30 minutes, and the operator of the
/// database does not promote the standby before the old primary is gone.
const GRACE_SECONDS: u32 = 30;
const LOG_LINES: i64 = 40;
/// The state of a service whose Deployment or StatefulSet wants no pod. A
/// person or a later rule decides the replicas, not the watch.
pub const SCALED_TO_0: &str = "scaled to 0";

/// The subject of an incident: the kind and the name of the workload.
pub fn subject(w: &Workload) -> String {
    format!("{}/{}", w.kind, w.name)
}

/// Access to the workloads of the installation.
pub trait Workloads: Send + Sync + 'static {
    fn list(&self) -> impl Future<Output = anyhow::Result<Vec<Workload>>> + Send;
    /// Deletes the pods of the workload that are not ready. The platform
    /// makes them again with the same data. It returns their names.
    fn restart(&self, subject: &str) -> impl Future<Output = anyhow::Result<Vec<String>>> + Send;
    fn diagnose(&self, subject: &str) -> impl Future<Output = anyhow::Result<Diagnosis>> + Send;
}

/// The pods of one namespace: the instances of a CloudNativePG cluster and
/// the pods of the Deployments with a label. The Deployments and
/// StatefulSets with the label tell the pods that are wanted: a pod that
/// the platform cannot make is not in the list of pods.
#[derive(Clone)]
pub struct KubeWorkloads {
    pub client: kube::Client,
    pub namespace: String,
    /// The name of the database cluster.
    pub database: Option<String>,
    /// The label (name, value) of the pods of the services.
    pub services: Option<(String, String)>,
}

/// A Deployment or a StatefulSet of the services.
pub struct Set {
    /// The kind of the object in the API: "Deployment" or "StatefulSet".
    pub kind: &'static str,
    pub name: String,
    /// The subject of its pods.
    pub subject: String,
    /// spec.replicas: the number of pods that it wants.
    pub replicas: u64,
    ready_replicas: u64,
    uid: String,
    match_labels: Option<BTreeMap<String, String>>,
    /// Its conditions, as facts for a diagnosis.
    conditions: Vec<String>,
}

impl Set {
    fn new(kind: &'static str, meta: ObjectMeta, template: Option<&ObjectMeta>, replicas: Option<i32>, ready_replicas: Option<i32>,
        match_labels: Option<BTreeMap<String, String>>, conditions: Vec<String>) -> Self {
        let name = meta.name.clone().unwrap_or_default();
        // The pods get the labels of the template. Their subject is the name
        // in these labels.
        let app = [template, Some(&meta)].into_iter().flatten().find_map(|m| m.labels.as_ref()?.get(APP).cloned());
        Set {
            kind,
            subject: format!("{SERVICE}/{}", app.unwrap_or_else(|| name.clone())),
            name,
            // The API default of spec.replicas is 1.
            replicas: replicas.unwrap_or(1).max(0) as u64,
            ready_replicas: ready_replicas.unwrap_or(0).max(0) as u64,
            uid: meta.uid.unwrap_or_default(),
            match_labels,
            conditions,
        }
    }
}

/// One condition of an object of the API, as a fact.
fn condition(of: &str, type_: &str, status: &str, reason: Option<&String>, message: Option<&String>) -> String {
    format!("{of} condition {type_} {status} {}: {}", reason.map_or("", String::as_str), message.map_or("", String::as_str)).trim().to_string()
}

fn label<'a>(p: &'a Pod, key: &str) -> Option<&'a str> {
    p.metadata.labels.as_ref()?.get(key).map(String::as_str)
}

fn pod_ready(p: &Pod) -> bool {
    p.metadata.deletion_timestamp.is_none()
        && p.status.as_ref().and_then(|s| s.conditions.as_ref()).is_some_and(|c| c.iter().any(|c| c.type_ == "Ready" && c.status == "True"))
}

fn pod_restarts(p: &Pod) -> u64 {
    p.status.as_ref().and_then(|s| s.container_statuses.as_ref()).map_or(0, |c| c.iter().map(|c| c.restart_count.max(0) as u64).sum())
}

/// A pod that ended (a job, an evicted pod) is not a part of a workload.
fn ended(p: &Pod) -> bool {
    matches!(p.status.as_ref().and_then(|s| s.phase.as_deref()), Some("Succeeded") | Some("Failed"))
}

impl KubeWorkloads {
    fn pods(&self) -> Api<Pod> {
        Api::namespaced(self.client.clone(), &self.namespace)
    }

    /// The subject of the workload of a pod, or `None` for a pod that the
    /// watch does not look at (a job of the database operator, a preflight
    /// pod, a pod of another application).
    pub fn subject_of(&self, p: &Pod) -> Option<String> {
        if ended(p) {
            return None;
        }
        if let Some(db) = &self.database {
            if label(p, "cnpg.io/cluster") == Some(db.as_str()) {
                return label(p, "cnpg.io/instanceName").map(|n| format!("{DATABASE}/{n}"));
            }
        }
        let (k, v) = self.services.as_ref()?;
        if label(p, k) != Some(v.as_str()) || label(p, LABEL_PREFLIGHT).is_some() {
            return None;
        }
        label(p, APP).map(|n| format!("{SERVICE}/{n}"))
    }

    /// The workloads of a list of pods and of the Deployments and
    /// StatefulSets of the services, in the order of their subjects. A set
    /// with no pod is a workload too.
    pub fn workloads(&self, pods: &[Pod], sets: &[Set]) -> Vec<Workload> {
        let mut by: BTreeMap<String, Vec<&Pod>> = BTreeMap::new();
        for p in pods {
            if let Some(s) = self.subject_of(p) {
                by.entry(s).or_default().push(p);
            }
        }
        let mut wanted: HashMap<&str, u64> = HashMap::new();
        for set in sets {
            *wanted.entry(set.subject.as_str()).or_default() += set.replicas;
            by.entry(set.subject.clone()).or_default();
        }
        by.into_iter().map(|(s, ps)| {
            let all_ready = ps.iter().all(|p| pod_ready(p));
            let (ready, state) = match wanted.get(s.as_str()).copied() {
                // The pods that stay are stopping: no pod is wanted.
                Some(0) => (true, Some(SCALED_TO_0.to_string())),
                // Each pod is ready, but a pod is missing. A restart has no
                // pod to delete.
                Some(want) if all_ready && (ps.len() as u64) < want => {
                    let state = if ps.is_empty() { format!("no pod, {want} wanted") } else { format!("{} of {want} pods", ps.len()) };
                    (false, Some(state))
                }
                _ => (all_ready, None),
            };
            let (kind, name) = s.split_once('/').unwrap_or(("", &s));
            Workload {
                name: name.to_string(),
                kind: kind.to_string(),
                role: ps.iter().find_map(|p| label(p, "cnpg.io/instanceRole")).map(str::to_string),
                ready,
                restarts: ps.iter().map(|p| pod_restarts(p)).sum(),
                state,
            }
        }).collect()
    }

    /// The Deployments and StatefulSets with the label of the services.
    pub async fn sets(&self) -> anyhow::Result<Vec<Set>> {
        let Some((k, v)) = &self.services else { return Ok(vec![]) };
        let lp = ListParams::default().labels(&format!("{k}={v}"));
        let mut out = Vec::new();
        for d in Api::<Deployment>::namespaced(self.client.clone(), &self.namespace).list(&lp).await?.items {
            let name = format!("Deployment {}", d.metadata.name.as_deref().unwrap_or_default());
            let st = d.status.unwrap_or_default();
            let conditions = st.conditions.iter().flatten()
                .map(|c| condition(&name, &c.type_, &c.status, c.reason.as_ref(), c.message.as_ref())).collect();
            let spec = d.spec.unwrap_or_default();
            out.push(Set::new("Deployment", d.metadata, spec.template.metadata.as_ref(), spec.replicas, st.ready_replicas,
                spec.selector.match_labels, conditions));
        }
        for s in Api::<StatefulSet>::namespaced(self.client.clone(), &self.namespace).list(&lp).await?.items {
            let name = format!("StatefulSet {}", s.metadata.name.as_deref().unwrap_or_default());
            let st = s.status.unwrap_or_default();
            let conditions = st.conditions.iter().flatten()
                .map(|c| condition(&name, &c.type_, &c.status, c.reason.as_ref(), c.message.as_ref())).collect();
            let spec = s.spec.unwrap_or_default();
            out.push(Set::new("StatefulSet", s.metadata, spec.template.metadata.as_ref(), spec.replicas, st.ready_replicas,
                spec.selector.match_labels, conditions));
        }
        Ok(out)
    }

    /// The facts of the Deployments and StatefulSets of a subject: their
    /// replicas and conditions, the conditions of the newest ReplicaSet of
    /// a Deployment (it has the error of a pod that it cannot make), and
    /// the last events of all of them.
    async fn set_facts(&self, subject: &str) -> anyhow::Result<Vec<String>> {
        let mut facts = Vec::new();
        let mut objects = Vec::new();
        for set in self.sets().await?.into_iter().filter(|s| s.subject == subject) {
            facts.push(format!("{} {}: {} replicas wanted, {} ready", set.kind, set.name, set.replicas, set.ready_replicas));
            facts.extend(set.conditions.iter().cloned());
            if set.kind == "Deployment" {
                let lp = ListParams::default().labels(&selector(set.match_labels.as_ref()));
                let rss: Api<ReplicaSet> = Api::namespaced(self.client.clone(), &self.namespace);
                let revision = |rs: &ReplicaSet| rs.metadata.annotations.as_ref().and_then(|a| a.get(REVISION)).and_then(|r| r.parse::<u64>().ok());
                let newest = rss.list(&lp).await?.items.into_iter().filter(|rs| owned_by(&rs.metadata, &set.uid)).max_by_key(revision);
                if let Some(rs) = newest {
                    let name = rs.metadata.name.clone().unwrap_or_default();
                    let of = format!("ReplicaSet {name}");
                    facts.extend(rs.status.iter().flat_map(|s| s.conditions.iter().flatten())
                        .map(|c| condition(&of, &c.type_, &c.status, c.reason.as_ref(), c.message.as_ref())));
                    objects.push(("ReplicaSet", name));
                }
            }
            objects.push((set.kind, set.name));
        }
        let events: Api<Event> = Api::namespaced(self.client.clone(), &self.namespace);
        let mut ev = Vec::new();
        for (kind, name) in &objects {
            let lp = ListParams::default().fields(&format!("involvedObject.kind={kind},involvedObject.name={name}"));
            ev.extend(events.list(&lp).await.map(|l| l.items).unwrap_or_default().into_iter().map(|e| (kind, name, e)));
        }
        ev.sort_by_key(|(_, _, e)| e.last_timestamp.as_ref().map(|t| t.0));
        facts.extend(ev.iter().rev().take(10).rev().map(|(kind, name, e)| format!("{kind} {name} event: {} {}: {}",
            e.type_.clone().unwrap_or_default(), e.reason.clone().unwrap_or_default(), e.message.clone().unwrap_or_default())));
        Ok(facts)
    }

    async fn pods_of(&self, subject: &str) -> anyhow::Result<Vec<Pod>> {
        let all = self.pods().list(&ListParams::default()).await?.items;
        Ok(all.into_iter().filter(|p| self.subject_of(p).as_deref() == Some(subject)).collect())
    }
}

/// The state of the first container of a pod, and how it stopped before.
fn container_state(p: &Pod) -> (String, Option<String>) {
    let Some(c) = p.status.as_ref().and_then(|s| s.container_statuses.as_ref()).and_then(|c| c.first()) else {
        let why = p.status.as_ref().and_then(|s| s.conditions.as_ref()).and_then(|c| c.iter().find(|c| c.status != "True"))
            .map(|c| format!("{}: {}", c.reason.clone().unwrap_or_default(), c.message.clone().unwrap_or_default()));
        return (why.unwrap_or_else(|| "no container".into()), None);
    };
    let state = match c.state.as_ref() {
        Some(s) if s.running.is_some() => "running".to_string(),
        Some(s) => {
            if let Some(w) = &s.waiting {
                format!("waiting: {} {}", w.reason.clone().unwrap_or_default(), w.message.clone().unwrap_or_default())
            } else if let Some(t) = &s.terminated {
                format!("stopped: {} exit code {}", t.reason.clone().unwrap_or_default(), t.exit_code)
            } else {
                "unknown".into()
            }
        }
        None => "unknown".into(),
    };
    let last = c.last_state.as_ref().and_then(|s| s.terminated.as_ref())
        .map(|t| format!("{} exit code {} {}", t.reason.clone().unwrap_or_default(), t.exit_code, t.message.clone().unwrap_or_default()).trim().to_string());
    (state.trim().to_string(), last)
}

impl Workloads for KubeWorkloads {
    async fn list(&self) -> anyhow::Result<Vec<Workload>> {
        let pods = self.pods().list(&ListParams::default()).await?.items;
        // The watch of the pods works on without the sets, for example
        // with a Role that does not permit to list them.
        let sets = self.sets().await.unwrap_or_else(|e| {
            tracing::warn!(error = %e, "watch: read deployments and statefulsets");
            vec![]
        });
        Ok(self.workloads(&pods, &sets))
    }

    async fn restart(&self, subject: &str) -> anyhow::Result<Vec<String>> {
        let mut out = Vec::new();
        for p in self.pods_of(subject).await? {
            let name = p.metadata.name.clone().unwrap_or_default();
            if pod_ready(&p) || p.metadata.deletion_timestamp.is_some() {
                continue;
            }
            self.pods().delete(&name, &DeleteParams::default().grace_period(GRACE_SECONDS)).await?;
            out.push(name);
        }
        Ok(out)
    }

    async fn diagnose(&self, subject: &str) -> anyhow::Result<Diagnosis> {
        let events: Api<Event> = Api::namespaced(self.client.clone(), &self.namespace);
        let mut pods = Vec::new();
        for p in self.pods_of(subject).await? {
            let name = p.metadata.name.clone().unwrap_or_default();
            let (state, last_exit) = container_state(&p);
            // The log of each container that runs, or of the one before it
            // when this one did not start. The API gives no log of a pod
            // with more than one container without the name of the
            // container (the pod of the queue has a write probe).
            let containers: Vec<String> = p.spec.iter().flat_map(|s| s.containers.iter().map(|c| c.name.clone())).collect();
            let mut log = String::new();
            for c in &containers {
                for previous in [false, true] {
                    let lp = LogParams { container: Some(c.clone()), tail_lines: Some(LOG_LINES), previous, ..Default::default() };
                    if let Ok(l) = self.pods().logs(&name, &lp).await {
                        if !l.trim().is_empty() {
                            if containers.len() > 1 {
                                if !log.is_empty() && !log.ends_with('\n') {
                                    log.push('\n');
                                }
                                log.push_str(&format!("--- container {c}\n"));
                            }
                            log.push_str(&l);
                            break;
                        }
                    }
                }
            }
            let lp = ListParams::default().fields(&format!("involvedObject.name={name}"));
            let mut ev: Vec<_> = events.list(&lp).await.map(|l| l.items).unwrap_or_default();
            ev.sort_by_key(|e| e.last_timestamp.as_ref().map(|t| t.0));
            let ev = ev.iter().rev().take(10).rev()
                .map(|e| format!("{} {}: {}", e.type_.clone().unwrap_or_default(), e.reason.clone().unwrap_or_default(), e.message.clone().unwrap_or_default()))
                .collect();
            pods.push(PodFacts {
                name,
                phase: p.status.as_ref().and_then(|s| s.phase.clone()).unwrap_or_default(),
                ready: pod_ready(&p),
                restarts: pod_restarts(&p),
                state,
                last_exit,
                log,
                events: ev,
            });
        }
        let workload = if subject.starts_with(&format!("{SERVICE}/")) {
            match self.set_facts(subject).await {
                Ok(f) => f,
                Err(e) if pods.is_empty() => return Err(e),
                Err(e) => {
                    tracing::warn!(subject, error = %e, "diagnose: read the facts of the deployment");
                    vec![]
                }
            }
        } else {
            vec![]
        };
        anyhow::ensure!(!pods.is_empty() || !workload.is_empty(), "no pod of {subject}");
        Ok(Diagnosis { subject: subject.to_string(), pods, workload: (!workload.is_empty()).then_some(workload) })
    }
}

/// The calls of the API that act on the cluster. The API is not async, so
/// the calls block.
pub trait Operator: Send + Sync {
    fn diagnose(&self, subject: &str) -> anyhow::Result<Diagnosis>;
    fn restart(&self, subject: &str) -> anyhow::Result<Vec<String>>;
}

/// An `Operator` from `Workloads`, for a runtime with more than one thread.
pub struct Blocking<W>(pub W);

impl<W: Workloads> Operator for Blocking<W> {
    fn diagnose(&self, subject: &str) -> anyhow::Result<Diagnosis> {
        tokio::task::block_in_place(|| tokio::runtime::Handle::current().block_on(self.0.diagnose(subject)))
    }
    fn restart(&self, subject: &str) -> anyhow::Result<Vec<String>> {
        tokio::task::block_in_place(|| tokio::runtime::Handle::current().block_on(self.0.restart(subject)))
    }
}

/// What the watch found in one look.
#[derive(Debug, Clone, PartialEq)]
pub enum Finding {
    /// An incident to record.
    Incident { kind: &'static str, subject: String, message: String },
    /// A workload to restart. The caller records the result.
    Restart { subject: String, not_ready: Duration },
    /// A workload that misses a pod: a restart deletes pods, so it can do
    /// nothing. The caller records "unhealthy" with the facts.
    NothingToRestart { subject: String, not_ready: Duration },
}

#[derive(Default)]
struct Seen {
    not_ready_since: Option<u64>,
    restarted_at: Option<u64>,
    /// An "unhealthy" incident is recorded for this time of trouble.
    flagged: bool,
}

/// The words for a workload in a message.
fn words(w: &Workload) -> String {
    match w.kind.as_str() {
        DATABASE => format!("Database instance {}", w.name),
        _ => format!("Service {}", w.name),
    }
}

/// The rules of the watch. It keeps no clock: each look gets the time.
pub struct Watch {
    /// A database instance that is not ready for this long is restarted.
    pub database_after: Duration,
    /// A service that is not ready for this long is restarted.
    pub service_after: Duration,
    /// A workload that is not ready this long after the restart is
    /// "unhealthy". The watch restarts a workload one time only, until the
    /// workload was ready again.
    pub give_up_after: Duration,
    primary: Option<String>,
    seen: HashMap<String, Seen>,
}

impl Watch {
    pub fn new(database_after: Duration, service_after: Duration, give_up_after: Duration) -> Self {
        Watch { database_after, service_after, give_up_after, primary: None, seen: HashMap::new() }
    }

    /// `releasing` is true while a release runs: the release has its own
    /// checks and its own way back.
    pub fn look(&mut self, now_ms: u64, workloads: &[Workload], releasing: bool) -> Vec<Finding> {
        let mut out = Vec::new();
        let databases: Vec<_> = workloads.iter().filter(|w| w.kind == DATABASE).collect();
        // The primary is the ready instance with that role. During a
        // failover no instance has it for a moment.
        let primary = databases.iter().find(|w| w.ready && w.role.as_deref() == Some("primary"));
        if let Some(p) = primary {
            if let Some(old) = self.primary.as_ref().filter(|old| **old != p.name) {
                out.push(Finding::Incident {
                    kind: "failover",
                    subject: subject(p),
                    message: format!("The primary of the database changed from {old} to {}.", p.name),
                });
            }
            self.primary = Some(p.name.clone());
        }
        // A service is not ready while the database has no primary. The
        // cause is the database, and a restart of the service does not help.
        let hold_services = releasing || (!databases.is_empty() && primary.is_none());
        for w in workloads {
            let key = subject(w);
            let s = self.seen.entry(key.clone()).or_default();
            if w.ready {
                if s.restarted_at.is_some() || s.flagged {
                    out.push(Finding::Incident { kind: "recovered", subject: key, message: format!("{} is ready again.", words(w)) });
                }
                *s = Seen::default();
                continue;
            }
            if w.kind != DATABASE && hold_services {
                // The time starts again when the cause is gone.
                if s.restarted_at.is_none() {
                    s.not_ready_since = None;
                }
                continue;
            }
            let after = if w.kind == DATABASE { self.database_after } else { self.service_after };
            let since = *s.not_ready_since.get_or_insert(now_ms);
            match s.restarted_at {
                None if !s.flagged && now_ms.saturating_sub(since) >= after.as_millis() as u64 => {
                    let not_ready = Duration::from_millis(now_ms - since);
                    // A not-ready workload has a state only when a pod is
                    // missing.
                    if w.state.is_some() {
                        s.flagged = true;
                        out.push(Finding::NothingToRestart { subject: key, not_ready });
                    } else {
                        s.restarted_at = Some(now_ms);
                        out.push(Finding::Restart { subject: key, not_ready });
                    }
                }
                Some(at) if !s.flagged && now_ms.saturating_sub(at) >= self.give_up_after.as_millis() as u64 => {
                    s.flagged = true;
                    out.push(Finding::Incident {
                        kind: "unhealthy",
                        subject: key,
                        message: format!("{} is still not ready {} minutes after its restart.", words(w), self.give_up_after.as_secs() / 60),
                    });
                }
                _ => {}
            }
        }
        out
    }

    /// The restart of `subject` failed: the rules have no more to do.
    pub fn restart_failed(&mut self, subject: &str) {
        if let Some(s) = self.seen.get_mut(subject) {
            s.flagged = true;
        }
    }
}

#[derive(Serialize, Deserialize)]
struct IncidentJson {
    seq: u64,
    kind: String,
    subject: String,
    message: String,
    at_ms: u64,
}

/// The incidents of the watch, in a file of the data directory, and the
/// last state that the watch saw. The file and the items have their own
/// locks: a reader does not wait while an add waits for the disk.
pub struct Incidents {
    file: Mutex<Option<File>>,
    items: Mutex<Vec<Incident>>,
    status: Mutex<Option<Vec<Workload>>>,
}

impl Incidents {
    /// With no directory, the incidents are in memory only (tests).
    pub fn open(dir: Option<&Path>) -> anyhow::Result<Self> {
        let mut items = Vec::new();
        let mut file = None;
        if let Some(dir) = dir {
            std::fs::create_dir_all(dir)?;
            let path = dir.join("incidents.jsonl");
            if let Ok(f) = File::open(&path) {
                for line in BufReader::new(f).lines() {
                    if let Ok(i) = serde_json::from_str::<IncidentJson>(&line?) {
                        items.push(Incident { seq: i.seq, kind: i.kind, subject: i.subject, message: i.message, at_ms: i.at_ms });
                    }
                }
            }
            file = Some(OpenOptions::new().create(true).append(true).open(&path)?);
        }
        Ok(Incidents { file: Mutex::new(file), items: Mutex::new(items), status: Mutex::new(None) })
    }

    pub fn add(&self, kind: &str, subject: &str, message: &str, at_ms: u64) -> Incident {
        // The lock of the file orders the adds, and it stays until the
        // items have the new one: the numbers stay in order.
        let mut file = self.file.lock().unwrap();
        let seq = self.items.lock().unwrap().last().map_or(1, |i| i.seq + 1);
        let i = Incident { seq, kind: kind.into(), subject: subject.into(), message: message.into(), at_ms };
        if let Some(f) = &mut *file {
            let line = serde_json::to_string(&IncidentJson { seq, kind: i.kind.clone(), subject: i.subject.clone(), message: i.message.clone(), at_ms }).unwrap_or_default();
            if let Err(e) = writeln!(f, "{line}").and_then(|_| f.sync_data()) {
                tracing::error!(error = %e, "write incident");
            }
        }
        self.items.lock().unwrap().push(i.clone());
        i
    }

    /// The incidents with seq greater than `after`, the oldest first.
    pub fn after(&self, after: u64, limit: usize) -> Vec<Incident> {
        self.items.lock().unwrap().iter().filter(|i| i.seq > after).take(limit).cloned().collect()
    }

    pub fn set_status(&self, workloads: Vec<Workload>) {
        *self.status.lock().unwrap() = Some(workloads);
    }

    /// `None` when no watch looked at the installation.
    pub fn status(&self) -> Option<Vec<Workload>> {
        self.status.lock().unwrap().clone()
    }
}

/// One look of the watch: read the workloads, record the findings, and
/// restart what the rules say.
pub async fn look_once<W: Workloads>(cluster: &W, watch: &mut Watch, incidents: &Incidents, now_ms: u64, releasing: bool) {
    let workloads = match cluster.list().await {
        Ok(w) => w,
        Err(e) => {
            tracing::warn!(error = %e, "watch: read workloads");
            return;
        }
    };
    for f in watch.look(now_ms, &workloads, releasing) {
        match f {
            Finding::Incident { kind, subject, message } => {
                tracing::warn!(kind, subject, message, "incident");
                incidents.add(kind, &subject, &message, now_ms);
            }
            Finding::Restart { subject, not_ready } => {
                let what = workloads.iter().find(|w| self::subject(w) == subject).map(words).unwrap_or_else(|| subject.clone());
                let mins = not_ready.as_secs_f64() / 60.0;
                match cluster.restart(&subject).await {
                    Ok(pods) => {
                        let m = format!("{what} was not ready for {mins:.1} minutes. The controller restarted it.");
                        tracing::warn!(subject, pods = pods.join(","), "watch: restarted a workload");
                        incidents.add("restarted", &subject, &m, now_ms);
                    }
                    Err(e) => {
                        watch.restart_failed(&subject);
                        let m = format!("{what} was not ready for {mins:.1} minutes, and the restart failed: {e}.");
                        tracing::error!(subject, error = %e, "watch: restart failed");
                        incidents.add("unhealthy", &subject, &m, now_ms);
                    }
                }
            }
            Finding::NothingToRestart { subject, not_ready } => {
                let w = workloads.iter().find(|w| self::subject(w) == subject);
                let what = w.map(words).unwrap_or_else(|| subject.clone());
                let state = w.and_then(|w| w.state.clone()).unwrap_or_default();
                let mins = not_ready.as_secs_f64() / 60.0;
                let facts = match cluster.diagnose(&subject).await {
                    Ok(d) => d.workload.unwrap_or_default().join("; "),
                    Err(e) => format!("no facts: {e}"),
                };
                // The notice of the incident stays short. diagnose gives all
                // facts.
                let facts: String = facts.chars().take(2000).collect();
                let m = format!("{what} was not ready for {mins:.1} minutes: {state}. The controller has no pod to restart. Facts: {facts}");
                tracing::error!(subject, state, "watch: a workload misses a pod");
                incidents.add("unhealthy", &subject, &m, now_ms);
            }
        }
    }
    incidents.set_status(workloads);
}

/// Looks at the installation each `every`, until the task is stopped.
pub async fn run<W: Workloads>(cluster: W, mut watch: Watch, incidents: Arc<Incidents>, every: Duration, releasing: impl Fn() -> bool + Send + 'static) {
    loop {
        look_once(&cluster, &mut watch, &incidents, crate::now_ms(), releasing()).await;
        tokio::time::sleep(every).await;
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn db(name: &str, role: &str, ready: bool) -> Workload {
        Workload { name: name.into(), kind: DATABASE.into(), role: Some(role.into()), ready, restarts: 0, state: None }
    }

    fn svc(name: &str, ready: bool) -> Workload {
        Workload { name: name.into(), kind: SERVICE.into(), role: None, ready, restarts: 0, state: None }
    }

    fn watch() -> Watch {
        Watch::new(Duration::from_secs(90), Duration::from_secs(180), Duration::from_secs(600))
    }

    const MIN: u64 = 60_000;

    #[test]
    fn failover_is_one_incident() {
        let mut w = watch();
        assert!(w.look(0, &[db("db-1", "primary", true), db("db-2", "replica", true)], false).is_empty());
        // During the failover no ready instance is the primary.
        assert!(w.look(1000, &[db("db-1", "primary", false), db("db-2", "replica", true)], false).is_empty());
        let f = w.look(2000, &[db("db-1", "primary", false), db("db-2", "primary", true)], false);
        assert_eq!(f.len(), 1);
        assert!(matches!(&f[0], Finding::Incident { kind: "failover", subject, message } if subject == "database/db-2" && message.contains("from db-1 to db-2")));
        assert!(w.look(3000, &[db("db-1", "replica", false), db("db-2", "primary", true)], false).is_empty());
    }

    #[test]
    fn restarts_one_time_then_gives_up() {
        let mut w = watch();
        let down = [db("db-1", "primary", false)];
        assert!(w.look(0, &down, false).is_empty());
        assert!(w.look(MIN, &down, false).is_empty());
        assert_eq!(w.look(MIN + MIN / 2, &down, false), vec![Finding::Restart { subject: "database/db-1".into(), not_ready: Duration::from_secs(90) }]);
        // No second restart.
        assert!(w.look(8 * MIN, &down, false).is_empty());
        let f = w.look(12 * MIN, &down, false);
        assert!(matches!(&f[..], [Finding::Incident { kind: "unhealthy", .. }]));
        assert!(w.look(30 * MIN, &down, false).is_empty());
        // Ready again: one incident, and the rules start again.
        let f = w.look(31 * MIN, &[db("db-1", "primary", true)], false);
        assert!(matches!(&f[..], [Finding::Incident { kind: "recovered", .. }]));
        assert!(w.look(32 * MIN, &[db("db-1", "primary", true)], false).is_empty());
        assert!(w.look(33 * MIN, &down, false).is_empty());
        assert!(matches!(&w.look(35 * MIN, &down, false)[..], [Finding::Restart { .. }]));
    }

    #[test]
    fn a_short_stop_is_no_incident() {
        let mut w = watch();
        assert!(w.look(0, &[svc("web", false)], false).is_empty());
        assert!(w.look(MIN, &[svc("web", true)], false).is_empty());
        // The time starts again with the next stop.
        assert!(w.look(2 * MIN, &[svc("web", false)], false).is_empty());
        assert!(w.look(4 * MIN, &[svc("web", false)], false).is_empty());
        assert_eq!(w.look(5 * MIN, &[svc("web", false)], false), vec![Finding::Restart { subject: "service/web".into(), not_ready: Duration::from_secs(180) }]);
    }

    #[test]
    fn a_service_waits_for_the_database_and_for_a_release() {
        let mut w = watch();
        // The database has no primary: the services are not the cause.
        let down = [db("db-1", "primary", false), svc("web", false)];
        assert!(w.look(0, &down, false).is_empty());
        let f = w.look(2 * MIN, &down, false);
        assert_eq!(f, vec![Finding::Restart { subject: "database/db-1".into(), not_ready: Duration::from_secs(120) }]);
        assert!(w.look(5 * MIN, &down, false).is_empty());
        // The database is back: the time of the service starts now.
        let up = [db("db-1", "primary", true), svc("web", false)];
        assert!(matches!(&w.look(6 * MIN, &up, false)[..], [Finding::Incident { kind: "recovered", .. }]));
        assert!(w.look(8 * MIN, &up, false).is_empty());
        // A release runs: it has its own checks.
        assert!(w.look(20 * MIN, &up, true).is_empty());
        assert!(w.look(21 * MIN, &up, false).is_empty());
        assert_eq!(w.look(24 * MIN, &up, false), vec![Finding::Restart { subject: "service/web".into(), not_ready: Duration::from_secs(180) }]);
    }

    #[test]
    fn a_missing_pod_is_unhealthy_at_once() {
        let mut w = watch();
        let none = [Workload { state: Some("no pod, 1 wanted".into()), ..svc("web", false) }];
        assert!(w.look(0, &none, false).is_empty());
        assert!(w.look(2 * MIN, &none, false).is_empty());
        assert_eq!(w.look(3 * MIN, &none, false), vec![Finding::NothingToRestart { subject: "service/web".into(), not_ready: Duration::from_secs(180) }]);
        // No restart, and no second incident.
        assert!(w.look(13 * MIN, &none, false).is_empty());
        assert!(w.look(30 * MIN, &none, false).is_empty());
        assert!(matches!(&w.look(31 * MIN, &[svc("web", true)], false)[..], [Finding::Incident { kind: "recovered", .. }]));
        // A release holds it like a service with pods.
        assert!(w.look(32 * MIN, &none, true).is_empty());
        assert!(w.look(40 * MIN, &none, true).is_empty());
        assert!(w.look(41 * MIN, &none, false).is_empty());
        assert_eq!(w.look(44 * MIN, &none, false), vec![Finding::NothingToRestart { subject: "service/web".into(), not_ready: Duration::from_secs(180) }]);
    }

    #[test]
    fn incidents_stay_in_the_file() {
        let dir = tempfile::tempdir().unwrap();
        let a = Incidents::open(Some(dir.path())).unwrap();
        assert_eq!(a.add("failover", "database/db-2", "m1", 5).seq, 1);
        assert_eq!(a.add("restarted", "database/db-1", "m2", 6).seq, 2);
        let b = Incidents::open(Some(dir.path())).unwrap();
        assert_eq!(b.after(1, 10).iter().map(|i| i.kind.as_str()).collect::<Vec<_>>(), ["restarted"]);
        assert_eq!(b.add("recovered", "database/db-1", "m3", 7).seq, 3);
        assert_eq!(b.after(0, 2).len(), 2);
        assert!(b.status().is_none());
    }

    /// The pods of a namespace become workloads. This needs no cluster:
    /// the client is not used.
    #[tokio::test]
    async fn pods_become_workloads() {
        let pod = |name: &str, labels: serde_json::Value, ready: &str, phase: &str| -> Pod {
            serde_json::from_value(serde_json::json!({
                "metadata": {"name": name, "labels": labels},
                "status": {"phase": phase, "conditions": [{"type": "Ready", "status": ready}],
                    "containerStatuses": [{"name": "c", "restartCount": 2, "ready": false, "image": "i", "imageID": "i",
                        "state": {"waiting": {"reason": "CrashLoopBackOff", "message": "back-off"}},
                        "lastState": {"terminated": {"exitCode": 1, "reason": "Error"}}}]},
            })).unwrap()
        };
        let cfg = kube::Config::new("http://127.0.0.1:1".parse().unwrap());
        let k = KubeWorkloads { client: kube::Client::try_from(cfg).unwrap(), namespace: "magi".into(), database: Some("db".into()),
            services: Some(("app.kubernetes.io/part-of".into(), "magi".into())) };
        let part = |name: &str| serde_json::json!({"app.kubernetes.io/part-of": "magi", "app.kubernetes.io/name": name});
        let pods = [
            pod("db-1", serde_json::json!({"cnpg.io/cluster": "db", "cnpg.io/instanceName": "db-1", "cnpg.io/instanceRole": "primary"}), "False", "Running"),
            // A job of the database operator, a pod of another cluster, a
            // preflight pod, and a pod that ended are not workloads.
            pod("db-2-join", serde_json::json!({"cnpg.io/cluster": "db", "cnpg.io/jobRole": "join"}), "True", "Running"),
            pod("other-1", serde_json::json!({"cnpg.io/cluster": "other", "cnpg.io/instanceName": "other-1"}), "True", "Running"),
            pod("web-pre", serde_json::json!({"app.kubernetes.io/part-of": "magi", "app.kubernetes.io/name": "web", "magi.release/preflight": "rel_1"}), "False", "Running"),
            pod("web-old", part("web"), "False", "Failed"),
            pod("web-a", part("web"), "True", "Running"),
            pod("web-b", part("web"), "False", "Running"),
            pod("api-a", part("api"), "True", "Running"),
        ];
        let w = k.workloads(&pods, &[]);
        assert_eq!(w.iter().map(|w| (subject(w), w.ready, w.restarts)).collect::<Vec<_>>(),
            [("database/db-1".to_string(), false, 2), ("service/api".to_string(), true, 2), ("service/web".to_string(), false, 4)]);
        assert_eq!(w[0].role.as_deref(), Some("primary"));
        let (state, last) = container_state(&pods[0]);
        assert_eq!((state.as_str(), last.as_deref()), ("waiting: CrashLoopBackOff back-off", Some("Error exit code 1")));
    }

    /// The queue answers, but it cannot write (dev, 2026-12-07). The pod
    /// runs, and Corndogs accepts connections, but the write probe fails, so
    /// the pod is not ready. A fake API server has the pod: the watch
    /// restarts it one time, then records "unhealthy", and the facts for
    /// level 3 have the log of each container.
    #[tokio::test]
    async fn a_queue_that_cannot_write_is_restarted() {
        use axum::body::Bytes;
        use axum::extract::{Path, Query, State};
        use axum::http::{StatusCode, Uri};
        use axum::routing::get;

        #[derive(Default)]
        struct FakeApi {
            /// The names of the deleted pods, and the query and the body of
            /// each delete.
            deleted: Mutex<Vec<(String, String)>>,
        }
        type S = State<Arc<FakeApi>>;
        let api = Arc::new(FakeApi::default());
        let pods = |State(a): S| async move {
            // The platform makes a new pod after each delete. Its volume
            // still fails.
            let n = a.deleted.lock().unwrap().len() + 1;
            axum::Json(serde_json::json!({"apiVersion": "v1", "kind": "PodList", "metadata": {}, "items": [{
                "metadata": {"name": format!("corndogs-{n}"), "labels": {"app.kubernetes.io/part-of": "magi", "app.kubernetes.io/name": "corndogs"}},
                "spec": {"containers": [{"name": "corndogs"}, {"name": "probe"}]},
                "status": {"phase": "Running", "conditions": [{"type": "Ready", "status": "False"}],
                    "containerStatuses": [
                        {"name": "corndogs", "ready": true, "restartCount": 0, "image": "i", "imageID": "i", "state": {"running": {}}},
                        {"name": "probe", "ready": false, "restartCount": 0, "image": "i", "imageID": "i", "state": {"running": {}}}]},
            }]}))
        };
        let delete = |State(a): S, Path(name): Path<String>, uri: Uri, body: Bytes| async move {
            let sent = format!("{} {}", uri.query().unwrap_or_default(), String::from_utf8_lossy(&body));
            a.deleted.lock().unwrap().push((name.clone(), sent));
            axum::Json(serde_json::json!({"apiVersion": "v1", "kind": "Pod", "metadata": {"name": name}}))
        };
        // As the real API: no log of a pod with two containers without the
        // name of the container.
        let logs = |Query(q): Query<HashMap<String, String>>| async move {
            match q.get("container").map(String::as_str) {
                Some("corndogs") => (StatusCode::OK, "level=error msg=\"write /data/corndogs.bolt: input/output error\"\n".to_string()),
                Some("probe") => (StatusCode::OK, "{\"msg\":\"queue write probe failed\",\"err\":\"submit: input/output error\"}\n".to_string()),
                _ => (StatusCode::BAD_REQUEST, "a container name must be specified".to_string()),
            }
        };
        let events = || async {
            axum::Json(serde_json::json!({"apiVersion": "v1", "kind": "EventList", "metadata": {}, "items": [{
                "metadata": {"name": "e1"}, "involvedObject": {"name": "corndogs-2"}, "type": "Warning", "reason": "Unhealthy",
                "message": "Readiness probe failed: HTTP probe failed with statuscode: 503",
            }]}))
        };
        let app = axum::Router::new()
            .route("/api/v1/namespaces/magi/pods", get(pods))
            .route("/api/v1/namespaces/magi/pods/{name}", axum::routing::delete(delete))
            .route("/api/v1/namespaces/magi/pods/{name}/log", get(logs))
            .route("/api/v1/namespaces/magi/events", get(events))
            .with_state(api.clone());
        let l = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let url = format!("http://{}", l.local_addr().unwrap());
        tokio::spawn(async move { axum::serve(l, app).await.unwrap() });

        let cfg = kube::Config::new(url.parse().unwrap());
        let k = KubeWorkloads { client: kube::Client::try_from(cfg).unwrap(), namespace: "magi".into(), database: None,
            services: Some(("app.kubernetes.io/part-of".into(), "magi".into())) };
        let mut w = watch();
        let incidents = Incidents::open(None).unwrap();
        let kinds = || incidents.after(0, 10).iter().map(|i| (i.kind.clone(), i.subject.clone())).collect::<Vec<_>>();

        // Less than 3 minutes: a queue that is only slow is not restarted.
        look_once(&k, &mut w, &incidents, 0, false).await;
        look_once(&k, &mut w, &incidents, 2 * MIN, false).await;
        assert_eq!(incidents.status().unwrap().iter().map(|w| (subject(w), w.ready)).collect::<Vec<_>>(), [("service/corndogs".to_string(), false)]);
        assert!(kinds().is_empty() && api.deleted.lock().unwrap().is_empty());

        look_once(&k, &mut w, &incidents, 3 * MIN, false).await;
        {
            let deleted = api.deleted.lock().unwrap();
            assert_eq!(deleted.len(), 1);
            assert_eq!(deleted[0].0, "corndogs-1");
            let sent = &deleted[0].1;
            assert!(sent.contains("\"gracePeriodSeconds\":30") || sent.contains("gracePeriodSeconds=30"), "{sent}");
        }
        assert_eq!(kinds(), [("restarted".to_string(), "service/corndogs".to_string())]);
        assert_eq!(incidents.after(0, 1)[0].message, "Service corndogs was not ready for 3.0 minutes. The controller restarted it.");

        // The new pod cannot write either: no second restart, and after 10
        // minutes the rules give it to level 3.
        look_once(&k, &mut w, &incidents, 8 * MIN, false).await;
        look_once(&k, &mut w, &incidents, 13 * MIN, false).await;
        assert_eq!(api.deleted.lock().unwrap().len(), 1);
        assert_eq!(kinds().last().unwrap(), &("unhealthy".to_string(), "service/corndogs".to_string()));

        let d = k.diagnose("service/corndogs").await.unwrap();
        let p = &d.pods[0];
        assert_eq!((p.name.as_str(), p.ready), ("corndogs-2", false));
        assert!(p.log.starts_with("--- container corndogs\n") && p.log.contains("corndogs.bolt: input/output error"), "{}", p.log);
        assert!(p.log.contains("--- container probe\n{\"msg\":\"queue write probe failed\""), "{}", p.log);
        assert_eq!(p.events, ["Warning Unhealthy: Readiness probe failed: HTTP probe failed with statuscode: 503"]);
    }

    /// A fake API server with the pods, the Deployments, the StatefulSets,
    /// the ReplicaSets, and the events that a test puts in it.
    #[derive(Default)]
    struct FakeCluster {
        pods: Mutex<Vec<serde_json::Value>>,
        deployments: Mutex<Vec<serde_json::Value>>,
        statefulsets: Mutex<Vec<serde_json::Value>>,
        replicasets: Mutex<Vec<serde_json::Value>>,
        events: Mutex<Vec<serde_json::Value>>,
        /// The names of the deleted pods.
        deleted: Mutex<Vec<String>>,
    }

    /// Starts the fake API server and returns the workloads of the services
    /// in it.
    async fn serve(api: Arc<FakeCluster>) -> KubeWorkloads {
        use axum::extract::{Path, Query, State};
        use axum::routing::get;
        type S = State<Arc<FakeCluster>>;
        type Q = Query<HashMap<String, String>>;
        fn list(api_version: &str, kind: &str, items: Vec<serde_json::Value>) -> axum::Json<serde_json::Value> {
            axum::Json(serde_json::json!({"apiVersion": api_version, "kind": kind, "metadata": {}, "items": items}))
        }
        // The watch must list the sets with the label of the services.
        fn labelled(q: &HashMap<String, String>, items: &Mutex<Vec<serde_json::Value>>) -> Vec<serde_json::Value> {
            if q.get("labelSelector").map(String::as_str) == Some("app.kubernetes.io/part-of=magi") { items.lock().unwrap().clone() } else { vec![] }
        }
        let app = axum::Router::new()
            .route("/api/v1/namespaces/magi/pods", get(|State(a): S| async move { list("v1", "PodList", a.pods.lock().unwrap().clone()) }))
            .route("/api/v1/namespaces/magi/pods/{name}", axum::routing::delete(|State(a): S, Path(name): Path<String>| async move {
                a.deleted.lock().unwrap().push(name.clone());
                axum::Json(serde_json::json!({"apiVersion": "v1", "kind": "Pod", "metadata": {"name": name}}))
            }))
            .route("/apis/apps/v1/namespaces/magi/deployments", get(|State(a): S, Query(q): Q| async move {
                list("apps/v1", "DeploymentList", labelled(&q, &a.deployments))
            }))
            .route("/apis/apps/v1/namespaces/magi/statefulsets", get(|State(a): S, Query(q): Q| async move {
                list("apps/v1", "StatefulSetList", labelled(&q, &a.statefulsets))
            }))
            .route("/apis/apps/v1/namespaces/magi/replicasets", get(|State(a): S| async move {
                list("apps/v1", "ReplicaSetList", a.replicasets.lock().unwrap().clone())
            }))
            // As the real API: the field selector selects the object of
            // the events.
            .route("/api/v1/namespaces/magi/events", get(|State(a): S, Query(q): Q| async move {
                let sel = q.get("fieldSelector").cloned().unwrap_or_default();
                let items = a.events.lock().unwrap().iter().filter(|e| sel.split(',').filter(|p| !p.is_empty()).all(|p| {
                    let (k, v) = p.split_once('=').unwrap_or((p, ""));
                    e["involvedObject"][k.trim_start_matches("involvedObject.")] == v
                })).cloned().collect();
                list("v1", "EventList", items)
            }))
            .with_state(api);
        let l = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let url = format!("http://{}", l.local_addr().unwrap());
        tokio::spawn(async move { axum::serve(l, app).await.unwrap() });
        let cfg = kube::Config::new(url.parse().unwrap());
        KubeWorkloads { client: kube::Client::try_from(cfg).unwrap(), namespace: "magi".into(), database: None,
            services: Some(("app.kubernetes.io/part-of".into(), "magi".into())) }
    }

    fn labels(app: &str) -> serde_json::Value {
        serde_json::json!({"app.kubernetes.io/part-of": "magi", "app.kubernetes.io/name": app})
    }

    fn fake_pod(name: &str, app: &str, ready: &str) -> serde_json::Value {
        serde_json::json!({"metadata": {"name": name, "labels": labels(app)},
            "status": {"phase": "Running", "conditions": [{"type": "Ready", "status": ready}]}})
    }

    fn fake_deployment(name: &str, replicas: i32, conditions: serde_json::Value) -> serde_json::Value {
        serde_json::json!({"metadata": {"name": name, "uid": format!("uid-{name}"), "labels": labels(name)},
            "spec": {"replicas": replicas, "selector": {"matchLabels": {"app.kubernetes.io/name": name}},
                "template": {"metadata": {"labels": labels(name)}}},
            "status": {"conditions": conditions}})
    }

    fn fake_statefulset(name: &str, replicas: i32) -> serde_json::Value {
        serde_json::json!({"metadata": {"name": name, "uid": format!("uid-{name}"), "labels": labels(name)},
            "spec": {"replicas": replicas, "serviceName": name, "selector": {"matchLabels": {"app.kubernetes.io/name": name}},
                "template": {"metadata": {"labels": labels(name)}}},
            "status": {"replicas": 0}})
    }

    fn status_of(incidents: &Incidents) -> Vec<(String, bool, Option<String>)> {
        incidents.status().unwrap().iter().map(|w| (subject(w), w.ready, w.state.clone())).collect()
    }

    /// The ServiceAccount of the queue is missing, so its ReplicaSet cannot
    /// make a pod, and the quota stops the pod of a StatefulSet. No pod is
    /// there to restart: after 3 minutes the watch records "unhealthy" with
    /// the facts of the Deployment and of its newest ReplicaSet.
    #[tokio::test]
    async fn a_deployment_with_no_pod_is_unhealthy_without_a_restart() {
        let refused = "pods \"corndogs-7f9-\" is forbidden: error looking up service account magi/corndogs: serviceaccount \"corndogs\" not found";
        let api = Arc::new(FakeCluster::default());
        *api.deployments.lock().unwrap() = vec![fake_deployment("corndogs", 1, serde_json::json!([
            {"type": "Available", "status": "False", "reason": "MinimumReplicasUnavailable", "message": "Deployment does not have minimum availability."},
        ]))];
        let rs = |name: &str, revision: &str, owner: &str, message: &str| serde_json::json!({
            "metadata": {"name": name, "uid": format!("uid-{name}"), "annotations": {"deployment.kubernetes.io/revision": revision},
                "ownerReferences": [{"apiVersion": "apps/v1", "kind": "Deployment", "name": owner, "uid": format!("uid-{owner}")}]},
            "spec": {"selector": {"matchLabels": {"app.kubernetes.io/name": owner}}},
            "status": {"replicas": 0, "conditions": [{"type": "ReplicaFailure", "status": "True", "reason": "FailedCreate", "message": message}]},
        });
        // The ReplicaSet of revision 10 is the newest, not the one of
        // revision 9. The ReplicaSet of another Deployment is not a fact.
        *api.replicasets.lock().unwrap() = vec![
            rs("corndogs-6c5", "9", "corndogs", "the old revision"),
            rs("corndogs-7f9", "10", "corndogs", refused),
            rs("web-5d4", "11", "web", "another deployment"),
        ];
        *api.statefulsets.lock().unwrap() = vec![fake_statefulset("search", 1)];
        let event = |kind: &str, name: &str, type_: &str, reason: &str, message: &str, at: &str| serde_json::json!({
            "metadata": {"name": format!("{name}.{reason}")}, "involvedObject": {"kind": kind, "name": name},
            "type": type_, "reason": reason, "message": message, "lastTimestamp": at,
        });
        *api.events.lock().unwrap() = vec![
            event("ReplicaSet", "corndogs-7f9", "Warning", "FailedCreate", format!("Error creating: {refused}").as_str(), "2026-12-07T10:00:00Z"),
            event("Deployment", "corndogs", "Normal", "ScalingReplicaSet", "Scaled up replica set corndogs-7f9 to 1", "2026-12-07T09:59:00Z"),
            event("Pod", "web-a", "Warning", "Unhealthy", "Readiness probe failed", "2026-12-07T10:01:00Z"),
            event("StatefulSet", "search", "Warning", "FailedCreate",
                "create Pod search-0 in StatefulSet search failed error: pods \"search-0\" is forbidden: exceeded quota: magi", "2026-12-07T10:00:00Z"),
        ];
        let k = serve(api.clone()).await;
        let mut w = watch();
        let incidents = Incidents::open(None).unwrap();
        let kinds = || incidents.after(0, 10).iter().map(|i| (i.kind.clone(), i.subject.clone())).collect::<Vec<_>>();

        look_once(&k, &mut w, &incidents, 0, false).await;
        look_once(&k, &mut w, &incidents, 2 * MIN, false).await;
        let none = Some("no pod, 1 wanted".to_string());
        assert_eq!(status_of(&incidents), [("service/corndogs".to_string(), false, none.clone()), ("service/search".to_string(), false, none)]);
        assert!(kinds().is_empty());

        look_once(&k, &mut w, &incidents, 3 * MIN, false).await;
        assert!(api.deleted.lock().unwrap().is_empty());
        assert_eq!(kinds(), [("unhealthy".to_string(), "service/corndogs".to_string()), ("unhealthy".to_string(), "service/search".to_string())]);
        let all = incidents.after(0, 10);
        let m = &all[0].message;
        assert!(m.starts_with("Service corndogs was not ready for 3.0 minutes: no pod, 1 wanted. The controller has no pod to restart. Facts: "), "{m}");
        assert!(m.contains(&format!("ReplicaSet corndogs-7f9 condition ReplicaFailure True FailedCreate: {refused}")), "{m}");
        assert!(m.contains(&format!("ReplicaSet corndogs-7f9 event: Warning FailedCreate: Error creating: {refused}")), "{m}");
        assert!(!m.contains("the old revision") && !m.contains("another deployment") && !m.contains("Readiness probe"), "{m}");
        assert!(all[1].message.contains("StatefulSet search event: Warning FailedCreate: create Pod search-0 in StatefulSet search failed error: pods \"search-0\" is forbidden: exceeded quota: magi"), "{}", all[1].message);

        // No restart and no second incident later.
        look_once(&k, &mut w, &incidents, 13 * MIN, false).await;
        look_once(&k, &mut w, &incidents, 20 * MIN, false).await;
        assert!(api.deleted.lock().unwrap().is_empty());
        assert_eq!(kinds().len(), 2);

        let d = k.diagnose("service/corndogs").await.unwrap();
        assert!(d.pods.is_empty());
        assert_eq!(d.workload.unwrap(), [
            "Deployment corndogs: 1 replicas wanted, 0 ready".to_string(),
            "Deployment corndogs condition Available False MinimumReplicasUnavailable: Deployment does not have minimum availability.".to_string(),
            format!("ReplicaSet corndogs-7f9 condition ReplicaFailure True FailedCreate: {refused}"),
            "Deployment corndogs event: Normal ScalingReplicaSet: Scaled up replica set corndogs-7f9 to 1".to_string(),
            format!("ReplicaSet corndogs-7f9 event: Warning FailedCreate: Error creating: {refused}"),
        ]);

        // The ServiceAccount is there again, and the pod is ready.
        *api.pods.lock().unwrap() = vec![fake_pod("corndogs-7f9-a", "corndogs", "True")];
        look_once(&k, &mut w, &incidents, 21 * MIN, false).await;
        assert_eq!(kinds().last().unwrap(), &("recovered".to_string(), "service/corndogs".to_string()));
        assert_eq!(status_of(&incidents)[0], ("service/corndogs".to_string(), true, None));
    }

    /// A Deployment or a StatefulSet with spec.replicas 0 is no incident.
    /// The status shows it, and the watch does not change the replicas.
    #[tokio::test]
    async fn a_deployment_scaled_to_0_is_no_incident() {
        let api = Arc::new(FakeCluster::default());
        *api.deployments.lock().unwrap() = vec![fake_deployment("web", 0, serde_json::json!([]))];
        *api.statefulsets.lock().unwrap() = vec![fake_statefulset("search", 0)];
        let k = serve(api.clone()).await;
        let mut w = watch();
        let incidents = Incidents::open(None).unwrap();
        for t in [0, 3 * MIN, 15 * MIN] {
            look_once(&k, &mut w, &incidents, t, false).await;
        }
        let scaled = Some(SCALED_TO_0.to_string());
        assert_eq!(status_of(&incidents), [("service/search".to_string(), true, scaled.clone()), ("service/web".to_string(), true, scaled)]);
        assert!(incidents.after(0, 10).is_empty());
        assert!(api.deleted.lock().unwrap().is_empty());
    }

    /// A Deployment with pods keeps the rules of the pods: the watch
    /// deletes the pod that is not ready. A Deployment with all its pods
    /// ready is ready. A Deployment with fewer ready pods than it wants has
    /// no pod to restart.
    #[tokio::test]
    async fn a_deployment_with_pods_keeps_the_restart() {
        let api = Arc::new(FakeCluster::default());
        *api.deployments.lock().unwrap() = vec![
            fake_deployment("web", 1, serde_json::json!([])),
            fake_deployment("api", 2, serde_json::json!([])),
            fake_deployment("search", 2, serde_json::json!([])),
        ];
        *api.pods.lock().unwrap() = vec![
            fake_pod("web-a", "web", "False"),
            fake_pod("api-a", "api", "True"),
            fake_pod("api-b", "api", "True"),
            fake_pod("search-a", "search", "True"),
        ];
        let k = serve(api.clone()).await;
        let mut w = watch();
        let incidents = Incidents::open(None).unwrap();
        look_once(&k, &mut w, &incidents, 0, false).await;
        assert_eq!(status_of(&incidents), [
            ("service/api".to_string(), true, None),
            ("service/search".to_string(), false, Some("1 of 2 pods".to_string())),
            ("service/web".to_string(), false, None),
        ]);
        look_once(&k, &mut w, &incidents, 3 * MIN, false).await;
        assert_eq!(*api.deleted.lock().unwrap(), ["web-a"]);
        let all = incidents.after(0, 10);
        assert_eq!(all.iter().map(|i| (i.kind.as_str(), i.subject.as_str())).collect::<Vec<_>>(),
            [("unhealthy", "service/search"), ("restarted", "service/web")]);
        assert_eq!(all[1].message, "Service web was not ready for 3.0 minutes. The controller restarted it.");
    }
}
