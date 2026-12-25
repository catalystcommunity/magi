#![allow(dead_code)]
//! Shared test helpers: a server on a random port and a CBOR client.

use std::sync::Arc;
use std::time::Duration;

use magi_release::api;
use magi_release::auth::{Fetch, FetchFuture, Linkchain, Verifier};
use magi_release::config::TargetConfig;
use magi_release::controller::{App, Cluster, ClusterImages, Worker, is_terminal};
use magi_release::server::{Server, router};
use magi_release::store::Store;

pub fn vector() -> serde_json::Value {
    serde_json::from_str(include_str!("../../../../lib/authn-rs/testdata/authn-vector.json")).unwrap()
}

/// The interop fixture of linkchain (lib/authn-rs/README.md).
pub fn linkchain_fixture() -> serde_json::Value {
    serde_json::from_str(include_str!("../../../../lib/authn-rs/testdata/linkchain-tokens.json")).unwrap()
}

pub fn linkchain_token(name: &str) -> String {
    linkchain_fixture()["tokens"][name].as_str().unwrap().to_string()
}

/// Gives the JWKS of the vector, as linkchain gives it.
struct VectorJwks(Vec<u8>);

impl Fetch for VectorJwks {
    fn get<'a>(&'a self, _url: &'a str) -> FetchFuture<'a> {
        let body = self.0.clone();
        Box::pin(async move { Ok(body) })
    }
}

/// The verifier of the linkchain tokens of the vector
/// (primitives/release/testdata/gen).
pub async fn vector_verifier() -> Verifier {
    let v = vector();
    let fetch = Arc::new(VectorJwks(v["jwks"].to_string().into_bytes()));
    let now = (magi_release::now_ms() / 1000) as i64;
    let l = Linkchain::new(v["issuer"].as_str().unwrap(), "https://linkchain.example.local/jwks/magi.json", fetch, now).await.unwrap();
    Verifier { linkchain: Some(Arc::new(l)) }
}

/// Serves the JWKS of the linkchain fixture over HTTP on a loopback port.
/// Gives its URL and the number of requests.
pub async fn serve_jwks() -> (String, Arc<std::sync::atomic::AtomicUsize>) {
    let n = Arc::new(std::sync::atomic::AtomicUsize::new(0));
    let jwks = linkchain_fixture()["jwks"].to_string();
    let count = n.clone();
    let app = axum::Router::new().route(
        "/jwks/magi.json",
        axum::routing::get(move || {
            count.fetch_add(1, std::sync::atomic::Ordering::SeqCst);
            let body = jwks.clone();
            async move { ([(axum::http::header::CONTENT_TYPE, "application/json")], body) }
        }),
    );
    let l = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
    let url = format!("http://{}/jwks/magi.json", l.local_addr().unwrap());
    tokio::spawn(async move { axum::serve(l, app).await.unwrap() });
    (url, n)
}

pub fn token(name: &str) -> String {
    vector()[name].as_str().unwrap().to_string()
}

pub struct Running {
    pub base: String,
    pub http: reqwest::Client,
    pub _dir: tempfile::TempDir,
    pub incidents: Arc<magi_release::watch::Incidents>,
}

/// Starts the controller with `cluster`. Durations are in seconds.
pub async fn start<C: Cluster + Clone>(cluster: C, targets: Vec<TargetConfig>, timeout: u64, stabilize: u64) -> Running {
    start_with(cluster, targets, timeout, stabilize, None, "unknown").await
}

/// `start` with the calls of the API that act on the cluster, and the
/// image of the controller.
pub async fn start_with<C: Cluster + Clone>(cluster: C, targets: Vec<TargetConfig>, timeout: u64, stabilize: u64, operator: Option<Arc<dyn magi_release::watch::Operator>>, image: &str) -> Running {
    let dir = tempfile::tempdir().unwrap();
    let store = Store::open(dir.path()).unwrap();
    start_on(dir, store, cluster, targets, timeout, stabilize, operator, image).await
}

/// `start_with` on a store that the test made in `dir`, for example a store
/// on a slow disk.
pub async fn start_on<C: Cluster + Clone>(dir: tempfile::TempDir, store: Store, cluster: C, targets: Vec<TargetConfig>, timeout: u64, stabilize: u64, operator: Option<Arc<dyn magi_release::watch::Operator>>, image: &str) -> Running {
    start_full(dir, store, cluster, targets, timeout, stabilize, operator, image, vector_verifier().await).await
}

/// `start` with the verifier `v`.
pub async fn start_verifier<C: Cluster + Clone>(cluster: C, targets: Vec<TargetConfig>, v: Verifier) -> Running {
    let dir = tempfile::tempdir().unwrap();
    let store = Store::open(dir.path()).unwrap();
    start_full(dir, store, cluster, targets, 5, 0, None, "unknown", v).await
}

#[allow(clippy::too_many_arguments)]
async fn start_full<C: Cluster + Clone>(dir: tempfile::TempDir, store: Store, cluster: C, targets: Vec<TargetConfig>, timeout: u64, stabilize: u64, operator: Option<Arc<dyn magi_release::watch::Operator>>, image: &str, v: Verifier) -> Running {
    let store = Arc::new(store);
    let targets = Arc::new(magi_release::config::Targets::fixed(targets));
    let images = Arc::new(ClusterImages(cluster.clone()));
    let (tx, rx) = tokio::sync::mpsc::unbounded_channel();
    let w = Worker { store: store.clone(), targets: targets.clone(), cluster, timeout: Duration::from_secs(timeout), stabilize: Duration::from_secs(stabilize) };
    tokio::spawn(w.run(rx));
    let incidents = Arc::new(magi_release::watch::Incidents::open(None).unwrap());
    let srv = Arc::new(Server { app: App { store, targets, queue: tx, incidents: incidents.clone(), operator, controller_image: image.into(), images: Some(images) }, verifier: Some(v) });
    magi_release::install_tls_provider();
    let l = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
    let base = format!("http://{}", l.local_addr().unwrap());
    tokio::spawn(async move { axum::serve(l, router(srv)).await.unwrap() });
    Running { base, http: reqwest::Client::new(), _dir: dir, incidents }
}

impl Running {
    /// Returns the CBOR body, or (status, JSON error body).
    pub async fn call(&self, tok: &str, op: &str, body: Vec<u8>) -> Result<Vec<u8>, (u16, serde_json::Value)> {
        let r = self.http.post(format!("{}/rpc/ReleaseService/{op}", self.base))
            .header("Content-Type", "application/cbor").bearer_auth(tok).body(body).send().await.unwrap();
        let status = r.status().as_u16();
        let b = r.bytes().await.unwrap().to_vec();
        if status == 200 { Ok(b) } else { Err((status, serde_json::from_slice(&b).unwrap())) }
    }

    pub async fn create(&self, tok: &str, images: &[(&str, &str)]) -> Result<api::Release, (u16, serde_json::Value)> {
        self.create_with(tok, images, None).await
    }

    /// `create` with the render of the released commit.
    pub async fn create_with(&self, tok: &str, images: &[(&str, &str)], manifests: Option<String>) -> Result<api::Release, (u16, serde_json::Value)> {
        let req = api::CreateReleaseRequest {
            images: images.iter().map(|(t, i)| api::TargetImage { target: t.to_string(), image: i.to_string() }).collect(),
            reason: Some("test".into()),
            manifests,
        };
        self.call(tok, "create", api::encode_create_release_request(&req).unwrap()).await.map(|b| api::decode_release(&b).unwrap())
    }

    pub async fn get(&self, tok: &str, id: &str) -> api::Release {
        let b = self.call(tok, "get", api::encode_get_release_request(&api::GetReleaseRequest { id: id.into() }).unwrap()).await.unwrap();
        api::decode_release(&b).unwrap()
    }

    pub async fn wait(&self, tok: &str, id: &str, limit: Duration) -> api::Release {
        let end = std::time::Instant::now() + limit;
        loop {
            let r = self.get(tok, id).await;
            if is_terminal(&r.status) || std::time::Instant::now() > end {
                return r;
            }
            tokio::time::sleep(Duration::from_millis(200)).await;
        }
    }
}

pub fn target(name: &str, ns: &str, dep: &str, container: &str, path: Option<&str>, port: Option<u64>) -> TargetConfig {
    TargetConfig {
        name: name.into(), namespace: ns.into(), deployment: dep.into(), container: container.into(),
        health_path: path.map(Into::into), health_port: port, timeout_seconds: None, stabilize_seconds: None,
        health_timeout_seconds: None, preflight_args: None, preflight_timeout_seconds: None, controller: false,
    }
}
