//! Verification of the bearer tokens of Magi in the Rust services
//! (primitives/release, primitives/egress), with the rules of lib/authn:
//!
//! - A magi1 token: `magi1.<b64url JSON payload>.<b64url Ed25519 signature
//!   over "magi1.<payload>">`, signed by an issuer key of Magi.
//! - A linkchain token: a JWT with the header alg ML-DSA-44 and typ at+jwt,
//!   for the audience magi (`linkchain`).
//!
//! The JWT header selects the verifier, and a token goes to one verifier
//! only: a linkchain token that fails is not tried as a magi1 token.

use std::collections::HashMap;
use std::path::Path;
use std::sync::Arc;

use base64::Engine;
use base64::engine::general_purpose::{STANDARD, URL_SAFE_NO_PAD};
use ed25519_dalek::{Signature, Verifier as _, VerifyingKey};
use serde::Deserialize;

pub mod linkchain;

pub use linkchain::{Fetch, FetchFuture, Linkchain, LinkchainError};

const PREFIX: &str = "magi1.";

/// Environment variables of the linkchain verifier, as in lib/authn. Both
/// empty: the verifier accepts only magi1 tokens.
pub const ENV_LINKCHAIN_ISSUER: &str = "MAGI_LINKCHAIN_ISSUER";
pub const ENV_LINKCHAIN_JWKS: &str = "MAGI_LINKCHAIN_JWKS";

/// An authenticated caller. Field names follow the lib/authn JSON payload.
#[derive(Debug, Clone, Default, PartialEq, Deserialize)]
#[serde(default)]
pub struct Principal {
    pub sub: String,
    /// A display name of a user. It is not an identifier.
    pub name: String,
    pub kind: String,
    pub scopes: Option<Vec<String>>,
    pub iss: String,
    pub kid: String,
    pub iat: i64,
    pub exp: i64,
    /// The linkchain session of a person. Only a linkchain token has it, so
    /// it is not part of the magi1 payload.
    #[serde(skip)]
    pub sid: String,
}

impl Principal {
    /// Same rule as lib/authn `Has`: "*" holds every scope, "name:*" holds
    /// every scope that starts with "name:".
    pub fn has(&self, scope: &str) -> bool {
        self.scopes.iter().flatten().any(|s| {
            s == "*"
                || s == scope
                || (s.ends_with(":*") && scope.starts_with(s.trim_end_matches('*')))
        })
    }
}

/// Error text matches lib/authn.
#[derive(Debug, Clone, PartialEq)]
pub enum AuthError {
    Invalid,
    Expired,
}

impl std::fmt::Display for AuthError {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str(match self {
            AuthError::Invalid => "invalid token",
            AuthError::Expired => "token expired",
        })
    }
}

impl From<LinkchainError> for AuthError {
    fn from(e: LinkchainError) -> Self {
        match e {
            LinkchainError::Expired => AuthError::Expired,
            _ => AuthError::Invalid,
        }
    }
}

/// On-disk issuer key. Only the public key is read.
#[derive(Debug, Deserialize)]
pub struct KeyFile {
    pub issuer: String,
    pub kid: String,
    pub public_key: String,
}

/// The `kind` of the principal of a linkchain subject (lib/authn
/// `linkchainKinds`). A runner and an inference host get the kind of their
/// magi1 token. A bridge connects an outside system, not a person. The
/// services decide on the kind, so a subject of another kind, or with no
/// name after the colon, gets no access at all.
pub fn linkchain_kind(sub: &str) -> Option<&'static str> {
    let (kind, name) = sub.split_once(':')?;
    if name.is_empty() {
        return None;
    }
    match kind {
        "user" => Some("user"),
        "service" | "runner" | "inference" | "bridge" => Some("service"),
        _ => None,
    }
}

/// The linkchain configuration (issuer, JWKS URL) from the two values of
/// `ENV_LINKCHAIN_ISSUER` and `ENV_LINKCHAIN_JWKS`. Both empty: none. One
/// empty: an error, so that the service does not start.
pub fn linkchain_config(issuer: &str, jwks: &str) -> anyhow::Result<Option<(String, String)>> {
    match (issuer.is_empty(), jwks.is_empty()) {
        (true, true) => Ok(None),
        (false, false) => Ok(Some((issuer.to_string(), jwks.to_string()))),
        _ => anyhow::bail!(
            "linkchain tokens: set both {ENV_LINKCHAIN_ISSUER} and {ENV_LINKCHAIN_JWKS}, or neither \
             ({ENV_LINKCHAIN_ISSUER}={issuer:?}, {ENV_LINKCHAIN_JWKS}={jwks:?})"
        ),
    }
}

/// `linkchain_config` of the environment of the process.
pub fn linkchain_env() -> anyhow::Result<Option<(String, String)>> {
    let get = |k| std::env::var(k).unwrap_or_default();
    linkchain_config(&get(ENV_LINKCHAIN_ISSUER), &get(ENV_LINKCHAIN_JWKS))
}

/// Reports whether the JWT header of `token` has alg ML-DSA-44 and typ
/// at+jwt (lib/authn `IsLinkchain`). The header alone selects the verifier.
pub fn is_linkchain(token: &str) -> bool {
    #[derive(Deserialize)]
    struct Head {
        #[serde(default)]
        alg: String,
        #[serde(default)]
        typ: String,
    }
    let Some((head, _)) = token.split_once('.') else { return false };
    if token.len() > 16384 {
        return false;
    }
    let Ok(b) = URL_SAFE_NO_PAD.decode(head) else { return false };
    matches!(serde_json::from_slice::<Head>(&b), Ok(h) if h.alg == linkchain::ALG && h.typ == "at+jwt")
}

/// The verifier of a service: the magi1 keys of the key files `paths`, and
/// with `linkchain` (from `linkchain_env`) the linkchain verifier that gets
/// its JWKS with the client of `fetch`. Only a service with linkchain makes
/// that client. `None` when the service has neither: then it refuses each
/// call. An error must stop the start of the service.
pub async fn load_service<P: AsRef<Path>, F: Fetch + 'static>(
    paths: &[P],
    linkchain: Option<(String, String)>,
    fetch: impl FnOnce() -> anyhow::Result<F>,
    now: i64,
) -> anyhow::Result<Option<Verifier>> {
    if paths.is_empty() && linkchain.is_none() {
        return Ok(None);
    }
    let mut v = Verifier::load(paths)?;
    if let Some((issuer, jwks)) = linkchain {
        v.linkchain = Some(Arc::new(Linkchain::new(&issuer, &jwks, fetch()?, now).await?));
    }
    Ok(Some(v))
}

#[derive(Debug, Default, Clone)]
pub struct Verifier {
    pub issuer: String,
    pub keys: HashMap<String, VerifyingKey>,
    /// Verifies the linkchain tokens. `None`: a linkchain token is invalid.
    pub linkchain: Option<Arc<Linkchain>>,
}

impl Verifier {
    /// Reads one or more key files. All files must name the same issuer.
    pub fn load<P: AsRef<Path>>(paths: &[P]) -> anyhow::Result<Self> {
        let mut v = Verifier::default();
        for p in paths {
            let p = p.as_ref();
            let k: KeyFile = serde_json::from_slice(&std::fs::read(p)?)
                .map_err(|e| anyhow::anyhow!("key file {}: {e}", p.display()))?;
            v.add(k).map_err(|e| anyhow::anyhow!("key file {}: {e}", p.display()))?;
        }
        Ok(v)
    }

    pub fn add(&mut self, k: KeyFile) -> anyhow::Result<()> {
        let raw = STANDARD.decode(k.public_key.trim())?;
        let bytes: [u8; 32] = raw.try_into().map_err(|_| anyhow::anyhow!("bad public key"))?;
        if !self.issuer.is_empty() && self.issuer != k.issuer {
            anyhow::bail!("issuer mismatch");
        }
        self.issuer = k.issuer;
        self.keys.insert(k.kid, VerifyingKey::from_bytes(&bytes)?);
        Ok(())
    }

    /// Returns the principal of a valid token that has not expired at `now`
    /// (Unix seconds). A linkchain token can make the verifier get the JWKS
    /// again (`Linkchain::verify`).
    pub async fn verify(&self, token: &str, now: i64) -> Result<Principal, AuthError> {
        if is_linkchain(token) {
            return self.verify_linkchain(token, now).await;
        }
        self.verify_magi1(token, now)
    }

    async fn verify_linkchain(&self, token: &str, now: i64) -> Result<Principal, AuthError> {
        let lc = self.linkchain.as_ref().ok_or(AuthError::Invalid)?;
        let mut p = lc.verify(token, now).await?;
        p.kind = linkchain_kind(&p.sub).ok_or(AuthError::Invalid)?.to_string();
        Ok(p)
    }

    fn verify_magi1(&self, token: &str, now: i64) -> Result<Principal, AuthError> {
        if !token.starts_with(PREFIX) || token.len() > 8192 {
            return Err(AuthError::Invalid);
        }
        let dot = token.rfind('.').ok_or(AuthError::Invalid)?;
        if dot <= PREFIX.len() {
            return Err(AuthError::Invalid);
        }
        let (signed, sig_text) = (&token[..dot], &token[dot + 1..]);
        let sig = URL_SAFE_NO_PAD.decode(sig_text).map_err(|_| AuthError::Invalid)?;
        let sig = Signature::from_slice(&sig).map_err(|_| AuthError::Invalid)?;
        let body = URL_SAFE_NO_PAD
            .decode(&signed[PREFIX.len()..])
            .map_err(|_| AuthError::Invalid)?;
        let p: Principal = serde_json::from_slice(&body).map_err(|_| AuthError::Invalid)?;
        let key = self.keys.get(&p.kid).ok_or(AuthError::Invalid)?;
        if p.iss != self.issuer || key.verify(signed.as_bytes(), &sig).is_err() {
            return Err(AuthError::Invalid);
        }
        if now >= p.exp {
            return Err(AuthError::Expired);
        }
        Ok(p)
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::linkchain::tests::{FIXTURE_NOW, StaticFetch, fixture, reencode};
    use futures::executor::block_on;

    fn vector() -> (Verifier, serde_json::Value) {
        let v: serde_json::Value =
            serde_json::from_str(include_str!("../testdata/authn-vector.json")).unwrap();
        let mut ver = Verifier::default();
        ver.add(serde_json::from_value(v["key"].clone()).unwrap()).unwrap();
        (ver, v)
    }

    /// The magi1 verifier of the vector with the linkchain verifier of the
    /// fixture.
    fn both() -> (Verifier, serde_json::Value, serde_json::Value) {
        let (mut ver, v) = vector();
        let f = fixture();
        let lc = block_on(Linkchain::new(f["issuer"].as_str().unwrap(), "https://linkchain.example.local/jwks/magi.json", StaticFetch::of(&f), FIXTURE_NOW)).unwrap();
        ver.linkchain = Some(Arc::new(lc));
        (ver, v, f)
    }

    fn verify(ver: &Verifier, t: &str, now: i64) -> Result<Principal, AuthError> {
        block_on(ver.verify(t, now))
    }

    #[test]
    fn verifies_go_tokens() {
        let (ver, v) = vector();
        let now = v["now"].as_i64().unwrap();
        let tok = |n: &str| v[n].as_str().unwrap().to_string();
        let op = verify(&ver, &tok("operator"), now).unwrap();
        assert_eq!(op.sub, "service:magi");
        assert_eq!(op.kind, "service");
        assert_eq!(op.iss, "magi.example.local");
        assert!(op.has("release:operate") && !op.has("release:admin"));
        let rd = verify(&ver, &tok("reader"), now).unwrap();
        assert!(rd.has("release:read") && !rd.has("release:operate"));
        let all = verify(&ver, &tok("wildcard"), now).unwrap();
        assert!(all.has("release:admin"));
        let none = verify(&ver, &tok("noscope"), now).unwrap();
        assert!(none.scopes.is_none() && !none.has("release:read"));
        assert_eq!(verify(&ver, &tok("expired"), now), Err(AuthError::Expired));
    }

    #[test]
    fn rejects_bad_tokens() {
        let (ver, v) = vector();
        let now = v["now"].as_i64().unwrap();
        let good = v["operator"].as_str().unwrap();
        // Changed payload, changed signature, wrong prefix, wrong issuer key.
        let mut bad = good.replacen("eyJzdWIiOiJzZXJ2aWNl", "eyJzdWIiOiJzZXJ2aWNm", 1);
        assert_eq!(verify(&ver, &bad, now), Err(AuthError::Invalid));
        bad = format!("{}A", &good[..good.len() - 1]);
        assert_eq!(verify(&ver, &bad, now), Err(AuthError::Invalid));
        assert_eq!(verify(&ver, &good.replacen("magi1.", "magi2.", 1), now), Err(AuthError::Invalid));
        assert_eq!(verify(&ver, "magi1..x", now), Err(AuthError::Invalid));
        let mut other = ver.clone();
        other.issuer = "other.example.local".into();
        assert_eq!(verify(&other, good, now), Err(AuthError::Invalid));
        other = ver.clone();
        other.keys = HashMap::new();
        assert_eq!(verify(&other, good, now), Err(AuthError::Invalid));
    }

    #[test]
    fn scope_rules() {
        let p = |s: &[&str]| Principal { scopes: Some(s.iter().map(|x| x.to_string()).collect()), ..Default::default() };
        assert!(p(&["release:*"]).has("release:operate"));
        assert!(!p(&["releases:*"]).has("release:operate"));
        assert!(!p(&["release:read"]).has("release:operate"));
        assert!(p(&["*"]).has("anything"));
    }

    #[test]
    fn linkchain_fixture_for_audience_magi() {
        let (ver, _, f) = both();
        let tok = |n: &str| f["tokens"][n].as_str().unwrap().to_string();
        let p = verify(&ver, &tok("valid"), FIXTURE_NOW).unwrap();
        assert_eq!(p.sub, "user:019d0000-0000-7000-8000-000000000001@example.local");
        assert_eq!(p.kind, "user");
        assert_eq!(p.scopes, Some(vec!["release:read".to_string(), "release:operate".to_string()]));
        assert!(p.has("release:operate") && !p.has("release:admin"));
        assert_eq!((p.iss.as_str(), p.exp, p.sid.as_str(), p.name.as_str()), ("https://linkchain.example.local", 4102444800, "ses_fixture", "Alex"));
        let p = verify(&ver, &tok("no_scope"), FIXTURE_NOW).unwrap();
        assert_eq!(p.scopes, Some(vec![]));
        assert!(!p.has("release:read"));
        assert_eq!(verify(&ver, &tok("expired"), FIXTURE_NOW), Err(AuthError::Expired));
        for n in ["wrong_audience", "wrong_issuer", "other_key", "eddsa_release", "eddsa_wrong_audience"] {
            assert_eq!(verify(&ver, &tok(n), FIXTURE_NOW), Err(AuthError::Invalid), "{n}");
        }
        // The magi1 tokens still work beside the linkchain tokens.
        let (_, v) = vector();
        let op = verify(&ver, v["operator"].as_str().unwrap(), v["now"].as_i64().unwrap()).unwrap();
        assert_eq!(op.sub, "service:magi");
    }

    #[test]
    fn linkchain_token_needs_the_linkchain_verifier() {
        let (ver, _) = vector();
        let f = fixture();
        assert_eq!(verify(&ver, f["tokens"]["valid"].as_str().unwrap(), FIXTURE_NOW), Err(AuthError::Invalid));
    }

    #[test]
    fn a_failed_linkchain_token_is_not_tried_as_magi1() {
        let (ver, v, _) = both();
        let now = v["now"].as_i64().unwrap();
        let good = v["operator"].as_str().unwrap();
        let (_, rest) = good.split_once('.').unwrap();
        let head = |h: &str| URL_SAFE_NO_PAD.encode(h);
        // The payload and the signature of a good magi1 token behind a
        // linkchain header.
        let t = format!("{}.{rest}", head(r#"{"alg":"ML-DSA-44","kid":"f8Ki1jKk92tRDy5cFcdN6I4bjnE6WIVDWoZcl-2eQcY","typ":"at+jwt"}"#));
        assert!(is_linkchain(&t));
        assert_eq!(verify(&ver, &t, now), Err(AuthError::Invalid));
        assert!(!is_linkchain(good));
        assert!(verify(&ver, good, now).is_ok());
    }

    #[test]
    fn linkchain_refuses_changed_tokens() {
        let (ver, _, f) = both();
        let valid = f["tokens"]["valid"].as_str().unwrap();
        let none = reencode(valid, Some(r#"{"alg":"none","kid":"f8Ki1jKk92tRDy5cFcdN6I4bjnE6WIVDWoZcl-2eQcY","typ":"at+jwt"}"#), None);
        let bad_kid = reencode(valid, Some(r#"{"alg":"ML-DSA-44","kid":"no-such-key","typ":"at+jwt"}"#), None);
        let tampered = reencode(valid, None, Some(&|c: &mut serde_json::Value| c["scope"] = "release:admin".into()));
        for t in [none, bad_kid, tampered] {
            assert_eq!(verify(&ver, &t, FIXTURE_NOW), Err(AuthError::Invalid), "{t:.80}");
        }
    }

    #[test]
    fn linkchain_subject_kinds() {
        for (sub, kind) in [("user:a@example.local", Some("user")), ("service:magi", Some("service")), ("runner:r1", Some("service")),
            ("inference:h1", Some("service")), ("bridge:nats", Some("service")), ("robot:x", None), ("user:", None), ("user", None), ("", None)] {
            assert_eq!(linkchain_kind(sub), kind, "{sub}");
        }
    }

    #[test]
    fn load_service_with_and_without_linkchain() {
        let f = fixture();
        let none: &[&str] = &[];
        let unused = || -> anyhow::Result<Arc<StaticFetch>> { panic!("no linkchain, so no JWKS client") };
        assert!(block_on(load_service(none, None, unused, FIXTURE_NOW)).unwrap().is_none());
        let cfg = || Some((f["issuer"].as_str().unwrap().to_string(), "https://linkchain.example.local/jwks/magi.json".to_string()));
        // Linkchain alone: linkchain tokens work, magi1 tokens have no key.
        let v = block_on(load_service(none, cfg(), || Ok(StaticFetch::of(&f)), FIXTURE_NOW)).unwrap().unwrap();
        assert_eq!(verify(&v, f["tokens"]["valid"].as_str().unwrap(), FIXTURE_NOW).unwrap().kind, "user");
        let (_, vec) = vector();
        assert_eq!(verify(&v, vec["operator"].as_str().unwrap(), vec["now"].as_i64().unwrap()), Err(AuthError::Invalid));
        // Key files alone: no linkchain verifier.
        let dir = std::env::temp_dir().join(format!("magi-authn-{}", std::process::id()));
        std::fs::create_dir_all(&dir).unwrap();
        let key = dir.join("issuer.json");
        std::fs::write(&key, vec["key"].to_string()).unwrap();
        let v = block_on(load_service(&[&key], None, unused, FIXTURE_NOW)).unwrap().unwrap();
        std::fs::remove_dir_all(&dir).unwrap();
        assert!(v.linkchain.is_none());
        assert!(verify(&v, vec["operator"].as_str().unwrap(), vec["now"].as_i64().unwrap()).is_ok());
        // No JWKS at start, or no JWKS client: the service does not start.
        let down = StaticFetch::of(&f);
        *down.body.lock().unwrap() = Err("connection refused".into());
        assert!(block_on(load_service(none, cfg(), || Ok(down), FIXTURE_NOW)).is_err());
        let no_client = || -> anyhow::Result<Arc<StaticFetch>> { anyhow::bail!("no TLS roots") };
        assert!(block_on(load_service(none, cfg(), no_client, FIXTURE_NOW)).is_err());
    }

    #[test]
    fn linkchain_config_needs_both_or_neither() {
        assert_eq!(linkchain_config("", "").unwrap(), None);
        assert_eq!(linkchain_config("https://lc.example.local", "https://lc.example.local/jwks/magi.json").unwrap(),
            Some(("https://lc.example.local".into(), "https://lc.example.local/jwks/magi.json".into())));
        let e = linkchain_config("https://lc.example.local", "").unwrap_err().to_string();
        assert!(e.contains(ENV_LINKCHAIN_ISSUER) && e.contains(ENV_LINKCHAIN_JWKS), "{e}");
        assert!(linkchain_config("", "https://lc.example.local/jwks/magi.json").is_err());
    }
}
