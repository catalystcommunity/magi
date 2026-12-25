//! The render of the released commit (`deploy/render.py --release`) and its
//! plan against the live objects.
//!
//! The image rollout patches only container images. A change that adds a
//! primitive also adds a Deployment, a Service, a route rule, an env of
//! magi, and a target in the ConfigMap release-targets (run_2VIh: a person
//! applied them by hand). The release compares each rendered object with
//! the live object. When one differs in more than its images, the release
//! applies each new or changed object with server-side apply before the
//! image rollout. The images stay the business of the rollout: an existing
//! Deployment keeps the images that it runs, and the rollout patches them
//! with its preflight and its health checks.
//!
//! Before, a release changed only images. The apply lets a commit create or
//! change a Deployment, a NetworkPolicy, or an HTTPRoute. The guards keep a
//! commit from getting more than the installation gives: no privileged pod,
//! no host path or host namespace, no other service account, no change of
//! the network isolation, and no new public host. A refused render fails
//! the release before any change; a person applies it by hand.

use std::collections::{BTreeSet, HashMap};

use anyhow::{anyhow, bail, ensure};
use serde_json::{Value, json};

use crate::config::{TargetConfig, parse_targets};
use crate::controller::Cluster;

/// The field manager of the release controller.
pub const FIELD_MANAGER: &str = "magi-release";
/// The field managers of `kubectl apply` without `--server-side`; `kubectl`
/// is the name of older versions. Server-side apply removes only the fields
/// of its own manager, so the release takes their fields over
/// (`cluster::take_over`), and the plan applies each object that has them.
pub const CLIENT_SIDE_APPLY: &[&str] = &["kubectl-client-side-apply", "kubectl"];
/// The defaults of the API server for a field of a list key: the key of a
/// port is `{"containerPort":8080,"protocol":"TCP"}` also when the render
/// has no protocol (render.py sets none).
const KEY_DEFAULTS: &[(&str, &str)] = &[("protocol", "TCP")];
/// The ConfigMap of the targets (deploy/render.py); its key is
/// `targets.json` or `targets.yaml`.
pub const TARGETS_CONFIGMAP: &str = "release-targets";
/// The image of a container in a render with no images file
/// (`render.py --release`). An existing Deployment keeps its live image; a
/// new Deployment gets the image of its release item.
pub const IMAGE_PLACEHOLDER: &str = "magi-release-image/";
/// The label of the objects of the installation. The report of objects
/// that the render no longer has looks at the objects with this label.
pub const PART_OF: &str = "app.kubernetes.io/part-of";
/// The value of `PART_OF` of each object of the installation (render.py).
pub const INSTALLATION: &str = "magi";
/// The end of the message of a refused render.
pub const BY_HAND: &str = "apply it by hand (deploy/README.md)";
/// The only capability that a container of a release can add: a port
/// below 1024 gives no access to the node.
const CAPABILITY: &str = "NET_BIND_SERVICE";

/// The kinds that a release applies, with their resource names. The Role
/// of the controller (deploy/rbac.yaml) has the same list. A Secret is not
/// here: Secrets stay outside of the repository.
pub const KINDS: &[(&str, &str, &str)] = &[
    ("apps/v1", "Deployment", "deployments"),
    ("v1", "Service", "services"),
    ("v1", "ConfigMap", "configmaps"),
    ("v1", "PersistentVolumeClaim", "persistentvolumeclaims"),
    ("networking.k8s.io/v1", "NetworkPolicy", "networkpolicies"),
    ("gateway.networking.k8s.io/v1", "HTTPRoute", "httproutes"),
];

/// The resource name of a kind of `KINDS`.
pub fn plural(api_version: &str, kind: &str) -> Option<&'static str> {
    KINDS.iter().find(|(a, k, _)| *a == api_version && *k == kind).map(|(_, _, p)| *p)
}

/// One object of the render or of the cluster.
#[derive(Debug, Clone, PartialEq, Eq, Hash, PartialOrd, Ord)]
pub struct ObjRef {
    pub api_version: String,
    pub kind: String,
    pub namespace: String,
    pub name: String,
}

impl std::fmt::Display for ObjRef {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(f, "{}/{}", self.kind, self.name)
    }
}

fn text<'a>(v: &'a Value, path: &[&str]) -> Option<&'a str> {
    path.iter().try_fold(v, |v, k| v.get(*k)).and_then(Value::as_str)
}

pub fn obj_ref(v: &Value) -> ObjRef {
    let s = |p: &[&str]| text(v, p).unwrap_or_default().to_string();
    ObjRef { api_version: s(&["apiVersion"]), kind: s(&["kind"]), namespace: s(&["metadata", "namespace"]), name: s(&["metadata", "name"]) }
}

/// The objects of a render: a JSON List (`{"items": [...]}`) or a list.
/// Each object needs apiVersion, kind, a name, and a namespace, and its kind
/// must be one of `KINDS`.
pub fn parse(text: &str) -> anyhow::Result<Vec<Value>> {
    let v: Value = serde_json::from_str(text).map_err(|e| anyhow!("manifests are not JSON: {e}"))?;
    let items = match v {
        Value::Array(a) => a,
        Value::Object(mut m) => match m.remove("items") {
            Some(Value::Array(a)) => a,
            _ => bail!("manifests: expected a List with items"),
        },
        _ => bail!("manifests: expected a List with items"),
    };
    let mut seen = BTreeSet::new();
    for o in &items {
        let r = obj_ref(o);
        ensure!(!r.api_version.is_empty() && !r.kind.is_empty() && !r.name.is_empty() && !r.namespace.is_empty(),
            "manifests: each object needs apiVersion, kind, metadata.name, and metadata.namespace ({r})");
        ensure!(plural(&r.api_version, &r.kind).is_some(),
            "manifests: {r} has the kind {} {}; a release applies only {}. Apply it by hand (deploy/README.md, \"Install or update\")",
            r.api_version, r.kind, KINDS.iter().map(|(_, k, _)| *k).collect::<Vec<_>>().join(", "));
        ensure!(seen.insert(r.clone()), "manifests: {r} is there twice");
    }
    Ok(items)
}

/// The targets of the ConfigMap release-targets of the render, or `None`
/// when the render has no such ConfigMap.
pub fn targets(objs: &[Value]) -> Option<anyhow::Result<Vec<TargetConfig>>> {
    let cm = objs.iter().find(|o| text(o, &["kind"]) == Some("ConfigMap") && text(o, &["metadata", "name"]) == Some(TARGETS_CONFIGMAP))?;
    let data = ["targets.json", "targets.yaml"].iter().find_map(|k| text(cm, &["data", k]));
    Some(match data {
        Some(d) => parse_targets(d).map_err(|e| anyhow!("ConfigMap {TARGETS_CONFIGMAP} of the render: {e:#}")),
        None => Err(anyhow!("ConfigMap {TARGETS_CONFIGMAP} of the render has no key targets.json")),
    })
}

/// The pod spec of a Deployment.
fn pod_spec(o: &Value) -> Option<&Value> {
    o.get("spec")?.get("template")?.get("spec")
}

fn pod_spec_mut(o: &mut Value) -> Option<&mut Value> {
    o.get_mut("spec")?.get_mut("template")?.get_mut("spec")
}

fn list<'a>(v: &'a Value, key: &str) -> impl Iterator<Item = &'a Value> {
    v.get(key).and_then(Value::as_array).into_iter().flatten()
}

/// The Secrets that an object needs: the Secret volumes, the env values
/// from a Secret, envFrom, and the pull secrets of its pod. A reference
/// with `optional: true` is not needed.
pub fn secrets(o: &Value) -> BTreeSet<String> {
    let mut out = BTreeSet::new();
    let Some(spec) = pod_spec(o) else { return out };
    let mut add = |r: Option<&Value>, key: &str| {
        if let Some(r) = r {
            if r.get("optional").and_then(Value::as_bool) != Some(true) {
                if let Some(n) = r.get(key).and_then(Value::as_str) {
                    out.insert(n.to_string());
                }
            }
        }
    };
    for v in list(spec, "volumes") {
        add(v.get("secret"), "secretName");
        for s in v.get("projected").map(|p| list(p, "sources")).into_iter().flatten() {
            add(s.get("secret"), "name");
        }
    }
    for c in list(spec, "containers").chain(list(spec, "initContainers")) {
        for e in list(c, "env") {
            add(e.get("valueFrom").and_then(|f| f.get("secretKeyRef")), "name");
        }
        for e in list(c, "envFrom") {
            add(e.get("secretRef"), "name");
        }
    }
    for p in list(spec, "imagePullSecrets") {
        add(Some(p), "name");
    }
    out
}

/// Whether each field of `want` is in `have` with the same value. Lists
/// must have the same length, item by item. The API server adds defaults
/// and status to the live object; they do not count. It also leaves out an
/// empty field (`"ports": []`, `"value": ""`): an empty field of `want`
/// agrees with a missing field.
pub fn subset(want: &Value, have: &Value) -> bool {
    match (want, have) {
        (Value::Object(w), Value::Object(h)) => w.iter().all(|(k, v)| match h.get(k) {
            Some(hv) => subset(v, hv),
            None => empty(v),
        }),
        (Value::Array(w), Value::Array(h)) => w.len() == h.len() && w.iter().zip(h).all(|(a, b)| subset(a, b)),
        (Value::Number(a), Value::Number(b)) => a.as_f64() == b.as_f64(),
        _ => want == have,
    }
}

fn empty(v: &Value) -> bool {
    match v {
        Value::Null => true,
        Value::String(s) => s.is_empty(),
        Value::Array(a) => a.is_empty(),
        Value::Object(o) => o.is_empty(),
        _ => false,
    }
}

/// The first field of `want` that is not in `have` (`subset`), as a path
/// such as `spec.ingress[0].from`, for the message of a guard.
pub fn difference(want: &Value, have: &Value, path: &str) -> Option<String> {
    let join = |k: &str| if path.is_empty() { k.to_string() } else { format!("{path}.{k}") };
    match (want, have) {
        (Value::Object(w), Value::Object(h)) => w.iter().find_map(|(k, v)| match h.get(k) {
            Some(hv) => difference(v, hv, &join(k.as_str())),
            None => (!empty(v)).then(|| join(k.as_str())),
        }),
        (Value::Array(w), Value::Array(h)) if w.len() == h.len() => {
            w.iter().zip(h).enumerate().find_map(|(i, (a, b))| difference(a, b, &format!("{path}[{i}]")))
        }
        _ => (!subset(want, have)).then(|| path.to_string()),
    }
}

fn name_of(v: &Value) -> &str {
    text(v, &["name"]).unwrap_or("?")
}

/// The keyed lists of a container that server-side apply merges by key:
/// (field, key, the word in the message).
const CONTAINER_KEYS: &[(&str, &str, &str)] = &[("env", "name", "env"), ("volumeMounts", "mountPath", "volumeMount"), ("ports", "name", "port")];

/// Each value of `key` that comes more than one time in `items`, in its
/// order, with the words of the message ("comes twice").
fn repeated<'a>(items: impl Iterator<Item = &'a Value>, key: &str) -> Vec<String> {
    let mut seen: Vec<(&str, usize)> = vec![];
    for k in items.filter_map(|i| i.get(key)?.as_str()) {
        match seen.iter_mut().find(|(s, _)| *s == k) {
            Some((_, n)) => *n += 1,
            None => seen.push((k, 1)),
        }
    }
    seen.into_iter().filter(|(_, n)| *n > 1)
        .map(|(k, n)| if n == 2 { format!("{k} comes twice") } else { format!("{k} comes {n} times") })
        .collect()
}

/// Each entry that a rendered pod has twice: a volume name, and in each
/// container or initContainer an env name, a volumeMount mountPath, or a
/// port name. Server-side apply refuses such a list ("duplicate entries for
/// key"), also when kubectl client-side apply merged it silently before:
/// rel_0I5z3TAr5Vog3TXZ failed in its apply of Deployment/magi. The plan
/// checks it before the release changes anything.
pub fn duplicates(objs: &[Value]) -> Vec<String> {
    let mut out = vec![];
    for o in objs {
        let Some(spec) = pod_spec(o) else { continue };
        let r = obj_ref(o);
        out.extend(repeated(list(spec, "volumes"), "name").into_iter().map(|d| format!("{r}: volume {d}")));
        for c in list(spec, "initContainers").chain(list(spec, "containers")) {
            for (field, key, word) in CONTAINER_KEYS {
                out.extend(repeated(list(c, field), key).into_iter().map(|d| format!("{r} container {}: {word} {d}", name_of(c))));
            }
        }
    }
    out
}

/// The checks of a Deployment that the release creates or changes. Each
/// refusal names the object and the field. A privileged container, a
/// host path, or a host namespace is root on a node; an other service
/// account or its token is more access to the API.
fn check_pod(r: &ObjRef, body: &Value, live: Option<&Value>, out: &mut Vec<String>) {
    let Some(spec) = pod_spec(body) else { return };
    let p = "spec.template.spec";
    let mut refuse = |field: String, why: String| out.push(format!("{r}: {field} {why}"));
    for k in ["hostNetwork", "hostPID", "hostIPC"] {
        if spec.get(k).and_then(Value::as_bool) == Some(true) {
            refuse(format!("{p}.{k}"), "is true".into());
        }
    }
    for v in list(spec, "volumes") {
        if v.get("hostPath").is_some() {
            refuse(format!("{p}.volumes[{}].hostPath", name_of(v)), "is a path of the node".into());
        }
    }
    // The pod of a Deployment gets "default" when the field is empty.
    let account = |s: &Value| {
        s.get("serviceAccountName").or_else(|| s.get("serviceAccount")).and_then(Value::as_str)
            .filter(|n| !n.is_empty()).unwrap_or("default").to_string()
    };
    let live_spec = live.and_then(pod_spec);
    let (have, want) = (account(spec), live_spec.map(account).unwrap_or_else(|| "default".into()));
    if have != want {
        let why = if live.is_some() { format!("the live object has {want:?}") } else { "a new Deployment has only \"default\"".into() };
        refuse(format!("{p}.serviceAccountName"), format!("is {have:?}; {why}"));
    }
    // Kubernetes mounts the token when the field is not set.
    let token = |s: &Value| s.get("automountServiceAccountToken").and_then(Value::as_bool).unwrap_or(true);
    if token(spec) && !live_spec.is_some_and(token) {
        let why = if live.is_some() { "the live object does not mount the token" } else { "a new Deployment does not mount it" };
        refuse(format!("{p}.automountServiceAccountToken"), format!("is true or not set (Kubernetes mounts the token); {why}"));
    }
    for key in ["initContainers", "containers", "ephemeralContainers"] {
        for c in list(spec, key) {
            let cp = format!("{p}.{key}[{}]", name_of(c));
            let sc = c.get("securityContext");
            let flag = |k: &str| sc.and_then(|s| s.get(k)).and_then(Value::as_bool);
            if flag("privileged") == Some(true) {
                refuse(format!("{cp}.securityContext.privileged"), "is true".into());
            }
            // Kubernetes allows the escalation when the field is not set.
            if flag("allowPrivilegeEscalation") != Some(false) {
                refuse(format!("{cp}.securityContext.allowPrivilegeEscalation"), "is true or not set (Kubernetes allows it); set it to false".into());
            }
            for cap in sc.and_then(|s| s.get("capabilities")).map(|c| list(c, "add")).into_iter().flatten() {
                let cap = cap.as_str().unwrap_or_default();
                if cap != CAPABILITY {
                    refuse(format!("{cp}.securityContext.capabilities.add"), format!("has {cap}; a release adds only {CAPABILITY}"));
                }
            }
            for (i, port) in list(c, "ports").enumerate() {
                if let Some(n) = port.get("hostPort").and_then(Value::as_i64).filter(|n| *n != 0) {
                    refuse(format!("{cp}.ports[{i}].hostPort"), format!("is {n}; a port of the node"));
                }
            }
        }
    }
}

/// `v` without its empty fields: the API server leaves them out.
fn prune(v: &Value) -> Value {
    match v {
        Value::Object(o) => Value::Object(o.iter().map(|(k, x)| (k.clone(), prune(x))).filter(|(_, x)| !empty(x)).collect()),
        Value::Array(a) => Value::Array(a.iter().map(prune).collect()),
        _ => v.clone(),
    }
}

/// Puts `value` at `key` of `o` when `o` is an object without it.
fn default(o: &mut Value, key: &str, value: Value) {
    if let Some(m) = o.as_object_mut() {
        m.entry(key).or_insert(value);
    }
}

fn items_mut<'a>(v: &'a mut Value, key: &str) -> impl Iterator<Item = &'a mut Value> {
    v.get_mut(key).and_then(Value::as_array_mut).into_iter().flatten()
}

/// A rule of an HTTPRoute with the defaults of the Gateway API, so that a
/// rendered rule and the live rule compare as equal.
fn route_rule(rule: &Value) -> Value {
    let mut r = prune(rule);
    default(&mut r, "matches", json!([{}]));
    for m in items_mut(&mut r, "matches") {
        default(m, "path", json!({}));
        if let Some(p) = m.get_mut("path") {
            default(p, "type", json!("PathPrefix"));
            default(p, "value", json!("/"));
        }
        for key in ["headers", "queryParams"] {
            for h in items_mut(m, key) {
                default(h, "type", json!("Exact"));
            }
        }
    }
    for b in items_mut(&mut r, "backendRefs") {
        default(b, "kind", json!("Service"));
        default(b, "weight", json!(1));
    }
    r
}

/// The spec of a NetworkPolicy with the defaults of the API server, so
/// that a field that the render drops shows: each port has a protocol
/// (TCP), and `policyTypes` has Ingress, and Egress when the policy has
/// egress rules. The order of `policyTypes` does not count.
fn policy_spec(o: &Value) -> Value {
    let mut s = match prune(o.get("spec").unwrap_or(&Value::Null)) {
        s @ Value::Object(_) => s,
        _ => json!({}),
    };
    for key in ["ingress", "egress"] {
        for rule in items_mut(&mut s, key) {
            for p in items_mut(rule, "ports") {
                default(p, "protocol", json!("TCP"));
            }
        }
    }
    let types = if s.get("egress").is_some() { json!(["Ingress", "Egress"]) } else { json!(["Ingress"]) };
    default(&mut s, "policyTypes", types);
    if let Some(t) = s.get_mut("policyTypes").and_then(Value::as_array_mut) {
        t.sort_by(|a, b| a.as_str().cmp(&b.as_str()));
    }
    s
}

/// The first field of `have` that `want` does not have, as a path. A value
/// that differs is not a missing field.
fn absent(have: &Value, want: &Value, path: &str) -> Option<String> {
    match (have, want) {
        (Value::Object(h), Value::Object(w)) => h.iter().find_map(|(k, v)| {
            let p = format!("{path}.{k}");
            match w.get(k) {
                Some(wv) => absent(v, wv, &p),
                None => (!empty(v)).then_some(p),
            }
        }),
        (Value::Array(h), Value::Array(w)) if h.len() == w.len() => {
            h.iter().zip(w).enumerate().find_map(|(i, (a, b))| absent(a, b, &format!("{path}[{i}]")))
        }
        _ => None,
    }
}

/// The first field of the live NetworkPolicy `live` that the rendered
/// `body` drops. A render without `policyTypes` gets the default of
/// Kubernetes (only Ingress, so the egress is open): when the live object
/// has other types, the render dropped the field.
fn dropped_policy_field(body: &Value, live: &Value) -> Option<String> {
    let (want, have) = (policy_spec(body), policy_spec(live));
    if let Some(p) = absent(&have, &want, "spec") {
        return Some(p);
    }
    let rendered_types = body.get("spec").and_then(|s| s.get("policyTypes")).is_some_and(|t| !empty(t));
    (!rendered_types && want.get("policyTypes") != have.get("policyTypes")).then(|| "spec.policyTypes".to_string())
}

/// An object in the form that a render and the live object compare in:
/// a NetworkPolicy has the spec of `policy_spec`, so that the order of
/// `policyTypes` and the defaults of the API server are not a change.
fn comparable(kind: &str, o: &Value) -> Value {
    let mut o = o.clone();
    if kind == "NetworkPolicy" {
        let spec = policy_spec(&o);
        o["spec"] = spec;
    }
    o
}

/// Whether the list item `item` is the item of the key `k:{json}` of a
/// fieldsV1 set: each field of the key has the same value in the item, or
/// the item has no such field and the value is the default (`KEY_DEFAULTS`).
fn has_key(item: &Value, key: &serde_json::Map<String, Value>) -> bool {
    key.iter().all(|(f, want)| match item.get(f) {
        Some(Value::Number(n)) => want.as_f64().is_some_and(|w| n.as_f64() == Some(w)),
        Some(v) if !v.is_null() => v == want,
        _ => KEY_DEFAULTS.iter().any(|(k, d)| *k == f.as_str() && want.as_str() == Some(*d)),
    })
}

/// The first field of the fieldsV1 set `set` that the object `obj` does not
/// have, as a path such as `spec.template.spec.containers[name=magi].env[name=A]`.
/// `f:name` is a field of a map; `k:{json}` is the list item with that key
/// (`has_key`); `v:json` is the item of a set with that value; `.` is the
/// node itself, which the parent found. A null field is not there: an
/// apply with null removes the field.
fn dropped_field(set: &Value, obj: &Value, path: &str) -> Option<String> {
    let Value::Object(set) = set else { return None };
    for (k, sub) in set {
        if let Some(name) = k.strip_prefix("f:") {
            let p = if path.is_empty() { name.to_string() } else { format!("{path}.{name}") };
            match obj.get(name).filter(|v| !v.is_null()) {
                Some(v) => {
                    if let Some(d) = dropped_field(sub, v, &p) {
                        return Some(d);
                    }
                }
                None => return Some(p),
            }
        } else if let Some(key) = k.strip_prefix("k:") {
            let Ok(Value::Object(key)) = serde_json::from_str::<Value>(key) else { continue };
            let fields: Vec<String> = key.iter().map(|(f, v)| format!("{f}={}", v.as_str().map_or_else(|| v.to_string(), String::from))).collect();
            let p = format!("{path}[{}]", fields.join(","));
            match obj.as_array().into_iter().flatten().find(|i| has_key(i, &key)) {
                Some(i) => {
                    if let Some(d) = dropped_field(sub, i, &p) {
                        return Some(d);
                    }
                }
                None => return Some(p),
            }
        } else if let Some(v) = k.strip_prefix("v:") {
            let Ok(v) = serde_json::from_str::<Value>(v) else { continue };
            if !obj.as_array().is_some_and(|a| a.contains(&v)) {
                return Some(format!("{path}[{v}]"));
            }
        }
    }
    None
}

/// Why the release applies a live object whose rendered fields are all in
/// it, or `None`. A field that the render dropped stays on the live object
/// until an apply of magi-release removes it, and server-side apply
/// removes only the fields of the Apply entry of magi-release:
/// 1. The live object has an Update entry of a client-side apply
///    (`CLIENT_SIDE_APPLY`) on the main resource. The apply takes these
///    fields over first (`cluster::take_over`). The first release after a
///    client-side apply thus cleans the object once.
/// 2. The Apply entry of magi-release has a field that `body` does not
///    have (`dropped_field`).
///
/// The walk reads only the Apply entry. The release sets no field there
/// that the render does not have: `body` has the images (`with_images`),
/// and the image patch of the rollout and its annotations (`magi.release/*`)
/// are in the Update entry of magi-release. Thus no field is ignored.
fn managed_change(body: &Value, live: &Value) -> Option<String> {
    let entries: Vec<&Value> = live.get("metadata").map(|m| list(m, "managedFields").collect()).unwrap_or_default();
    let main = |e: &Value| text(e, &["subresource"]).unwrap_or_default().is_empty();
    let mut managers: Vec<&str> = vec![];
    for &e in &entries {
        let m = text(e, &["manager"]).unwrap_or_default();
        if main(e) && text(e, &["operation"]) == Some("Update") && CLIENT_SIDE_APPLY.contains(&m) && !managers.contains(&m) {
            managers.push(m);
        }
    }
    if !managers.is_empty() {
        return Some(format!("it has the fields of a client-side kubectl apply ({})", managers.join(", ")));
    }
    let ours = entries.iter().copied().find(|&e| main(e) && text(e, &["operation"]) == Some("Apply") && text(e, &["manager"]) == Some(FIELD_MANAGER))?;
    let p = dropped_field(ours.get("fieldsV1")?, body, "")?;
    Some(format!("{p} is a field of {FIELD_MANAGER}, and the render no longer has it"))
}

fn parent_ref(p: &Value) -> Value {
    let mut p = prune(p);
    default(&mut p, "group", json!("gateway.networking.k8s.io"));
    default(&mut p, "kind", json!("Gateway"));
    p
}

/// The paths of a rule (with the defaults), for the messages and the record.
fn rule_paths(rule: &Value) -> String {
    list(rule, "matches").map(|m| text(m, &["path", "value"]).unwrap_or("/")).collect::<Vec<_>>().join(", ")
}

/// Each backend reference in `v`: the backends of the rule and the
/// backends of its filters (for example a mirror).
fn backend_refs<'a>(v: &'a Value, out: &mut Vec<&'a Value>) {
    match v {
        Value::Object(o) => {
            for (k, x) in o {
                match (k.as_str(), x) {
                    ("backendRefs", Value::Array(a)) => {
                        for b in a {
                            out.push(b);
                        }
                    }
                    ("backendRef", Value::Object(_)) => out.push(x),
                    _ => {}
                }
                backend_refs(x, out);
            }
        }
        Value::Array(a) => {
            for x in a {
                backend_refs(x, out);
            }
        }
        _ => {}
    }
}

/// The fields of an HTTPRoute spec that `check_route` compares one by one.
const ROUTE_FIELDS: &[&str] = &["parentRefs", "hostnames", "rules"];

/// The checks of an HTTPRoute of the render with a live object, and of a
/// new HTTPRoute. The release can add a rule whose backends are Services
/// of the render. It refuses a new route, a change of an existing rule, and
/// each difference of the hostnames and the parents in both directions:
/// each one can make an internal service public. A dropped list is a
/// change too: a route with no hostnames answers each hostname of the
/// listener, and a forced apply removes the live list. Each other field of
/// the live spec must be the same in the render for the same reason. It
/// gives the lines of the added rules for the record.
fn check_route(r: &ObjRef, body: &Value, live: Option<&Value>, services: &BTreeSet<(String, String)>, out: &mut Vec<String>) -> Vec<String> {
    let Some(live) = live else {
        out.push(format!("{r}: spec.parentRefs is new; a new HTTPRoute makes services public"));
        return vec![];
    };
    let null = Value::Null;
    let (spec, live_spec) = (body.get("spec").unwrap_or(&null), live.get("spec").unwrap_or(&null));
    let parent = |p: &Value| {
        let section = text(p, &["sectionName"]).map(|s| format!(" section {s}")).unwrap_or_default();
        format!("{} {}{section}", text(p, &["namespace"]).unwrap_or(r.namespace.as_str()), name_of(p))
    };
    let parents: Vec<Value> = list(spec, "parentRefs").map(parent_ref).collect();
    let live_parents: Vec<Value> = list(live_spec, "parentRefs").map(parent_ref).collect();
    for (i, p) in parents.iter().enumerate() {
        if !live_parents.contains(p) {
            out.push(format!("{r}: spec.parentRefs[{i}] is new ({})", parent(p)));
        }
    }
    for (i, p) in live_parents.iter().enumerate() {
        if !parents.contains(p) {
            out.push(format!("{r}: spec.parentRefs[{i}] ({}) of the live object is not in the render", parent(p)));
        }
    }
    let hosts: Vec<&Value> = list(spec, "hostnames").collect();
    let live_hosts: Vec<&Value> = list(live_spec, "hostnames").collect();
    for h in &hosts {
        if !live_hosts.contains(h) {
            out.push(format!("{r}: spec.hostnames has the new hostname {}", h.as_str().unwrap_or_default()));
        }
    }
    if hosts.is_empty() && !live_hosts.is_empty() {
        out.push(format!("{r}: spec.hostnames of the live object is not in the render; with no hostnames, the route answers each hostname of the listener"));
    } else {
        for h in live_hosts.iter().filter(|h| !hosts.contains(h)) {
            out.push(format!("{r}: spec.hostnames of the live object has {}, which is not in the render", h.as_str().unwrap_or_default()));
        }
    }
    let (want, have) = (prune(spec), prune(live_spec));
    let keys: BTreeSet<&String> = want.as_object().into_iter().chain(have.as_object()).flat_map(|m| m.keys()).collect();
    for k in keys.into_iter().filter(|k| !ROUTE_FIELDS.contains(&k.as_str())) {
        match (want.get(k), have.get(k)) {
            (None, Some(_)) => out.push(format!("{r}: spec.{k} of the live object is not in the render")),
            (w, h) if w != h => out.push(format!("{r}: spec.{k} differs from the live object")),
            _ => {}
        }
    }
    // The live rules must stay, unchanged and in their order; each other
    // rendered rule is an added rule.
    let have: Vec<Value> = list(live_spec, "rules").map(route_rule).collect();
    let mut next = 0;
    let mut added = vec![];
    for (i, rule) in list(spec, "rules").map(route_rule).enumerate() {
        if have.get(next) == Some(&rule) {
            next += 1;
            continue;
        }
        let paths = rule_paths(&rule);
        let mut refs = vec![];
        backend_refs(&rule, &mut refs);
        if list(&rule, "backendRefs").next().is_none() {
            out.push(format!("{r}: spec.rules[{i}] ({paths}) is a new rule with no backend; a new rule needs a Service of the render"));
        }
        for b in &refs {
            let (kind, group, ns, name) = (text(b, &["kind"]).unwrap_or("Service"), text(b, &["group"]).unwrap_or(""),
                text(b, &["namespace"]).unwrap_or(r.namespace.as_str()), name_of(b));
            if kind != "Service" || !group.is_empty() || ns != r.namespace || !services.contains(&(ns.to_string(), name.to_string())) {
                out.push(format!("{r}: spec.rules[{i}] ({paths}) is a new rule with the backend {kind} {ns}/{name}, which is not a Service of the render"));
            }
        }
        let names: Vec<&str> = list(&rule, "backendRefs").map(name_of).collect();
        added.push(format!("{paths} (Service {})", names.join(", ")));
    }
    if let Some(rule) = have.get(next) {
        out.push(format!("{r}: spec.rules[{next}] ({}) of the live object is changed, dropped, or in an other order in the render", rule_paths(rule)));
    }
    added
}

/// The namespaces of the objects of a render.
fn namespaces(objs: &[Value]) -> BTreeSet<String> {
    objs.iter().map(|o| obj_ref(o).namespace).collect()
}

/// The objects of a kind of the installation in `namespace` that the
/// render does not have: each live object with the label `PART_OF` =
/// `INSTALLATION`, whatever its field manager.
async fn installed_not_rendered<C: Cluster>(c: &C, rendered: &BTreeSet<ObjRef>, api_version: &str, kind: &str, namespace: &str) -> anyhow::Result<Vec<ObjRef>> {
    let items = c.list_objects(api_version, kind, namespace, &format!("{PART_OF}={INSTALLATION}")).await?;
    Ok(items.iter().map(|i| {
        let mut r = obj_ref(i);
        r.api_version = api_version.into();
        r.kind = kind.into();
        r.namespace = namespace.into();
        r
    }).filter(|r| !rendered.contains(r)).collect())
}

/// The NetworkPolicies of the installation that the render no longer has
/// (`installed_not_rendered`) in each namespace of the render. A failed
/// list stops the release: without it, the guard does not know.
async fn dropped_policies<C: Cluster>(c: &C, objs: &[Value]) -> anyhow::Result<Vec<String>> {
    let rendered: BTreeSet<ObjRef> = objs.iter().map(obj_ref).collect();
    let mut out = vec![];
    for namespace in namespaces(objs) {
        let dropped = installed_not_rendered(c, &rendered, "networking.k8s.io/v1", "NetworkPolicy", &namespace).await
            .map_err(|e| anyhow!("list the NetworkPolicies in namespace {namespace}: {e:#}. Nothing was changed"))?;
        out.extend(dropped.into_iter().map(|r| format!("{r}: the render no longer has it; a release does not drop a NetworkPolicy")));
    }
    Ok(out)
}

/// `o` with the images of its containers resolved: the image of the live
/// container of the same name, else the image of the release item of the
/// Deployment and container (`release`), else the rendered image when it
/// is not a placeholder.
pub fn with_images(o: &Value, live: Option<&Value>, release: &HashMap<(String, String), String>) -> anyhow::Result<Value> {
    let mut o = o.clone();
    let r = obj_ref(&o);
    let live_images: HashMap<String, String> = live.and_then(pod_spec).map(|s| {
        list(s, "containers").chain(list(s, "initContainers"))
            .filter_map(|c| Some((c.get("name")?.as_str()?.to_string(), c.get("image")?.as_str()?.to_string())))
            .collect()
    }).unwrap_or_default();
    let Some(spec) = pod_spec_mut(&mut o) else { return Ok(o) };
    for key in ["containers", "initContainers"] {
        for c in spec.get_mut(key).and_then(Value::as_array_mut).into_iter().flatten() {
            let name = c.get("name").and_then(Value::as_str).unwrap_or_default().to_string();
            let image = match (live_images.get(&name), release.get(&(r.name.clone(), name.clone()))) {
                (Some(img), _) => img.clone(),
                (None, Some(img)) => img.clone(),
                (None, None) => match c.get("image").and_then(Value::as_str) {
                    Some(img) if !img.starts_with(IMAGE_PLACEHOLDER) && !img.is_empty() => img.to_string(),
                    _ => bail!("{r} is new or has the new container {name}, and the release has no image for it: put its target in the release (deploy/render.py gives each Go service a target)"),
                },
            };
            c["image"] = Value::String(image);
        }
    }
    Ok(o)
}

/// What the release does with one rendered object.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Action {
    Create,
    Change,
    Same,
}

/// One rendered object, its images resolved, and its action.
#[derive(Debug, Clone)]
pub struct Step {
    pub obj: ObjRef,
    pub body: Value,
    pub action: Action,
    /// The rules that the step adds to an HTTPRoute: the paths and the
    /// Services.
    pub added_rules: Vec<String>,
    /// `metadata.generation` of the live object, `None` for a new object.
    /// The apply changed the spec of the object (for a Deployment, its pod
    /// template) when the generation of the result is a different one.
    pub generation: Option<i64>,
}

impl Step {
    /// The lines in the release record: the object, and each rule that it
    /// adds to an HTTPRoute.
    pub fn lines(&self) -> Vec<String> {
        let first = match self.action {
            Action::Create => format!("created {}", self.obj),
            Action::Change => format!("changed {}", self.obj),
            Action::Same => format!("applied {}", self.obj),
        };
        std::iter::once(first).chain(self.added_rules.iter().map(|r| format!("{}: added the rule {r}", self.obj))).collect()
    }
}

/// The plan of a release with a render.
#[derive(Debug, Clone, Default)]
pub struct Plan {
    /// Each rendered object, in the order of the render.
    pub steps: Vec<Step>,
    /// The objects of the installation that the render no longer has.
    pub not_rendered: Vec<String>,
}

impl Plan {
    /// The release applies the render when one object is new or changed.
    pub fn changes(&self) -> bool {
        self.steps.iter().any(|s| s.action != Action::Same)
    }

    /// The Deployments that the render makes, by namespace and name.
    pub fn created_deployment(&self, namespace: &str, name: &str) -> bool {
        self.steps.iter().any(|s| s.action == Action::Create && s.obj.kind == "Deployment" && s.obj.namespace == namespace && s.obj.name == name)
    }
}

/// Compares the render with the live objects. It changes nothing. It fails
/// first when a rendered pod has an entry twice (`duplicates`): server-side
/// apply refuses it. It fails
/// when a rendered object needs a Secret that does not exist: the Secrets
/// stay outside of the repository, and a person creates them. It also
/// fails when a guard refuses a new or changed object (`check_pod`,
/// `check_route`, the NetworkPolicies).
/// `release` has the image of each release item by Deployment and
/// container.
pub async fn plan<C: Cluster>(c: &C, objs: &[Value], release: &HashMap<(String, String), String>) -> anyhow::Result<Plan> {
    let twice = duplicates(objs);
    if !twice.is_empty() {
        bail!("the render has an entry twice, and server-side apply refuses it: {}. Nothing was changed. \
            Remove the duplicate from deploy/render.py, then release again", twice.join("; "));
    }
    let mut missing = vec![];
    let mut checked: HashMap<(String, String), bool> = HashMap::new();
    for o in objs {
        let r = obj_ref(o);
        for s in secrets(o) {
            let key = (r.namespace.clone(), s.clone());
            let exists = match checked.get(&key) {
                Some(e) => *e,
                None => {
                    let e = c.secret_exists(&r.namespace, &s).await
                        .map_err(|e| anyhow!("check the Secret {s} in namespace {} ({r}): {e:#}. Nothing was changed", r.namespace))?;
                    checked.insert(key, e);
                    e
                }
            };
            if !exists {
                missing.push(format!("{s} (for {r}) in namespace {}", r.namespace));
            }
        }
    }
    if !missing.is_empty() {
        let (what, fix) = if missing.len() == 1 { ("the Secret", "Create the Secret") } else { ("the Secrets", "Create the Secrets") };
        bail!("the render needs {what} {}, which does not exist. Nothing was changed. {fix} (deploy/README.md tells the keys of each Secret), then release again",
            missing.join(", "));
    }
    let services: BTreeSet<(String, String)> = objs.iter().map(obj_ref).filter(|r| r.kind == "Service").map(|r| (r.namespace, r.name)).collect();
    let mut refused = vec![];
    let mut steps = vec![];
    for o in objs {
        let r = obj_ref(o);
        let live = c.get_object(&r).await.map_err(|e| anyhow!("read {r}: {e:#}"))?;
        let body = with_images(o, live.as_ref(), release)?;
        let action = match &live {
            None => Action::Create,
            Some(l) if subset(&comparable(&r.kind, &body), &comparable(&r.kind, l)) => Action::Same,
            Some(_) => Action::Change,
        };
        // A render that only drops fields is a subset of the live object.
        // The managed fields show the dropped fields (`managed_change`):
        // the object counts as changed, and the apply removes them.
        let why = match (&live, action) {
            (Some(l), Action::Same) => managed_change(&body, l),
            _ => None,
        };
        if let Some(why) = &why {
            tracing::info!(object = %r, namespace = %r.namespace, why = %why, "the object counts as changed");
        }
        let applied = if why.is_some() { Action::Change } else { action };
        // An object that stays the same gets nothing new from the apply.
        // A NetworkPolicy or an HTTPRoute that drops a field is the
        // exception: the rendered fields are a subset of the live object,
        // but a forced apply removes the dropped field (an atomic list such
        // as `ports` or `from`, or the hostnames). The guards thus compare
        // the live spec with the rendered spec. The guard of a NetworkPolicy
        // uses the comparison of the rendered fields (`action`): when they
        // are all live and the spec is the live spec, the apply of its
        // managed fields does not change the network isolation. The guard
        // of a Deployment checks each Deployment that the release applies
        // (`applied`): a dropped field can be a field of a guard.
        let mut added_rules = vec![];
        match (r.kind.as_str(), applied, &live) {
            ("NetworkPolicy", _, Some(l)) => {
                let (want, have) = (policy_spec(&body), policy_spec(l));
                let dropped = (action == Action::Change || want != have).then(|| dropped_policy_field(&body, l)).flatten();
                let why = match dropped {
                    Some(p) => Some(format!("{p} of the live object is not in the render")),
                    None if action == Action::Change => Some(format!("{} differs from the live object",
                        difference(&comparable(&r.kind, &body), &comparable(&r.kind, l), "").unwrap_or_else(|| "spec".into()))),
                    None if want != have => Some(format!("{} of the live object is not in the render",
                        difference(&have, &want, "spec").unwrap_or_else(|| "spec".into()))),
                    None => None,
                };
                if let Some(why) = why {
                    refused.push(format!("{r}: {why}; a release does not change a NetworkPolicy"));
                }
            }
            ("HTTPRoute", _, _) => added_rules = check_route(&r, &body, live.as_ref(), &services, &mut refused),
            (_, Action::Same, _) => {}
            ("Deployment", _, _) => check_pod(&r, &body, live.as_ref(), &mut refused),
            _ => {}
        }
        let generation = live.as_ref().and_then(|l| l.pointer("/metadata/generation")).and_then(Value::as_i64);
        steps.push(Step { obj: r, body, action: applied, added_rules, generation });
    }
    refused.extend(dropped_policies(c, objs).await?);
    if !refused.is_empty() {
        bail!("the render asks for more than the installation gives: {}. Nothing was changed. A release does not change privileges, the network isolation, \
            or the public routes; {BY_HAND}", refused.join("; "));
    }
    let not_rendered = not_rendered(c, objs).await;
    Ok(Plan { steps, not_rendered })
}

/// The objects of the installation that the render no longer has: each
/// live object of a kind of `KINDS` in a namespace of the render, with the
/// label `PART_OF` = `INSTALLATION`, whatever its field manager. An object
/// that a person applied with kubectl is part of the installation too
/// (for example the objects of `render.py --base`). A failed list is only
/// a warning: the list is a report.
async fn not_rendered<C: Cluster>(c: &C, objs: &[Value]) -> Vec<String> {
    let rendered: BTreeSet<ObjRef> = objs.iter().map(obj_ref).collect();
    let mut out = vec![];
    for namespace in namespaces(objs) {
        for (api_version, kind, _) in KINDS {
            match installed_not_rendered(c, &rendered, api_version, kind, &namespace).await {
                Ok(rs) => out.extend(rs.iter().map(ToString::to_string)),
                Err(e) => tracing::warn!(kind, namespace, error = %format!("{e:#}"), "list the objects of the installation"),
            }
        }
    }
    out.sort();
    out
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    fn dep(name: &str, image: &str, env: Value) -> Value {
        json!({"apiVersion": "apps/v1", "kind": "Deployment", "metadata": {"name": name, "namespace": "magi", "labels": {PART_OF: "magi"}},
            "spec": {"template": {"spec": {
                "imagePullSecrets": [{"name": "magi-registry"}],
                "containers": [{"name": name, "image": image, "env": env}],
                "volumes": [{"name": "k", "secret": {"secretName": format!("{name}-key")}}, {"name": "o", "secret": {"secretName": "opt", "optional": true}}]}}}})
    }

    #[test]
    fn the_secrets_of_a_deployment() {
        let d = dep("credentials", "x", json!([{"name": "P", "valueFrom": {"secretKeyRef": {"name": "magi-db-app", "key": "password"}}}]));
        assert_eq!(secrets(&d).into_iter().collect::<Vec<_>>(), ["credentials-key", "magi-db-app", "magi-registry"]);
        assert!(secrets(&json!({"apiVersion": "v1", "kind": "Service"})).is_empty());
    }

    /// A live object has defaults and status; they do not count. A new env
    /// does.
    #[test]
    fn a_live_object_with_defaults_is_the_same() {
        let want = dep("magi", "magi:1", json!([{"name": "A", "value": "1"}]));
        let mut have = want.clone();
        have["status"] = json!({"replicas": 1});
        have["spec"]["template"]["spec"]["containers"][0]["imagePullPolicy"] = json!("IfNotPresent");
        have["metadata"]["annotations"] = json!({"deployment.kubernetes.io/revision": "4"});
        assert!(subset(&want, &have));
        let more = dep("magi", "magi:1", json!([{"name": "A", "value": "1"}, {"name": "MAGI_CREDENTIALS_URL", "value": "http://credentials.magi.svc:8080"}]));
        assert!(!subset(&more, &have));
    }

    /// The API server leaves out an empty field: the apprentice has
    /// `"ports": []`, and an env such as MAGI_RUNNER can be "". A value that
    /// became empty while the live object has a value is a change.
    #[test]
    fn an_empty_field_agrees_with_a_missing_field() {
        let want = json!({"spec": {"ports": [], "env": [{"name": "MAGI_RUNNER", "value": ""}], "x": null, "o": {}}});
        let have = json!({"spec": {"env": [{"name": "MAGI_RUNNER"}]}});
        assert!(subset(&want, &have));
        let set = json!({"spec": {"env": [{"name": "MAGI_RUNNER", "value": "pi"}]}});
        assert!(!subset(&json!({"spec": {"env": [{"name": "MAGI_RUNNER", "value": ""}]}}), &set));
        assert!(!subset(&json!({"spec": {"automount": false}}), &json!({"spec": {}})));
    }

    /// The defaults of the API server do not count in a NetworkPolicy; a
    /// field that the render drops does, also when the rest is a subset of
    /// the live object.
    #[test]
    fn a_network_policy_without_a_field_is_not_the_live_policy() {
        let live = json!({"spec": {"podSelector": {}, "policyTypes": ["Egress", "Ingress"],
            "ingress": [{"from": [{"podSelector": {"matchLabels": {"a": "magi"}}}], "ports": [{"port": 8080, "protocol": "TCP"}]}]}});
        let want = json!({"spec": {"podSelector": {}, "policyTypes": ["Ingress", "Egress"],
            "ingress": [{"from": [{"podSelector": {"matchLabels": {"a": "magi"}}}], "ports": [{"port": 8080}]}]}});
        assert_eq!(policy_spec(&want), policy_spec(&live));
        let mut no_ports = want.clone();
        no_ports["spec"]["ingress"][0].as_object_mut().unwrap().remove("ports");
        assert!(subset(&policy_spec(&no_ports), &policy_spec(&live)));
        // The order of policyTypes is not a change of the live object.
        assert!(subset(&comparable("NetworkPolicy", &want), &comparable("NetworkPolicy", &live)));
        assert!(!subset(&want, &live));
        assert!(!subset(&comparable("Deployment", &want), &comparable("Deployment", &live)));
        assert_eq!(difference(&policy_spec(&live), &policy_spec(&no_ports), "spec").as_deref(), Some("spec.ingress[0].ports"));
        let mut no_types = want.clone();
        no_types["spec"].as_object_mut().unwrap().remove("policyTypes");
        assert_eq!(difference(&policy_spec(&live), &policy_spec(&no_types), "spec").as_deref(), Some("spec.policyTypes"));
        // Kubernetes gives Ingress, and Egress with egress rules.
        let only = json!({"spec": {"ingress": [{}], "egress": [{"ports": [{"port": 53, "protocol": "UDP"}]}]}});
        assert_eq!(policy_spec(&only)["policyTypes"], json!(["Egress", "Ingress"]));
        assert_eq!(policy_spec(&only)["ingress"], json!([{}]));
        assert_eq!(policy_spec(&json!({"spec": {"ingress": []}}))["policyTypes"], json!(["Ingress"]));
    }

    /// A field that the render leaves out is a dropped field; a value that
    /// differs is not. A render without policyTypes drops the types of the
    /// live object only when the default of Kubernetes is not the same.
    #[test]
    fn the_dropped_field_of_a_network_policy_is_named() {
        let live = json!({"spec": {"policyTypes": ["Ingress", "Egress"],
            "ingress": [{"from": [{"podSelector": {"matchLabels": {"a": "magi"}}}], "ports": [{"port": 8080, "protocol": "TCP"}]}]}});
        let same = json!({"spec": {"policyTypes": ["Egress", "Ingress"],
            "ingress": [{"from": [{"podSelector": {"matchLabels": {"a": "magi"}}}], "ports": [{"port": 8080}]}]}});
        assert_eq!(dropped_policy_field(&same, &live), None);
        let mut other = same.clone();
        other["spec"]["ingress"][0]["from"][0]["podSelector"]["matchLabels"]["a"] = json!("web");
        assert_eq!(dropped_policy_field(&other, &live), None);
        let mut no_ports = same.clone();
        no_ports["spec"]["ingress"][0].as_object_mut().unwrap().remove("ports");
        assert_eq!(dropped_policy_field(&no_ports, &live).as_deref(), Some("spec.ingress[0].ports"));
        let mut no_types = same.clone();
        no_types["spec"].as_object_mut().unwrap().remove("policyTypes");
        assert_eq!(dropped_policy_field(&no_types, &live).as_deref(), Some("spec.policyTypes"));
        let mut only_ingress = live.clone();
        only_ingress["spec"]["policyTypes"] = json!(["Ingress"]);
        assert_eq!(dropped_policy_field(&no_types, &only_ingress), None);
    }

    /// An existing Deployment keeps its live image; a new one gets the image
    /// of its release item; a placeholder with no item is an error.
    #[test]
    fn images_come_from_the_live_object_or_the_release() {
        let rendered = dep("magi", "magi-release-image/magi", json!([]));
        let live = dep("magi", "registry.example.local/magi/magi:7", json!([]));
        let none = HashMap::new();
        let got = with_images(&rendered, Some(&live), &none).unwrap();
        assert_eq!(got["spec"]["template"]["spec"]["containers"][0]["image"], "registry.example.local/magi/magi:7");
        let items = HashMap::from([(("credentials".to_string(), "credentials".to_string()), "registry.example.local/magi/credentials:1".to_string())]);
        let got = with_images(&dep("credentials", "magi-release-image/credentials", json!([])), None, &items).unwrap();
        assert_eq!(got["spec"]["template"]["spec"]["containers"][0]["image"], "registry.example.local/magi/credentials:1");
        let e = with_images(&dep("search", "magi-release-image/search", json!([])), None, &none).unwrap_err().to_string();
        assert!(e.contains("Deployment/search is new") && e.contains("no image"), "{e}");
    }

    #[test]
    fn a_render_has_only_known_kinds() {
        let ok = json!({"kind": "List", "items": [dep("magi", "x", json!([]))]}).to_string();
        assert_eq!(parse(&ok).unwrap().len(), 1);
        let role = json!({"items": [{"apiVersion": "rbac.authorization.k8s.io/v1", "kind": "Role", "metadata": {"name": "r", "namespace": "magi"}}]}).to_string();
        let e = parse(&role).unwrap_err().to_string();
        assert!(e.contains("Role/r") && e.contains("a release applies only"), "{e}");
        let secret = json!([{"apiVersion": "v1", "kind": "Secret", "metadata": {"name": "s", "namespace": "magi"}}]).to_string();
        assert!(parse(&secret).is_err());
        let twice = json!([dep("magi", "x", json!([])), dep("magi", "x", json!([]))]).to_string();
        assert!(parse(&twice).unwrap_err().to_string().contains("twice"));
        assert!(parse("[{").is_err());
    }

    /// The release does not apply a Namespace: its pod security labels are
    /// the business of a person (`render.py --base`).
    #[test]
    fn a_render_has_no_namespace() {
        let ns = json!([{"apiVersion": "v1", "kind": "Namespace", "metadata": {"name": "magi", "namespace": "magi"}}]).to_string();
        let e = parse(&ns).unwrap_err().to_string();
        assert!(e.contains("Namespace/magi") && e.contains("a release applies only"), "{e}");
    }

    #[test]
    fn the_first_difference_is_named() {
        let have = json!({"spec": {"ingress": [{"ports": [80]}, {"ports": [443]}], "x": 1}});
        assert_eq!(difference(&json!({"spec": {"ingress": [{"ports": [80]}, {"ports": [8443]}]}}), &have, "").as_deref(), Some("spec.ingress[1].ports[0]"));
        assert_eq!(difference(&json!({"spec": {"egress": [{}]}}), &have, "").as_deref(), Some("spec.egress"));
        assert_eq!(difference(&json!({"spec": {"ingress": [{}]}}), &have, "").as_deref(), Some("spec.ingress"));
        assert_eq!(difference(&json!({"spec": {"x": 1}}), &have, ""), None);
    }

    /// The API server adds the defaults of the Gateway API to a rule. A
    /// rule with no matches matches each path: it is not the rule of one
    /// path.
    #[test]
    fn a_route_rule_compares_with_its_defaults() {
        let rendered = json!({"matches": [{"path": {"value": "/login/"}}], "backendRefs": [{"name": "identity", "port": 8080}], "filters": []});
        let live = json!({"matches": [{"path": {"type": "PathPrefix", "value": "/login/"}}],
            "backendRefs": [{"group": "", "kind": "Service", "name": "identity", "port": 8080, "weight": 1}]});
        assert_eq!(route_rule(&rendered), route_rule(&live));
        let all = json!({"backendRefs": [{"name": "identity", "port": 8080}]});
        assert_ne!(route_rule(&all), route_rule(&live));
        assert_eq!(rule_paths(&route_rule(&all)), "/");
        assert_eq!(parent_ref(&json!({"name": "gw"})), parent_ref(&json!({"name": "gw", "group": "gateway.networking.k8s.io", "kind": "Gateway"})));
    }

    /// The hostnames and the parents of a route must be the live ones in
    /// both directions; each other field of the live spec must be in the
    /// render. The defaults of the Gateway API and the order do not count.
    #[test]
    fn a_route_keeps_its_hostnames_parents_and_fields() {
        let route = |parents: Value, hosts: Value| json!({"apiVersion": "gateway.networking.k8s.io/v1", "kind": "HTTPRoute",
            "metadata": {"name": "magi", "namespace": "magi"},
            "spec": {"parentRefs": parents, "hostnames": hosts, "rules": [{"backendRefs": [{"name": "magi", "port": 8080}]}]}});
        let (http, https) = (json!({"name": "gw", "namespace": "gw", "sectionName": "http"}), json!({"name": "gw", "namespace": "gw", "sectionName": "https"}));
        let live = route(json!([http, https]), json!(["magi.example.local", "www.example.local"]));
        let r = obj_ref(&live);
        let services = BTreeSet::from([("magi".to_string(), "magi".to_string())]);
        let check = |body: &Value, live: &Value| {
            let mut out = vec![];
            check_route(&r, body, Some(live), &services, &mut out);
            out
        };
        let mut defaults = route(json!([https, http]), json!(["www.example.local", "magi.example.local"]));
        defaults["spec"]["parentRefs"][0]["kind"] = json!("Gateway");
        assert_eq!(check(&defaults, &live), Vec::<String>::new());
        assert_eq!(check(&route(json!([http]), json!(["magi.example.local"])), &live), [
            "HTTPRoute/magi: spec.parentRefs[1] (gw gw section https) of the live object is not in the render",
            "HTTPRoute/magi: spec.hostnames of the live object has www.example.local, which is not in the render",
        ]);
        let mut none = live.clone();
        none["spec"].as_object_mut().unwrap().remove("hostnames");
        assert_eq!(check(&none, &live),
            ["HTTPRoute/magi: spec.hostnames of the live object is not in the render; with no hostnames, the route answers each hostname of the listener"]);
        let mut more = live.clone();
        more["spec"]["useDefaultGateways"] = json!("All");
        assert_eq!(check(&live, &more), ["HTTPRoute/magi: spec.useDefaultGateways of the live object is not in the render"]);
        assert_eq!(check(&more, &live), ["HTTPRoute/magi: spec.useDefaultGateways differs from the live object"]);
    }

    /// NET_BIND_SERVICE is the one capability that a container can add. A
    /// Deployment keeps the service account and the token of its live
    /// object (the release controller has both).
    #[test]
    fn a_pod_keeps_what_the_live_object_has() {
        let mut d = dep("release", "x", json!([]));
        d["spec"]["template"]["spec"]["serviceAccountName"] = json!("release");
        d["spec"]["template"]["spec"]["automountServiceAccountToken"] = json!(true);
        d["spec"]["template"]["spec"]["containers"][0]["securityContext"] =
            json!({"allowPrivilegeEscalation": false, "capabilities": {"add": ["NET_BIND_SERVICE"], "drop": ["ALL"]}});
        let r = obj_ref(&d);
        let mut out = vec![];
        check_pod(&r, &d, Some(&d), &mut out);
        assert!(out.is_empty(), "{out:?}");
        check_pod(&r, &d, None, &mut out);
        assert_eq!(out, [
            "Deployment/release: spec.template.spec.serviceAccountName is \"release\"; a new Deployment has only \"default\"",
            "Deployment/release: spec.template.spec.automountServiceAccountToken is true or not set (Kubernetes mounts the token); a new Deployment does not mount it",
        ]);
    }

    /// Each keyed list that server-side apply refuses with a key twice, in
    /// a container and an initContainer, names the object, the container,
    /// and the key. A port without a name and the same name in two
    /// containers are not duplicates.
    #[test]
    fn an_entry_twice_is_named() {
        let mut d = dep("magi", "x", json!([{"name": "MAGI_MODELS_URL", "value": "a"}, {"name": "MAGI_LISTEN", "value": ":8080"}]));
        assert_eq!(duplicates(std::slice::from_ref(&d)), Vec::<String>::new());
        let spec = &mut d["spec"]["template"]["spec"];
        spec["containers"][0]["env"].as_array_mut().unwrap().push(json!({"name": "MAGI_MODELS_URL", "value": "a"}));
        spec["containers"][0]["volumeMounts"] = json!([{"name": "k", "mountPath": "/etc/magi/k"}, {"name": "o", "mountPath": "/etc/magi/k"}]);
        spec["containers"][0]["ports"] = json!([{"containerPort": 1}, {"containerPort": 2}, {"name": "http", "containerPort": 8080},
            {"name": "http", "containerPort": 8081}, {"name": "http", "containerPort": 8082}]);
        spec["containers"].as_array_mut().unwrap().push(json!({"name": "probe", "env": [{"name": "MAGI_LISTEN", "value": ":8081"}]}));
        spec["initContainers"] = json!([{"name": "init", "env": [{"name": "A"}, {"name": "A"}]}]);
        spec["volumes"].as_array_mut().unwrap().push(json!({"name": "k", "emptyDir": {}}));
        assert_eq!(duplicates(&[d, json!({"apiVersion": "v1", "kind": "Service", "metadata": {"name": "magi"}})]), [
            "Deployment/magi: volume k comes twice",
            "Deployment/magi container init: env A comes twice",
            "Deployment/magi container magi: env MAGI_MODELS_URL comes twice",
            "Deployment/magi container magi: volumeMount /etc/magi/k comes twice",
            "Deployment/magi container magi: port http comes 3 times",
        ]);
    }

    /// The walk of a fieldsV1 set finds the first field that the render
    /// dropped: a map field, a list item by its key (env by name,
    /// volumeMounts by mountPath, ports by containerPort and the default
    /// protocol), a field of a list item, and a set item by value.
    #[test]
    fn the_dropped_field_of_the_release_is_named() {
        let body = json!({"metadata": {"labels": {"app": "magi"}}, "spec": {"template": {"spec": {
            "containers": [{"name": "magi", "env": [{"name": "MAGI_LISTEN"}],
                "volumeMounts": [{"name": "k", "mountPath": "/etc/magi/k"}], "ports": [{"name": "http", "containerPort": 8080}]}],
            "finalizers": ["a"]}}}});
        let c = |fields: Value| json!({"f:spec": {"f:template": {"f:spec": {"f:containers": {"k:{\"name\":\"magi\"}": fields}}}}});
        let same = c(json!({".": {}, "f:name": {},
            "f:env": {".": {}, "k:{\"name\":\"MAGI_LISTEN\"}": {".": {}, "f:name": {}}},
            "f:volumeMounts": {"k:{\"mountPath\":\"/etc/magi/k\"}": {"f:name": {}, "f:mountPath": {}}},
            "f:ports": {"k:{\"containerPort\":8080,\"protocol\":\"TCP\"}": {"f:containerPort": {}}}}));
        assert_eq!(dropped_field(&same, &body, ""), None);
        assert_eq!(dropped_field(&json!({"f:metadata": {"f:labels": {".": {}, "f:app": {}}}, "f:spec": {"f:template": {"f:spec": {"f:finalizers": {"v:\"a\"": {}}}}}}), &body, ""), None);
        let env = c(json!({"f:env": {"k:{\"name\":\"MAGI_AUTH_KEYS\"}": {".": {}, "f:name": {}, "f:value": {}}}}));
        assert_eq!(dropped_field(&env, &body, "").as_deref(), Some("spec.template.spec.containers[name=magi].env[name=MAGI_AUTH_KEYS]"));
        let mount = c(json!({"f:volumeMounts": {"k:{\"mountPath\":\"/etc/magi/auth\"}": {".": {}}}}));
        assert_eq!(dropped_field(&mount, &body, "").as_deref(), Some("spec.template.spec.containers[name=magi].volumeMounts[mountPath=/etc/magi/auth]"));
        let udp = c(json!({"f:ports": {"k:{\"containerPort\":8080,\"protocol\":\"UDP\"}": {".": {}}}}));
        assert_eq!(dropped_field(&udp, &body, "").as_deref(), Some("spec.template.spec.containers[name=magi].ports[containerPort=8080,protocol=UDP]"));
        let value = c(json!({"f:env": {"k:{\"name\":\"MAGI_LISTEN\"}": {"f:value": {}}}}));
        assert_eq!(dropped_field(&value, &body, "").as_deref(), Some("spec.template.spec.containers[name=magi].env[name=MAGI_LISTEN].value"));
        let set = json!({"f:spec": {"f:template": {"f:spec": {"f:finalizers": {"v:\"b\"": {}}}}}});
        assert_eq!(dropped_field(&set, &body, "").as_deref(), Some("spec.template.spec.finalizers[\"b\"]"));
        let annotations = json!({"f:metadata": {"f:annotations": {"f:x": {}}}});
        assert_eq!(dropped_field(&annotations, &body, "").as_deref(), Some("metadata.annotations"));
        let mut null = body.clone();
        null["metadata"]["labels"]["app"] = Value::Null;
        assert_eq!(dropped_field(&json!({"f:metadata": {"f:labels": {"f:app": {}}}}), &null, "").as_deref(), Some("metadata.labels.app"));
    }

    /// An Update entry of a client-side apply on the main resource is a
    /// reason to apply. The Apply entry of magi-release is a reason when it
    /// has a dropped field. The entries of other managers, a client-side
    /// entry of a subresource, and the Update entry of magi-release are not.
    #[test]
    fn the_managed_fields_tell_why_an_object_is_applied() {
        let body = json!({"metadata": {"name": "magi"}, "spec": {"replicas": 1}});
        let live = |entries: Value| json!({"metadata": {"name": "magi", "managedFields": entries}, "spec": {"replicas": 1, "paused": true}});
        let ours = json!({"manager": FIELD_MANAGER, "operation": "Apply", "fieldsV1": {"f:spec": {"f:replicas": {}}}});
        let others = json!([
            {"manager": "k3s", "operation": "Update", "fieldsV1": {"f:spec": {"f:paused": {}}}},
            {"manager": FIELD_MANAGER, "operation": "Update", "fieldsV1": {"f:metadata": {"f:annotations": {"f:magi.release/id": {}}}}},
            {"manager": "kubectl-client-side-apply", "operation": "Update", "subresource": "status", "fieldsV1": {"f:status": {}}},
            {"manager": "kubectl-client-side-apply", "operation": "Apply", "fieldsV1": {"f:spec": {}}},
        ]);
        let mut entries = others.as_array().unwrap().clone();
        entries.push(ours.clone());
        assert_eq!(managed_change(&body, &live(json!(entries))), None);
        assert_eq!(managed_change(&body, &live(json!([]))), None);
        assert_eq!(managed_change(&body, &json!({"metadata": {}})), None);
        let mut dropped = entries.clone();
        dropped.push(json!({"manager": FIELD_MANAGER, "operation": "Apply", "fieldsV1": {"f:spec": {"f:paused": {}}}}));
        dropped.retain(|e| *e != ours);
        assert_eq!(managed_change(&body, &live(json!(dropped))).as_deref(), Some("spec.paused is a field of magi-release, and the render no longer has it"));
        for m in CLIENT_SIDE_APPLY {
            let mut cs = entries.clone();
            cs.push(json!({"manager": m, "operation": "Update", "fieldsV1": {"f:spec": {"f:replicas": {}}}}));
            assert_eq!(managed_change(&body, &live(json!(cs))), Some(format!("it has the fields of a client-side kubectl apply ({m})")));
        }
    }

    #[test]
    fn the_targets_of_the_render() {
        let cm = json!({"apiVersion": "v1", "kind": "ConfigMap", "metadata": {"name": "release-targets", "namespace": "magi"},
            "data": {"targets.json": json!({"targets": [{"name": "credentials", "namespace": "magi", "deployment": "credentials", "container": "credentials"}]}).to_string()}});
        let ts = targets(&[cm]).unwrap().unwrap();
        assert_eq!(ts[0].name, "credentials");
        assert!(targets(&[dep("magi", "x", json!([]))]).is_none());
    }
}
