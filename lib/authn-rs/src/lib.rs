//! Verification of the bearer tokens of lib/authn for the Rust services
//! (primitives/release, primitives/egress). The rules are those of
//! lib/authn (README.md, authn.go):
//!
//! - A magi1 token: `magi1.<b64url JSON payload>.<b64url Ed25519 signature
//!   over "magi1.<payload>">`.
//! - A linkchain token: a JWT with the header alg ML-DSA-44 and typ at+jwt,
//!   for the audience magi ([`linkchain`]).
//!
//! The JWT header selects the verifier. A token goes to one verifier only:
//! a linkchain token that fails is not tried as a magi1 token.

use std::collections::HashMap;
use std::path::Path;
use std::sync::Arc;

use base64::Engine;
use base64::engine::general_purpose::{GeneralPurpose, GeneralPurposeConfig, STANDARD, URL_SAFE_NO_PAD};
use base64::engine::DecodePaddingMode;
use ed25519_dalek::{Signature, Verifier as _, VerifyingKey};
use serde::Deserialize;

pub mod linkchain;

pub use linkchain::{Fetch, FetchFuture, Linkchain};

const PREFIX: &str = "magi1.";

/// Kinds of principal.
pub const KIND_USER: &str = "user";
pub const KIND_SERVICE: &str = "service";

/// Environment variables of the linkchain verifier. Both empty: a Verifier
/// accepts only magi1 tokens.
pub const ENV_LINKCHAIN_ISSUER: &str = "MAGI_LINKCHAIN_ISSUER";
pub const ENV_LINKCHAIN_JWKS: &str = "MAGI_LINKCHAIN_JWKS";

/// The Kind of each subject kind of linkchain (design, section 3.1), as in
/// lib/authn. A runner or an inference host has the kind service, as its
/// magi1 token has. A bridge is a program that connects an outside system,
/// not a person, so it also has the kind service. Other subject kinds get
/// no access at all.
pub fn linkchain_kind(subject_kind: &str) -> Option<&'static str> {
    match subject_kind {
        "user" => Some(KIND_USER),
        "service" | "runner" | "inference" | "bridge" => Some(KIND_SERVICE),
        _ => None,
    }
}

/// An authenticated caller. Field names follow the lib/authn JSON payload.
#[derive(Debug, Clone, Default, PartialEq, Deserialize)]
#[serde(default)]
pub struct Principal {
    pub sub: String,
    /// A display name for a user. It is not an identifier.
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

/// On-disk issuer key. Only the public key is read.
#[derive(Debug, Deserialize)]
pub struct KeyFile {
    pub issuer: String,
    pub kid: String,
    pub public_key: String,
}

#[derive(Debug, Default, Clone)]
pub struct Verifier {
    pub issuer: String,
    pub keys: HashMap<String, VerifyingKey>,
    /// Verifies the linkchain tokens. None: a linkchain token is invalid.
    pub linkchain: Option<Arc<Linkchain>>,
}

/// Reads the linkchain configuration: the issuer and the JWKS URL. Both
/// empty: None. Only one of them set is an error, so that the service does
/// not start with half a configuration.
pub fn linkchain_config(issuer: &str, jwks: &str) -> anyhow::Result<Option<(String, String)>> {
    match (issuer.is_empty(), jwks.is_empty()) {
        (true, true) => Ok(None),
        (false, false) => Ok(Some((issuer.into(), jwks.into()))),
        _ => anyhow::bail!(
            "linkchain tokens: set both {ENV_LINKCHAIN_ISSUER} and {ENV_LINKCHAIN_JWKS}, or neither ({ENV_LINKCHAIN_ISSUER}={issuer:?}, {ENV_LINKCHAIN_JWKS}={jwks:?})"
        ),
    }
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

    /// `load`, and the linkchain verifier of MAGI_LINKCHAIN_ISSUER and
    /// MAGI_LINKCHAIN_JWKS. It fails when only one of them is set, and when
    /// the first fetch of the JWKS fails: then the service does not start.
    /// `fetch` gets the JWKS with the HTTP client of the service.
    pub async fn load_env<P: AsRef<Path>>(paths: &[P], fetch: Arc<dyn Fetch>, now: i64) -> anyhow::Result<Self> {
        let env = |n: &str| std::env::var(n).unwrap_or_default();
        let config = linkchain_config(&env(ENV_LINKCHAIN_ISSUER), &env(ENV_LINKCHAIN_JWKS))?;
        let mut v = Self::load(paths)?;
        if let Some((issuer, jwks)) = config {
            let l = Linkchain::new(&issuer, &jwks, fetch, now)
                .await
                .map_err(|e| anyhow::anyhow!("linkchain tokens ({ENV_LINKCHAIN_ISSUER}, {ENV_LINKCHAIN_JWKS}): {e}"))?;
            v.linkchain = Some(Arc::new(l));
        }
        Ok(v)
    }

    /// Reports whether the verifier accepts no token at all.
    pub fn is_empty(&self) -> bool {
        self.keys.is_empty() && self.linkchain.is_none()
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
    /// (Unix seconds).
    pub async fn verify(&self, token: &str, now: i64) -> Result<Principal, AuthError> {
        if is_linkchain(token) {
            return self.verify_linkchain(token, now).await;
        }
        self.verify_magi1(token, now)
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

    async fn verify_linkchain(&self, token: &str, now: i64) -> Result<Principal, AuthError> {
        let l = self.linkchain.as_ref().ok_or(AuthError::Invalid)?;
        let c = l.verify(token, now).await.map_err(|e| match e {
            linkchain::Error::Expired(_) => AuthError::Expired,
            _ => AuthError::Invalid,
        })?;
        let (subject_kind, name) = c.subject.split_once(':').unwrap_or((&c.subject, ""));
        let kind = linkchain_kind(subject_kind).filter(|_| !name.is_empty()).ok_or(AuthError::Invalid)?;
        Ok(Principal {
            kind: kind.into(),
            name: c.name,
            scopes: Some(c.scopes),
            iss: l.issuer().into(),
            kid: String::new(),
            iat: c.issued_at,
            exp: c.expires,
            sid: c.sid,
            sub: c.subject,
        })
    }
}

/// The base64url of Go RawURLEncoding without Strict, as lib/authn
/// IsLinkchain decodes the header.
const LAX_URL: GeneralPurpose =
    GeneralPurpose::new(&base64::alphabet::URL_SAFE, GeneralPurposeConfig::new().with_decode_allow_trailing_bits(true).with_decode_padding_mode(DecodePaddingMode::RequireNone));

/// Reports whether the JWT header of `token` has alg ML-DSA-44 and typ
/// at+jwt, as lib/authn IsLinkchain. The header alone selects the verifier.
pub fn is_linkchain(token: &str) -> bool {
    #[derive(Deserialize)]
    struct Header {
        #[serde(default)]
        alg: String,
        #[serde(default)]
        typ: String,
    }
    let Some((head, _)) = token.split_once('.') else { return false };
    if token.len() > 16384 {
        return false;
    }
    let Ok(b) = LAX_URL.decode(head) else { return false };
    serde_json::from_slice::<Header>(&b).is_ok_and(|h| h.alg == linkchain::ALG && h.typ == "at+jwt")
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::linkchain::tests::{FakeFetch, ISSUER, NOW, TestKey, fixture_issuer, fixture_jwks, fixture_token};

    fn vector() -> (Verifier, serde_json::Value) {
        let v: serde_json::Value = serde_json::from_str(include_str!("../testdata/authn-vector.json")).unwrap();
        let mut ver = Verifier::default();
        ver.add(serde_json::from_value(v["key"].clone()).unwrap()).unwrap();
        (ver, v)
    }

    /// The magi1 verifier of the vector and the linkchain verifier of the
    /// interop fixture.
    async fn both() -> (Verifier, serde_json::Value) {
        let (mut ver, v) = vector();
        let l = Linkchain::new(&fixture_issuer(), "https://linkchain.example.local/jwks/magi.json", FakeFetch::new(&fixture_jwks()), NOW).await.unwrap();
        ver.linkchain = Some(Arc::new(l));
        (ver, v)
    }

    #[tokio::test]
    async fn verifies_go_tokens() {
        let (ver, v) = vector();
        let now = v["now"].as_i64().unwrap();
        let tok = |n: &str| v[n].as_str().unwrap().to_string();
        let op = ver.verify(&tok("operator"), now).await.unwrap();
        assert_eq!(op.sub, "service:magi");
        assert_eq!(op.kind, "service");
        assert_eq!(op.iss, "magi.example.local");
        assert!(op.has("release:operate") && !op.has("release:admin"));
        let rd = ver.verify(&tok("reader"), now).await.unwrap();
        assert!(rd.has("release:read") && !rd.has("release:operate"));
        let all = ver.verify(&tok("wildcard"), now).await.unwrap();
        assert!(all.has("release:admin"));
        let none = ver.verify(&tok("noscope"), now).await.unwrap();
        assert!(none.scopes.is_none() && !none.has("release:read"));
        assert_eq!(ver.verify(&tok("expired"), now).await, Err(AuthError::Expired));
    }

    #[tokio::test]
    async fn rejects_bad_tokens() {
        let (ver, v) = vector();
        let now = v["now"].as_i64().unwrap();
        let good = v["operator"].as_str().unwrap();
        // Changed payload, changed signature, wrong prefix, wrong issuer key.
        let mut bad = good.replacen("eyJzdWIiOiJzZXJ2aWNl", "eyJzdWIiOiJzZXJ2aWNm", 1);
        assert_eq!(ver.verify(&bad, now).await, Err(AuthError::Invalid));
        bad = format!("{}A", &good[..good.len() - 1]);
        assert_eq!(ver.verify(&bad, now).await, Err(AuthError::Invalid));
        assert_eq!(ver.verify(&good.replacen("magi1.", "magi2.", 1), now).await, Err(AuthError::Invalid));
        assert_eq!(ver.verify("magi1..x", now).await, Err(AuthError::Invalid));
        let mut other = ver.clone();
        other.issuer = "other.example.local".into();
        assert_eq!(other.verify(good, now).await, Err(AuthError::Invalid));
        other = ver.clone();
        other.keys = HashMap::new();
        assert_eq!(other.verify(good, now).await, Err(AuthError::Invalid));
    }

    #[test]
    fn scope_rules() {
        let p = |s: &[&str]| Principal { scopes: Some(s.iter().map(|x| x.to_string()).collect()), ..Default::default() };
        assert!(p(&["release:*"]).has("release:operate"));
        assert!(!p(&["releases:*"]).has("release:operate"));
        assert!(!p(&["release:read"]).has("release:operate"));
        assert!(p(&["*"]).has("anything"));
    }

    #[tokio::test]
    async fn linkchain_fixture_tokens() {
        let (ver, _) = both().await;
        let p = ver.verify(&fixture_token("valid"), NOW).await.unwrap();
        assert_eq!(
            p,
            Principal {
                sub: "user:019d0000-0000-7000-8000-000000000001@example.local".into(),
                name: "Alex".into(),
                kind: "user".into(),
                scopes: Some(vec!["release:read".into(), "release:operate".into()]),
                iss: "https://linkchain.example.local".into(),
                kid: String::new(),
                iat: 1797300000,
                exp: 4102444800,
                sid: "ses_fixture".into(),
            }
        );
        assert!(p.has("release:operate") && !p.has("release:admin"));
        let p = ver.verify(&fixture_token("no_scope"), NOW).await.unwrap();
        assert_eq!(p.scopes, Some(vec![]));
        assert!(!p.has("release:read"));
        assert_eq!(ver.verify(&fixture_token("expired"), NOW).await, Err(AuthError::Expired));
        for name in ["wrong_audience", "wrong_issuer", "other_key", "eddsa_release", "eddsa_wrong_audience"] {
            assert_eq!(ver.verify(&fixture_token(name), NOW).await, Err(AuthError::Invalid), "{name}");
        }
    }

    #[tokio::test]
    async fn header_selects_the_verifier() {
        assert!(is_linkchain(&fixture_token("valid")));
        // EdDSA tokens are not for the audience magi: they go to the magi1
        // verifier, which refuses them.
        assert!(!is_linkchain(&fixture_token("eddsa_wrong_audience")));
        let (ver, v) = both().await;
        let now = v["now"].as_i64().unwrap();
        let magi1 = v["operator"].as_str().unwrap();
        assert!(!is_linkchain(magi1));
        // A magi1 token still works beside the linkchain verifier.
        assert_eq!(ver.verify(magi1, now).await.unwrap().sub, "service:magi");
        // A magi1 token with a linkchain header goes to the linkchain
        // verifier only, which refuses it: no fallback to magi1.
        let head = URL_SAFE_NO_PAD.encode(r#"{"alg":"ML-DSA-44","typ":"at+jwt","kid":"f8Ki1jKk92tRDy5cFcdN6I4bjnE6WIVDWoZcl-2eQcY"}"#);
        let disguised = format!("{head}.{}", &magi1[PREFIX.len()..]);
        assert!(is_linkchain(&disguised));
        assert_eq!(ver.verify(&disguised, now).await, Err(AuthError::Invalid));
        let l = ver.linkchain.as_ref().unwrap();
        assert_eq!(l.verify(&disguised, now).await.unwrap_err(), linkchain::Error::Signature);
        // Without a linkchain verifier, a linkchain token is invalid.
        let (magi1_only, _) = vector();
        assert_eq!(magi1_only.verify(&fixture_token("valid"), NOW).await, Err(AuthError::Invalid));
    }

    #[tokio::test]
    async fn refuses_alg_none_and_a_bad_kid() {
        let (ver, _) = both().await;
        let valid = fixture_token("valid");
        let parts: Vec<&str> = valid.split('.').collect();
        let none = format!("{}.{}.", URL_SAFE_NO_PAD.encode(r#"{"alg":"none","typ":"at+jwt"}"#), parts[1]);
        assert_eq!(ver.verify(&none, NOW).await, Err(AuthError::Invalid));
        let l = ver.linkchain.as_ref().unwrap();
        let none = format!("{}.{}.", URL_SAFE_NO_PAD.encode(r#"{"alg":"none","typ":"at+jwt","kid":"x"}"#), parts[1]);
        assert_eq!(l.verify(&none, NOW).await.unwrap_err(), linkchain::Error::Alg("\"none\" is never accepted".into()));
        let bad_kid = format!("{}.{}.{}", URL_SAFE_NO_PAD.encode(r#"{"alg":"ML-DSA-44","typ":"at+jwt","kid":"nokey"}"#), parts[1], parts[2]);
        assert_eq!(ver.verify(&bad_kid, NOW).await, Err(AuthError::Invalid));
        assert_eq!(l.verify(&bad_kid, NOW).await.unwrap_err(), linkchain::Error::UnknownKid("nokey".into()));
        // A changed payload of the valid token: the signature fails.
        let mut claims: serde_json::Value = serde_json::from_slice(&URL_SAFE_NO_PAD.decode(parts[1]).unwrap()).unwrap();
        claims["scope"] = "release:admin".into();
        let tampered = format!("{}.{}.{}", parts[0], URL_SAFE_NO_PAD.encode(claims.to_string()), parts[2]);
        assert_eq!(ver.verify(&tampered, NOW).await, Err(AuthError::Invalid));
        assert_eq!(l.verify(&tampered, NOW).await.unwrap_err(), linkchain::Error::Signature);
    }

    #[tokio::test]
    async fn subject_kinds() {
        let k = TestKey::new(1);
        let l = Linkchain::new(ISSUER, "https://linkchain.example.local/jwks/magi.json", FakeFetch::new(&TestKey::jwks(&[&k])), NOW).await.unwrap();
        let ver = Verifier { linkchain: Some(Arc::new(l)), ..Default::default() };
        for (sub, kind) in [
            ("user:a@example.local", "user"),
            ("service:magi", "service"),
            ("runner:r1", "service"),
            ("inference:gpu1", "service"),
            ("bridge:nats", "service"),
        ] {
            let p = ver.verify(&k.token(sub, NOW), NOW).await.unwrap();
            assert_eq!((p.sub.as_str(), p.kind.as_str()), (sub, kind));
        }
        // The token verifies, but the subject has no known kind or no name.
        let l = ver.linkchain.as_ref().unwrap();
        for sub in ["machine:m1", "user:", "user", "admin:root", ""] {
            let t = k.token(sub, NOW);
            assert!(l.verify(&t, NOW).await.is_ok(), "{sub}");
            assert_eq!(ver.verify(&t, NOW).await, Err(AuthError::Invalid), "{sub}");
        }
    }

    #[test]
    fn linkchain_config_needs_both_or_neither() {
        assert_eq!(linkchain_config("", "").unwrap(), None);
        assert_eq!(
            linkchain_config(ISSUER, "https://linkchain.example.local/jwks/magi.json").unwrap(),
            Some((ISSUER.to_string(), "https://linkchain.example.local/jwks/magi.json".to_string()))
        );
        for (i, j) in [(ISSUER, ""), ("", "https://linkchain.example.local/jwks/magi.json")] {
            let e = linkchain_config(i, j).unwrap_err().to_string();
            assert!(e.contains("set both MAGI_LINKCHAIN_ISSUER and MAGI_LINKCHAIN_JWKS, or neither"), "{e}");
        }
    }

    #[test]
    fn is_empty() {
        assert!(Verifier::default().is_empty());
        assert!(!vector().0.is_empty());
    }
}
