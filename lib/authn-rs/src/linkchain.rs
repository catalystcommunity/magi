//! Verification of linkchain access tokens for the audience magi.
//!
//! The rules are those of linkchain docs/design.md section 4.4, and the
//! reference is the Go module github.com/catalystcommunity/linkchain/verify
//! (verify.go, token.go, jwks.go), which lib/authn uses:
//!
//!  1. A token longer than 8,192 bytes is refused before it is parsed.
//!  2. The header has exactly the fields alg, kid, and typ; typ is at+jwt.
//!  3. alg is ML-DSA-44. A JWK whose alg is not ML-DSA-44 never enters the
//!     key set. EdDSA tokens are for other audiences only.
//!  4. none, HS*, jku, x5u, jwk, x5c, and crit are refused.
//!  5. iss equals the issuer, and aud is one string equal to "magi".
//!  6. A token is refused when now >= exp + 60 s. Magi also refuses a token
//!     whose iat is more than 60 s in the future.
//!  7. base64url decoding is strict.
//!  8. The JWKS is fetched at start, again when the key set is 10 minutes
//!     old, and on an unknown kid at most once in 60 seconds. A failed
//!     fetch keeps the last good key set.
//!
//! This crate has no HTTP client: each service fetches the JWKS with the
//! client that it already has (`Fetch`).

use std::collections::HashMap;
use std::future::Future;
use std::pin::Pin;
use std::sync::{Arc, Mutex};
use std::time::Duration;

use base64::Engine;
use base64::engine::general_purpose::URL_SAFE_NO_PAD;
use ml_dsa::{EncodedVerifyingKey, MlDsa44, Signature, VerifyingKey};
use serde::Deserialize;
use sha2::{Digest, Sha256};

use crate::Principal;

/// The audience of Magi.
pub const AUDIENCE: &str = "magi";
/// The only algorithm of the audience magi.
pub const ALG: &str = "ML-DSA-44";
const TYP: &str = "at+jwt";
/// The longest token that is parsed (rule 1).
pub const MAX_LEN: usize = 8192;
/// Seconds after exp in which a token is still good (rule 6). The same skew
/// applies to an iat in the future.
pub const LEEWAY: i64 = 60;
/// Seconds after which the key set is fetched again (rule 8).
pub const REFRESH_INTERVAL: i64 = 600;
/// The fewest seconds between two fetches for an unknown kid (rule 8).
pub const UNKNOWN_KID_INTERVAL: i64 = 60;
/// The longest time of one JWKS fetch.
pub const FETCH_TIMEOUT: Duration = Duration::from_secs(10);
/// The largest JWKS that a fetch reads.
pub const MAX_JWKS_BYTES: usize = 1 << 20;
/// The length of an ML-DSA-44 public key.
const PUB_LEN: usize = 1312;

/// The body of a JWKS fetch, or the reason why it failed.
pub type FetchFuture<'a> = Pin<Box<dyn Future<Output = Result<Vec<u8>, String>> + Send + 'a>>;

/// Gets the JWKS. An implementation sends GET with `Accept:
/// application/json`, does not follow a redirect, gives up after
/// `FETCH_TIMEOUT`, gives an error for a status other than 200, and reads
/// at most `MAX_JWKS_BYTES` + 1 bytes.
pub trait Fetch: Send + Sync {
    fn get<'a>(&'a self, url: &'a str) -> FetchFuture<'a>;
}

impl<T: Fetch + ?Sized> Fetch for Arc<T> {
    fn get<'a>(&'a self, url: &'a str) -> FetchFuture<'a> {
        (**self).get(url)
    }
}

/// The reason of a refusal. `AuthError` makes `Expired` "token expired"
/// and each other reason "invalid token".
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum LinkchainError {
    TooLong,
    Malformed,
    Header,
    Alg,
    UnknownKid,
    Signature,
    Issuer,
    Audience,
    Expired,
    IssuedLater,
}

impl std::fmt::Display for LinkchainError {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str(match self {
            LinkchainError::TooLong => "token longer than 8192 bytes",
            LinkchainError::Malformed => "malformed token",
            LinkchainError::Header => "bad header",
            LinkchainError::Alg => "algorithm refused",
            LinkchainError::UnknownKid => "unknown kid",
            LinkchainError::Signature => "bad signature",
            LinkchainError::Issuer => "wrong issuer",
            LinkchainError::Audience => "wrong audience",
            LinkchainError::Expired => "expired",
            LinkchainError::IssuedLater => "iat in the future",
        })
    }
}

type Keys = HashMap<String, Arc<VerifyingKey<MlDsa44>>>;

struct State {
    /// The last good key set.
    keys: Arc<Keys>,
    /// The start of the last fetch.
    fetched_at: i64,
    /// The start of the last fetch for an unknown kid.
    kid_at: Option<i64>,
    /// The error of the last fetch.
    fetch_err: Option<String>,
}

/// The verifier of the linkchain tokens of one issuer for the audience
/// magi. It is safe for concurrent use.
pub struct Linkchain {
    issuer: String,
    jwks_url: String,
    fetch: Box<dyn Fetch>,
    state: Mutex<State>,
}

impl std::fmt::Debug for Linkchain {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("Linkchain").field("issuer", &self.issuer).field("jwks_url", &self.jwks_url).finish_non_exhaustive()
    }
}

#[derive(Clone, Copy)]
enum Due {
    Refresh,
    UnknownKid,
}

impl Linkchain {
    /// Gives the verifier of the tokens of `issuer`, with the ML-DSA-44 keys
    /// of the JWKS at `jwks_url`. It fetches the JWKS now: a failed first
    /// fetch is an error, as there is no key set to keep. `now` is Unix
    /// seconds.
    pub async fn new(issuer: &str, jwks_url: &str, fetch: impl Fetch + 'static, now: i64) -> anyhow::Result<Self> {
        anyhow::ensure!(!issuer.is_empty(), "linkchain: an issuer is required");
        check_url(jwks_url)?;
        let lc = Linkchain {
            issuer: issuer.to_string(),
            jwks_url: jwks_url.to_string(),
            fetch: Box::new(fetch),
            state: Mutex::new(State { keys: Arc::default(), fetched_at: now, kid_at: None, fetch_err: None }),
        };
        lc.fetch().await.map_err(|e| anyhow::anyhow!("linkchain: get keys from {jwks_url}: {e}"))?;
        Ok(lc)
    }

    /// Checks the token by all rules and gives its principal, with no kind:
    /// `crate::Verifier` sets the kind from the subject. `now` is Unix
    /// seconds.
    pub async fn verify(&self, token: &str, now: i64) -> Result<Principal, LinkchainError> {
        let p = parse(token)?;
        let fetched = self.due(Due::Refresh, now);
        if fetched {
            let _ = self.fetch().await;
        }
        let mut k = self.key(&p.kid);
        if k.is_none() && !fetched && self.due(Due::UnknownKid, now) {
            let _ = self.fetch().await;
            k = self.key(&p.kid);
        }
        let k = k.ok_or(LinkchainError::UnknownKid)?;
        let c = check(&p, &k, &self.issuer, now)?;
        Ok(Principal {
            sub: c.sub,
            name: c.name,
            scopes: Some(c.scope.split_whitespace().map(str::to_string).collect()),
            iss: self.issuer.clone(),
            exp: c.exp,
            sid: c.sid,
            ..Default::default()
        })
    }

    /// The error of the last JWKS fetch, or `None` when it worked.
    pub fn last_fetch_error(&self) -> Option<String> {
        self.state.lock().unwrap().fetch_err.clone()
    }

    /// The kids of the key set now.
    pub fn kids(&self) -> Vec<String> {
        let mut k: Vec<String> = self.state.lock().unwrap().keys.keys().cloned().collect();
        k.sort();
        k
    }

    /// Reports whether the time of `which` is at least its interval ago.
    /// When it is, it sets that time to now, so that only this caller
    /// fetches. A fetch for any reason also moves the next periodic fetch.
    fn due(&self, which: Due, now: i64) -> bool {
        let mut s = self.state.lock().unwrap();
        let (at, interval) = match which {
            Due::Refresh => (Some(s.fetched_at), REFRESH_INTERVAL),
            Due::UnknownKid => (s.kid_at, UNKNOWN_KID_INTERVAL),
        };
        if at.is_some_and(|at| now - at < interval) {
            return false;
        }
        if let Due::UnknownKid = which {
            s.kid_at = Some(now);
        }
        s.fetched_at = now;
        true
    }

    fn key(&self, kid: &str) -> Option<Arc<VerifyingKey<MlDsa44>>> {
        self.state.lock().unwrap().keys.get(kid).cloned()
    }

    /// Gets the key set. A good set replaces the key set; a failure keeps
    /// the last good one.
    async fn fetch(&self) -> Result<(), String> {
        let got = match self.fetch.get(&self.jwks_url).await {
            Ok(b) if b.len() > MAX_JWKS_BYTES => Err(format!("the JWK set is larger than {MAX_JWKS_BYTES} bytes")),
            Ok(b) => parse_set(&b),
            Err(e) => Err(e),
        };
        let mut s = self.state.lock().unwrap();
        match got {
            Ok(keys) => {
                s.keys = Arc::new(keys);
                s.fetch_err = None;
                Ok(())
            }
            Err(e) => {
                tracing::warn!(url = %self.jwks_url, err = %e, "linkchain: get keys failed; the last good key set stays");
                s.fetch_err = Some(e.clone());
                Err(e)
            }
        }
    }
}

/// Accepts an https URL, and an http URL only for a loopback host
/// (127.0.0.1, ::1, or localhost) of a test.
pub fn check_url(raw: &str) -> anyhow::Result<()> {
    let bad = || anyhow::anyhow!("linkchain: JWKS URL {raw:?} is not https (http only for 127.0.0.1 or localhost)");
    let u: http::Uri = raw.parse().map_err(|_| bad())?;
    let a = u.authority().ok_or_else(bad)?;
    if a.as_str().contains('@') || a.host().is_empty() {
        return Err(bad());
    }
    match u.scheme_str() {
        Some("https") => Ok(()),
        Some("http") if matches!(a.host().to_ascii_lowercase().as_str(), "127.0.0.1" | "[::1]" | "::1" | "localhost") => Ok(()),
        _ => Err(bad()),
    }
}

/// A token after the checks that need no key.
struct Parsed<'a> {
    kid: String,
    /// The JWS signing input.
    input: &'a str,
    sig: Vec<u8>,
    payload: Vec<u8>,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct Header {
    alg: String,
    kid: String,
    typ: String,
}

/// The claims that the verifier reads. A claim that is null, or of another
/// type, is an error. Unknown claims are ignored.
#[derive(Deserialize)]
#[allow(dead_code)] // client_id and jti are read only for their type
struct Claims {
    #[serde(default)]
    iss: String,
    #[serde(default)]
    sub: String,
    aud: String,
    #[serde(default)]
    scope: String,
    #[serde(default)]
    client_id: String,
    #[serde(default)]
    name: String,
    #[serde(default)]
    sid: String,
    #[serde(default)]
    jti: String,
    #[serde(default)]
    iat: i64,
    exp: i64,
}

/// Decodes base64url with no padding and no unused bits that are not zero
/// (rule 7).
fn b64(s: &str) -> Result<Vec<u8>, LinkchainError> {
    URL_SAFE_NO_PAD.decode(s).map_err(|_| LinkchainError::Malformed)
}

/// Reports whether `b` is one JSON object, not an array that serde could
/// also read into a struct.
fn is_object(b: &[u8]) -> bool {
    b.trim_ascii_start().first() == Some(&b'{')
}

/// Applies the rules 1, 2, 4, 7, and the alg part of rule 3.
fn parse(token: &str) -> Result<Parsed<'_>, LinkchainError> {
    if token.len() > MAX_LEN {
        return Err(LinkchainError::TooLong);
    }
    let parts: Vec<&str> = token.split('.').collect();
    let [h, c, s] = parts[..] else { return Err(LinkchainError::Malformed) };
    let hb = b64(h)?;
    if !is_object(&hb) {
        return Err(LinkchainError::Malformed);
    }
    // deny_unknown_fields refuses crit, jku, x5u, jwk, x5c, and each other
    // field; serde refuses a field that comes twice.
    let head: Header = serde_json::from_slice(&hb).map_err(|_| LinkchainError::Header)?;
    if head.typ != TYP {
        return Err(LinkchainError::Header);
    }
    if head.alg != ALG {
        return Err(LinkchainError::Alg);
    }
    let sig = b64(s)?;
    let payload = b64(c)?;
    Ok(Parsed { kid: head.kid, input: &token[..h.len() + 1 + c.len()], sig, payload })
}

/// Verifies the signature with `k`, then the claims: rules 5 and 6.
fn check(p: &Parsed, k: &VerifyingKey<MlDsa44>, issuer: &str, now: i64) -> Result<Claims, LinkchainError> {
    let sig = Signature::<MlDsa44>::try_from(p.sig.as_slice()).map_err(|_| LinkchainError::Signature)?;
    // The empty context, as Go crypto/mldsa signs.
    if !k.verify_with_context(p.input.as_bytes(), &[], &sig) {
        return Err(LinkchainError::Signature);
    }
    if !is_object(&p.payload) {
        return Err(LinkchainError::Malformed);
    }
    let m: serde_json::Map<String, serde_json::Value> = serde_json::from_slice(&p.payload).map_err(|_| LinkchainError::Malformed)?;
    if !matches!(m.get("aud"), Some(serde_json::Value::String(_))) {
        return Err(LinkchainError::Audience);
    }
    let c: Claims = serde_json::from_slice(&p.payload).map_err(|_| LinkchainError::Malformed)?;
    if c.iss != issuer {
        return Err(LinkchainError::Issuer);
    }
    if c.aud != AUDIENCE {
        return Err(LinkchainError::Audience);
    }
    if now - LEEWAY >= c.exp {
        return Err(LinkchainError::Expired);
    }
    if c.iat > now + LEEWAY {
        return Err(LinkchainError::IssuedLater);
    }
    Ok(c)
}

/// A member of a JWK set. Members that the verifier does not need are
/// ignored; a private member is never read.
#[derive(Deserialize)]
struct Jwk {
    #[serde(default)]
    kty: String,
    #[serde(default)]
    alg: String,
    #[serde(default, rename = "use")]
    use_: String,
    #[serde(default, rename = "pub")]
    pub_: String,
    #[serde(default)]
    kid: String,
}

/// Reads one public JWK. It refuses a key whose alg is not ML-DSA-44 (rule
/// 3), a key whose use is not sig, and a kid that is not the RFC 7638
/// thumbprint of the key.
fn parse_key(j: &Jwk) -> Result<VerifyingKey<MlDsa44>, String> {
    if j.alg != ALG {
        return Err(format!("key {:?}: alg {:?}, the audience uses {ALG}", j.kid, j.alg));
    }
    if !j.use_.is_empty() && j.use_ != "sig" {
        return Err(format!("key {:?}: use {:?} is not sig", j.kid, j.use_));
    }
    if j.kty != "AKP" {
        return Err(format!("key {:?}: kty {:?} is not AKP", j.kid, j.kty));
    }
    let raw = URL_SAFE_NO_PAD.decode(&j.pub_).map_err(|e| format!("key {:?}: pub: {e}", j.kid))?;
    if raw.len() != PUB_LEN {
        return Err(format!("key {:?}: pub has {} bytes, not {PUB_LEN}", j.kid, raw.len()));
    }
    let enc = EncodedVerifyingKey::<MlDsa44>::try_from(raw.as_slice()).map_err(|_| format!("key {:?}: bad pub", j.kid))?;
    // The required members of RFC 7638 in lexicographic order, with no
    // spaces. pub is base64url, so it needs no JSON escape.
    let thumb = URL_SAFE_NO_PAD.encode(Sha256::digest(format!(r#"{{"alg":"{ALG}","kty":"AKP","pub":"{}"}}"#, j.pub_)));
    if j.kid != thumb {
        return Err(format!("key {:?}: kid is not the thumbprint {thumb:?}", j.kid));
    }
    Ok(VerifyingKey::<MlDsa44>::decode(&enc))
}

/// Reads a JWK set and gives its ML-DSA-44 keys by kid. A key of another
/// algorithm, or one that does not parse, is left out. A set with no usable
/// key, or with a kid that comes twice, is an error: it is not a good key
/// set, and the verifier keeps the last good one.
pub(crate) fn parse_set(b: &[u8]) -> Result<Keys, String> {
    #[derive(Deserialize)]
    struct Set {
        #[serde(default)]
        keys: Vec<serde_json::Value>,
    }
    let set: Set = serde_json::from_slice(b).map_err(|e| format!("JWK set: {e}"))?;
    let mut out = Keys::new();
    let mut refused = Vec::new();
    for raw in set.keys {
        let j: Jwk = match serde_json::from_value(raw) {
            Ok(j) => j,
            Err(e) => {
                refused.push(e.to_string());
                continue;
            }
        };
        match parse_key(&j) {
            Ok(k) => {
                if out.insert(j.kid.clone(), Arc::new(k)).is_some() {
                    return Err(format!("JWK set: kid {:?} comes twice", j.kid));
                }
            }
            Err(e) => refused.push(e),
        }
    }
    if out.is_empty() {
        return Err(format!("JWK set: no usable {ALG} key: {}", refused.join("; ")));
    }
    Ok(out)
}

#[cfg(test)]
pub(crate) mod tests {
    use super::*;
    use futures::executor::block_on;
    use std::sync::atomic::{AtomicUsize, Ordering};

    /// The clock of the fixture (linkchain README, "Interop fixture").
    pub const FIXTURE_NOW: i64 = 1797400000;
    const URL: &str = "https://linkchain.example.local/jwks/magi.json";
    const KID: &str = "f8Ki1jKk92tRDy5cFcdN6I4bjnE6WIVDWoZcl-2eQcY";

    pub fn fixture() -> serde_json::Value {
        serde_json::from_str(include_str!("../testdata/linkchain-tokens.json")).unwrap()
    }

    /// A JWKS server that gives one body, and counts the fetches.
    pub struct StaticFetch {
        pub body: Mutex<Result<Vec<u8>, String>>,
        pub count: AtomicUsize,
    }

    impl StaticFetch {
        pub fn of(f: &serde_json::Value) -> Arc<StaticFetch> {
            Arc::new(StaticFetch { body: Mutex::new(Ok(f["jwks"].to_string().into_bytes())), count: AtomicUsize::new(0) })
        }
        fn count(&self) -> usize {
            self.count.load(Ordering::SeqCst)
        }
    }

    impl Fetch for StaticFetch {
        fn get<'a>(&'a self, url: &'a str) -> FetchFuture<'a> {
            assert_eq!(url, URL);
            self.count.fetch_add(1, Ordering::SeqCst);
            let b = self.body.lock().unwrap().clone();
            Box::pin(async move { b })
        }
    }

    /// `token` with another header and with changed claims. The signature
    /// stays.
    pub fn reencode(token: &str, header: Option<&str>, claims: Option<&dyn Fn(&mut serde_json::Value)>) -> String {
        let p: Vec<&str> = token.split('.').collect();
        let h = header.map_or(p[0].to_string(), |h| URL_SAFE_NO_PAD.encode(h));
        let c = match claims {
            Some(f) => {
                let mut v: serde_json::Value = serde_json::from_slice(&URL_SAFE_NO_PAD.decode(p[1]).unwrap()).unwrap();
                f(&mut v);
                URL_SAFE_NO_PAD.encode(v.to_string())
            }
            None => p[1].to_string(),
        };
        format!("{h}.{c}.{}", p[2])
    }

    fn setup() -> (Linkchain, Arc<StaticFetch>, serde_json::Value) {
        let f = fixture();
        let fetch = StaticFetch::of(&f);
        let lc = block_on(Linkchain::new(f["issuer"].as_str().unwrap(), URL, fetch.clone(), FIXTURE_NOW)).unwrap();
        (lc, fetch, f)
    }

    fn tok<'a>(f: &'a serde_json::Value, n: &str) -> &'a str {
        f["tokens"][n].as_str().unwrap()
    }

    #[test]
    fn fixture_tokens() {
        let (lc, _, f) = setup();
        let v = |n: &str| block_on(lc.verify(tok(&f, n), FIXTURE_NOW));
        let p = v("valid").unwrap();
        assert_eq!(p.scopes, Some(vec!["release:read".to_string(), "release:operate".to_string()]));
        assert_eq!(p.kind, "");
        assert_eq!(v("no_scope").unwrap().scopes, Some(vec![]));
        assert_eq!(v("expired"), Err(LinkchainError::Expired));
        assert_eq!(v("wrong_audience"), Err(LinkchainError::Audience));
        assert_eq!(v("wrong_issuer"), Err(LinkchainError::Issuer));
        assert_eq!(v("other_key"), Err(LinkchainError::UnknownKid));
        // EdDSA is for other audiences only.
        assert_eq!(v("eddsa_release"), Err(LinkchainError::Alg));
        assert_eq!(v("eddsa_wrong_audience"), Err(LinkchainError::Alg));
    }

    #[test]
    fn only_ml_dsa_keys_enter_the_key_set() {
        let (lc, _, f) = setup();
        assert_eq!(f["jwks"]["keys"].as_array().unwrap().len(), 2);
        assert_eq!(lc.kids(), vec![KID.to_string()]);
        // A set with only the EdDSA key has no usable key.
        let eddsa: Vec<_> = f["jwks"]["keys"].as_array().unwrap().iter().filter(|k| k["alg"] == "EdDSA").cloned().collect();
        let e = parse_set(serde_json::json!({"keys": eddsa}).to_string().as_bytes()).unwrap_err();
        assert!(e.contains("no usable ML-DSA-44 key") && e.contains("EdDSA"), "{e}");
        // An ML-DSA key with another alg, another use, or a kid that is not
        // its thumbprint.
        let mldsa = f["jwks"]["keys"].as_array().unwrap().iter().find(|k| k["alg"] == ALG).unwrap().clone();
        for (field, value) in [("alg", "ML-DSA-65"), ("use", "enc"), ("kid", "other"), ("kty", "OKP")] {
            let mut k = mldsa.clone();
            k[field] = value.into();
            assert!(parse_set(serde_json::json!({"keys": [k]}).to_string().as_bytes()).is_err(), "{field}");
        }
        let e = parse_set(serde_json::json!({"keys": [mldsa, mldsa]}).to_string().as_bytes()).unwrap_err();
        assert!(e.contains("comes twice"), "{e}");
    }

    #[test]
    fn header_rules() {
        let (lc, _, f) = setup();
        let valid = tok(&f, "valid");
        let with = |h: &str| block_on(lc.verify(&reencode(valid, Some(h), None), FIXTURE_NOW));
        assert_eq!(with(&format!(r#"{{"alg":"none","kid":"{KID}","typ":"at+jwt"}}"#)), Err(LinkchainError::Alg));
        assert_eq!(with(&format!(r#"{{"alg":"HS256","kid":"{KID}","typ":"at+jwt"}}"#)), Err(LinkchainError::Alg));
        assert_eq!(with(&format!(r#"{{"alg":"ML-DSA-44","kid":"{KID}","typ":"JWT"}}"#)), Err(LinkchainError::Header));
        assert_eq!(with(&format!(r#"{{"alg":"ML-DSA-44","kid":"{KID}","typ":"at+jwt","crit":["exp"]}}"#)), Err(LinkchainError::Header));
        assert_eq!(with(&format!(r#"{{"alg":"ML-DSA-44","kid":"{KID}","typ":"at+jwt","jku":"https://x.example.local"}}"#)), Err(LinkchainError::Header));
        assert_eq!(with(&format!(r#"{{"alg":"ML-DSA-44","kid":"{KID}","kid":"{KID}","typ":"at+jwt"}}"#)), Err(LinkchainError::Header));
        assert_eq!(with(&format!(r#"{{"alg":"ML-DSA-44","typ":"at+jwt"}}"#)), Err(LinkchainError::Header));
        assert_eq!(with(&format!(r#"["ML-DSA-44","{KID}","at+jwt"]"#)), Err(LinkchainError::Malformed));
        assert_eq!(with(r#"{"alg":"ML-DSA-44","kid":"no-such-key","typ":"at+jwt"}"#), Err(LinkchainError::UnknownKid));
        // The same header in the same order verifies: the test changes only
        // what it names.
        assert!(with(&format!(r#"{{"alg":"ML-DSA-44","kid":"{KID}","typ":"at+jwt"}}"#)).is_ok());
    }

    #[test]
    fn token_form_rules() {
        let (lc, _, f) = setup();
        let valid = tok(&f, "valid");
        let v = |t: &str| block_on(lc.verify(t, FIXTURE_NOW));
        let tampered = reencode(valid, None, Some(&|c: &mut serde_json::Value| c["scope"] = "release:admin".into()));
        assert_eq!(v(&tampered), Err(LinkchainError::Signature));
        let (rest, sig) = valid.rsplit_once('.').unwrap();
        let mut other = sig.as_bytes().to_vec();
        other[10] = if other[10] == b'A' { b'B' } else { b'A' };
        assert_eq!(v(&format!("{rest}.{}", String::from_utf8(other).unwrap())), Err(LinkchainError::Signature));
        assert_eq!(v(&format!("{rest}.{sig}=")), Err(LinkchainError::Malformed));
        assert_eq!(v(&format!("{valid}.x")), Err(LinkchainError::Malformed));
        assert_eq!(v(&format!("{rest}.")), Err(LinkchainError::Signature));
        assert_eq!(v(&"a".repeat(MAX_LEN + 1)), Err(LinkchainError::TooLong));
        // At the limit the token is parsed: three parts are missing.
        assert_eq!(v(&"a".repeat(MAX_LEN)), Err(LinkchainError::Malformed));
    }

    #[test]
    fn jwks_size_and_key_length() {
        let (lc, fetch, f) = setup();
        let set = f["jwks"].to_string();
        // JSON allows spaces after the set: pad it to the limit and past it.
        let pad = |n: usize| format!("{set}{}", " ".repeat(n - set.len())).into_bytes();
        *fetch.body.lock().unwrap() = Ok(pad(MAX_JWKS_BYTES));
        assert!(block_on(lc.verify(tok(&f, "valid"), FIXTURE_NOW + REFRESH_INTERVAL)).is_ok());
        assert_eq!(lc.last_fetch_error(), None);
        *fetch.body.lock().unwrap() = Ok(pad(MAX_JWKS_BYTES + 1));
        assert!(block_on(lc.verify(tok(&f, "valid"), FIXTURE_NOW + 2 * REFRESH_INTERVAL)).is_ok());
        assert!(lc.last_fetch_error().unwrap().contains("larger than"));
        // A pub that is one byte short is not an ML-DSA-44 key.
        let mut k = f["jwks"]["keys"].as_array().unwrap().iter().find(|k| k["alg"] == ALG).unwrap().clone();
        let raw = URL_SAFE_NO_PAD.decode(k["pub"].as_str().unwrap()).unwrap();
        assert_eq!(raw.len(), PUB_LEN);
        k["pub"] = URL_SAFE_NO_PAD.encode(&raw[..PUB_LEN - 1]).into();
        let e = parse_set(serde_json::json!({"keys": [k]}).to_string().as_bytes()).unwrap_err();
        assert!(e.contains("1311 bytes"), "{e}");
    }

    #[test]
    fn header_detection_bound() {
        // lib/authn IsLinkchain reads the header of a token of at most
        // 16384 bytes.
        let head = URL_SAFE_NO_PAD.encode(format!(r#"{{"alg":"ML-DSA-44","kid":"{KID}","typ":"at+jwt"}}"#));
        let at = format!("{head}.{}", "a".repeat(16384 - head.len() - 1));
        assert_eq!(at.len(), 16384);
        assert!(crate::is_linkchain(&at));
        assert!(!crate::is_linkchain(&format!("{at}a")));
        assert!(!crate::is_linkchain(&format!("{}.x.y", URL_SAFE_NO_PAD.encode(r#"{"alg":"EdDSA","typ":"at+jwt"}"#))));
    }

    #[test]
    fn time_rules() {
        let (lc, _, f) = setup();
        // exp 1797303600: good until exp + 60 s.
        let exp = 1797303600;
        assert!(block_on(lc.verify(tok(&f, "expired"), exp + LEEWAY - 1)).is_ok());
        assert_eq!(block_on(lc.verify(tok(&f, "expired"), exp + LEEWAY)), Err(LinkchainError::Expired));
        // iat 1797300000: not more than 60 s in the future.
        let iat = 1797300000;
        assert!(block_on(lc.verify(tok(&f, "valid"), iat - LEEWAY)).is_ok());
        assert_eq!(block_on(lc.verify(tok(&f, "valid"), iat - LEEWAY - 1)), Err(LinkchainError::IssuedLater));
    }

    #[test]
    fn jwks_fetch_rules() {
        let (lc, fetch, f) = setup();
        assert_eq!(fetch.count(), 1, "fetch at start");
        let t0 = FIXTURE_NOW;
        let unknown = tok(&f, "other_key");
        assert_eq!(block_on(lc.verify(unknown, t0)), Err(LinkchainError::UnknownKid));
        assert_eq!(fetch.count(), 2, "an unknown kid fetches again");
        assert_eq!(block_on(lc.verify(unknown, t0 + UNKNOWN_KID_INTERVAL - 1)), Err(LinkchainError::UnknownKid));
        assert_eq!(fetch.count(), 2, "at most once in 60 s");
        assert_eq!(block_on(lc.verify(unknown, t0 + UNKNOWN_KID_INTERVAL)), Err(LinkchainError::UnknownKid));
        assert_eq!(fetch.count(), 3);
        // A known kid does not fetch until the key set is 10 minutes old.
        let t1 = t0 + UNKNOWN_KID_INTERVAL;
        assert!(block_on(lc.verify(tok(&f, "valid"), t1 + REFRESH_INTERVAL - 1)).is_ok());
        assert_eq!(fetch.count(), 3);
        // A failed fetch keeps the last good key set.
        *fetch.body.lock().unwrap() = Err("HTTP 503".into());
        assert!(block_on(lc.verify(tok(&f, "valid"), t1 + REFRESH_INTERVAL)).is_ok());
        assert_eq!(fetch.count(), 4, "the interval fetches again");
        assert_eq!(lc.last_fetch_error().as_deref(), Some("HTTP 503"));
        // A set with no usable key is not a good key set either.
        *fetch.body.lock().unwrap() = Ok(br#"{"keys":[]}"#.to_vec());
        assert!(block_on(lc.verify(tok(&f, "valid"), t1 + 2 * REFRESH_INTERVAL)).is_ok());
        assert!(lc.last_fetch_error().unwrap().contains("no usable"));
        *fetch.body.lock().unwrap() = Ok(f["jwks"].to_string().into_bytes());
        assert!(block_on(lc.verify(tok(&f, "valid"), t1 + 3 * REFRESH_INTERVAL)).is_ok());
        assert_eq!(lc.last_fetch_error(), None);
    }

    #[test]
    fn new_needs_a_good_first_fetch_and_an_https_url() {
        let f = fixture();
        let iss = f["issuer"].as_str().unwrap();
        let fetch = StaticFetch::of(&f);
        *fetch.body.lock().unwrap() = Err("connection refused".into());
        let e = block_on(Linkchain::new(iss, URL, fetch, FIXTURE_NOW)).unwrap_err().to_string();
        assert!(e.contains("connection refused"), "{e}");
        assert!(block_on(Linkchain::new("", URL, StaticFetch::of(&f), FIXTURE_NOW)).is_err());
        for ok in ["https://lc.example.local/jwks/magi.json", "http://127.0.0.1:8080/j", "http://localhost/j", "http://[::1]:9/j"] {
            assert!(check_url(ok).is_ok(), "{ok}");
        }
        for bad in ["http://lc.example.local/jwks/magi.json", "https://u@lc.example.local/j", "/jwks/magi.json", "ftp://lc.example.local/j", ""] {
            assert!(check_url(bad).is_err(), "{bad}");
        }
    }
}
