//! Verification of the bearer tokens of lib/authn for the Rust services
//! (primitives/release, primitives/egress). The rules are those of
//! lib/authn (README.md, authn.go): only a linkchain access token is valid,
//! a JWT with the header alg ML-DSA-44 and typ at+jwt, for the audience
//! magi ([`linkchain`]). Any other token, for example a magi1 token of the
//! removed issuer of Magi, is invalid.

use std::sync::Arc;

use base64::Engine;
use base64::engine::general_purpose::{GeneralPurpose, GeneralPurposeConfig};
use base64::engine::DecodePaddingMode;
use serde::Deserialize;

pub mod linkchain;

pub use linkchain::{Fetch, FetchFuture, Linkchain};

/// Kinds of principal.
pub const KIND_USER: &str = "user";
pub const KIND_SERVICE: &str = "service";

/// Environment variables of the linkchain verifier. The two are required.
pub const ENV_LINKCHAIN_ISSUER: &str = "MAGI_LINKCHAIN_ISSUER";
pub const ENV_LINKCHAIN_JWKS: &str = "MAGI_LINKCHAIN_JWKS";

/// The Kind of each subject kind of linkchain (design, section 3.1), as in
/// lib/authn. A runner or an inference host has the kind service. A bridge
/// is a program that connects an outside system, not a person, so it also
/// has the kind service. Other subject kinds get no access at all.
pub fn linkchain_kind(subject_kind: &str) -> Option<&'static str> {
    match subject_kind {
        "user" => Some(KIND_USER),
        "service" | "runner" | "inference" | "bridge" => Some(KIND_SERVICE),
        _ => None,
    }
}

/// An authenticated caller. Field names follow lib/authn.
#[derive(Debug, Clone, Default, PartialEq)]
pub struct Principal {
    pub sub: String,
    /// A display name for a user. It is not an identifier.
    pub name: String,
    pub kind: String,
    pub scopes: Option<Vec<String>>,
    pub iss: String,
    pub iat: i64,
    pub exp: i64,
    /// The linkchain session of a person.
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

#[derive(Debug, Default, Clone)]
pub struct Verifier {
    /// Verifies the linkchain tokens. None: each token is invalid, as with
    /// a nil Linkchain of lib/authn.
    pub linkchain: Option<Arc<Linkchain>>,
}

/// Reads the linkchain configuration: the issuer and the JWKS URL. The two
/// are required: a service without them accepts no token, so it does not
/// start.
pub fn linkchain_config(issuer: &str, jwks: &str) -> anyhow::Result<(String, String)> {
    if issuer.is_empty() || jwks.is_empty() {
        anyhow::bail!(
            "linkchain tokens: {ENV_LINKCHAIN_ISSUER} and {ENV_LINKCHAIN_JWKS} are required ({ENV_LINKCHAIN_ISSUER}={issuer:?}, {ENV_LINKCHAIN_JWKS}={jwks:?})"
        );
    }
    Ok((issuer.into(), jwks.into()))
}

impl Verifier {
    /// The linkchain verifier of MAGI_LINKCHAIN_ISSUER and
    /// MAGI_LINKCHAIN_JWKS. It fails when one of them is not set, and when
    /// the first fetch of the JWKS fails: then the service does not start.
    /// `fetch` gets the JWKS with the HTTP client of the service.
    pub async fn load_env(fetch: Arc<dyn Fetch>, now: i64) -> anyhow::Result<Self> {
        let env = |n: &str| std::env::var(n).unwrap_or_default();
        let (issuer, jwks) = linkchain_config(&env(ENV_LINKCHAIN_ISSUER), &env(ENV_LINKCHAIN_JWKS))?;
        let l = Linkchain::new(&issuer, &jwks, fetch, now)
            .await
            .map_err(|e| anyhow::anyhow!("linkchain tokens ({ENV_LINKCHAIN_ISSUER}, {ENV_LINKCHAIN_JWKS}): {e}"))?;
        Ok(Verifier { linkchain: Some(Arc::new(l)) })
    }

    /// Returns the principal of a valid linkchain token that has not
    /// expired at `now` (Unix seconds).
    pub async fn verify(&self, token: &str, now: i64) -> Result<Principal, AuthError> {
        if !is_linkchain(token) {
            return Err(AuthError::Invalid);
        }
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
/// at+jwt, as lib/authn IsLinkchain. A token without that header is
/// invalid before the signature check.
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
    use base64::engine::general_purpose::URL_SAFE_NO_PAD;
    use crate::linkchain::tests::{FakeFetch, ISSUER, NOW, TestKey, fixture_issuer, fixture_jwks, fixture_token};

    /// The verifier of the vector of Go tokens (primitives/release/testdata/gen).
    async fn vector() -> (Verifier, serde_json::Value) {
        let v: serde_json::Value = serde_json::from_str(include_str!("../testdata/authn-vector.json")).unwrap();
        let jwks = v["jwks"].to_string();
        let l = Linkchain::new(v["issuer"].as_str().unwrap(), "https://linkchain.example.local/jwks/magi.json", FakeFetch::new(jwks.as_bytes()), v["now"].as_i64().unwrap())
            .await
            .unwrap();
        (Verifier { linkchain: Some(Arc::new(l)) }, v)
    }

    /// The verifier of the interop fixture of linkchain.
    async fn fixture() -> Verifier {
        let l = Linkchain::new(&fixture_issuer(), "https://linkchain.example.local/jwks/magi.json", FakeFetch::new(&fixture_jwks()), NOW).await.unwrap();
        Verifier { linkchain: Some(Arc::new(l)) }
    }

    #[tokio::test]
    async fn verifies_go_tokens() {
        let (ver, v) = vector().await;
        let now = v["now"].as_i64().unwrap();
        let tok = |n: &str| v[n].as_str().unwrap().to_string();
        let op = ver.verify(&tok("operator"), now).await.unwrap();
        assert_eq!(op.sub, "service:magi");
        assert_eq!(op.kind, "service");
        assert_eq!(op.iss, "https://linkchain.example.local");
        assert!(op.has("release:operate") && !op.has("release:admin"));
        let rd = ver.verify(&tok("reader"), now).await.unwrap();
        assert_eq!(rd.kind, "user");
        assert!(rd.has("release:read") && !rd.has("release:operate"));
        let all = ver.verify(&tok("wildcard"), now).await.unwrap();
        assert!(all.has("release:admin"));
        let none = ver.verify(&tok("noscope"), now).await.unwrap();
        assert!(none.scopes == Some(vec![]) && !none.has("release:read"));
        assert_eq!(ver.verify(&tok("expired"), now).await, Err(AuthError::Expired));
    }

    /// A magi1 token is invalid, also a validly signed one: the magi1
    /// format is removed (lib/authn/README.md).
    #[tokio::test]
    async fn refuses_magi1_tokens() {
        let (ver, v) = vector().await;
        let now = v["now"].as_i64().unwrap();
        let magi1 = v["magi1"].as_str().unwrap();
        assert!(magi1.starts_with("magi1.") && !is_linkchain(magi1));
        assert_eq!(ver.verify(magi1, now).await, Err(AuthError::Invalid));
        assert_eq!(ver.verify("magi1..x", now).await, Err(AuthError::Invalid));
        // A magi1 payload with a linkchain header: the signature fails.
        let head = URL_SAFE_NO_PAD.encode(r#"{"alg":"ML-DSA-44","typ":"at+jwt","kid":"f8Ki1jKk92tRDy5cFcdN6I4bjnE6WIVDWoZcl-2eQcY"}"#);
        let disguised = format!("{head}.{}", &magi1["magi1.".len()..]);
        assert!(is_linkchain(&disguised));
        assert_eq!(ver.verify(&disguised, now).await, Err(AuthError::Invalid));
    }

    #[tokio::test]
    async fn rejects_bad_tokens() {
        let (ver, v) = vector().await;
        let now = v["now"].as_i64().unwrap();
        let good = v["operator"].as_str().unwrap();
        // Changed signature, a token of another issuer key, no verifier.
        let bad = format!("{}A", &good[..good.len() - 1]);
        assert_eq!(ver.verify(&bad, now).await, Err(AuthError::Invalid));
        assert_eq!(fixture().await.verify(good, now).await, Err(AuthError::Invalid));
        assert_eq!(Verifier::default().verify(good, now).await, Err(AuthError::Invalid));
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
        let ver = fixture().await;
        let p = ver.verify(&fixture_token("valid"), NOW).await.unwrap();
        assert_eq!(
            p,
            Principal {
                sub: "user:019d0000-0000-7000-8000-000000000001@example.local".into(),
                name: "Alex".into(),
                kind: "user".into(),
                scopes: Some(vec!["release:read".into(), "release:operate".into()]),
                iss: "https://linkchain.example.local".into(),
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
    async fn header_selects_the_check() {
        assert!(is_linkchain(&fixture_token("valid")));
        // EdDSA tokens are not for the audience magi: they are invalid.
        assert!(!is_linkchain(&fixture_token("eddsa_wrong_audience")));
        let ver = fixture().await;
        assert_eq!(ver.verify(&fixture_token("eddsa_wrong_audience"), NOW).await, Err(AuthError::Invalid));
        // Without a linkchain verifier, a linkchain token is invalid.
        assert_eq!(Verifier::default().verify(&fixture_token("valid"), NOW).await, Err(AuthError::Invalid));
    }

    #[tokio::test]
    async fn refuses_alg_none_and_a_bad_kid() {
        let ver = fixture().await;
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
        let ver = Verifier { linkchain: Some(Arc::new(l)) };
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
    fn linkchain_config_needs_both() {
        assert_eq!(
            linkchain_config(ISSUER, "https://linkchain.example.local/jwks/magi.json").unwrap(),
            (ISSUER.to_string(), "https://linkchain.example.local/jwks/magi.json".to_string())
        );
        for (i, j) in [("", ""), (ISSUER, ""), ("", "https://linkchain.example.local/jwks/magi.json")] {
            let e = linkchain_config(i, j).unwrap_err().to_string();
            assert!(e.contains("MAGI_LINKCHAIN_ISSUER and MAGI_LINKCHAIN_JWKS are required"), "{e}");
        }
    }
}
