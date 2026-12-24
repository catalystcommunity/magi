//! Process settings. Each flag has an environment variable default.

use std::path::PathBuf;

use crate::linkchain::{ENV_CREDENTIAL_FILE, ENV_URL};

/// Where the proxy gets its token for Magi: the public URL of linkchain and
/// the linkchain credential file of the proxy.
#[derive(Debug, Clone, PartialEq)]
pub struct OwnToken {
    pub url: String,
    pub credential_file: PathBuf,
}

#[derive(Debug, Clone)]
pub struct Settings {
    /// The API (EgressService).
    pub listen: String,
    /// The proxy port for environments.
    pub proxy_listen: String,
    pub policy: PathBuf,
    pub ca_cert: PathBuf,
    pub ca_key: PathBuf,
    pub env_key: PathBuf,
    pub secrets_dir: Option<PathBuf>,
    pub upstream_ca: Option<PathBuf>,
    pub magi_url: Option<String>,
    pub magi_token: Option<OwnToken>,
    /// The SSH host key of the proxy (OpenSSH format). None turns SSH off.
    pub ssh_host_key: Option<PathBuf>,
}

/// `--name value` or `--name=value`, else the environment variable.
pub fn flag(args: &[String], name: &str, env: &str) -> Option<String> {
    let long = format!("--{name}");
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
}

fn addr(a: String) -> String {
    if a.starts_with(':') { format!("0.0.0.0{a}") } else { a }
}

impl Settings {
    pub fn from_args(args: &[String]) -> anyhow::Result<Self> {
        let get = |n: &str, e: &str| flag(args, n, e);
        let need = |n: &str, e: &str| get(n, e).ok_or_else(|| anyhow::anyhow!("--{n} ({e}) is required"));
        let s = Settings {
            listen: addr(get("listen", "MAGI_LISTEN").unwrap_or_else(|| ":8080".into())),
            proxy_listen: addr(get("proxy-listen", "MAGI_EGRESS_PROXY_LISTEN").unwrap_or_else(|| ":3128".into())),
            policy: need("policy", "MAGI_EGRESS_POLICY")?.into(),
            ca_cert: need("ca-cert", "MAGI_EGRESS_CA_CERT")?.into(),
            ca_key: need("ca-key", "MAGI_EGRESS_CA_KEY")?.into(),
            env_key: need("env-key", "MAGI_EGRESS_ENV_KEY")?.into(),
            secrets_dir: get("secrets-dir", "MAGI_EGRESS_SECRETS_DIR").map(PathBuf::from),
            upstream_ca: get("upstream-ca", "MAGI_EGRESS_UPSTREAM_CA").map(PathBuf::from),
            magi_url: get("magi-url", "MAGI_URL"),
            magi_token: own_token(&get)?,
            ssh_host_key: get("ssh-host-key", "MAGI_EGRESS_SSH_HOST_KEY").map(PathBuf::from),
        };
        anyhow::ensure!(
            s.magi_url.is_some() == s.magi_token.is_some(),
            "MAGI_URL and a token for Magi go together: set MAGI_URL with {ENV_URL} and {ENV_CREDENTIAL_FILE}"
        );
        Ok(s)
    }
}

/// The linkchain credential when its two values are set. Only one of the
/// two values stops the start.
fn own_token(get: &dyn Fn(&str, &str) -> Option<String>) -> anyhow::Result<Option<OwnToken>> {
    match (get("linkchain-url", ENV_URL), get("credential-file", ENV_CREDENTIAL_FILE)) {
        (Some(url), Some(f)) => Ok(Some(OwnToken { url, credential_file: f.into() })),
        (None, None) => Ok(None),
        (u, f) => anyhow::bail!(
            "linkchain credential: set both --linkchain-url ({ENV_URL}) and --credential-file ({ENV_CREDENTIAL_FILE}), or neither ({ENV_URL}={:?}, {ENV_CREDENTIAL_FILE}={:?})",
            u.unwrap_or_default(),
            f.unwrap_or_default()
        ),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn settings(extra: &[&str]) -> anyhow::Result<Settings> {
        let mut args: Vec<String> =
            ["--policy", "p.json", "--ca-cert", "ca.crt", "--ca-key", "ca.key", "--env-key", "k"].iter().map(|s| s.to_string()).collect();
        args.extend(extra.iter().map(|s| s.to_string()));
        Settings::from_args(&args)
    }

    #[test]
    fn linkchain_credential() {
        let s = settings(&["--magi-url", "http://magi.example.local", "--linkchain-url", "https://linkchain.example.local", "--credential-file", "/c/credential"])
            .unwrap();
        assert_eq!(s.magi_token, Some(OwnToken { url: "https://linkchain.example.local".into(), credential_file: "/c/credential".into() }));
        assert_eq!(settings(&[]).unwrap().magi_token, None);
    }

    /// A token file is no form of the own token: with only a token file,
    /// MAGI_URL has no token, and the proxy does not start.
    #[test]
    fn a_token_file_is_not_a_token() {
        let e = settings(&["--magi-url", "http://magi.example.local", "--magi-token", "/t/token"]).unwrap_err().to_string();
        assert!(e.starts_with("MAGI_URL and a token for Magi go together"), "{e}");
    }

    #[test]
    fn half_linkchain_configuration_stops_the_start() {
        let e = settings(&["--magi-url", "http://magi.example.local", "--linkchain-url", "https://linkchain.example.local"])
            .unwrap_err()
            .to_string();
        assert_eq!(
            e,
            "linkchain credential: set both --linkchain-url (MAGI_LINKCHAIN_URL) and --credential-file (MAGI_LINKCHAIN_CREDENTIAL_FILE), or neither (MAGI_LINKCHAIN_URL=\"https://linkchain.example.local\", MAGI_LINKCHAIN_CREDENTIAL_FILE=\"\")"
        );
        let e = settings(&["--magi-url", "http://magi.example.local", "--credential-file", "/c/credential"]).unwrap_err().to_string();
        assert!(e.starts_with("linkchain credential: set both"), "{e}");
    }

    #[test]
    fn magi_url_needs_a_token() {
        let e = settings(&["--magi-url", "http://magi.example.local"]).unwrap_err().to_string();
        assert!(e.starts_with("MAGI_URL and a token for Magi go together"), "{e}");
        let e = settings(&["--linkchain-url", "https://linkchain.example.local", "--credential-file", "/c/credential"]).unwrap_err().to_string();
        assert!(e.starts_with("MAGI_URL and a token for Magi go together"), "{e}");
    }
}
