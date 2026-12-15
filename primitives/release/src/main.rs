use std::sync::Arc;

use magi_release::auth;
use magi_release::cluster::{GuardSpec, KubeCluster, run_guard};
use magi_release::config::{Settings, Targets};
use magi_release::controller::{App, ClusterImages, Worker, is_terminal};
use magi_release::watch::{Blocking, Incidents, KubeWorkloads, Operator, Watch};
use magi_release::server::{Server, router};
use magi_release::store::Store;

fn main() -> anyhow::Result<()> {
    // The CPU limit of the pod sets available_parallelism, and with it the
    // number of worker threads; worker_threads keeps a minimum.
    let cpus = std::thread::available_parallelism().map_or(1, |n| n.get());
    tokio::runtime::Builder::new_multi_thread()
        .worker_threads(magi_release::worker_threads(cpus))
        .enable_all()
        .build()?
        .block_on(run())
}

async fn run() -> anyhow::Result<()> {
    tracing_subscriber::fmt().json().with_env_filter(
        tracing_subscriber::EnvFilter::try_from_default_env().unwrap_or_else(|_| "info".into()),
    ).init();
    let args: Vec<String> = std::env::args().skip(1).collect();
    // The guard pod of a rollout of the controller itself.
    if args.first().map(String::as_str) == Some("guard") {
        let spec: GuardSpec = serde_json::from_str(args.get(1).map(String::as_str).unwrap_or_default())?;
        let cluster = KubeCluster::connect(None, spec.via_proxy).await?;
        return run_guard(&cluster, &spec).await;
    }
    let cfg = Settings::from_args(&args)?;
    // Only one of the two linkchain variables stops the start, also with no
    // MAGI_AUTH_KEYS, as in lib/authn.
    let linkchain = auth::linkchain_env()?;
    if let Some((issuer, jwks)) = &linkchain {
        tracing::info!(issuer, jwks, "linkchain tokens for the audience magi");
    }
    let verifier = auth::load_service(&cfg.auth_keys, linkchain, auth::Jwks::new, (magi_release::now_ms() / 1000) as i64).await?;
    if verifier.is_none() {
        tracing::warn!("MAGI_AUTH_KEYS and MAGI_LINKCHAIN_ISSUER are empty; every call is rejected");
    }
    // The targets file is read again at each use (a release can change
    // the ConfigMap release-targets).
    let targets = Arc::new(Targets::load(&cfg.targets)?);
    let store = Arc::new(Store::open(&cfg.data)?);
    let mut cluster = KubeCluster::connect(cfg.kube_context.clone(), cfg.health_via_proxy).await?;
    cluster.pod_name = cfg.pod_name.clone();
    // The log and health-status tell which version runs, also during a
    // rollout of the controller itself.
    let controller_image = cluster.running_image(targets.get().values().find(|t| t.controller)).await;
    let incidents = Arc::new(Incidents::open(Some(&cfg.data))?);
    let mut operator: Option<Arc<dyn Operator>> = None;
    let watch = cfg.watch_namespace.clone().map(|namespace| {
        tracing::info!(namespace, database = ?cfg.watch_database, services = ?cfg.watch_services, "watch started");
        let k = KubeWorkloads { client: cluster.client.clone(), namespace, database: cfg.watch_database.clone(), services: cfg.watch_services.clone() };
        operator = Some(Arc::new(Blocking(k.clone())));
        let rules = Watch::new(cfg.database_restart_after, cfg.service_restart_after, cfg.give_up_after);
        let releases = store.clone();
        let releasing = move || releases.all().iter().any(|r| !is_terminal(&r.release.status));
        tokio::spawn(magi_release::watch::run(k, rules, incidents.clone(), std::time::Duration::from_secs(15), releasing))
    });
    let images = Arc::new(ClusterImages(cluster.clone()));
    let (tx, rx) = tokio::sync::mpsc::unbounded_channel();
    let worker = Worker { store: store.clone(), targets: targets.clone(), cluster, timeout: cfg.timeout, stabilize: cfg.stabilize };
    let worker = tokio::spawn(worker.run(rx));
    let server = Arc::new(Server { app: App { store, targets, queue: tx, incidents, operator, controller_image: controller_image.clone(), images: Some(images) }, verifier });
    let listener = tokio::net::TcpListener::bind(&cfg.listen).await?;
    tracing::info!(listen = %cfg.listen, image = %controller_image, "release controller started");
    axum::serve(listener, router(server)).with_graceful_shutdown(shutdown()).await?;
    // An interrupted release is restored at the next start.
    worker.abort();
    if let Some(w) = watch {
        w.abort();
    }
    tracing::info!("release controller stopped");
    Ok(())
}

/// PID 1 in a container gets no default SIGTERM action, so handle it.
async fn shutdown() {
    let mut term = tokio::signal::unix::signal(tokio::signal::unix::SignalKind::terminate()).expect("SIGTERM handler");
    tokio::select! {
        _ = term.recv() => {}
        _ = tokio::signal::ctrl_c() => {}
    }
}
