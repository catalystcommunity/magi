//! Magi release controller: applies images to Kubernetes Deployments, checks
//! health, and rolls back a failed release.

pub mod api;
pub mod auth;
pub mod cluster;
pub mod config;
pub mod controller;
pub mod render;
pub mod server;
pub mod store;
pub mod watch;

/// Unix time in milliseconds.
pub fn now_ms() -> u64 {
    std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .map(|d| d.as_millis() as u64)
        .unwrap_or(0)
}

/// Makes ring the crypto provider of rustls for the process. reqwest has
/// TLS for the JWKS of linkchain (auth::HttpFetch), and then each reqwest
/// client needs a provider: without one, building a client panics. The
/// reqwest feature with a provider is not used because it also names quinn,
/// which is not in the offline cargo cache. A second call does nothing.
pub fn install_tls_provider() {
    let _ = rustls::crypto::ring::default_provider().install_default();
}

/// The least number of worker threads of the runtime. The runtime takes
/// one thread for each CPU, and the CPU limit of the pod (500m) gives one
/// CPU: then one task that blocks for a moment stops all answers, also the
/// answer to the readiness probe.
pub const MIN_WORKER_THREADS: usize = 4;

/// The number of worker threads of the runtime on `cpus` CPUs.
pub fn worker_threads(cpus: usize) -> usize {
    cpus.max(MIN_WORKER_THREADS)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_cpu_limit_does_not_leave_one_worker_thread() {
        assert_eq!(worker_threads(1), MIN_WORKER_THREADS);
        assert_eq!(worker_threads(0), MIN_WORKER_THREADS);
        assert_eq!(worker_threads(16), 16);
    }
}
