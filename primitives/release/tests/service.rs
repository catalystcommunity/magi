//! State machine and transport tests with a fake cluster.

mod common;

use std::collections::{BTreeMap, HashMap};
use std::sync::{Arc, Mutex};
use std::time::Duration;

use common::*;
use magi_release::api;
use magi_release::config::TargetConfig;
use magi_release::controller::{Cluster, Guard};
use magi_release::render::{ObjRef, obj_ref};
use serde_json::{Value, json};

/// Images named "*:bad-preflight" fail the preflight, "*:bad-rollout" fail
/// the rollout, and "*:unhealthy" fail the health check. With `break_restore`, restoring any image fails.
#[derive(Clone, Default)]
struct Fake {
    images: Arc<Mutex<HashMap<String, String>>>,
    log: Arc<Mutex<Vec<String>>>,
    break_restore: bool,
    /// The image of the pod of the controller process (`own_image`).
    own: Option<String>,
    /// The time of each rollout.
    rollout: Duration,
    /// The objects of the cluster by "Kind/namespace/name". A Deployment
    /// that the release applies gets the image of its first container in
    /// `images`.
    objects: Arc<Mutex<BTreeMap<String, Value>>>,
    /// The Secrets that exist, by "namespace/name".
    secrets: Arc<Mutex<Vec<String>>>,
    /// The API server refuses each read of a Secret.
    secrets_down: bool,
    /// The API server refuses each list of objects.
    lists_down: bool,
}

fn key(r: &ObjRef) -> String {
    format!("{}/{}/{}", r.kind, r.namespace, r.name)
}

impl Fake {
    fn with(images: &[(&str, &str)]) -> Self {
        let f = Fake::default();
        for (d, i) in images {
            f.images.lock().unwrap().insert(d.to_string(), i.to_string());
        }
        f
    }
    fn image(&self, d: &str) -> String {
        self.images.lock().unwrap()[d].clone()
    }
    fn put(&self, o: Value) {
        self.objects.lock().unwrap().insert(key(&obj_ref(&o)), o);
    }
    fn object(&self, k: &str) -> Value {
        self.objects.lock().unwrap()[k].clone()
    }
}

/// The fieldsV1 set of an applied object, as the API server makes it: a
/// map by its keys, a list of items with a name by name, each other value
/// as a leaf.
fn fields_of(v: &Value) -> Value {
    match v {
        Value::Object(m) if !m.is_empty() => Value::Object(m.iter().map(|(k, v)| (format!("f:{k}"), fields_of(v))).collect()),
        Value::Array(a) if !a.is_empty() && a.iter().all(|i| i.get("name").is_some()) => {
            let mut s = serde_json::Map::from_iter([(".".to_string(), json!({}))]);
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

/// The image of the first container of a Deployment.
fn first_image(o: &Value) -> Option<String> {
    o.pointer("/spec/template/spec/containers/0/image").and_then(Value::as_str).map(String::from)
}

impl Cluster for Fake {
    async fn current_image(&self, t: &TargetConfig) -> anyhow::Result<String> {
        self.images.lock().unwrap().get(&t.deployment).cloned().ok_or_else(|| anyhow::anyhow!("no deployment"))
    }
    async fn set_image(&self, t: &TargetConfig, image: &str, _release: &str, previous: &str) -> anyhow::Result<()> {
        if self.break_restore && image == previous {
            anyhow::bail!("api unavailable");
        }
        self.log.lock().unwrap().push(format!("{}={image}", t.deployment));
        self.images.lock().unwrap().insert(t.deployment.clone(), image.into());
        if let Some(o) = self.objects.lock().unwrap().get_mut(&format!("Deployment/{}/{}", t.namespace, t.deployment)) {
            o["spec"]["template"]["spec"]["containers"][0]["image"] = json!(image);
        }
        Ok(())
    }
    async fn wait_rollout(&self, t: &TargetConfig, _: Duration) -> anyhow::Result<()> {
        tokio::time::sleep(self.rollout).await;
        if self.image(&t.deployment).ends_with(":bad-rollout") { anyhow::bail!("ImagePullBackOff") }
        Ok(())
    }
    async fn preflight(&self, t: &TargetConfig, image: &str, _release: &str) -> anyhow::Result<()> {
        self.log.lock().unwrap().push(format!("preflight {}={image}", t.deployment));
        if image.ends_with(":bad-preflight") { anyhow::bail!("exit code 1: workflow: missing field") }
        Ok(())
    }
    async fn verify(&self, t: &TargetConfig, _: Duration) -> anyhow::Result<()> {
        if self.image(&t.deployment).ends_with(":unhealthy") { anyhow::bail!("GET /healthz: status 500") }
        Ok(())
    }
    async fn own_image(&self, _: &TargetConfig) -> anyhow::Result<String> {
        self.own.clone().ok_or_else(|| anyhow::anyhow!("no pod"))
    }
    async fn start_guard(&self, t: &TargetConfig, image: &str, previous: &str, _release: &str, _: Guard) -> anyhow::Result<()> {
        self.log.lock().unwrap().push(format!("guard {}={image} back to {previous}", t.deployment));
        Ok(())
    }
    async fn end_guard(&self, t: &TargetConfig) -> anyhow::Result<()> {
        self.log.lock().unwrap().push(format!("end guard {}", t.deployment));
        Ok(())
    }
    async fn get_object(&self, r: &ObjRef) -> anyhow::Result<Option<Value>> {
        Ok(self.objects.lock().unwrap().get(&key(r)).cloned())
    }
    /// The take-over and the apply of the release: the applied object
    /// replaces the live object, and its fields are the Apply entry of
    /// magi-release. The entries of the other managers stay.
    async fn apply_object(&self, obj: &Value) -> anyhow::Result<Value> {
        let r = obj_ref(obj);
        let mut o = obj.clone();
        let live = self.objects.lock().unwrap().get(&key(&r)).cloned();
        let ours = |e: &Value| e["manager"] == "magi-release" && e["operation"] == "Apply";
        let client_side = |e: &Value| e["operation"] == "Update" && (e["manager"] == "kubectl-client-side-apply" || e["manager"] == "kubectl");
        let mut entries = vec![json!({"manager": "magi-release", "operation": "Apply", "fieldsV1": fields_of(obj)})];
        entries.extend(live.iter().flat_map(|l| l["metadata"]["managedFields"].as_array().cloned().unwrap_or_default())
            .filter(|e| !ours(e) && !client_side(e)));
        o["metadata"]["managedFields"] = json!(entries);
        let image = first_image(&o);
        self.log.lock().unwrap().push(format!("apply {r}{}", image.as_ref().map(|i| format!(" image={i}")).unwrap_or_default()));
        if let (true, Some(i)) = (r.kind == "Deployment", image) {
            self.images.lock().unwrap().insert(r.name.clone(), i);
        }
        self.put(o.clone());
        Ok(o)
    }
    async fn secret_exists(&self, namespace: &str, name: &str) -> anyhow::Result<bool> {
        if self.secrets_down {
            anyhow::bail!("the server is currently unable to handle the request");
        }
        Ok(self.secrets.lock().unwrap().contains(&format!("{namespace}/{name}")))
    }
    async fn list_objects(&self, _api_version: &str, kind: &str, namespace: &str, selector: &str) -> anyhow::Result<Vec<Value>> {
        if self.lists_down {
            anyhow::bail!("the server is currently unable to handle the request");
        }
        let (k, v) = selector.split_once('=').unwrap();
        Ok(self.objects.lock().unwrap().values().filter(|o| {
            let r = obj_ref(o);
            r.kind == kind && r.namespace == namespace && o["metadata"]["labels"][k] == v
        }).cloned().collect())
    }
}

fn targets() -> Vec<TargetConfig> {
    vec![target("web", "magi", "web", "web", Some("/healthz"), Some(8080)), target("api", "magi", "api", "api", None, None)]
}

const LONG: Duration = Duration::from_secs(10);

#[tokio::test]
async fn success_then_manual_rollback() {
    let f = Fake::with(&[("web", "web:1"), ("api", "api:1")]);
    let s = start(f.clone(), targets(), 5, 0).await;
    let op = token("operator");
    let r = s.create(&op, &[("web", "web:2"), ("api", "api:2")]).await.unwrap();
    assert!(r.id.starts_with("rel_") && r.status == "pending" && r.owner == "service:magi");
    let r = s.wait(&op, &r.id, LONG).await;
    assert_eq!(r.status, "succeeded");
    assert_eq!(r.items[0].previous_image, "web:1");
    assert_eq!((f.image("web"), f.image("api")), ("web:2".into(), "api:2".into()));

    let b = s.call(&op, "rollback", api::encode_rollback_request(&api::RollbackRequest { id: r.id.clone() }).unwrap()).await.unwrap();
    let rb = api::decode_release(&b).unwrap();
    assert_eq!(rb.items[0].image, "web:1");
    assert_eq!(s.wait(&op, &rb.id, LONG).await.status, "succeeded");
    assert_eq!(f.image("web"), "web:1");
    assert_eq!(s.wait(&op, &r.id, LONG).await.status, "rolled-back");
    // A rolled-back release cannot be rolled back again.
    let e = s.call(&op, "rollback", api::encode_rollback_request(&api::RollbackRequest { id: r.id.clone() }).unwrap()).await.unwrap_err();
    assert_eq!(e.0, 409);
}

#[tokio::test]
async fn failed_rollout_restores_all_items() {
    let f = Fake::with(&[("web", "web:1"), ("api", "api:1")]);
    let s = start(f.clone(), targets(), 5, 0).await;
    let op = token("operator");
    let r = s.create(&op, &[("web", "web:2"), ("api", "api:bad-rollout")]).await.unwrap();
    let r = s.wait(&op, &r.id, LONG).await;
    assert_eq!(r.status, "rolled-back");
    assert!(r.items[1].message.as_deref().unwrap().contains("ImagePullBackOff"));
    assert_eq!((f.image("web"), f.image("api")), ("web:1".into(), "api:1".into()));
}

#[tokio::test]
async fn failed_health_restores() {
    let f = Fake::with(&[("web", "web:1"), ("api", "api:1")]);
    let s = start(f.clone(), targets(), 5, 0).await;
    let op = token("wildcard");
    let r = s.create(&op, &[("web", "web:unhealthy")]).await.unwrap();
    let r = s.wait(&op, &r.id, LONG).await;
    assert_eq!(r.status, "rolled-back");
    assert!(r.items[0].message.as_deref().unwrap().contains("health"));
    assert_eq!(f.image("web"), "web:1");
}

#[tokio::test]
async fn failed_restore_is_failed() {
    let mut f = Fake::with(&[("web", "web:1"), ("api", "api:1")]);
    f.break_restore = true;
    let s = start(f.clone(), targets(), 5, 0).await;
    let op = token("operator");
    let r = s.create(&op, &[("web", "web:bad-rollout")]).await.unwrap();
    let r = s.wait(&op, &r.id, LONG).await;
    assert_eq!(r.status, "failed");
    assert!(r.items[0].message.as_deref().unwrap().contains("restore failed"));
}

#[tokio::test]
async fn releases_run_one_at_a_time_in_order() {
    let f = Fake::with(&[("web", "web:1"), ("api", "api:1")]);
    let s = start(f.clone(), targets(), 5, 0).await;
    let op = token("operator");
    let a = s.create(&op, &[("web", "web:2")]).await.unwrap();
    let b = s.create(&op, &[("web", "web:3")]).await.unwrap();
    assert_eq!(s.wait(&op, &b.id, LONG).await.items[0].previous_image, "web:2");
    assert_eq!(s.wait(&op, &a.id, LONG).await.status, "succeeded");
    assert_eq!(*f.log.lock().unwrap(), ["preflight web=web:2", "web=web:2", "preflight web=web:3", "web=web:3"]);
}

#[tokio::test]
async fn items_roll_out_in_order_with_preflight() {
    let f = Fake::with(&[("web", "web:1"), ("api", "api:1")]);
    let s = start(f.clone(), targets(), 5, 0).await;
    let op = token("operator");
    let r = s.create(&op, &[("api", "api:2"), ("web", "web:2")]).await.unwrap();
    assert_eq!(s.wait(&op, &r.id, LONG).await.status, "succeeded");
    assert_eq!(*f.log.lock().unwrap(), ["preflight api=api:2", "api=api:2", "preflight web=web:2", "web=web:2"]);
}

#[tokio::test]
async fn failed_preflight_changes_nothing() {
    let f = Fake::with(&[("web", "web:1"), ("api", "api:1")]);
    let s = start(f.clone(), targets(), 5, 0).await;
    let op = token("operator");
    let r = s.create(&op, &[("web", "web:bad-preflight"), ("api", "api:2")]).await.unwrap();
    let r = s.wait(&op, &r.id, LONG).await;
    assert_eq!(r.status, "rolled-back");
    assert!(r.items[0].message.as_deref().unwrap().contains("preflight: exit code 1"));
    assert!(r.items[1].message.as_deref().unwrap().starts_with("not applied"));
    assert_eq!(*f.log.lock().unwrap(), ["preflight web=web:bad-preflight"]);
}

#[tokio::test]
async fn failed_preflight_restores_the_items_before() {
    let f = Fake::with(&[("web", "web:1"), ("api", "api:1")]);
    let s = start(f.clone(), targets(), 5, 0).await;
    let op = token("operator");
    let r = s.create(&op, &[("web", "web:2"), ("api", "api:bad-preflight")]).await.unwrap();
    let r = s.wait(&op, &r.id, LONG).await;
    assert_eq!(r.status, "rolled-back");
    assert_eq!((f.image("web"), f.image("api")), ("web:1".into(), "api:1".into()));
    assert_eq!(*f.log.lock().unwrap(), ["preflight web=web:2", "web=web:2", "preflight api=api:bad-preflight", "web=web:1"]);
}

#[tokio::test]
async fn validation_and_authorization() {
    let f = Fake::with(&[("web", "web:1"), ("api", "api:1")]);
    let s = start(f, targets(), 5, 0).await;
    let (op, rd, none) = (token("operator"), token("reader"), token("noscope"));
    assert_eq!(s.create(&op, &[("nope", "x:1")]).await.unwrap_err().0, 400);
    assert_eq!(s.create(&op, &[("web", "bad image")]).await.unwrap_err().0, 400);
    assert_eq!(s.create(&op, &[("web", "a:1"), ("web", "a:2")]).await.unwrap_err().0, 400);
    assert_eq!(s.create(&op, &[]).await.unwrap_err().0, 400);
    assert_eq!(s.create(&rd, &[("web", "web:2")]).await.unwrap_err().0, 403);
    assert_eq!(s.create(&token("expired"), &[("web", "web:2")]).await.unwrap_err(), (401, serde_json::json!({"code": 401, "message": "token expired"})));
    assert_eq!(s.call("", "get", vec![]).await.unwrap_err().0, 401);
    assert_eq!(s.call(&op, "nope", vec![]).await.unwrap_err().0, 404);
    assert_eq!(s.call(&op, "get", vec![0xff]).await.unwrap_err().0, 400);

    let r = s.create(&op, &[("web", "web:2")]).await.unwrap();
    // Reader sees everything; a principal without scopes sees only its own records.
    assert_eq!(s.get(&rd, &r.id).await.id, r.id);
    let e = s.call(&none, "get", api::encode_get_release_request(&api::GetReleaseRequest { id: r.id.clone() }).unwrap()).await.unwrap_err();
    assert_eq!(e.0, 404);
    let list = |t: String| {
        let s = &s;
        async move { api::decode_list_releases_response(&s.call(&t, "list", api::encode_list_releases_request(&api::ListReleasesRequest { limit: None }).unwrap()).await.unwrap()).unwrap() }
    };
    assert_eq!(list(rd.clone()).await.releases.len(), 1);
    assert_eq!(list(none.clone()).await.releases.len(), 0);
    let b = s.call(&rd, "list-targets", api::encode_list_targets_request(&api::ListTargetsRequest { name: Some("web".into()) }).unwrap()).await.unwrap();
    let t = api::decode_list_targets_response(&b).unwrap();
    assert_eq!(t.targets.len(), 1);
    assert_eq!(t.targets[0].health_port, Some(8080));
    assert_eq!(s.call(&none, "list-targets", api::encode_list_targets_request(&api::ListTargetsRequest { name: None }).unwrap()).await.unwrap_err().0, 403);
    let h = reqwest::get(format!("{}/healthz", s.base)).await.unwrap();
    assert_eq!(h.status(), 200);
}

/// The server accepts the linkchain tokens of the interop fixture for the
/// audience magi, and refuses a magi1 token with 401. The verifier gets the
/// JWKS with the HTTP client of the controller (auth::HttpFetch) from a
/// real HTTP server.
#[tokio::test]
async fn linkchain_tokens_through_http() {
    use magi_release::auth::{HttpFetch, Linkchain, Verifier};
    let (jwks, fetched) = serve_jwks().await;
    let issuer = linkchain_fixture()["issuer"].as_str().unwrap().to_string();
    let now = (magi_release::now_ms() / 1000) as i64;
    let lc = Linkchain::new(&issuer, &jwks, Arc::new(HttpFetch::new().unwrap()), now).await.unwrap();
    assert_eq!(fetched.load(std::sync::atomic::Ordering::SeqCst), 1);
    let v = Verifier { linkchain: Some(Arc::new(lc)) };
    let f = Fake::with(&[("web", "web:1"), ("api", "api:1")]);
    let s = start_verifier(f.clone(), targets(), v).await;

    // valid has the scopes release:read and release:operate.
    let user = linkchain_token("valid");
    let r = s.create(&user, &[("web", "web:2")]).await.unwrap();
    assert_eq!(r.owner, "user:019d0000-0000-7000-8000-000000000001@example.local");
    assert_eq!(s.wait(&user, &r.id, LONG).await.status, "succeeded");
    assert_eq!(f.image("web"), "web:2");
    // No scopes: no create, and only its own records. no_scope has the
    // subject of valid, so it owns the release.
    let none = linkchain_token("no_scope");
    assert_eq!(s.create(&none, &[("web", "web:3")]).await.unwrap_err().0, 403);
    assert_eq!(s.get(&none, &r.id).await.id, r.id);
    assert_eq!(s.create(&linkchain_token("expired"), &[("web", "web:3")]).await.unwrap_err(), (401, json!({"code": 401, "message": "token expired"})));
    for name in ["wrong_audience", "wrong_issuer", "other_key", "eddsa_wrong_audience"] {
        assert_eq!(s.create(&linkchain_token(name), &[("web", "web:3")]).await.unwrap_err(), (401, json!({"code": 401, "message": "invalid token"})), "{name}");
    }
    // A magi1 token, also a validly signed one, is invalid.
    let get = api::encode_get_release_request(&api::GetReleaseRequest { id: r.id.clone() }).unwrap();
    assert_eq!(s.call(&token("magi1"), "get", get).await.unwrap_err(), (401, json!({"code": 401, "message": "invalid token"})));
}

/// list-targets with a name gives the image that the target has now. A
/// list of all targets reads no Deployment, so it gives no image. A target
/// whose Deployment cannot be read is an error that names it.
#[tokio::test]
async fn named_target_has_its_current_image() {
    let f = Fake::with(&[("web", "web:7")]);
    let s = start(f.clone(), targets(), 5, 0).await;
    let rd = token("reader");
    let list = |name: Option<&str>| {
        let (s, rd) = (&s, &rd);
        let req = api::ListTargetsRequest { name: name.map(String::from) };
        async move { s.call(rd, "list-targets", api::encode_list_targets_request(&req).unwrap()).await }
    };
    let t = api::decode_list_targets_response(&list(Some("web")).await.unwrap()).unwrap();
    assert_eq!(t.targets.len(), 1);
    assert_eq!(t.targets[0].image.as_deref(), Some("web:7"));
    let all = api::decode_list_targets_response(&list(None).await.unwrap()).unwrap();
    assert_eq!(all.targets.len(), 2);
    assert!(all.targets.iter().all(|t| t.image.is_none()), "{:?}", all.targets);
    // The fake has no Deployment "api".
    let (code, body) = list(Some("api")).await.unwrap_err();
    assert_eq!(code, 502);
    assert!(body["message"].as_str().unwrap().contains("read the image of target api"), "{body}");
}

#[tokio::test]
async fn interrupted_release_is_restored_at_start() {
    use magi_release::controller::Worker;
    use magi_release::store::{Record, Store};
    let dir = tempfile::tempdir().unwrap();
    let store = Arc::new(Store::open(dir.path()).unwrap());
    let rec = Record {
        release: api::Release {
            id: "rel_x".into(), owner: "service:magi".into(), status: "verifying".into(), reason: None,
            items: vec![api::ReleaseItem { target: "web".into(), image: "web:2".into(), previous_image: "web:1".into(), status: "verifying".into(), message: None }],
            created_ms: 1, updated_ms: 1, applied: None, not_rendered: None,
        },
        rollback_of: None,
        manifests: None, targets: None,
    };
    store.put(rec).unwrap();
    let f = Fake::with(&[("web", "web:2"), ("api", "api:1")]);
    let targets = Arc::new(magi_release::config::Targets::fixed(targets()));
    let (tx, rx) = tokio::sync::mpsc::unbounded_channel();
    drop(tx);
    Worker { store: store.clone(), targets, cluster: f.clone(), timeout: LONG, stabilize: Duration::ZERO }.run(rx).await;
    assert_eq!(store.get("rel_x").unwrap().release.status, "rolled-back");
    assert_eq!(f.image("web"), "web:1");
}

/// The targets with the release controller itself.
fn targets_with_controller() -> Vec<TargetConfig> {
    let mut me = target("release", "magi", "release", "release", Some("/healthz"), Some(8080));
    me.controller = true;
    let mut ts = targets();
    ts.push(me);
    ts
}

/// The record that the old process wrote before it patched its own
/// Deployment: web is done, and the controller rolls out itself.
fn rolling_itself() -> magi_release::store::Record {
    let item = |target: &str, image: &str, previous: &str, status: &str| api::ReleaseItem {
        target: target.into(), image: image.into(), previous_image: previous.into(), status: status.into(), message: None,
    };
    magi_release::store::Record {
        release: api::Release {
            id: "rel_self".into(), owner: "service:magi".into(), status: "rolling".into(), reason: None,
            items: vec![item("web", "web:2", "web:1", "succeeded"), item("release", "release:2", "release:1", "rolling-itself")],
            created_ms: 1, updated_ms: 1, applied: None, not_rendered: None,
        },
        rollback_of: None,
        manifests: None, targets: None,
    }
}

/// The start of a controller process with `store` as its data.
async fn process(store: Arc<magi_release::store::Store>, f: Fake) {
    let targets = Arc::new(magi_release::config::Targets::fixed(targets_with_controller()));
    let (tx, rx) = tokio::sync::mpsc::unbounded_channel();
    drop(tx);
    magi_release::controller::Worker { store, targets, cluster: f, timeout: LONG, stabilize: Duration::ZERO }.run(rx).await
}

/// Runs the start of a new controller process with the record of
/// `rolling_itself` in its data, and gives the release at the end.
async fn start_after_self_rollout(f: Fake) -> api::Release {
    let dir = tempfile::tempdir().unwrap();
    let store = Arc::new(magi_release::store::Store::open(dir.path()).unwrap());
    store.put(rolling_itself()).unwrap();
    process(store.clone(), f.clone()).await;
    store.get("rel_self").unwrap().release
}

/// The controller is an item of the release: it goes last, after each
/// other item passed. The old process starts the guard, records
/// "rolling-itself", and patches its own Deployment. Then the platform
/// stops it; the release is not at its end.
#[tokio::test]
async fn the_controller_rolls_out_itself_last() {
    let f = Fake::with(&[("web", "web:1"), ("api", "api:1"), ("release", "release:1")]);
    let s = start(f.clone(), targets_with_controller(), 5, 0).await;
    let op = token("operator");
    let r = s.create(&op, &[("release", "release:2"), ("web", "web:2")]).await.unwrap();
    assert_eq!(r.items.iter().map(|i| i.target.as_str()).collect::<Vec<_>>(), ["web", "release"]);
    let end = std::time::Instant::now() + LONG;
    let r = loop {
        let r = s.get(&op, &r.id).await;
        if r.items[1].status == "rolling-itself" && f.image("release") == "release:2" {
            break r;
        }
        assert!(std::time::Instant::now() < end, "no record of the rollout of the controller: {r:?}");
        tokio::time::sleep(Duration::from_millis(50)).await;
    };
    assert_eq!(r.status, "rolling");
    assert_eq!((r.items[0].status.as_str(), r.items[1].previous_image.as_str()), ("succeeded", "release:1"));
    assert_eq!(*f.log.lock().unwrap(), [
        "preflight web=web:2", "web=web:2", "preflight release=release:2", "end guard release",
        "guard release=release:2 back to release:1", "release=release:2",
    ]);
}

/// A failed item before the controller: the controller does not roll out
/// itself, and the release restores the other items.
#[tokio::test]
async fn the_controller_does_not_roll_out_after_a_failed_item() {
    let f = Fake::with(&[("web", "web:1"), ("api", "api:1"), ("release", "release:1")]);
    let s = start(f.clone(), targets_with_controller(), 5, 0).await;
    let op = token("operator");
    let r = s.create(&op, &[("release", "release:2"), ("web", "web:unhealthy")]).await.unwrap();
    let r = s.wait(&op, &r.id, LONG).await;
    assert_eq!(r.status, "rolled-back");
    assert!(r.items[1].message.as_deref().unwrap().starts_with("not applied"), "{:?}", r.items[1]);
    assert_eq!(f.image("release"), "release:1");
    assert!(!f.log.lock().unwrap().iter().any(|l| l.contains("release=")), "{:?}", f.log.lock().unwrap());
}

/// The new process finds the record, runs the new image, and its rollout
/// is ready: the release succeeded, and the guard goes away.
#[tokio::test]
async fn the_new_controller_finishes_its_release() {
    let mut f = Fake::with(&[("web", "web:2"), ("api", "api:1"), ("release", "release:2")]);
    f.own = Some("release:2".into());
    let r = start_after_self_rollout(f.clone()).await;
    assert_eq!(r.status, "succeeded");
    assert!(r.items.iter().all(|i| i.status == "succeeded" && i.message.is_none()), "{:?}", r.items);
    assert_eq!(*f.log.lock().unwrap(), ["end guard release"]);
}

/// The new pod never got ready: the guard put the previous image back, and
/// the old image starts again. It finds the record, records "failed", and
/// restores the other items, as for each failed release.
#[tokio::test]
async fn the_old_controller_records_a_failed_rollout_of_itself() {
    let mut f = Fake::with(&[("web", "web:2"), ("api", "api:1"), ("release", "release:1")]);
    f.own = Some("release:1".into());
    let r = start_after_self_rollout(f.clone()).await;
    assert_eq!(r.status, "failed");
    assert_eq!(r.items[1].status, "failed");
    assert_eq!(r.items[1].message.as_deref(), Some("the new controller did not get ready; the controller runs release:1 again"));
    assert_eq!(r.items[0].status, "rolled-back");
    assert_eq!(f.image("web"), "web:1");
    // The Deployment of the controller is on the image that runs: no patch.
    assert_eq!(*f.log.lock().unwrap(), ["end guard release", "web=web:1"]);
}

/// The new process runs, but it does not pass its health check: it writes
/// the cause and puts the previous image back. The old image starts again
/// and finishes the release with that cause.
#[tokio::test]
async fn an_unhealthy_new_controller_restores_the_previous_image() {
    let mut f = Fake::with(&[("web", "web:2"), ("api", "api:1"), ("release", "release:unhealthy")]);
    f.own = Some("release:unhealthy".into());
    let dir = tempfile::tempdir().unwrap();
    let store = Arc::new(magi_release::store::Store::open(dir.path()).unwrap());
    let mut rec = rolling_itself();
    rec.release.items[1].image = "release:unhealthy".into();
    store.put(rec).unwrap();
    // The platform stops the new process after its patch.
    let new = tokio::spawn(process(store.clone(), f.clone()));
    let end = std::time::Instant::now() + LONG;
    while f.image("release") != "release:1" {
        assert!(std::time::Instant::now() < end, "no restore of the controller");
        tokio::time::sleep(Duration::from_millis(20)).await;
    }
    new.abort();
    let r = store.get("rel_self").unwrap().release;
    assert_eq!((r.status.as_str(), r.items[1].status.as_str()), ("rolling", "rolling-itself"));
    assert_eq!(r.items[1].message.as_deref(), Some("health: GET /healthz: status 500; restoring release:1"));

    let mut f = f;
    f.own = Some("release:1".into());
    process(store.clone(), f.clone()).await;
    let r = store.get("rel_self").unwrap().release;
    assert_eq!(r.status, "failed");
    assert_eq!(r.items[1].message.as_deref(),
        Some("health: GET /healthz: status 500; restoring release:1; the new controller did not get ready; the controller runs release:1 again"));
    assert_eq!(f.image("web"), "web:1");
}

/// Workloads that the test sets. It records the restarts.
#[derive(Clone, Default)]
struct FakeWorkloads {
    workloads: Arc<Mutex<Vec<api::Workload>>>,
    restarted: Arc<Mutex<Vec<String>>>,
    refuse: bool,
}

impl FakeWorkloads {
    /// (subject, role, ready)
    fn set(&self, v: &[(&str, &str, bool)]) {
        *self.workloads.lock().unwrap() = v.iter().map(|(s, r, ok)| {
            let (kind, name) = s.split_once('/').unwrap();
            api::Workload { name: name.into(), kind: kind.into(), role: (!r.is_empty()).then(|| r.to_string()), ready: *ok, restarts: 0, state: None }
        }).collect();
    }
    fn do_restart(&self, subject: &str) -> anyhow::Result<Vec<String>> {
        if self.refuse {
            anyhow::bail!("forbidden");
        }
        self.restarted.lock().unwrap().push(subject.into());
        Ok(vec![format!("{}-pod", subject.split_once('/').unwrap().1)])
    }
    fn facts(&self, subject: &str) -> anyhow::Result<api::Diagnosis> {
        Ok(api::Diagnosis { subject: subject.into(), pods: vec![api::PodFacts {
            name: "web-a".into(), phase: "Running".into(), ready: false, restarts: 7, state: "waiting: CrashLoopBackOff".into(),
            last_exit: Some("Error exit code 1".into()), log: "panic: no config\n".into(), events: vec!["Warning BackOff: restarting".into()],
        }], workload: None })
    }
}

impl magi_release::watch::Workloads for FakeWorkloads {
    async fn list(&self) -> anyhow::Result<Vec<api::Workload>> {
        Ok(self.workloads.lock().unwrap().clone())
    }
    async fn restart(&self, subject: &str) -> anyhow::Result<Vec<String>> {
        self.do_restart(subject)
    }
    async fn diagnose(&self, subject: &str) -> anyhow::Result<api::Diagnosis> {
        self.facts(subject)
    }
}

impl magi_release::watch::Operator for FakeWorkloads {
    fn diagnose(&self, subject: &str) -> anyhow::Result<api::Diagnosis> {
        self.facts(subject)
    }
    fn restart(&self, subject: &str) -> anyhow::Result<Vec<String>> {
        self.do_restart(subject)
    }
}

#[tokio::test]
async fn watch_restarts_and_reports() {
    use magi_release::watch::{Watch, look_once};
    let cluster = FakeWorkloads::default();
    let r = start_with(Fake::default(), vec![], 5, 0, Some(Arc::new(cluster.clone())), "registry.example.local/magi/release:v7").await;
    let (read, op) = (token("reader"), token("operator"));
    let status = |b: Vec<u8>| api::decode_health_status_response(&b).unwrap();
    let list = |b: Vec<u8>| api::decode_list_incidents_response(&b).unwrap().incidents;
    let status_req = |kind: Option<&str>| api::encode_health_status_request(&api::HealthStatusRequest { kind: kind.map(str::to_string) }).unwrap();
    let list_req = |after: u64| api::encode_list_incidents_request(&api::ListIncidentsRequest { after: Some(after), limit: None }).unwrap();
    let restart_req = |s: &str| api::encode_restart_workload_request(&api::RestartWorkloadRequest { subject: s.into(), reason: Some("the log shows a lock that stays".into()) }).unwrap();
    let diagnose_req = |s: &str| api::encode_diagnose_request(&api::DiagnoseRequest { subject: s.into() }).unwrap();
    // No watch looked yet. The controller tells its image.
    let st = status(r.call(&read, "health-status", status_req(None)).await.unwrap());
    assert!(!st.watched);
    assert_eq!(st.controller_image.as_deref(), Some("registry.example.local/magi/release:v7"));
    assert_eq!(r.call(&token("noscope"), "list-incidents", list_req(0)).await.unwrap_err().0, 403);
    assert_eq!(r.call(&read, "diagnose", diagnose_req("service/web")).await.unwrap_err().0, 404);

    let mut w = Watch::new(Duration::from_secs(90), Duration::from_secs(180), Duration::from_secs(600));
    let min = 60_000;
    cluster.set(&[("database/db-1", "primary", true), ("database/db-2", "replica", true), ("service/web", "", true)]);
    look_once(&cluster, &mut w, &r.incidents, 0, false).await;
    let st = status(r.call(&read, "health-status", status_req(None)).await.unwrap());
    assert!(st.watched && st.workloads.len() == 3 && st.workloads[0].role.as_deref() == Some("primary"));
    assert_eq!(status(r.call(&read, "health-status", status_req(Some("service"))).await.unwrap()).workloads.len(), 1);
    assert!(list(r.call(&read, "list-incidents", list_req(0)).await.unwrap()).is_empty());

    // The primary breaks: the old primary is restarted after 90 seconds,
    // the standby takes over, and the old primary joins again.
    cluster.set(&[("database/db-1", "primary", false), ("database/db-2", "replica", true), ("service/web", "", false)]);
    look_once(&cluster, &mut w, &r.incidents, min, false).await;
    look_once(&cluster, &mut w, &r.incidents, 3 * min, false).await;
    assert_eq!(*cluster.restarted.lock().unwrap(), ["database/db-1"]);
    cluster.set(&[("database/db-1", "replica", false), ("database/db-2", "primary", true), ("service/web", "", true)]);
    look_once(&cluster, &mut w, &r.incidents, 4 * min, false).await;
    cluster.set(&[("database/db-1", "replica", true), ("database/db-2", "primary", true), ("service/web", "", true)]);
    look_once(&cluster, &mut w, &r.incidents, 5 * min, false).await;
    let got = list(r.call(&read, "list-incidents", list_req(0)).await.unwrap());
    assert_eq!(got.iter().map(|i| (i.seq, i.kind.as_str(), i.subject.as_str())).collect::<Vec<_>>(),
        [(1, "restarted", "database/db-1"), (2, "failover", "database/db-2"), (3, "recovered", "database/db-1")]);
    assert!(got[0].message.contains("Database instance db-1 was not ready for 2.0 minutes"));
    assert_eq!(list(r.call(&read, "list-incidents", list_req(2)).await.unwrap()).len(), 1);

    // The API: the facts of a workload, and a restart on request. Only a
    // workload that the watch saw, and only with the scope.
    let d = api::decode_diagnosis(&r.call(&read, "diagnose", diagnose_req("service/web")).await.unwrap()).unwrap();
    assert!(d.pods[0].log.contains("no config") && d.pods[0].restarts == 7);
    assert_eq!(r.call(&read, "restart-workload", restart_req("service/web")).await.unwrap_err().0, 403);
    assert_eq!(r.call(&op, "restart-workload", restart_req("service/other")).await.unwrap_err().0, 404);
    let done = api::decode_restart_workload_response(&r.call(&op, "restart-workload", restart_req("service/web")).await.unwrap()).unwrap();
    assert_eq!(done.restarted, ["web-pod"]);
    let got = list(r.call(&read, "list-incidents", list_req(3)).await.unwrap());
    assert!(got.len() == 1 && got[0].kind == "restarted" && got[0].message.contains("on request of") && got[0].message.contains("a lock that stays"));

    // A restart that the cluster refuses is an incident.
    let cluster = FakeWorkloads { refuse: true, ..Default::default() };
    let mut w = Watch::new(Duration::from_secs(90), Duration::from_secs(180), Duration::from_secs(600));
    cluster.set(&[("service/web", "", false)]);
    look_once(&cluster, &mut w, &r.incidents, 0, false).await;
    look_once(&cluster, &mut w, &r.incidents, 3 * min, false).await;
    look_once(&cluster, &mut w, &r.incidents, 20 * min, false).await;
    let got = list(r.call(&read, "list-incidents", list_req(4)).await.unwrap());
    assert_eq!(got.len(), 1);
    assert!(got[0].kind == "unhealthy" && got[0].message.contains("the restart failed: forbidden"));
}

/// The controller answers /healthz and the RPCs while a release runs (dev,
/// 2026-12-13: the readiness probe of the release pod timed out during each
/// release, Kubernetes took the pod out of its Service, and the preflight
/// of Magi got "connection refused"). The CPU limit of the pod (500m) gives
/// the runtime one worker thread, and each write of the store waits for the
/// disk. A write must not stop the answers.
#[tokio::test(flavor = "multi_thread", worker_threads = 1)]
async fn answers_while_a_release_runs() {
    let dir = tempfile::tempdir().unwrap();
    let slow_disk = |f: &std::fs::File| {
        std::thread::sleep(Duration::from_millis(400));
        f.sync_data()
    };
    let store = magi_release::store::Store::open(dir.path()).unwrap().with_sync(slow_disk);
    let f = Fake { rollout: Duration::from_millis(300), ..Fake::with(&[("web", "web:1"), ("api", "api:1")]) };
    let r = start_on(dir, store, f.clone(), targets(), 5, 0, None, "unknown").await;
    let (op, read) = (token("operator"), token("reader"));
    let rel = r.create(&op, &[("web", "web:2"), ("api", "api:2")]).await.unwrap();
    let list_req = api::encode_list_targets_request(&api::ListTargetsRequest { name: None }).unwrap();
    let limit = Duration::from_millis(200);
    let end = std::time::Instant::now() + LONG;
    let mut looks = 0;
    let status = loop {
        let t = std::time::Instant::now();
        let h = r.http.get(format!("{}/healthz", r.base)).timeout(LONG).send().await.unwrap();
        assert_eq!((h.status().as_u16(), h.text().await.unwrap().as_str()), (200, "ok\n"));
        let took = t.elapsed();
        assert!(took < limit, "GET /healthz took {took:?} during the release");

        let t = std::time::Instant::now();
        let b = r.call(&read, "list-targets", list_req.clone()).await.unwrap();
        let took = t.elapsed();
        assert_eq!(api::decode_list_targets_response(&b).unwrap().targets.len(), 2);
        assert!(took < limit, "list-targets took {took:?} during the release");

        // A read of the store does not wait for a write to the disk.
        let t = std::time::Instant::now();
        let got = r.get(&read, &rel.id).await;
        let took = t.elapsed();
        assert!(took < limit, "get took {took:?} during the release");
        looks += 1;
        if magi_release::controller::is_terminal(&got.status) || std::time::Instant::now() > end {
            break got.status;
        }
        tokio::time::sleep(Duration::from_millis(50)).await;
    };
    assert_eq!(status, "succeeded");
    // The checks ran while the release ran, not only after it.
    assert!(looks >= 5, "{looks} looks");
    assert_eq!((f.image("web"), f.image("api")), ("web:2".to_string(), "api:2".to_string()));
}

/// A Deployment of the render: one container, the env, and the Secret
/// volumes. Its image is the placeholder of `render.py --release`. It has
/// no token and no privilege escalation, as each Deployment of render.py.
fn rendered_dep(name: &str, env: Value, secrets: &[&str]) -> Value {
    json!({"apiVersion": "apps/v1", "kind": "Deployment",
        "metadata": {"name": name, "namespace": "magi", "labels": {"app.kubernetes.io/part-of": "magi", "app.kubernetes.io/name": name}},
        "spec": {"replicas": 1, "template": {"metadata": {"labels": {"app.kubernetes.io/name": name}}, "spec": {
            "automountServiceAccountToken": false,
            "imagePullSecrets": [{"name": "magi-registry"}],
            "containers": [{"name": name, "image": format!("magi-release-image/{name}"), "env": env,
                "securityContext": {"allowPrivilegeEscalation": false, "capabilities": {"drop": ["ALL"]}}}],
            "volumes": secrets.iter().map(|s| json!({"name": s, "secret": {"secretName": s}})).collect::<Vec<_>>()}}}})
}

fn rendered_svc(name: &str) -> Value {
    json!({"apiVersion": "v1", "kind": "Service", "metadata": {"name": name, "namespace": "magi", "labels": {"app.kubernetes.io/part-of": "magi"}},
        "spec": {"selector": {"app.kubernetes.io/name": name}, "ports": [{"name": "http", "port": 8080, "targetPort": "http"}]}})
}

fn rendered_targets(names: &[&str]) -> Value {
    let ts: Vec<Value> = names.iter().map(|n| json!({"name": n, "namespace": "magi", "deployment": n, "container": n, "health_path": "/healthz"})).collect();
    json!({"apiVersion": "v1", "kind": "ConfigMap", "metadata": {"name": "release-targets", "namespace": "magi", "labels": {"app.kubernetes.io/part-of": "magi"}},
        "data": {"targets.json": json!({"targets": ts}).to_string()}})
}

/// The live object of a rendered object: the image that runs, and a
/// default of the API server.
fn live(mut o: Value, image: &str) -> Value {
    if o["kind"] == "Deployment" {
        o["spec"]["template"]["spec"]["containers"][0]["image"] = json!(image);
        o["spec"]["template"]["spec"]["containers"][0]["imagePullPolicy"] = json!("IfNotPresent");
        o["status"] = json!({"replicas": 1});
    }
    o
}

/// The installation before the change that adds the primitive
/// credentials (run_2VIh): magi and its Service, the ConfigMap
/// release-targets with magi only, and the Secrets.
fn installation(secrets: &[&str]) -> Fake {
    let f = Fake::with(&[("magi", "magi:1")]);
    f.put(live(rendered_dep("magi", json!([{"name": "MAGI_LISTEN", "value": ":8080"}]), &["magi-linkchain-magi"]), "magi:1"));
    f.put(rendered_svc("magi"));
    f.put(rendered_targets(&["magi"]));
    // An object that an earlier release applied and the render no longer
    // has, and an object of render.py --base that no release applied.
    let mut old = live(rendered_dep("old-tool", json!([]), &[]), "old:1");
    old["metadata"]["managedFields"] = json!([{"manager": "magi-release", "operation": "Apply"}]);
    f.put(old);
    let mut registry = live(rendered_dep("registry", json!([]), &[]), "registry:2");
    registry["metadata"]["managedFields"] = json!([{"manager": "kubectl-client-side-apply", "operation": "Update"}]);
    f.put(registry);
    *f.secrets.lock().unwrap() = secrets.iter().map(|s| format!("magi/{s}")).collect();
    f
}

/// The render of the commit that adds credentials: a new Deployment and
/// Service, a new env of magi, and a new target.
fn credentials_render() -> String {
    list_of(credentials_objects())
}

fn credentials_objects() -> Vec<Value> {
    vec![
        rendered_targets(&["magi", "credentials"]),
        rendered_dep("credentials", json!([]), &["magi-credentials"]),
        rendered_svc("credentials"),
        rendered_dep("magi", json!([{"name": "MAGI_LISTEN", "value": ":8080"}, {"name": "MAGI_CREDENTIALS_URL", "value": "http://credentials.magi.svc:8080"}]), &["magi-linkchain-magi"]),
        rendered_svc("magi"),
    ]
}

fn list_of(items: Vec<Value>) -> String {
    json!({"apiVersion": "v1", "kind": "List", "items": items}).to_string()
}

/// A release adds a primitive (run_2VIh). The live targets do not have
/// it: the targets come from the render. The release applies the rendered
/// objects before the image rollout: the new Deployment with the image of
/// its item, and the changed objects with the images that run; an object
/// that stays the same is not applied. Then it rolls
/// out the images in the order of the items. The record tells what it
/// applied and what the render no longer has, whatever its field manager:
/// also the objects that kubectl applied, of a kind that the render does
/// not have. It deletes nothing. A second release of the same render
/// applies nothing, and each object is there one time.
#[tokio::test]
async fn a_new_service_in_the_render_is_applied_and_rolled_out() {
    let f = installation(&["magi-registry", "magi-linkchain-magi", "magi-credentials"]);
    // A PersistentVolumeClaim of render.py --base that kubectl applied. An
    // object of an other namespace and an object without the label are not
    // part of the installation in the namespaces of the render.
    f.put(json!({"apiVersion": "v1", "kind": "PersistentVolumeClaim",
        "metadata": {"name": "registry-data", "namespace": "magi", "labels": {"app.kubernetes.io/part-of": "magi"},
            "managedFields": [{"manager": "kubectl-client-side-apply", "operation": "Update"}]}}));
    let mut elsewhere = rendered_svc("proxy");
    elsewhere["metadata"]["namespace"] = json!("magi-egress");
    f.put(elsewhere);
    let mut unlabeled = rendered_svc("scratch");
    unlabeled["metadata"].as_object_mut().unwrap().remove("labels");
    f.put(unlabeled);
    let file = vec![target("magi", "magi", "magi", "magi", Some("/healthz"), None)];
    let s = start(f.clone(), file, 5, 0).await;
    let op = token("operator");
    // Without the render, the target is unknown, as before.
    assert_eq!(s.create(&op, &[("credentials", "credentials:2")]).await.unwrap_err().0, 400);

    let r = s.create_with(&op, &[("credentials", "credentials:2"), ("magi", "magi:2")], Some(credentials_render())).await.unwrap();
    let r = s.wait(&op, &r.id, LONG).await;
    assert_eq!(r.status, "succeeded", "{r:?}");
    assert_eq!(r.applied.as_deref().unwrap(), [
        "changed ConfigMap/release-targets", "created Deployment/credentials", "created Service/credentials", "changed Deployment/magi",
    ]);
    assert_eq!(r.not_rendered.as_deref().unwrap(), ["Deployment/old-tool", "Deployment/registry", "PersistentVolumeClaim/registry-data"]);
    assert_eq!((r.items[0].target.as_str(), r.items[0].previous_image.as_str()), ("credentials", ""));
    assert_eq!(r.items[1].previous_image, "magi:1");
    assert_eq!(*f.log.lock().unwrap(), [
        "apply ConfigMap/release-targets", "apply Deployment/credentials image=credentials:2", "apply Service/credentials",
        "apply Deployment/magi image=magi:1",
        "preflight credentials=credentials:2", "credentials=credentials:2", "preflight magi=magi:2", "magi=magi:2",
    ]);
    assert_eq!((f.image("credentials"), f.image("magi")), ("credentials:2".to_string(), "magi:2".to_string()));
    let magi = f.object("Deployment/magi/magi");
    assert_eq!(magi["spec"]["template"]["spec"]["containers"][0]["env"][1]["name"], "MAGI_CREDENTIALS_URL");
    assert!(f.object("ConfigMap/magi/release-targets")["data"]["targets.json"].as_str().unwrap().contains("credentials"));
    // Nothing was deleted.
    assert!(f.objects.lock().unwrap().contains_key("Deployment/magi/old-tool"));
    assert!(f.objects.lock().unwrap().contains_key("Deployment/magi/registry"));
    assert!(f.objects.lock().unwrap().contains_key("PersistentVolumeClaim/magi/registry-data"));

    f.log.lock().unwrap().clear();
    let again = s.create_with(&op, &[("magi", "magi:3")], Some(credentials_render())).await.unwrap();
    let again = s.wait(&op, &again.id, LONG).await;
    assert_eq!(again.status, "succeeded", "{again:?}");
    assert_eq!(again.applied, None);
    assert_eq!(*f.log.lock().unwrap(), ["preflight magi=magi:3", "magi=magi:3"]);
    let names: Vec<String> = f.objects.lock().unwrap().keys().filter(|k| k.contains("credentials") || k.contains("/magi/magi")).cloned().collect();
    assert_eq!(names, ["Deployment/magi/credentials", "Deployment/magi/magi", "Service/magi/credentials", "Service/magi/magi"]);
}

/// A rendered object needs a Secret that does not exist: the release fails
/// before any change, with the name of the Secret and the fix.
#[tokio::test]
async fn a_missing_secret_fails_the_release_before_any_change() {
    let f = installation(&["magi-registry", "magi-linkchain-magi"]);
    let s = start(f.clone(), vec![target("magi", "magi", "magi", "magi", None, None)], 5, 0).await;
    let op = token("operator");
    let r = s.create_with(&op, &[("credentials", "credentials:2"), ("magi", "magi:2")], Some(credentials_render())).await.unwrap();
    let r = s.wait(&op, &r.id, LONG).await;
    assert_eq!(r.status, "failed");
    let want = "not applied: the render needs the Secret magi-credentials (for Deployment/credentials) in namespace magi, which does not exist. \
        Nothing was changed. Create the Secret (deploy/README.md tells the keys of each Secret), then release again";
    for it in &r.items {
        assert_eq!((it.status.as_str(), it.message.as_deref()), ("failed", Some(want)));
    }
    assert!(f.log.lock().unwrap().is_empty(), "{:?}", f.log.lock().unwrap());
    assert_eq!(f.image("magi"), "magi:1");
    assert!(!f.objects.lock().unwrap().contains_key("Deployment/magi/credentials"));
    assert_eq!(r.applied, None);
}

/// A rendered pod with an env name twice: server-side apply refuses it
/// (rel_0I5z3TAr5Vog3TXZ). The release fails before any change, also
/// before the image rollout, and names the object, the container, and the
/// key. Each Secret exists, so no other check stops the release.
#[tokio::test]
async fn an_env_twice_fails_the_release_before_any_change() {
    let f = installation(&["magi-registry", "magi-linkchain-magi", "magi-credentials"]);
    let s = start(f.clone(), vec![target("magi", "magi", "magi", "magi", None, None)], 5, 0).await;
    let op = token("operator");
    let mut objs = credentials_objects();
    pod(&mut objs, "magi")["containers"][0]["env"].as_array_mut().unwrap()
        .push(json!({"name": "MAGI_CREDENTIALS_URL", "value": "http://credentials.magi.svc:8080"}));
    let r = s.create_with(&op, &[("credentials", "credentials:2"), ("magi", "magi:2")], Some(list_of(objs))).await.unwrap();
    let r = s.wait(&op, &r.id, LONG).await;
    assert_eq!(r.status, "failed");
    let want = "not applied: the render has an entry twice, and server-side apply refuses it: \
        Deployment/magi container magi: env MAGI_CREDENTIALS_URL comes twice. Nothing was changed. \
        Remove the duplicate from deploy/render.py, then release again";
    assert_eq!(r.items.len(), 2);
    for it in &r.items {
        assert_eq!((it.status.as_str(), it.message.as_deref()), ("failed", Some(want)));
    }
    assert!(f.log.lock().unwrap().is_empty(), "{:?}", f.log.lock().unwrap());
    assert_eq!(f.image("magi"), "magi:1");
    assert!(!f.objects.lock().unwrap().contains_key("Deployment/magi/credentials"));
    assert_eq!(r.applied, None);
}

/// A Secret that the API server does not tell about is not a missing
/// Secret: the release fails before any change with the cause.
#[tokio::test]
async fn a_secret_that_cannot_be_read_is_not_a_missing_secret() {
    let mut f = installation(&["magi-registry", "magi-linkchain-magi", "magi-credentials"]);
    f.secrets_down = true;
    let s = start(f.clone(), vec![target("magi", "magi", "magi", "magi", None, None)], 5, 0).await;
    let op = token("operator");
    let r = s.create_with(&op, &[("credentials", "credentials:2")], Some(credentials_render())).await.unwrap();
    let r = s.wait(&op, &r.id, LONG).await;
    assert_eq!(r.status, "failed");
    let m = r.items[0].message.as_deref().unwrap();
    assert!(m.starts_with("not applied: check the Secret ") && m.contains("unable to handle the request") && !m.contains("does not exist"), "{m}");
    assert!(f.log.lock().unwrap().is_empty());
}

/// A render that is not valid is refused at create, and the target of an
/// item must be in the targets of the render.
#[tokio::test]
async fn a_render_is_checked_at_create() {
    let f = installation(&[]);
    let s = start(f, vec![target("magi", "magi", "magi", "magi", None, None)], 5, 0).await;
    let op = token("operator");
    let (code, body) = s.create_with(&op, &[("magi", "magi:2")], Some("[{".into())).await.unwrap_err();
    assert!(code == 400 && body["message"].as_str().unwrap().contains("not JSON"), "{body}");
    let role = json!([{"apiVersion": "rbac.authorization.k8s.io/v1", "kind": "Role", "metadata": {"name": "release", "namespace": "magi"}}]).to_string();
    let (code, body) = s.create_with(&op, &[("magi", "magi:2")], Some(role)).await.unwrap_err();
    assert!(code == 400 && body["message"].as_str().unwrap().contains("Role/release"), "{body}");
    let only_magi = json!([rendered_targets(&["magi"])]).to_string();
    let (code, body) = s.create_with(&op, &[("credentials", "credentials:2")], Some(only_magi)).await.unwrap_err();
    assert!(code == 400 && body["message"].as_str().unwrap().contains("unknown target \"credentials\""), "{body}");
}

/// A new pod template of the Deployment of this controller restarts this
/// process. The release applies it after its other items, when the
/// release succeeded.
#[tokio::test]
async fn a_changed_deployment_of_the_controller_is_applied_last() {
    let f = installation(&["magi-registry", "magi-linkchain-magi"]);
    f.images.lock().unwrap().insert("release".into(), "release:1".into());
    f.put(live(rendered_dep("release", json!([]), &[]), "release:1"));
    let mut me = target("release", "magi", "release", "release", None, None);
    me.controller = true;
    let mut cm = rendered_targets(&["magi"]);
    let mut ts: Value = serde_json::from_str(cm["data"]["targets.json"].as_str().unwrap()).unwrap();
    ts["targets"].as_array_mut().unwrap().push(json!({"name": "release", "namespace": "magi", "deployment": "release", "container": "release", "controller": true}));
    cm["data"]["targets.json"] = json!(ts.to_string());
    f.put(cm.clone());
    let render = json!([cm, rendered_dep("release", json!([{"name": "MAGI_RELEASE_NEW", "value": "1"}]), &[]),
        rendered_dep("magi", json!([{"name": "MAGI_LISTEN", "value": ":9090"}]), &["magi-linkchain-magi"])]).to_string();
    let s = start(f.clone(), vec![target("magi", "magi", "magi", "magi", None, None), me], 5, 0).await;
    let op = token("operator");
    let r = s.create_with(&op, &[("magi", "magi:2")], Some(render)).await.unwrap();
    let r = s.wait(&op, &r.id, LONG).await;
    assert_eq!(r.status, "succeeded", "{r:?}");
    let end = std::time::Instant::now() + LONG;
    while s.get(&op, &r.id).await.applied.is_none_or(|a| a.len() < 2) {
        assert!(std::time::Instant::now() < end, "the Deployment of the controller was not applied");
        tokio::time::sleep(Duration::from_millis(20)).await;
    }
    assert_eq!(s.get(&op, &r.id).await.applied.unwrap(), ["changed Deployment/magi", "changed Deployment/release"]);
    // The ConfigMap of the render is the live one: the release does not
    // apply it.
    assert_eq!(*f.log.lock().unwrap(), ["apply Deployment/magi image=magi:1", "preflight magi=magi:2", "magi=magi:2",
        "apply Deployment/release image=release:1"]);
}

/// The Deployment magi of `installation` as an earlier apply left it: the
/// live object of the rendered `applied` with the image magi:1, and these
/// entries in its managedFields.
fn applied_magi(f: &Fake, applied: &Value, entries: Value) {
    let mut applied = applied.clone();
    applied["spec"]["template"]["spec"]["containers"][0]["image"] = json!("magi:1");
    let mut magi = live(applied.clone(), "magi:1");
    magi["metadata"]["annotations"] = json!({"magi.release/id": "rel_1", "deployment.kubernetes.io/revision": "4"});
    let entries = entries.as_array().unwrap().iter().map(|e| {
        let mut e = e.clone();
        if e.get("fieldsV1").is_none() {
            e["fieldsV1"] = fields_of(&applied);
        }
        e
    }).collect::<Vec<_>>();
    magi["metadata"]["managedFields"] = json!(entries);
    f.put(magi);
}

/// The entries of the managers that are not the release and not a
/// client-side apply: the annotation of the image patch of a release
/// (an Update entry of magi-release), and the revision of k3s.
fn other_entries() -> Vec<Value> {
    vec![
        json!({"manager": "magi-release", "operation": "Update", "fieldsV1": {"f:metadata": {"f:annotations": {"f:magi.release/id": {}}}}}),
        json!({"manager": "k3s", "operation": "Update", "fieldsV1": {"f:metadata": {"f:annotations": {"f:deployment.kubernetes.io/revision": {}}}}}),
    ]
}

/// Releases `render` with the image `image` of magi, and gives the release.
async fn release_magi(s: &Running, render: &Value, image: &str) -> api::Release {
    let op = token("operator");
    let r = s.create_with(&op, &[("magi", image)], Some(list_of(vec![render.clone()]))).await.unwrap();
    let r = s.wait(&op, &r.id, LONG).await;
    assert_eq!(r.status, "succeeded", "{r:?}");
    r
}

/// The render drops the env MAGI_AUTH_KEYS, the only env of the container
/// magi, and the Apply entry of magi-release has it. Each rendered field is
/// in the live object, but the release applies the Deployment, and the env
/// is gone. The next release of the same render applies nothing.
#[tokio::test]
async fn a_render_that_only_drops_an_env_is_applied() {
    let f = installation(&["magi-registry", "magi-linkchain-magi"]);
    let before = rendered_dep("magi", json!([{"name": "MAGI_AUTH_KEYS", "value": "k1"}]), &["magi-linkchain-magi"]);
    applied_magi(&f, &before, json!([{"manager": "magi-release", "operation": "Apply"}]));
    let mut render = rendered_dep("magi", json!([]), &["magi-linkchain-magi"]);
    pod(std::slice::from_mut(&mut render), "magi")["containers"][0].as_object_mut().unwrap().remove("env");
    let s = start(f.clone(), vec![target("magi", "magi", "magi", "magi", None, None)], 5, 0).await;

    let r = release_magi(&s, &render, "magi:2").await;
    assert_eq!(r.applied.as_deref().unwrap(), ["changed Deployment/magi"]);
    assert_eq!(*f.log.lock().unwrap(), ["apply Deployment/magi image=magi:1", "preflight magi=magi:2", "magi=magi:2"]);
    let magi = f.object("Deployment/magi/magi");
    assert_eq!(magi["spec"]["template"]["spec"]["containers"][0].get("env"), None, "{magi}");
    assert_eq!(magi["spec"]["template"]["spec"]["containers"][0]["image"], "magi:2");

    f.log.lock().unwrap().clear();
    let again = release_magi(&s, &render, "magi:3").await;
    assert_eq!(again.applied, None);
    assert_eq!(*f.log.lock().unwrap(), ["preflight magi=magi:3", "magi=magi:3"]);
}

/// The Apply entry of magi-release has the fields of the render, and the
/// other managers have fields that the render does not have (an
/// annotation of the image patch, the revision of k3s). The release does
/// not apply the Deployment.
#[tokio::test]
async fn an_unchanged_render_with_the_fields_of_the_release_is_not_applied() {
    let f = installation(&["magi-registry", "magi-linkchain-magi"]);
    let render = rendered_dep("magi", json!([{"name": "MAGI_LISTEN", "value": ":8080"}]), &["magi-linkchain-magi"]);
    let mut entries = vec![json!({"manager": "magi-release", "operation": "Apply"})];
    entries.extend(other_entries());
    applied_magi(&f, &render, json!(entries));
    let s = start(f.clone(), vec![target("magi", "magi", "magi", "magi", None, None)], 5, 0).await;

    let r = release_magi(&s, &render, "magi:2").await;
    assert_eq!(r.applied, None);
    assert_eq!(*f.log.lock().unwrap(), ["preflight magi=magi:2", "magi=magi:2"]);
}

/// The first install was a client-side `kubectl apply`, and the render
/// does not change a field. The first release applies the Deployment once:
/// the take-over makes the fields of kubectl the fields of magi-release.
/// The entries of the other managers stay. The next release applies
/// nothing.
#[tokio::test]
async fn an_object_of_a_client_side_apply_is_applied_once() {
    let f = installation(&["magi-registry", "magi-linkchain-magi"]);
    let render = rendered_dep("magi", json!([{"name": "MAGI_LISTEN", "value": ":8080"}]), &["magi-linkchain-magi"]);
    let mut entries = vec![json!({"manager": "kubectl-client-side-apply", "operation": "Update"})];
    entries.extend(other_entries());
    applied_magi(&f, &render, json!(entries));
    let s = start(f.clone(), vec![target("magi", "magi", "magi", "magi", None, None)], 5, 0).await;

    let r = release_magi(&s, &render, "magi:2").await;
    assert_eq!(r.applied.as_deref().unwrap(), ["changed Deployment/magi"]);
    assert_eq!(*f.log.lock().unwrap(), ["apply Deployment/magi image=magi:1", "preflight magi=magi:2", "magi=magi:2"]);
    let magi = f.object("Deployment/magi/magi");
    let managers: Vec<(&str, &str)> = magi["metadata"]["managedFields"].as_array().unwrap().iter()
        .map(|e| (e["manager"].as_str().unwrap(), e["operation"].as_str().unwrap())).collect();
    assert_eq!(managers, [("magi-release", "Apply"), ("magi-release", "Update"), ("k3s", "Update")]);
    assert_eq!(magi["metadata"]["managedFields"].as_array().unwrap()[1..], other_entries()[..]);

    f.log.lock().unwrap().clear();
    let again = release_magi(&s, &render, "magi:3").await;
    assert_eq!(again.applied, None);
    assert_eq!(*f.log.lock().unwrap(), ["preflight magi=magi:3", "magi=magi:3"]);
}

fn rendered_policy(name: &str, from: &str) -> Value {
    json!({"apiVersion": "networking.k8s.io/v1", "kind": "NetworkPolicy",
        "metadata": {"name": name, "namespace": "magi", "labels": {"app.kubernetes.io/part-of": "magi"}},
        "spec": {"podSelector": {"matchLabels": {"app.kubernetes.io/name": name}}, "policyTypes": ["Ingress"],
            "ingress": [{"from": [{"podSelector": {"matchLabels": {"app.kubernetes.io/name": from}}}]}]}})
}

/// An HTTPRoute of the render with one rule for each (path, Service).
fn rendered_route(name: &str, rules: &[(&str, &str)]) -> Value {
    json!({"apiVersion": "gateway.networking.k8s.io/v1", "kind": "HTTPRoute",
        "metadata": {"name": name, "namespace": "magi", "labels": {"app.kubernetes.io/part-of": "magi"}},
        "spec": {"parentRefs": [{"name": "gw", "namespace": "gw", "sectionName": "http"}], "hostnames": ["magi.example.local"],
            "rules": rules.iter().map(|(path, svc)| json!({"matches": [{"path": {"type": "PathPrefix", "value": path}}],
                "backendRefs": [{"name": svc, "port": 8080}], "timeouts": {"request": "120s"}})).collect::<Vec<_>>()}})
}

/// The live HTTPRoute magi: the API server adds the defaults of the
/// Gateway API.
fn live_route(rules: &[(&str, &str)]) -> Value {
    let mut o = rendered_route("magi", rules);
    o["spec"]["parentRefs"][0]["group"] = json!("gateway.networking.k8s.io");
    o["spec"]["parentRefs"][0]["kind"] = json!("Gateway");
    for r in o["spec"]["rules"].as_array_mut().unwrap() {
        r["backendRefs"][0]["group"] = json!("");
        r["backendRefs"][0]["kind"] = json!("Service");
        r["backendRefs"][0]["weight"] = json!(1);
    }
    o
}

/// The installation of `installation` with all Secrets, the public route
/// to magi, and the NetworkPolicy of corndogs.
fn guarded_installation() -> Fake {
    let f = installation(&["magi-registry", "magi-linkchain-magi", "magi-credentials"]);
    f.put(live_route(&[("/", "magi")]));
    f.put(rendered_policy("corndogs", "workflow"));
    f
}

/// The render that adds credentials, with the route and the NetworkPolicy
/// of `guarded_installation`.
fn guarded_objects() -> Vec<Value> {
    let mut objs = credentials_objects();
    objs.push(rendered_route("magi", &[("/", "magi")]));
    objs.push(rendered_policy("corndogs", "workflow"));
    objs
}

fn find_mut<'a>(objs: &'a mut [Value], kind: &str, name: &str) -> &'a mut Value {
    objs.iter_mut().find(|o| o["kind"] == kind && o["metadata"]["name"] == name).unwrap()
}

fn pod<'a>(objs: &'a mut [Value], name: &str) -> &'a mut Value {
    &mut find_mut(objs, "Deployment", name)["spec"]["template"]["spec"]
}

/// The release adds a route rule to a Service of the render and a new
/// NetworkPolicy. The live route has the defaults of the Gateway API: its
/// rule stays the same rule. The record has the added rule with its path.
#[tokio::test]
async fn a_new_route_rule_and_a_new_network_policy_are_applied() {
    let f = guarded_installation();
    let s = start(f.clone(), vec![target("magi", "magi", "magi", "magi", None, None)], 5, 0).await;
    let op = token("operator");
    let mut objs = guarded_objects();
    *find_mut(&mut objs, "HTTPRoute", "magi") = rendered_route("magi", &[("/rpc/CredentialsService/", "credentials"), ("/", "magi")]);
    objs.push(rendered_policy("credentials", "magi"));
    let r = s.create_with(&op, &[("credentials", "credentials:2"), ("magi", "magi:2")], Some(list_of(objs))).await.unwrap();
    let r = s.wait(&op, &r.id, LONG).await;
    assert_eq!(r.status, "succeeded", "{r:?}");
    assert_eq!(r.applied.as_deref().unwrap(), [
        "changed ConfigMap/release-targets", "created Deployment/credentials", "created Service/credentials", "changed Deployment/magi",
        "changed HTTPRoute/magi", "HTTPRoute/magi: added the rule /rpc/CredentialsService/ (Service credentials)", "created NetworkPolicy/credentials",
    ]);
    let rules = f.object("HTTPRoute/magi/magi")["spec"]["rules"].clone();
    assert_eq!(rules[0]["backendRefs"][0]["name"], "credentials");
    assert_eq!(rules.as_array().unwrap().len(), 2);
    assert_eq!(f.image("credentials"), "credentials:2");
}

/// Each guard refuses the render before any change. The message names the
/// object and the field, and tells the person to apply it by hand. The
/// render without the edit passes (the tests above).
#[tokio::test]
async fn a_render_that_asks_for_more_fails_before_any_change() {
    fn case(edit: fn(&mut Vec<Value>), want: &'static str) -> (fn(&mut Vec<Value>), &'static str) {
        (edit, want)
    }
    let cases = vec![
        case(|o| pod(o, "credentials")["containers"][0]["securityContext"]["privileged"] = json!(true),
            "Deployment/credentials: spec.template.spec.containers[credentials].securityContext.privileged is true"),
        case(|o| pod(o, "credentials")["containers"][0]["securityContext"]["allowPrivilegeEscalation"] = json!(true),
            "Deployment/credentials: spec.template.spec.containers[credentials].securityContext.allowPrivilegeEscalation is true or not set"),
        case(|o| pod(o, "credentials")["containers"][0]["securityContext"]["capabilities"]["add"] = json!(["NET_BIND_SERVICE", "SYS_ADMIN"]),
            "Deployment/credentials: spec.template.spec.containers[credentials].securityContext.capabilities.add has SYS_ADMIN; a release adds only NET_BIND_SERVICE"),
        case(|o| pod(o, "credentials")["volumes"].as_array_mut().unwrap().push(json!({"name": "node", "hostPath": {"path": "/"}})),
            "Deployment/credentials: spec.template.spec.volumes[node].hostPath is a path of the node"),
        case(|o| pod(o, "credentials")["hostNetwork"] = json!(true), "Deployment/credentials: spec.template.spec.hostNetwork is true"),
        case(|o| pod(o, "credentials")["hostPID"] = json!(true), "Deployment/credentials: spec.template.spec.hostPID is true"),
        case(|o| pod(o, "credentials")["hostIPC"] = json!(true), "Deployment/credentials: spec.template.spec.hostIPC is true"),
        case(|o| pod(o, "credentials")["containers"][0]["ports"] = json!([{"name": "http", "containerPort": 8080, "hostPort": 80}]),
            "Deployment/credentials: spec.template.spec.containers[credentials].ports[0].hostPort is 80"),
        case(|o| pod(o, "credentials")["serviceAccountName"] = json!("release"),
            "Deployment/credentials: spec.template.spec.serviceAccountName is \"release\"; a new Deployment has only \"default\""),
        case(|o| pod(o, "magi")["serviceAccountName"] = json!("release"),
            "Deployment/magi: spec.template.spec.serviceAccountName is \"release\"; the live object has \"default\""),
        case(|o| pod(o, "credentials")["automountServiceAccountToken"] = json!(true),
            "Deployment/credentials: spec.template.spec.automountServiceAccountToken is true or not set (Kubernetes mounts the token); a new Deployment does not mount it"),
        case(|o| { pod(o, "magi").as_object_mut().unwrap().remove("automountServiceAccountToken"); },
            "Deployment/magi: spec.template.spec.automountServiceAccountToken is true or not set (Kubernetes mounts the token); the live object does not mount the token"),
        case(|o| find_mut(o, "NetworkPolicy", "corndogs")["spec"]["ingress"][0]["from"][0]["podSelector"]["matchLabels"]["app.kubernetes.io/name"] = json!("magi"),
            "NetworkPolicy/corndogs: spec.ingress[0].from[0].podSelector.matchLabels.app.kubernetes.io/name differs from the live object; a release does not change a NetworkPolicy"),
        case(|o| o.retain(|x| x["kind"] != "NetworkPolicy"),
            "NetworkPolicy/corndogs: the render no longer has it; a release does not drop a NetworkPolicy"),
        case(|o| *find_mut(o, "HTTPRoute", "magi") = rendered_route("magi", &[("/", "credentials")]),
            "HTTPRoute/magi: spec.rules[0] (/) of the live object is changed, dropped, or in an other order in the render"),
        case(|o| find_mut(o, "HTTPRoute", "magi")["spec"]["hostnames"].as_array_mut().unwrap().push(json!("admin.example.local")),
            "HTTPRoute/magi: spec.hostnames has the new hostname admin.example.local"),
        case(|o| find_mut(o, "HTTPRoute", "magi")["spec"]["parentRefs"].as_array_mut().unwrap().push(json!({"name": "public", "namespace": "gw"})),
            "HTTPRoute/magi: spec.parentRefs[1] is new (gw public)"),
        // A dropped list is a change too: the rendered fields are a subset
        // of the live route, but a forced apply removes the live list.
        case(|o| { find_mut(o, "HTTPRoute", "magi")["spec"].as_object_mut().unwrap().remove("hostnames"); },
            "HTTPRoute/magi: spec.hostnames of the live object is not in the render; with no hostnames, the route answers each hostname of the listener"),
        case(|o| {
            *find_mut(o, "HTTPRoute", "magi") = rendered_route("magi", &[("/rpc/CredentialsService/", "credentials"), ("/", "magi")]);
            find_mut(o, "HTTPRoute", "magi")["spec"].as_object_mut().unwrap().remove("hostnames");
        }, "HTTPRoute/magi: spec.hostnames of the live object is not in the render"),
        case(|o| { find_mut(o, "HTTPRoute", "magi")["spec"].as_object_mut().unwrap().remove("parentRefs"); },
            "HTTPRoute/magi: spec.parentRefs[0] (gw gw section http) of the live object is not in the render"),
        case(|o| find_mut(o, "HTTPRoute", "magi")["spec"]["parentRefs"][0]["sectionName"] = json!("https"),
            "HTTPRoute/magi: spec.parentRefs[0] is new (gw gw section https); HTTPRoute/magi: spec.parentRefs[0] (gw gw section http) of the live object is not in the render"),
        case(|o| *find_mut(o, "HTTPRoute", "magi") = rendered_route("magi", &[("/admin/", "release"), ("/", "magi")]),
            "HTTPRoute/magi: spec.rules[0] (/admin/) is a new rule with the backend Service magi/release, which is not a Service of the render"),
        case(|o| o.push(rendered_route("public", &[("/", "credentials")])),
            "HTTPRoute/public: spec.parentRefs is new; a new HTTPRoute makes services public"),
    ];
    let op = token("operator");
    for (edit, want) in cases {
        let f = guarded_installation();
        let s = start(f.clone(), vec![target("magi", "magi", "magi", "magi", None, None)], 5, 0).await;
        let mut objs = guarded_objects();
        edit(&mut objs);
        let r = s.create_with(&op, &[("credentials", "credentials:2"), ("magi", "magi:2")], Some(list_of(objs))).await.unwrap();
        let r = s.wait(&op, &r.id, LONG).await;
        assert_eq!(r.status, "failed", "{want}: {r:?}");
        for it in &r.items {
            let m = it.message.as_deref().unwrap();
            assert_eq!(it.status, "failed", "{want}");
            assert!(m.starts_with("not applied: the render asks for more than the installation gives: "), "{m}");
            assert!(m.contains(want) && m.contains("Nothing was changed"), "want {want:?} in {m}");
            assert!(m.ends_with("apply it by hand (deploy/README.md)"), "{m}");
            assert!(!m.contains("has NET_BIND_SERVICE"), "{m}");
        }
        assert!(f.log.lock().unwrap().is_empty(), "{want}: {:?}", f.log.lock().unwrap());
        assert_eq!(f.image("magi"), "magi:1");
        assert!(!f.objects.lock().unwrap().contains_key("Deployment/magi/credentials"), "{want}");
        assert_eq!(f.object("HTTPRoute/magi/magi"), live_route(&[("/", "magi")]), "{want}");
        assert_eq!(r.applied, None, "{want}");
    }
}

/// The NetworkPolicy search of render.py: one rule with `from` and
/// `ports`, and no egress. The live object has the defaults of the API
/// server: the protocol of the port.
fn search_policy(live: bool) -> Value {
    let mut o = rendered_policy("search", "magi");
    o["spec"]["policyTypes"] = json!(["Ingress", "Egress"]);
    o["spec"]["ingress"][0]["ports"] = json!([{"port": 8080}]);
    if live {
        o["spec"]["ingress"][0]["ports"][0]["protocol"] = json!("TCP");
    }
    o
}

/// A render that drops a field of an existing NetworkPolicy loosens it:
/// its rules are atomic lists, and a forced apply replaces them. The
/// release refuses it before any change, also when the other objects of
/// the render are new. The same policy with only the defaults left out
/// passes, and the release does not apply it.
#[tokio::test]
async fn a_render_that_drops_a_field_of_a_network_policy_fails_before_any_change() {
    let op = token("operator");
    let run = |edit: fn(&mut Value)| {
        let op = op.clone();
        async move {
            let f = guarded_installation();
            f.put(search_policy(true));
            let s = start(f.clone(), vec![target("magi", "magi", "magi", "magi", None, None)], 5, 0).await;
            let mut objs = guarded_objects();
            let mut search = search_policy(false);
            edit(&mut search);
            objs.push(search);
            let r = s.create_with(&op, &[("credentials", "credentials:2"), ("magi", "magi:2")], Some(list_of(objs))).await.unwrap();
            let r = s.wait(&op, &r.id, LONG).await;
            (f, r)
        }
    };

    let (f, r) = run(|_| {}).await;
    assert_eq!(r.status, "succeeded", "{r:?}");
    assert!(!r.applied.as_deref().unwrap().iter().any(|a| a.contains("NetworkPolicy")), "{:?}", r.applied);
    assert!(!f.log.lock().unwrap().iter().any(|l| l.contains("NetworkPolicy")), "{:?}", f.log.lock().unwrap());
    assert_eq!(f.object("NetworkPolicy/magi/search"), search_policy(true));

    // The order of policyTypes does not count: the policy is the live one.
    let (f, r) = run(|o| o["spec"]["policyTypes"] = json!(["Egress", "Ingress"])).await;
    assert_eq!(r.status, "succeeded", "{r:?}");
    assert!(!r.applied.as_deref().unwrap().iter().any(|a| a.contains("NetworkPolicy")), "{:?}", r.applied);
    assert!(!f.log.lock().unwrap().iter().any(|l| l.contains("NetworkPolicy")), "{:?}", f.log.lock().unwrap());
    assert_eq!(f.object("NetworkPolicy/magi/search"), search_policy(true));

    fn case(edit: fn(&mut Value), want: &'static str) -> (fn(&mut Value), &'static str) {
        (edit, want)
    }
    let cases = vec![
        case(|o| { o["spec"]["ingress"][0].as_object_mut().unwrap().remove("ports"); },
            "NetworkPolicy/search: spec.ingress[0].ports of the live object is not in the render; a release does not change a NetworkPolicy"),
        case(|o| { o["spec"]["ingress"][0].as_object_mut().unwrap().remove("from"); },
            "NetworkPolicy/search: spec.ingress[0].from of the live object is not in the render; a release does not change a NetworkPolicy"),
        // Without the field, Kubernetes gives only Ingress: the egress of
        // the pod is open.
        case(|o| { o["spec"].as_object_mut().unwrap().remove("policyTypes"); },
            "NetworkPolicy/search: spec.policyTypes of the live object is not in the render; a release does not change a NetworkPolicy"),
    ];
    for (edit, want) in cases {
        let (f, r) = run(edit).await;
        assert_eq!(r.status, "failed", "{want}: {r:?}");
        for it in &r.items {
            let m = it.message.as_deref().unwrap();
            assert_eq!(it.status, "failed", "{want}");
            assert!(m.starts_with("not applied: the render asks for more than the installation gives: "), "{m}");
            assert!(m.contains(want) && m.contains("Nothing was changed"), "want {want:?} in {m}");
            assert!(m.ends_with("apply it by hand (deploy/README.md)"), "{m}");
        }
        assert!(f.log.lock().unwrap().is_empty(), "{want}: {:?}", f.log.lock().unwrap());
        assert_eq!(f.object("NetworkPolicy/magi/search"), search_policy(true), "{want}");
        assert!(!f.objects.lock().unwrap().contains_key("Deployment/magi/credentials"), "{want}");
        assert_eq!(r.applied, None, "{want}");
    }
}

/// The guard of the NetworkPolicies needs the list of the installation. A
/// list that fails is not an empty list: the release fails before any
/// change with the cause.
#[tokio::test]
async fn a_failed_list_of_the_network_policies_stops_the_release() {
    let mut f = guarded_installation();
    f.lists_down = true;
    let s = start(f.clone(), vec![target("magi", "magi", "magi", "magi", None, None)], 5, 0).await;
    let op = token("operator");
    let r = s.create_with(&op, &[("credentials", "credentials:2"), ("magi", "magi:2")], Some(list_of(guarded_objects()))).await.unwrap();
    let r = s.wait(&op, &r.id, LONG).await;
    assert_eq!(r.status, "failed");
    let m = r.items[0].message.as_deref().unwrap();
    assert_eq!(m, "not applied: list the NetworkPolicies in namespace magi: the server is currently unable to handle the request. Nothing was changed");
    assert!(f.log.lock().unwrap().is_empty());
}
