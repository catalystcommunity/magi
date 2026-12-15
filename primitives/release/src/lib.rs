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
