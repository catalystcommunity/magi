use std::io::Write as _;
use std::os::unix::fs::OpenOptionsExt as _;
use std::path::Path;
use std::sync::Arc;

use magi_egress::auth::{HttpFetch, Verifier};
use magi_egress::ca::{self, Ca};
use magi_egress::config::{OwnToken, Settings, flag};
use magi_egress::flow::Proxy;
use magi_egress::records::Records;
use magi_egress::linkchain::Linkchain;
use magi_egress::magi::{Magi, Token};
use magi_egress::plugins::Plugins;
use magi_egress::policy::Policy;
use magi_egress::scan::Secrets;
use magi_egress::server::{Server, router};
use magi_egress::{net, proxy};

const USAGE: &str = "usage:
  magi-egress [serve] [flags]          run the proxy (see README.md for the flags)
  magi-egress ca --out DIR [--name N]  make a CA: DIR/ca.crt and DIR/ca.key (mode 600)
  magi-egress key --out FILE           make an environment key (mode 600)
  magi-egress ssh-key --out FILE       make the SSH host key (mode 600); prints the public key
  magi-egress credential --env-key FILE --env ENV --out FILE
                                       write the proxy password of ENV (mode 600)";

/// Writes a private file. It does not replace a file that is there.
fn write_private(path: &Path, data: &[u8]) -> anyhow::Result<()> {
    let mut f = std::fs::OpenOptions::new().write(true).create_new(true).mode(0o600).open(path).map_err(|e| anyhow::anyhow!("{}: {e}", path.display()))?;
    f.write_all(data)?;
    Ok(())
}

#[tokio::main]
async fn main() -> anyhow::Result<()> {
    tracing_subscriber::fmt()
        .json()
        .with_env_filter(tracing_subscriber::EnvFilter::try_from_default_env().unwrap_or_else(|_| "info".into()))
        .init();
    let args: Vec<String> = std::env::args().skip(1).collect();
    let need = |n: &str| flag(&args, n, "").ok_or_else(|| anyhow::anyhow!("--{n} is required\n{USAGE}"));
    match args.first().map(String::as_str) {
        Some("ca") => {
            let dir = Path::new(&need("out")?).to_path_buf();
            let (c, k) = ca::generate(&flag(&args, "name", "").unwrap_or_else(|| "Magi egress CA".into()))?;
            write_private(&dir.join("ca.key"), k.as_bytes())?;
            std::fs::write(dir.join("ca.crt"), c)?;
            println!("wrote {}/ca.crt and {}/ca.key", dir.display(), dir.display());
            return Ok(());
        }
        Some("key") => {
            let key: [u8; 32] = rand::random();
            write_private(Path::new(&need("out")?), hex::encode(key).as_bytes())?;
            return Ok(());
        }
        Some("ssh-key") => {
            let seed: [u8; 32] = rand::random();
            let k = russh::keys::PrivateKey::from(russh::keys::ssh_key::private::Ed25519Keypair::from_seed(&seed));
            let pem = k.to_openssh(russh::keys::ssh_key::LineEnding::LF)?;
            write_private(Path::new(&need("out")?), pem.as_bytes())?;
            println!("{}", magi_egress::ssh::public_line(&k));
            return Ok(());
        }
        Some("credential") => {
            let key = read_key(Path::new(&need("env-key")?))?;
            write_private(Path::new(&need("out")?), proxy::credential(&key, &need("env")?).as_bytes())?;
            return Ok(());
        }
        Some("-h" | "--help" | "help") => {
            println!("{USAGE}");
            return Ok(());
        }
        _ => {}
    }
    let args: Vec<String> = args.into_iter().skip_while(|a| a == "serve").collect();
    serve(Settings::from_args(&args)?).await
}

fn read_key(p: &Path) -> anyhow::Result<Vec<u8>> {
    let k = std::fs::read(p).map_err(|e| anyhow::anyhow!("{}: {e}", p.display()))?;
    let k = String::from_utf8_lossy(&k).trim().as_bytes().to_vec();
    anyhow::ensure!(k.len() >= 32, "{}: the key must have at least 32 bytes", p.display());
    Ok(k)
}

async fn serve(cfg: Settings) -> anyhow::Result<()> {
    let policy = Policy::load(&cfg.policy)?;
    // Half a linkchain configuration, or a JWKS that cannot be read at
    // start, stops the proxy (lib/authn LoadVerifier).
    let jwks = Arc::new(HttpFetch(net::client(net::roots(None)?)?));
    let verifier = Verifier::load_env(&cfg.auth_keys, jwks, (magi_egress::now_ms() / 1000) as i64).await?;
    let verifier = if verifier.is_empty() {
        tracing::warn!("MAGI_AUTH_KEYS and MAGI_LINKCHAIN_ISSUER are empty; every API call is rejected");
        None
    } else {
        Some(verifier)
    };
    let upstream = net::client(net::roots(cfg.upstream_ca.as_deref())?)?;
    let magi = match (&cfg.magi_url, &cfg.magi_token) {
        (Some(u), Some(t)) => {
            let client = net::client(net::roots(None)?)?;
            let token = match t {
                OwnToken::File(p) => Token::File(p.clone()),
                // A credential file that is not there or that has no
                // credential stops the start (lib/authn/tokens).
                OwnToken::Linkchain { url, credential_file } => {
                    let l = Linkchain::new(url, credential_file.clone(), client.clone())?;
                    tracing::info!(linkchain = %url, "the tokens for Magi come from a linkchain credential");
                    Token::Linkchain(Arc::new(l))
                }
            };
            Some(Arc::new(Magi::new(u, token, client)))
        }
        _ => {
            tracing::warn!("MAGI_URL is not set; plugins cannot call Magi and flows have no owner");
            None
        }
    };
    let secrets = match &cfg.secrets_dir {
        Some(d) => Arc::new(Secrets::load_dir(d)?),
        None => Arc::new(Secrets::default()),
    };
    let plugins = Plugins::load(&policy.plugins, magi.clone())?;
    let records = Arc::new(Records::new(5000));
    tracing::info!(destinations = policy.destinations.len(), secrets = secrets.len(), plugins = plugins.list.len(), "policy loaded");
    let p = Arc::new(Proxy {
        policy,
        secrets,
        plugins,
        magi,
        records: records.clone(),
        ca: Ca::load(&cfg.ca_cert, &cfg.ca_key)?,
        upstream,
        env_key: read_key(&cfg.env_key)?,
        ssh_key: match &cfg.ssh_host_key {
            Some(p) => {
                let k = russh::keys::PrivateKey::from_openssh(std::fs::read(p).map_err(|e| anyhow::anyhow!("{}: {e}", p.display()))?)?;
                tracing::info!(key = %magi_egress::ssh::public_line(&k), "SSH proxy on");
                Some(k)
            }
            None => None,
        },
    });
    let api = tokio::net::TcpListener::bind(&cfg.listen).await?;
    let pl = tokio::net::TcpListener::bind(&cfg.proxy_listen).await?;
    tracing::info!(listen = %cfg.listen, proxy = %cfg.proxy_listen, "egress proxy started");
    let server = Arc::new(Server { records, verifier });
    tokio::select! {
        r = axum::serve(api, router(server)).with_graceful_shutdown(shutdown()) => r?,
        r = proxy::serve(p, pl) => r?,
    }
    tracing::info!("egress proxy stopped");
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
