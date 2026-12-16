//! Verification of linkchain audience tokens for the audience "magi".
//!
//! The rules are those of linkchain docs/design.md section 4.4. The
//! reference is verify/verify.go of the linkchain module (the verifier of
//! lib/authn): this module follows it rule by rule, with the algorithm
//! ML-DSA-44 of the audience magi.
//!
//!  1. It refuses a token longer than 8,192 bytes, before it parses it.
//!  2. It refuses a header with a field other than alg, kid, typ, and typ
//!     other than at+jwt.
//!  3. It refuses an alg other than ML-DSA-44, and a JWK whose alg is
//!     different (such a key never enters the key set). EdDSA tokens are
//!     for other audiences.
//!  4. It refuses none, HS*, jku, x5u, jwk, x5c, and crit.
//!  5. iss must equal the issuer, and aud must be one string equal to
//!     "magi".
//!  6. It refuses a token when now >= exp + 60 s. It also refuses a token
//!     whose iat is more than 60 s in the future.
//!  7. It uses strict base64url decoding.
//!  8. It gets the keys over TLS (an http URL only for 127.0.0.1, ::1, or
//!     localhost, in tests): at start ([`Linkchain::new`]), and again when
//!     the key set is 10 minutes old. On an unknown kid it gets them again,
//!     at most once in 60 seconds. When a fetch fails, it keeps the last
//!     good key set.
//!
//! The refresh is done by the verify call that finds the key set old, so
//! there is no background task.

use std::collections::HashMap;
use std::fmt;
use std::future::Future;
use std::pin::Pin;
use std::sync::{Arc, Mutex};
use std::time::Duration;

use base64::Engine;
use base64::engine::general_purpose::URL_SAFE_NO_PAD;
use ml_dsa::{EncodedVerifyingKey, MlDsa44, Signature, VerifyingKey};
use serde::de::{self, Deserializer, MapAccess, Visitor};
use serde::Deserialize;
use serde_json::Value;
use sha2::{Digest, Sha256};

/// The audience of the tokens that Magi accepts.
pub const AUDIENCE: &str = "magi";
/// The one algorithm of the audience magi.
pub const ALG: &str = "ML-DSA-44";
const TYP: &str = "at+jwt";
/// The longest token that verify parses (rule 1).
pub const MAX_LEN: usize = 8192;
/// Seconds after exp in which a token is still good (rule 6). The same
/// skew applies to an iat in the future.
pub const LEEWAY: i64 = 60;
/// Seconds after which verify gets the key set again (rule 8).
pub const REFRESH_INTERVAL: i64 = 600;
/// The shortest time in seconds between two fetches for an unknown kid.
pub const UNKNOWN_KID_INTERVAL: i64 = 60;
/// The longest time of one fetch.
pub const FETCH_TIMEOUT: Duration = Duration::from_secs(10);
/// The largest JWK set that a fetch reads.
pub const MAX_SET_BYTES: usize = 1 << 20;

/// The result of one fetch: the body of the JWK set, or the reason of the
/// failure.
pub type FetchFuture<'a> = Pin<Box<dyn Future<Output = Result<Vec<u8>, String>> + Send + 'a>>;

/// Gets the JWK set. Each service gives its own HTTP client.
///
/// An implementation must:
/// - stop after [`FETCH_TIMEOUT`],
/// - give an error for each status other than 200, also for a redirect
///   (a redirect could leave TLS),
/// - read at most [`MAX_SET_BYTES`] + 1 bytes of the body.
pub trait Fetch: Send + Sync {
    fn get<'a>(&'a self, url: &'a str) -> FetchFuture<'a>;
}

/// The reason of a refusal. The text follows linkchain verify.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum Error {
    TooLong,
    Malformed(String),
    Header(String),
    Alg(String),
    UnknownKid(String),
    Signature,
    Issuer(String),
    Audience(String),
    Expired(i64),
    IssuedInFuture(i64),
}

impl fmt::Display for Error {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Error::TooLong => write!(f, "verify: token longer than {MAX_LEN} bytes"),
            Error::Malformed(m) => write!(f, "verify: malformed token: {m}"),
            Error::Header(m) => write!(f, "verify: bad header: {m}"),
            Error::Alg(m) => write!(f, "verify: algorithm refused: {m}"),
            Error::UnknownKid(k) => write!(f, "verify: unknown kid: {k:?}"),
            Error::Signature => f.write_str("verify: bad signature"),
            Error::Issuer(i) => write!(f, "verify: wrong issuer: {i:?}"),
            Error::Audience(a) => write!(f, "verify: wrong audience: {a}"),
            Error::Expired(exp) => write!(f, "verify: expired: exp {exp}"),
            Error::IssuedInFuture(iat) => write!(f, "verify: issued in the future: iat {iat}"),
        }
    }
}

impl std::error::Error for Error {}

/// The claims of a verified token that Magi uses.
#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct Claims {
    /// sub, for example "user:<id>@<domain>".
    pub subject: String,
    /// The scopes of scope, in their order. Empty when the token has none.
    pub scopes: Vec<String>,
    pub issued_at: i64,
    pub expires: i64,
    /// sid: the session of a person, "" for other subjects.
    pub sid: String,
    /// name: a display name, never an identifier. It can be "".
    pub name: String,
}

type KeySet = HashMap<String, Arc<VerifyingKey<MlDsa44>>>;

struct State {
    keys: KeySet,
    /// The start of the last fetch.
    fetched_at: Option<i64>,
    /// The start of the last fetch for an unknown kid.
    kid_at: Option<i64>,
    fetch_err: Option<String>,
}

/// Verifies the linkchain tokens of one issuer for the audience magi. It is
/// safe for concurrent use.
pub struct Linkchain {
    issuer: String,
    jwks_url: String,
    fetch: Arc<dyn Fetch>,
    /// One fetch at a time.
    fetch_lock: tokio::sync::Mutex<()>,
    state: Mutex<State>,
}

impl fmt::Debug for Linkchain {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("Linkchain").field("issuer", &self.issuer).field("jwks_url", &self.jwks_url).finish_non_exhaustive()
    }
}

impl Linkchain {
    /// Gives a verifier of the tokens whose iss is `issuer`, with the
    /// ML-DSA-44 keys of the JWK set at `jwks_url`. It gets the keys now:
    /// a failed first fetch is an error, as there is no key set to keep.
    /// `now` is the time in Unix seconds.
    pub async fn new(issuer: &str, jwks_url: &str, fetch: Arc<dyn Fetch>, now: i64) -> Result<Self, String> {
        if issuer.is_empty() {
            return Err("verify: an issuer is required".into());
        }
        check_url(jwks_url)?;
        let l = Linkchain {
            issuer: issuer.into(),
            jwks_url: jwks_url.into(),
            fetch,
            fetch_lock: tokio::sync::Mutex::new(()),
            state: Mutex::new(State { keys: HashMap::new(), fetched_at: Some(now), kid_at: None, fetch_err: None }),
        };
        l.refresh().await?;
        Ok(l)
    }

    pub fn issuer(&self) -> &str {
        &self.issuer
    }

    /// Checks the token by all rules of section 4.4 at `now` (Unix seconds)
    /// and gives its claims.
    pub async fn verify(&self, token: &str, now: i64) -> Result<Claims, Error> {
        let p = parse(token)?;
        let fetched = self.due(now, |s| &mut s.fetched_at, REFRESH_INTERVAL);
        if fetched {
            // A failed fetch keeps the last good key set.
            let _ = self.refresh().await;
        }
        let mut k = self.key(&p.kid);
        if k.is_none() && !fetched && self.due(now, |s| &mut s.kid_at, UNKNOWN_KID_INTERVAL) {
            let _ = self.refresh().await;
            k = self.key(&p.kid);
        }
        let k = k.ok_or_else(|| Error::UnknownKid(p.kid.clone()))?;
        let c = check(&p, &k, &self.issuer, now)?;
        Ok(Claims {
            subject: c.sub,
            scopes: c.scope.split_whitespace().map(str::to_string).collect(),
            issued_at: c.iat,
            expires: c.exp,
            sid: c.sid,
            name: c.name,
        })
    }

    /// The error of the last key fetch, or None when it worked. The
    /// verifier uses the last good key set after a failure.
    pub fn last_fetch_error(&self) -> Option<String> {
        self.state.lock().unwrap().fetch_err.clone()
    }

    /// Reports whether the time in `at` is at least `interval` ago. When it
    /// is, it sets that time to now, so that only this caller fetches. A
    /// fetch for any reason also moves the time of the next periodic fetch.
    fn due(&self, now: i64, at: fn(&mut State) -> &mut Option<i64>, interval: i64) -> bool {
        let mut s = self.state.lock().unwrap();
        let slot = at(&mut s);
        if slot.is_some_and(|t| now - t < interval) {
            return false;
        }
        *slot = Some(now);
        s.fetched_at = Some(now);
        true
    }

    fn key(&self, kid: &str) -> Option<Arc<VerifyingKey<MlDsa44>>> {
        self.state.lock().unwrap().keys.get(kid).cloned()
    }

    /// Gets the key set. On success it replaces the key set; on a failure
    /// it keeps the last good one.
    async fn refresh(&self) -> Result<(), String> {
        let _one = self.fetch_lock.lock().await;
        let got = match self.fetch.get(&self.jwks_url).await {
            Ok(b) if b.len() > MAX_SET_BYTES => Err(format!("the JWK set is larger than {MAX_SET_BYTES} bytes")),
            Ok(b) => parse_set(&b),
            Err(e) => Err(e),
        }
        .map_err(|e| format!("verify: get keys from {}: {e}", self.jwks_url));
        let mut s = self.state.lock().unwrap();
        match got {
            Ok(keys) => {
                s.keys = keys;
                s.fetch_err = None;
                Ok(())
            }
            Err(e) => {
                s.fetch_err = Some(e.clone());
                Err(e)
            }
        }
    }
}

/// Accepts an https URL, and an http URL only for a loopback host
/// (127.0.0.1, ::1, or localhost) of a test.
pub fn check_url(raw: &str) -> Result<(), String> {
    let bad = || format!("verify: JWKS URL {raw:?} is not an absolute URL with a host and no user");
    let (scheme, rest) = raw.split_once("://").ok_or_else(bad)?;
    let authority = rest.split(['/', '?', '#']).next().unwrap_or_default();
    if authority.is_empty() || authority.contains('@') {
        return Err(bad());
    }
    let host = match authority.strip_prefix('[') {
        Some(v6) => v6.split(']').next().unwrap_or_default(),
        None => authority.rsplit_once(':').map_or(authority, |(h, _)| h),
    };
    if host.is_empty() {
        return Err(bad());
    }
    if scheme.eq_ignore_ascii_case("https") {
        return Ok(());
    }
    if scheme.eq_ignore_ascii_case("http") && matches!(host.to_ascii_lowercase().as_str(), "127.0.0.1" | "::1" | "localhost") {
        return Ok(());
    }
    Err(format!("verify: JWKS URL {raw:?} is not https (http only for 127.0.0.1 or localhost)"))
}

/// A token after the checks that need no key: its length, its three parts
/// in strict base64url, and its header.
struct Parsed {
    kid: String,
    /// The JWS signing input.
    input: String,
    sig: Vec<u8>,
    payload: Vec<u8>,
}

/// Applies the rules 1, 2, 4, 7, and the alg part of rule 3.
fn parse(token: &str) -> Result<Parsed, Error> {
    if token.len() > MAX_LEN {
        return Err(Error::TooLong);
    }
    let parts: Vec<&str> = token.split('.').collect();
    if parts.len() != 3 {
        return Err(Error::Malformed(format!("want 3 parts, got {}", parts.len())));
    }
    let hb = strict_b64(parts[0]).map_err(|e| Error::Malformed(format!("header: {e}")))?;
    let (alg, kid) = parse_header(&hb)?;
    if alg == "none" || alg.starts_with("HS") {
        return Err(Error::Alg(format!("{alg:?} is never accepted")));
    }
    if alg != ALG {
        return Err(Error::Alg(format!("{alg:?}, the audience uses {ALG:?}")));
    }
    let sig = strict_b64(parts[2]).map_err(|e| Error::Malformed(format!("signature: {e}")))?;
    let payload = strict_b64(parts[1]).map_err(|e| Error::Malformed(format!("claims: {e}")))?;
    Ok(Parsed { kid, input: format!("{}.{}", parts[0], parts[1]), sig, payload })
}

/// Reads a header that has exactly the fields alg, kid, and typ, with typ
/// at+jwt. Gives alg and kid.
fn parse_header(b: &[u8]) -> Result<(String, String), Error> {
    let m = decode_object(b).map_err(|e| Error::Malformed(format!("header: {e}")))?;
    for f in ["crit", "jku", "x5u", "jwk", "x5c"] {
        if m.contains_key(f) {
            return Err(Error::Header(format!("field {f:?} is refused")));
        }
    }
    if let Some(f) = m.keys().find(|f| !matches!(f.as_str(), "alg" | "kid" | "typ")) {
        return Err(Error::Header(format!("unknown field {f:?}")));
    }
    let field = |name: &str| match m.get(name) {
        None => Err(Error::Header(format!("no {name:?}"))),
        Some(Value::String(s)) => Ok(s.clone()),
        Some(_) => Err(Error::Header(format!("{name:?}: not a string"))),
    };
    let (alg, kid, typ) = (field("alg")?, field("kid")?, field("typ")?);
    if typ != TYP {
        return Err(Error::Header(format!("typ {typ:?}, want {TYP:?}")));
    }
    Ok((alg, kid))
}

/// The claims of section 4.1 that a verifier reads.
#[derive(Default)]
struct RawClaims {
    iss: String,
    sub: String,
    aud: String,
    scope: String,
    sid: String,
    name: String,
    iat: i64,
    exp: i64,
}

/// Verifies the signature of `p` with `k`, then the claims: rules 5 and 6.
fn check(p: &Parsed, k: &VerifyingKey<MlDsa44>, issuer: &str, now: i64) -> Result<RawClaims, Error> {
    let sig = Signature::<MlDsa44>::try_from(p.sig.as_slice()).map_err(|_| Error::Signature)?;
    // The empty context, as crypto/mldsa of Go signs.
    if !k.verify_with_context(p.input.as_bytes(), &[], &sig) {
        return Err(Error::Signature);
    }
    let c = parse_claims(&p.payload)?;
    if c.iss != issuer {
        return Err(Error::Issuer(c.iss));
    }
    if c.aud != AUDIENCE {
        return Err(Error::Audience(format!("{:?}", c.aud)));
    }
    if now - LEEWAY >= c.exp {
        return Err(Error::Expired(c.exp));
    }
    if c.iat > now + LEEWAY {
        return Err(Error::IssuedInFuture(c.iat));
    }
    Ok(c)
}

/// Reads the claims by their exact names. It ignores claims that it does
/// not know. aud must be one string, and exp an integer.
fn parse_claims(b: &[u8]) -> Result<RawClaims, Error> {
    let m = decode_object(b).map_err(|e| Error::Malformed(format!("claims: {e}")))?;
    let mut c = RawClaims::default();
    match m.get("aud") {
        Some(Value::String(s)) => c.aud = s.clone(),
        _ => return Err(Error::Audience("aud must be one string".into())),
    }
    if !m.contains_key("exp") {
        return Err(Error::Malformed("no exp".into()));
    }
    for (name, slot) in [("iss", &mut c.iss), ("sub", &mut c.sub), ("scope", &mut c.scope), ("sid", &mut c.sid), ("name", &mut c.name)] {
        match m.get(name) {
            None => {}
            Some(Value::String(s)) => *slot = s.clone(),
            Some(_) => return Err(Error::Malformed(format!("claim {name:?} is not a string"))),
        }
    }
    for name in ["client_id", "jti"] {
        if m.get(name).is_some_and(|v| !v.is_string()) {
            return Err(Error::Malformed(format!("claim {name:?} is not a string")));
        }
    }
    for (name, slot) in [("iat", &mut c.iat), ("exp", &mut c.exp)] {
        match m.get(name) {
            None => {}
            Some(v) => *slot = v.as_i64().ok_or_else(|| Error::Malformed(format!("claim {name:?} is not an integer")))?,
        }
    }
    Ok(c)
}

/// One JSON object and its members. A name that comes twice is an error,
/// and so is data after the object.
struct Object(HashMap<String, Value>);

impl<'de> Deserialize<'de> for Object {
    fn deserialize<D: Deserializer<'de>>(d: D) -> Result<Self, D::Error> {
        struct V;
        impl<'de> Visitor<'de> for V {
            type Value = Object;
            fn expecting(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
                f.write_str("a JSON object")
            }
            fn visit_map<A: MapAccess<'de>>(self, mut a: A) -> Result<Object, A::Error> {
                let mut m = HashMap::new();
                while let Some(k) = a.next_key::<String>()? {
                    if m.contains_key(&k) {
                        return Err(de::Error::custom(format!("name {k:?} comes twice")));
                    }
                    let v: Value = a.next_value()?;
                    m.insert(k, v);
                }
                Ok(Object(m))
            }
        }
        d.deserialize_map(V)
    }
}

fn decode_object(b: &[u8]) -> Result<HashMap<String, Value>, String> {
    serde_json::from_slice::<Object>(b).map(|o| o.0).map_err(|e| e.to_string())
}

/// Decodes base64url with no padding (rule 7). It refuses a non-canonical
/// encoding: padding, line breaks, or unused bits that are not zero.
fn strict_b64(s: &str) -> Result<Vec<u8>, String> {
    let b = URL_SAFE_NO_PAD.decode(s).map_err(|e| e.to_string())?;
    if URL_SAFE_NO_PAD.encode(&b) != s {
        return Err("not canonical base64url".into());
    }
    Ok(b)
}

/// A member of a JWK set (section 4.3). Members that a verifier does not
/// need are ignored; a private member is never read.
#[derive(Deserialize, Default)]
#[serde(default)]
struct Jwk {
    kty: String,
    alg: String,
    #[serde(rename = "use")]
    use_: String,
    #[serde(rename = "pub")]
    public: String,
    kid: String,
}

/// Reads one public JWK. It refuses a key whose alg is not ML-DSA-44
/// (rule 3), a key whose use is not sig, and a kid that is not the RFC 7638
/// thumbprint.
fn parse_key(j: &Jwk) -> Result<VerifyingKey<MlDsa44>, String> {
    if j.alg != ALG {
        return Err(format!("key {:?}: alg {:?}, the audience uses {ALG:?}", j.kid, j.alg));
    }
    if !j.use_.is_empty() && j.use_ != "sig" {
        return Err(format!("key {:?}: use {:?} is not sig", j.kid, j.use_));
    }
    if j.kty != "AKP" {
        return Err(format!("key {:?}: kty {:?} is not a key of {ALG}", j.kid, j.kty));
    }
    let b = strict_b64(&j.public).map_err(|e| format!("key {:?}: pub: {e}", j.kid))?;
    let enc = EncodedVerifyingKey::<MlDsa44>::try_from(b.as_slice())
        .map_err(|_| format!("key {:?}: pub has {} bytes, not the size of an {ALG} key", j.kid, b.len()))?;
    // The required members of RFC 7638 in lexicographic order. pub is
    // canonical base64url, so it needs no JSON escape.
    let members = format!(r#"{{"alg":"{ALG}","kty":"AKP","pub":"{}"}}"#, j.public);
    let thumb = URL_SAFE_NO_PAD.encode(Sha256::digest(members.as_bytes()));
    if j.kid != thumb {
        return Err(format!("key {:?}: kid is not the thumbprint {thumb:?}", j.kid));
    }
    Ok(VerifyingKey::<MlDsa44>::decode(&enc))
}

/// Reads a JWK set and gives its ML-DSA-44 keys by kid. A key of another
/// algorithm, or one that does not parse, is left out. A set with no
/// ML-DSA-44 key, or with a kid that comes twice, is an error: it is not a
/// good key set, and the verifier keeps the last good one.
fn parse_set(b: &[u8]) -> Result<KeySet, String> {
    #[derive(Deserialize)]
    struct Set {
        #[serde(default)]
        keys: Vec<Value>,
    }
    let set: Set = serde_json::from_slice(b).map_err(|e| format!("JWK set: {e}"))?;
    let mut out = KeySet::new();
    let mut refused = Vec::new();
    for raw in set.keys {
        let j = match Jwk::deserialize(raw) {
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
    if out.is_empty() && refused.is_empty() {
        return Err(format!("JWK set: no {ALG} key"));
    }
    if out.is_empty() {
        return Err(format!("JWK set: no usable {ALG} key: {}", refused.join("; ")));
    }
    Ok(out)
}

#[cfg(test)]
pub(crate) mod tests {
    use super::*;
    use std::sync::atomic::{AtomicUsize, Ordering};

    /// The clock of the interop fixture: after the exp of expired
    /// (1797303600) and before the exp of the valid tokens (4102444800).
    pub const NOW: i64 = 1797400000;

    pub fn fixture() -> Value {
        serde_json::from_str(include_str!("../testdata/linkchain-tokens.json")).unwrap()
    }

    pub fn fixture_token(name: &str) -> String {
        fixture()["tokens"][name].as_str().unwrap().to_string()
    }

    pub fn fixture_issuer() -> String {
        fixture()["issuer"].as_str().unwrap().to_string()
    }

    /// A JWK set server for tests: it gives `body`, or an error when `body`
    /// is None, and counts the calls.
    #[derive(Default)]
    pub struct FakeFetch {
        pub body: Mutex<Option<Vec<u8>>>,
        pub calls: AtomicUsize,
    }

    impl FakeFetch {
        pub fn new(body: &[u8]) -> Arc<Self> {
            Arc::new(FakeFetch { body: Mutex::new(Some(body.to_vec())), calls: AtomicUsize::new(0) })
        }
        pub fn set(&self, body: Option<&[u8]>) {
            *self.body.lock().unwrap() = body.map(<[u8]>::to_vec);
        }
        pub fn calls(&self) -> usize {
            self.calls.load(Ordering::SeqCst)
        }
    }

    impl Fetch for FakeFetch {
        fn get<'a>(&'a self, _url: &'a str) -> FetchFuture<'a> {
            self.calls.fetch_add(1, Ordering::SeqCst);
            let r = self.body.lock().unwrap().clone().ok_or_else(|| "HTTP 503".to_string());
            Box::pin(async move { r })
        }
    }

    pub fn fixture_jwks() -> Vec<u8> {
        fixture()["jwks"].to_string().into_bytes()
    }

    pub async fn fixture_verifier() -> (Linkchain, Arc<FakeFetch>) {
        let f = FakeFetch::new(&fixture_jwks());
        let l = Linkchain::new(&fixture_issuer(), "https://linkchain.example.local/jwks/magi.json", f.clone(), NOW).await.unwrap();
        (l, f)
    }

    /// An ML-DSA-44 key of a test, from a fixed seed, and its JWK.
    pub struct TestKey {
        key: ml_dsa::ExpandedSigningKey<MlDsa44>,
        pub kid: String,
        pub jwk: Value,
    }

    impl TestKey {
        pub fn new(seed: u8) -> Self {
            let key = ml_dsa::ExpandedSigningKey::<MlDsa44>::from_seed(&[seed; 32].into());
            let public = URL_SAFE_NO_PAD.encode(key.verifying_key().encode());
            let members = format!(r#"{{"alg":"ML-DSA-44","kty":"AKP","pub":"{public}"}}"#);
            let kid = URL_SAFE_NO_PAD.encode(Sha256::digest(members.as_bytes()));
            let jwk = serde_json::json!({"kty": "AKP", "alg": "ML-DSA-44", "pub": public, "kid": kid, "use": "sig"});
            TestKey { key, kid, jwk }
        }

        /// Signs the header and the claims as they are, so that a test can
        /// make a token that breaks one rule.
        pub fn sign(&self, header: &Value, claims: &Value) -> String {
            let input = format!("{}.{}", URL_SAFE_NO_PAD.encode(header.to_string()), URL_SAFE_NO_PAD.encode(claims.to_string()));
            let sig = self.key.sign_deterministic(input.as_bytes(), &[]).unwrap();
            format!("{input}.{}", URL_SAFE_NO_PAD.encode(sig.encode()))
        }

        /// A good token of `sub` for the audience magi.
        pub fn token(&self, sub: &str, iat: i64) -> String {
            self.sign(&self.header(), &self.claims(sub, iat))
        }

        pub fn header(&self) -> Value {
            serde_json::json!({"alg": "ML-DSA-44", "typ": "at+jwt", "kid": self.kid})
        }

        pub fn claims(&self, sub: &str, iat: i64) -> Value {
            serde_json::json!({"iss": ISSUER, "sub": sub, "aud": "magi", "scope": "release:read", "iat": iat, "exp": iat + 3600, "jti": "t"})
        }

        pub fn jwks(keys: &[&TestKey]) -> Vec<u8> {
            serde_json::json!({"keys": keys.iter().map(|k| k.jwk.clone()).collect::<Vec<_>>()}).to_string().into_bytes()
        }
    }

    pub const ISSUER: &str = "https://linkchain.example.local";
    const URL: &str = "https://linkchain.example.local/jwks/magi.json";

    async fn verifier_of(keys: &[&TestKey], now: i64) -> (Linkchain, Arc<FakeFetch>) {
        let f = FakeFetch::new(&TestKey::jwks(keys));
        (Linkchain::new(ISSUER, URL, f.clone(), now).await.unwrap(), f)
    }

    #[tokio::test]
    async fn interop_fixture_good_tokens() {
        let (l, _) = fixture_verifier().await;
        let sub = "user:019d0000-0000-7000-8000-000000000001@example.local";
        let c = l.verify(&fixture_token("valid"), NOW).await.unwrap();
        assert_eq!(
            c,
            Claims {
                subject: sub.into(),
                scopes: vec!["release:read".into(), "release:operate".into()],
                issued_at: 1797300000,
                expires: 4102444800,
                sid: "ses_fixture".into(),
                name: "Alex".into()
            }
        );
        let c = l.verify(&fixture_token("no_scope"), NOW).await.unwrap();
        assert_eq!(c.subject, sub);
        assert!(c.scopes.is_empty());
    }

    #[tokio::test]
    async fn interop_fixture_bad_tokens() {
        let (l, _) = fixture_verifier().await;
        let refused = |name: &str| {
            let t = fixture_token(name);
            let l = &l;
            async move { l.verify(&t, NOW).await.unwrap_err() }
        };
        assert_eq!(refused("expired").await, Error::Expired(1797303600));
        assert_eq!(refused("wrong_audience").await, Error::Audience("\"other\"".into()));
        assert_eq!(refused("wrong_issuer").await, Error::Issuer("https://evil.example.local".into()));
        assert_eq!(refused("other_key").await, Error::UnknownKid("tWpG_yGbGrlri8kdwB0R4oqj29kJPpeRtxlpQ4puY5E".into()));
        for name in ["eddsa_release", "eddsa_wrong_audience"] {
            match refused(name).await {
                Error::Alg(m) => assert!(m.contains("\"EdDSA\""), "{name}: {m}"),
                e => panic!("{name}: {e}"),
            }
        }
    }

    #[tokio::test]
    async fn expiry_has_a_skew_of_60_seconds() {
        let (l, _) = fixture_verifier().await;
        let t = fixture_token("expired");
        assert!(l.verify(&t, 1797303600 + 59).await.is_ok());
        assert_eq!(l.verify(&t, 1797303600 + 60).await.unwrap_err(), Error::Expired(1797303600));
    }

    #[tokio::test]
    async fn the_eddsa_key_of_the_fixture_is_left_out() {
        let set = parse_set(&fixture_jwks()).unwrap();
        assert_eq!(set.keys().collect::<Vec<_>>(), vec!["f8Ki1jKk92tRDy5cFcdN6I4bjnE6WIVDWoZcl-2eQcY"]);
        let ed = serde_json::json!({"keys": [fixture()["jwks"]["keys"][1]]}).to_string();
        let e = parse_set(ed.as_bytes()).unwrap_err();
        assert!(e.contains("no usable ML-DSA-44 key") && e.contains("alg \"EdDSA\""), "{e}");
    }

    #[test]
    fn jwk_rules() {
        let k = TestKey::new(1);
        let with = |f: &dyn Fn(&mut Value)| {
            let mut j = k.jwk.clone();
            f(&mut j);
            parse_set(serde_json::json!({"keys": [j]}).to_string().as_bytes()).unwrap_err()
        };
        assert!(with(&|j| j["use"] = "enc".into()).contains("use \"enc\" is not sig"));
        assert!(with(&|j| j["kty"] = "OKP".into()).contains("kty \"OKP\""));
        assert!(with(&|j| j["kid"] = "other".into()).contains("kid is not the thumbprint"));
        assert!(with(&|j| j["pub"] = "AAAA".into()).contains("pub has 3 bytes"));
        assert!(with(&|j| j["alg"] = "EdDSA".into()).contains("alg \"EdDSA\""));
        assert_eq!(parse_set(br#"{"keys":[]}"#).unwrap_err(), "JWK set: no ML-DSA-44 key");
        let dup = serde_json::json!({"keys": [k.jwk, k.jwk]}).to_string();
        assert!(parse_set(dup.as_bytes()).unwrap_err().contains("comes twice"));
    }

    #[tokio::test]
    async fn header_rules() {
        let k = TestKey::new(1);
        let (l, _) = verifier_of(&[&k], NOW).await;
        let claims = k.claims("user:a@example.local", NOW);
        let bad = |h: Value| {
            let t = k.sign(&h, &claims);
            let l = &l;
            async move { l.verify(&t, NOW).await.unwrap_err() }
        };
        let kid = k.kid.as_str();
        assert_eq!(bad(serde_json::json!({"alg": "none", "typ": "at+jwt", "kid": kid})).await, Error::Alg("\"none\" is never accepted".into()));
        assert_eq!(bad(serde_json::json!({"alg": "HS256", "typ": "at+jwt", "kid": kid})).await, Error::Alg("\"HS256\" is never accepted".into()));
        assert_eq!(
            bad(serde_json::json!({"alg": "ML-DSA-44", "typ": "at+jwt", "kid": kid, "crit": ["exp"]})).await,
            Error::Header("field \"crit\" is refused".into())
        );
        assert_eq!(
            bad(serde_json::json!({"alg": "ML-DSA-44", "typ": "at+jwt", "kid": kid, "jku": "https://x.example.local"})).await,
            Error::Header("field \"jku\" is refused".into())
        );
        assert_eq!(
            bad(serde_json::json!({"alg": "ML-DSA-44", "typ": "at+jwt", "kid": kid, "cty": "x"})).await,
            Error::Header("unknown field \"cty\"".into())
        );
        assert_eq!(bad(serde_json::json!({"alg": "ML-DSA-44", "typ": "JWT", "kid": kid})).await, Error::Header("typ \"JWT\", want \"at+jwt\"".into()));
        assert_eq!(bad(serde_json::json!({"alg": "ML-DSA-44", "typ": "at+jwt"})).await, Error::Header("no \"kid\"".into()));
        assert_eq!(bad(serde_json::json!({"alg": "ML-DSA-44", "typ": "at+jwt", "kid": "nokey"})).await, Error::UnknownKid("nokey".into()));
        // A name that comes twice in the header.
        let dup = format!(r#"{{"alg":"ML-DSA-44","typ":"at+jwt","kid":"{kid}","kid":"{kid}"}}"#);
        let t = format!("{}.{}.AAAA", URL_SAFE_NO_PAD.encode(dup), URL_SAFE_NO_PAD.encode(claims.to_string()));
        match l.verify(&t, NOW).await.unwrap_err() {
            Error::Malformed(m) => assert!(m.contains("comes twice"), "{m}"),
            e => panic!("{e}"),
        }
    }

    #[tokio::test]
    async fn token_rules() {
        let k = TestKey::new(1);
        let (l, _) = verifier_of(&[&k], NOW).await;
        let good = k.token("user:a@example.local", NOW);
        assert!(l.verify(&good, NOW).await.is_ok());
        let parts: Vec<&str> = good.split('.').collect();

        // A changed payload: the signature does not match.
        let mut claims = k.claims("user:a@example.local", NOW);
        claims["scope"] = "release:admin".into();
        let tampered = format!("{}.{}.{}", parts[0], URL_SAFE_NO_PAD.encode(claims.to_string()), parts[2]);
        assert_eq!(l.verify(&tampered, NOW).await.unwrap_err(), Error::Signature);
        // A signature of the wrong size.
        assert_eq!(l.verify(&format!("{}.{}.AAAA", parts[0], parts[1]), NOW).await.unwrap_err(), Error::Signature);
        // Not canonical base64url: padding.
        match l.verify(&format!("{}.{}.{}=", parts[0], parts[1], parts[2]), NOW).await.unwrap_err() {
            Error::Malformed(m) => assert!(m.starts_with("signature:"), "{m}"),
            e => panic!("{e}"),
        }
        assert_eq!(l.verify(&format!("{good}.x"), NOW).await.unwrap_err(), Error::Malformed("want 3 parts, got 4".into()));
        assert_eq!(l.verify(&"a".repeat(MAX_LEN + 1), NOW).await.unwrap_err(), Error::TooLong);

        // iat in the future: a skew of 60 s.
        assert!(l.verify(&k.token("user:a@example.local", NOW + 60), NOW).await.is_ok());
        assert_eq!(l.verify(&k.token("user:a@example.local", NOW + 61), NOW).await.unwrap_err(), Error::IssuedInFuture(NOW + 61));

        let claims_with = |f: &dyn Fn(&mut Value)| {
            let mut c = k.claims("user:a@example.local", NOW);
            f(&mut c);
            k.sign(&k.header(), &c)
        };
        let t = claims_with(&|c| c["aud"] = serde_json::json!(["magi"]));
        assert_eq!(l.verify(&t, NOW).await.unwrap_err(), Error::Audience("aud must be one string".into()));
        let t = claims_with(&|c| {
            c.as_object_mut().unwrap().remove("exp");
        });
        assert_eq!(l.verify(&t, NOW).await.unwrap_err(), Error::Malformed("no exp".into()));
        let t = claims_with(&|c| c["exp"] = serde_json::json!(4102444800.5));
        assert_eq!(l.verify(&t, NOW).await.unwrap_err(), Error::Malformed("claim \"exp\" is not an integer".into()));
        let t = claims_with(&|c| c["sub"] = Value::Null);
        assert_eq!(l.verify(&t, NOW).await.unwrap_err(), Error::Malformed("claim \"sub\" is not a string".into()));
        let t = claims_with(&|c| c["scope"] = "a  b c".into());
        assert_eq!(l.verify(&t, NOW).await.unwrap().scopes, vec!["a", "b", "c"]);
    }

    #[tokio::test]
    async fn unknown_kid_fetches_again_at_most_once_in_60_seconds() {
        let (old, new) = (TestKey::new(1), TestKey::new(2));
        let (l, f) = verifier_of(&[&old], NOW).await;
        assert_eq!(f.calls(), 1);
        let t = new.token("user:a@example.local", NOW);
        // The issuer rotates its key: the first unknown kid fetches again.
        f.set(Some(&TestKey::jwks(&[&old, &new])));
        assert!(l.verify(&t, NOW + 1).await.is_ok());
        assert_eq!(f.calls(), 2);
        // Another unknown kid within 60 s does not fetch.
        let other = TestKey::new(3).token("user:a@example.local", NOW);
        assert_eq!(l.verify(&other, NOW + 30).await.unwrap_err(), Error::UnknownKid(TestKey::new(3).kid));
        assert_eq!(f.calls(), 2);
        // After 60 s it fetches again.
        assert!(l.verify(&other, NOW + 61).await.is_err());
        assert_eq!(f.calls(), 3);
    }

    #[tokio::test]
    async fn refresh_after_10_minutes_keeps_the_last_good_set() {
        let k = TestKey::new(1);
        let (l, f) = verifier_of(&[&k], NOW).await;
        let t = k.token("user:a@example.local", NOW);
        assert!(l.verify(&t, NOW + REFRESH_INTERVAL - 1).await.is_ok());
        assert_eq!(f.calls(), 1);
        // The fetch fails: the old key set stays.
        f.set(None);
        assert!(l.verify(&t, NOW + REFRESH_INTERVAL).await.is_ok());
        assert_eq!(f.calls(), 2);
        assert!(l.last_fetch_error().unwrap().contains("HTTP 503"));
        // A set with no usable key is not a good set either.
        f.set(Some(br#"{"keys":[]}"#));
        assert!(l.verify(&t, NOW + 2 * REFRESH_INTERVAL).await.is_ok());
        assert_eq!(f.calls(), 3);
        // A good set without the key replaces the set.
        f.set(Some(&TestKey::jwks(&[&TestKey::new(2)])));
        assert!(l.verify(&t, NOW + 3 * REFRESH_INTERVAL).await.is_err());
        assert_eq!(l.last_fetch_error(), None);
    }

    #[tokio::test]
    async fn new_needs_the_keys_and_a_tls_url() {
        let f = FakeFetch::new(b"");
        f.set(None);
        let e = Linkchain::new(ISSUER, URL, f, NOW).await.unwrap_err();
        assert!(e.contains("HTTP 503"), "{e}");
        let big = FakeFetch::new(&vec![b' '; MAX_SET_BYTES + 1]);
        let e = Linkchain::new(ISSUER, URL, big, NOW).await.unwrap_err();
        assert!(e.contains("larger than"), "{e}");
        let f = FakeFetch::new(&TestKey::jwks(&[&TestKey::new(1)]));
        let e = Linkchain::new("", URL, f.clone(), NOW).await.unwrap_err();
        assert!(e.contains("issuer is required"), "{e}");
        let e = Linkchain::new(ISSUER, "http://linkchain.example.local/jwks/magi.json", f.clone(), NOW).await.unwrap_err();
        assert!(e.contains("is not https"), "{e}");
        assert_eq!(f.calls(), 0);
    }

    #[test]
    fn url_rules() {
        for ok in ["https://linkchain.example.local/jwks/magi.json", "http://127.0.0.1:8080/j", "http://localhost/j", "http://[::1]:9/j", "HTTPS://h.example.local"] {
            assert_eq!(check_url(ok), Ok(()), "{ok}");
        }
        for bad in ["http://linkchain.example.local/j", "https://user@h.example.local/j", "linkchain.example.local", "https:///j", "ftp://h.example.local", "http://127.0.0.1.example.local/j"] {
            assert!(check_url(bad).is_err(), "{bad}");
        }
    }
}
