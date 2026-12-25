//! Process settings and the targets file.

use std::collections::HashMap;
use std::path::{Path, PathBuf};
use std::sync::{Arc, RwLock};
use std::time::Duration;

use serde::{Deserialize, Serialize};

use crate::api::Target;

/// One configured target. Fields other than the contract `Target` fields
/// stay local to the controller.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct TargetConfig {
    pub name: String,
    pub namespace: String,
    pub deployment: String,
    pub container: String,
    pub health_path: Option<String>,
    pub health_port: Option<u64>,
    /// Time limit of one health probe in seconds (default 10).
    #[serde(default)]
    pub health_timeout_seconds: Option<u64>,
    /// Rollout timeout in seconds.
    pub timeout_seconds: Option<u64>,
    /// Stabilization window in seconds.
    pub stabilize_seconds: Option<u64>,
    /// Arguments of a preflight run: before the controller changes the
    /// Deployment, it runs the new image once with these arguments, in a
    /// pod with the pod spec of the Deployment. Exit code 0 passes.
    #[serde(default)]
    pub preflight_args: Option<Vec<String>>,
    /// Time limit of the preflight run in seconds (default 120).
    #[serde(default)]
    pub preflight_timeout_seconds: Option<u64>,
    /// The Deployment of this controller. A release rolls it out last,
    /// and the new process finishes the release (`Worker::finish_self`).
    #[serde(default)]
    pub controller: bool,
}

impl TargetConfig {
    pub fn to_api(&self) -> Target {
        Target {
            name: self.name.clone(),
            namespace: self.namespace.clone(),
            deployment: self.deployment.clone(),
            container: self.container.clone(),
            health_path: self.health_path.clone(),
            health_port: self.health_port,
            image: None,
        }
    }
}

#[derive(Deserialize)]
#[serde(untagged)]
enum TargetsFile {
    Wrapped { targets: Vec<TargetConfig> },
    List(Vec<TargetConfig>),
}

/// Parses YAML or JSON: either a list of targets or `{targets: [...]}`.
pub fn parse_targets(text: &str) -> anyhow::Result<Vec<TargetConfig>> {
    let ts = match serde_yaml::from_str::<TargetsFile>(text)? {
        TargetsFile::Wrapped { targets } | TargetsFile::List(targets) => targets,
    };
    let mut seen = std::collections::HashSet::new();
    for t in &ts {
        for (k, v) in [("name", &t.name), ("namespace", &t.namespace), ("deployment", &t.deployment), ("container", &t.container)] {
            anyhow::ensure!(!v.is_empty(), "target {:?}: {k} is required", t.name);
        }
        anyhow::ensure!(seen.insert(t.name.clone()), "target {:?} is listed twice", t.name);
        if let Some(a) = &t.preflight_args {
            anyhow::ensure!(!a.is_empty(), "target {:?}: preflight_args must not be empty", t.name);
        }
        if let Some(p) = &t.health_path {
            anyhow::ensure!(p.starts_with('/'), "target {:?}: health_path must start with /", t.name);
        }
        anyhow::ensure!(t.health_timeout_seconds != Some(0), "target {:?}: health_timeout_seconds must be more than 0", t.name);
    }
    anyhow::ensure!(ts.iter().filter(|t| t.controller).count() <= 1, "only one target can be the controller");
    Ok(ts)
}

pub fn load_targets(path: &Path) -> anyhow::Result<Vec<TargetConfig>> {
    let text = std::fs::read_to_string(path)
        .map_err(|e| anyhow::anyhow!("targets file {}: {e}", path.display()))?;
    parse_targets(&text)
}

/// Targets by name.
pub type TargetMap = HashMap<String, TargetConfig>;

pub fn target_map(ts: Vec<TargetConfig>) -> TargetMap {
    ts.into_iter().map(|t| (t.name.clone(), t)).collect()
}

/// The targets of the targets file. The file is a mount of the ConfigMap
/// release-targets, and a release can change that ConfigMap. Each read
/// reads the file again, so a new target needs no restart. A file that
/// cannot be read or parsed keeps the targets of the last good read.
pub struct Targets {
    path: Option<PathBuf>,
    state: RwLock<(String, Arc<TargetMap>)>,
}

impl Targets {
    /// Targets that do not change (tests).
    pub fn fixed(ts: Vec<TargetConfig>) -> Self {
        Targets { path: None, state: RwLock::new((String::new(), Arc::new(target_map(ts)))) }
    }

    /// Reads the file; it must be good at start.
    pub fn load(path: &Path) -> anyhow::Result<Self> {
        let text = std::fs::read_to_string(path)
            .map_err(|e| anyhow::anyhow!("targets file {}: {e}", path.display()))?;
        let map = target_map(parse_targets(&text)?);
        Ok(Targets { path: Some(path.to_path_buf()), state: RwLock::new((text, Arc::new(map))) })
    }

    /// The targets now.
    pub fn get(&self) -> Arc<TargetMap> {
        if let Some(path) = &self.path {
            match std::fs::read_to_string(path) {
                Ok(text) if text != self.state.read().unwrap().0 => match parse_targets(&text) {
                    Ok(ts) => {
                        tracing::info!(file = %path.display(), targets = ts.len(), "targets file changed");
                        *self.state.write().unwrap() = (text, Arc::new(target_map(ts)));
                    }
                    Err(e) => tracing::warn!(file = %path.display(), error = %format!("{e:#}"), "targets file changed and is not valid; the old targets stay"),
                },
                Ok(_) => {}
                Err(e) => tracing::warn!(file = %path.display(), error = %e, "read the targets file; the old targets stay"),
            }
        }
        self.state.read().unwrap().1.clone()
    }
}

#[derive(Debug, Clone)]
pub struct Settings {
    pub listen: String,
    pub targets: PathBuf,
    pub data: PathBuf,
    pub timeout: Duration,
    pub stabilize: Duration,
    pub health_via_proxy: bool,
    pub kube_context: Option<String>,
    /// The name of the pod of this process. The new process of a release
    /// of the controller reads its own image from it.
    pub pod_name: Option<String>,
    /// The watch: the namespace, the CloudNativePG cluster of the
    /// database, and the label (name, value) of the pods of the services.
    pub watch_namespace: Option<String>,
    pub watch_database: Option<String>,
    pub watch_services: Option<(String, String)>,
    /// A database instance that is not ready for this long is restarted.
    pub database_restart_after: Duration,
    /// A service that is not ready for this long is restarted.
    pub service_restart_after: Duration,
    /// A workload that is not ready this long after the restart is
    /// "unhealthy".
    pub give_up_after: Duration,
}

impl Settings {
    /// Reads `--name value` / `--name=value` flags. Each flag defaults to its
    /// environment variable.
    pub fn from_args(args: &[String]) -> anyhow::Result<Self> {
        let get = |flag: &str, env: &str| -> Option<String> {
            let long = format!("--{flag}");
            let mut it = args.iter();
            while let Some(a) = it.next() {
                if *a == long {
                    return it.next().cloned();
                }
                if let Some(v) = a.strip_prefix(&format!("{long}=")) {
                    return Some(v.to_string());
                }
            }
            std::env::var(env).ok().filter(|v| !v.is_empty())
        };
        let secs = |flag: &str, env: &str, def: u64| -> anyhow::Result<Duration> {
            Ok(Duration::from_secs(match get(flag, env) {
                Some(v) => v.parse().map_err(|_| anyhow::anyhow!("{env}: expected seconds"))?,
                None => def,
            }))
        };
        let mut listen = get("listen", "MAGI_LISTEN").unwrap_or_else(|| ":8080".into());
        if listen.starts_with(':') {
            listen = format!("0.0.0.0{listen}");
        }
        let health = get("health", "MAGI_RELEASE_HEALTH").unwrap_or_else(|| "direct".into());
        anyhow::ensure!(health == "direct" || health == "proxy", "MAGI_RELEASE_HEALTH: direct or proxy");
        // MAGI_RELEASE_DATABASE is namespace/cluster. MAGI_RELEASE_SERVICES
        // is namespace/label=value.
        let split = |env: &str, v: String| -> anyhow::Result<(String, String)> {
            match v.split_once('/') {
                Some((ns, rest)) if !ns.is_empty() && !rest.is_empty() => Ok((ns.to_string(), rest.to_string())),
                _ => anyhow::bail!("{env}: expected namespace/name"),
            }
        };
        let database = get("database", "MAGI_RELEASE_DATABASE").map(|v| split("MAGI_RELEASE_DATABASE", v)).transpose()?;
        let services = get("services", "MAGI_RELEASE_SERVICES").map(|v| split("MAGI_RELEASE_SERVICES", v)).transpose()?;
        let watch_services = match &services {
            Some((_, l)) => match l.split_once('=') {
                Some((k, v)) if !k.is_empty() && !v.is_empty() => Some((k.to_string(), v.to_string())),
                _ => anyhow::bail!("MAGI_RELEASE_SERVICES: expected namespace/label=value"),
            },
            None => None,
        };
        if let (Some((a, _)), Some((b, _))) = (&database, &services) {
            anyhow::ensure!(a == b, "MAGI_RELEASE_DATABASE and MAGI_RELEASE_SERVICES must name one namespace");
        }
        let watch_namespace = database.as_ref().or(services.as_ref()).map(|(ns, _)| ns.clone());
        Ok(Settings {
            listen,
            watch_namespace,
            watch_database: database.map(|(_, name)| name),
            watch_services,
            database_restart_after: secs("database-restart-after", "MAGI_RELEASE_DATABASE_RESTART_AFTER", 90)?,
            service_restart_after: secs("service-restart-after", "MAGI_RELEASE_SERVICE_RESTART_AFTER", 180)?,
            give_up_after: secs("give-up-after", "MAGI_RELEASE_GIVE_UP_AFTER", 600)?,
            targets: get("targets", "MAGI_RELEASE_TARGETS").unwrap_or_else(|| "/etc/magi/release/targets.yaml".into()).into(),
            data: get("data", "MAGI_RELEASE_DATA").unwrap_or_else(|| "/var/lib/magi-release".into()).into(),
            timeout: secs("timeout", "MAGI_RELEASE_TIMEOUT", 180)?,
            stabilize: secs("stabilize", "MAGI_RELEASE_STABILIZE", 20)?,
            health_via_proxy: health == "proxy",
            kube_context: get("kube-context", "MAGI_KUBE_CONTEXT"),
            // Kubernetes sets HOSTNAME to the name of the pod.
            pod_name: get("pod-name", "MAGI_RELEASE_POD").or_else(|| std::env::var("HOSTNAME").ok().filter(|v| !v.is_empty())),
        })
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn parses_both_forms() {
        let y = "targets:\n- {name: web, namespace: magi, deployment: web, container: web, health_path: /healthz, health_port: 8080}\n";
        let t = parse_targets(y).unwrap();
        assert_eq!(t[0].health_port, Some(8080));
        let j = r#"[{"name":"a","namespace":"n","deployment":"d","container":"c"}]"#;
        assert_eq!(parse_targets(j).unwrap()[0].name, "a");
        assert!(parse_targets(r#"[{"name":"a","namespace":"n","deployment":"d","container":"c"},{"name":"a","namespace":"n","deployment":"d","container":"c"}]"#).is_err());
        assert!(parse_targets(r#"[{"name":"a","namespace":"","deployment":"d","container":"c"}]"#).is_err());
        let both = r#"[{"name":"a","namespace":"n","deployment":"a","container":"c","controller":true},{"name":"b","namespace":"n","deployment":"b","container":"c","controller":true}]"#;
        assert_eq!(parse_targets(both).unwrap_err().to_string(), "only one target can be the controller");
        let one = parse_targets(r#"[{"name":"release","namespace":"n","deployment":"release","container":"release","controller":true}]"#).unwrap();
        assert!(one[0].controller);
    }

    #[test]
    fn parses_the_health_timeout() {
        let t = parse_targets(r#"[{"name":"a","namespace":"n","deployment":"d","container":"c","health_timeout_seconds":20}]"#).unwrap();
        assert_eq!(t[0].health_timeout_seconds, Some(20));
        let t = parse_targets(r#"[{"name":"a","namespace":"n","deployment":"d","container":"c"}]"#).unwrap();
        assert_eq!(t[0].health_timeout_seconds, None);
        let zero = parse_targets(r#"[{"name":"a","namespace":"n","deployment":"d","container":"c","health_timeout_seconds":0}]"#).unwrap_err();
        assert_eq!(zero.to_string(), r#"target "a": health_timeout_seconds must be more than 0"#);
    }

    /// A change of the file (a new ConfigMap) is read at the next use, with
    /// no restart. A broken file keeps the targets of the last good read.
    #[test]
    fn the_targets_file_is_read_again_when_it_changes() {
        let dir = std::env::temp_dir().join(format!("magi-release-targets-{}", std::process::id()));
        std::fs::create_dir_all(&dir).unwrap();
        let path = dir.join("targets.json");
        let one = r#"[{"name":"magi","namespace":"n","deployment":"magi","container":"magi"}]"#;
        std::fs::write(&path, one).unwrap();
        let t = Targets::load(&path).unwrap();
        assert_eq!(t.get().keys().collect::<Vec<_>>(), ["magi"]);
        let two = r#"[{"name":"magi","namespace":"n","deployment":"magi","container":"magi"},{"name":"credentials","namespace":"n","deployment":"credentials","container":"credentials"}]"#;
        std::fs::write(&path, two).unwrap();
        let mut names: Vec<_> = t.get().keys().cloned().collect();
        names.sort();
        assert_eq!(names, ["credentials", "magi"]);
        std::fs::write(&path, "[{").unwrap();
        assert_eq!(t.get().len(), 2);
        std::fs::remove_file(&path).unwrap();
        assert_eq!(t.get().len(), 2);
        std::fs::remove_dir_all(&dir).unwrap();
    }

    #[test]
    fn watch_settings() {
        let args = |v: &[&str]| v.iter().map(|s| s.to_string()).collect::<Vec<_>>();
        let s = Settings::from_args(&args(&["--database", "magi/magi-db", "--services", "magi/app.kubernetes.io/part-of=magi"])).unwrap();
        assert_eq!(s.watch_namespace.as_deref(), Some("magi"));
        assert_eq!(s.watch_database.as_deref(), Some("magi-db"));
        assert_eq!(s.watch_services, Some(("app.kubernetes.io/part-of".to_string(), "magi".to_string())));
        assert!(Settings::from_args(&args(&["--database", "magi-db"])).is_err());
        assert!(Settings::from_args(&args(&["--services", "magi/part-of"])).is_err());
        assert!(Settings::from_args(&args(&["--database", "a/db", "--services", "b/k=v"])).is_err());
    }
}
