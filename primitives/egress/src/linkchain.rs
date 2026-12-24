//! The tokens of the proxy for its calls to Magi, from a linkchain
//! credential. This is the behavior of the linkchain form of the Go programs
//! (lib/authn/tokens, Linkchain, with
//! github.com/catalystcommunity/linkchain/tokensource):
//!
//! - The credential (a token of the audience linkchain) is in a file. At 2/3
//!   of its life, the proxy renews it with an exchange to linkchain, and
//!   writes the new credential to the file atomically, with mode 600.
//! - A token of the audience magi comes from an exchange of the credential.
//!   The proxy keeps it, and gets a new one at 2/3 of its life, before it
//!   expires.
//! - A refused renewal (a service credential does not renew) is tried again
//!   after REFUSED_RETRY, another failure after FAILED_RETRY. The current
//!   credential stays in use until it expires.
//!
//! The call is TokenService/exchange of the linkchain contract
//! (contracts/linkchain.csil): POST <url>/rpc/TokenService/exchange with a
//! CBOR body, with the CBOR transport of the calls to Magi (src/magi.rs).
//! The exchange has no bearer token: the credential is the proof. Only the
//! token of the audience magi goes to Magi.
//!
//! Unlike tokensource, the proxy does not do the legacy renewal of a magi1
//! token: a magi1 token in the credential file stops the start, so a magi1
//! token never goes to linkchain.

use std::io::Write as _;
use std::os::unix::fs::{OpenOptionsExt as _, PermissionsExt as _};
use std::path::{Path, PathBuf};
use std::sync::Arc;
use std::time::Duration;

use base64::Engine as _;
use bytes::Bytes;
use ciborium::Value;
use http_body_util::{BodyExt as _, Full, Limited};

use crate::net::Client;

/// The environment variables of the linkchain form, the same as the Go
/// programs (tokens.EnvLinkchainURL, tokens.EnvLinkchainCredentialFile).
pub const ENV_URL: &str = "MAGI_LINKCHAIN_URL";
pub const ENV_CREDENTIAL_FILE: &str = "MAGI_LINKCHAIN_CREDENTIAL_FILE";
/// The audience of the tokens for Magi.
pub const AUDIENCE: &str = "magi";
/// The audience of a credential. An exchange for it is a renewal.
pub const CREDENTIAL_AUDIENCE: &str = "linkchain";
/// The subject_token_type of a credential.
pub const CREDENTIAL_TYPE: &str = "urn:linkchain:token-type:credential";
/// The wait after linkchain refused a renewal (an HTTP 4xx other than 429),
/// and after another failure (tokensource.RefusedRetry, FailedRetry).
pub const REFUSED_RETRY: Duration = Duration::from_secs(3600);
pub const FAILED_RETRY: Duration = Duration::from_secs(60);
/// The longest time of one call to linkchain (tokensource.CallTimeout).
pub const CALL_TIMEOUT: Duration = Duration::from_secs(30);
const SERVICE: &str = "TokenService";
const MAGI1_PREFIX: &str = "magi1.";
const MAX_BODY: usize = 1 << 20;

/// A token and its life, in Unix milliseconds.
#[derive(Debug, Clone)]
struct Held {
    token: String,
    start_ms: u64,
    exp_ms: u64,
}

impl Held {
    /// At or after 2/3 of the life.
    fn due(&self, now_ms: u64) -> bool {
        now_ms >= self.start_ms + (self.exp_ms.saturating_sub(self.start_ms)) * 2 / 3
    }
}

struct State {
    cred: Held,
    /// No renewal before this time after a failed renewal.
    renew_after_ms: u64,
    token: Option<Held>,
}

/// The failure of one exchange.
#[derive(Debug)]
enum CallError {
    /// linkchain answered with an error status.
    Status { code: i64, message: String },
    /// No answer, or an answer that is not the contract.
    Failed(String),
}

impl CallError {
    /// linkchain refused the request: a second try soon gets the same answer.
    fn refused(&self) -> bool {
        matches!(self, CallError::Status { code, .. } if (400..500).contains(code) && *code != 429)
    }
}

impl std::fmt::Display for CallError {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            CallError::Status { code, message } => write!(f, "linkchain refused the exchange: {code}: {message}"),
            CallError::Failed(e) => write!(f, "linkchain: {e}"),
        }
    }
}

/// The answer of an exchange (ExchangeResponse).
#[derive(Debug, Clone, PartialEq)]
pub struct Exchanged {
    pub token: String,
    pub audience: String,
    pub subject: String,
    pub scope: Vec<String>,
    pub expires_ms: u64,
}

/// Gives the tokens of the audience magi from a linkchain credential. It is
/// safe for concurrent use: one exchange at a time.
pub struct Linkchain {
    base: String,
    path: PathBuf,
    client: Client,
    now: Arc<dyn Fn() -> u64 + Send + Sync>,
    state: tokio::sync::Mutex<State>,
}

impl Linkchain {
    /// The linkchain at base (its public URL) with the credential in the file
    /// credential_file. It reads the file now: a file that is not there, that
    /// has no credential, or that has a magi1 token is an error.
    pub fn new(base: &str, credential_file: PathBuf, client: Client) -> anyhow::Result<Self> {
        check_url(base)?;
        let text = std::fs::read_to_string(&credential_file)
            .map_err(|e| anyhow::anyhow!("linkchain credential file {}: {e}", credential_file.display()))?;
        let cred = parse_credential(text.trim()).map_err(|e| anyhow::anyhow!("linkchain credential file {}: {e}", credential_file.display()))?;
        Ok(Linkchain {
            base: base.trim_end_matches('/').to_string(),
            path: credential_file,
            client,
            now: Arc::new(crate::now_ms),
            state: tokio::sync::Mutex::new(State { cred, renew_after_ms: 0, token: None }),
        })
    }

    /// Takes the time (Unix milliseconds) from now. A test gives a fake clock.
    pub fn with_clock(mut self, now: Arc<dyn Fn() -> u64 + Send + Sync>) -> Self {
        self.now = now;
        self
    }

    /// A token of the audience magi. It is kept until 2/3 of its life. When
    /// a new one fails, the kept token is used while it is still valid.
    pub async fn token(&self) -> Result<String, String> {
        let mut st = self.state.lock().await;
        let now = (self.now)();
        if let Some(k) = &st.token
            && !k.due(now)
        {
            return Ok(k.token.clone());
        }
        match self.new_token(&mut st, now).await {
            Ok(t) => Ok(t),
            Err(e) => match &st.token {
                Some(k) if now < k.exp_ms => {
                    tracing::warn!(error = %e, "no new token from linkchain; the kept token is still valid");
                    Ok(k.token.clone())
                }
                _ => Err(e),
            },
        }
    }

    /// The credential, renewed first when 2/3 of its life has passed.
    pub async fn credential(&self) -> Result<String, String> {
        let mut st = self.state.lock().await;
        self.current_credential(&mut st).await
    }

    async fn new_token(&self, st: &mut State, now: u64) -> Result<String, String> {
        let cred = self.current_credential(st).await?;
        let r = self.exchange(&cred, AUDIENCE).await.map_err(|e| format!("token of {AUDIENCE}: {e}"))?;
        if r.expires_ms <= now {
            return Err(format!("token of {AUDIENCE}: linkchain gave a token that expires at once"));
        }
        if r.token.starts_with(MAGI1_PREFIX) || r.token == cred {
            return Err(format!("token of {AUDIENCE}: linkchain gave no access token"));
        }
        st.token = Some(Held { token: r.token.clone(), start_ms: now, exp_ms: r.expires_ms });
        Ok(r.token)
    }

    async fn current_credential(&self, st: &mut State) -> Result<String, String> {
        let now = (self.now)();
        if now < st.renew_after_ms || !st.cred.due(now) {
            if now >= st.cred.exp_ms {
                return Err(format!("the linkchain credential expired at Unix time {}", st.cred.exp_ms / 1000));
            }
            return Ok(st.cred.token.clone());
        }
        match self.renew(st).await {
            Ok(()) => {
                st.renew_after_ms = 0;
                tracing::info!(file = %self.path.display(), "linkchain credential renewed");
                Ok(st.cred.token.clone())
            }
            Err(e) => {
                let wait = if e.refused() { REFUSED_RETRY } else { FAILED_RETRY };
                st.renew_after_ms = now + wait.as_millis() as u64;
                if now < st.cred.exp_ms {
                    tracing::warn!(error = %e, retry_s = wait.as_secs(), "renewal of the linkchain credential failed; the current credential is still valid");
                    Ok(st.cred.token.clone())
                } else {
                    Err(format!("the linkchain credential expired, and its renewal failed: {e}"))
                }
            }
        }
    }

    /// Exchanges the credential for a new one, and writes it to the file
    /// before it uses it.
    async fn renew(&self, st: &mut State) -> Result<(), CallError> {
        let r = self.exchange(&st.cred.token, CREDENTIAL_AUDIENCE).await?;
        let h = parse_credential(&r.token).map_err(|e| CallError::Failed(format!("renewal: {e}")))?;
        write_atomic(&self.path, format!("{}\n", r.token).as_bytes())
            .map_err(|e| CallError::Failed(format!("write the credential file {}: {e}", self.path.display())))?;
        st.cred = h;
        Ok(())
    }

    async fn exchange(&self, subject_token: &str, audience: &str) -> Result<Exchanged, CallError> {
        let body = encode_request(subject_token, audience);
        let req = http::Request::post(format!("{}/rpc/{SERVICE}/exchange", self.base))
            .header(http::header::CONTENT_TYPE, "application/cbor")
            .body(Full::new(Bytes::from(body)))
            .map_err(|e| CallError::Failed(e.to_string()))?;
        let res = tokio::time::timeout(CALL_TIMEOUT, async {
            let res = self.client.request(req).await.map_err(|e| CallError::Failed(e.to_string()))?;
            let status = res.status();
            let body = Limited::new(res.into_body(), MAX_BODY)
                .collect()
                .await
                .map_err(|e| CallError::Failed(format!("read the answer: {e}")))?
                .to_bytes();
            Ok::<_, CallError>((status, body))
        })
        .await
        .map_err(|_| CallError::Failed(format!("no answer in {} s", CALL_TIMEOUT.as_secs())))??;
        let (status, body) = res;
        if status != http::StatusCode::OK {
            return Err(status_error(status.as_u16(), &body));
        }
        decode_response(&body).map_err(|e| CallError::Failed(format!("decode ExchangeResponse: {e}")))
    }
}

/// The error of a non-200 answer: the JSON body {"code", "message"} of
/// linkchain, else the status and the body.
fn status_error(status: u16, body: &[u8]) -> CallError {
    let v = serde_json::from_slice::<serde_json::Value>(body).ok();
    let code = v.as_ref().and_then(|v| v["code"].as_i64()).filter(|c| *c != 0);
    match code {
        Some(code) => CallError::Status { code, message: v.as_ref().and_then(|v| v["message"].as_str()).unwrap_or_default().to_string() },
        None => CallError::Status { code: status.into(), message: String::from_utf8_lossy(body).trim().to_string() },
    }
}

/// The URL must be absolute with a host, and https. Only a test can use
/// http with a loopback host.
fn check_url(base: &str) -> anyhow::Result<()> {
    let bad = || anyhow::anyhow!("linkchain URL {base:?} is not an absolute URL with a host");
    let u: http::Uri = base.parse().map_err(|_| bad())?;
    let auth = u.authority().ok_or_else(bad)?;
    if u.scheme().is_none() || auth.as_str().contains('@') || u.query().is_some() || base.contains('#') || auth.host().is_empty() {
        return Err(bad());
    }
    let host = auth.host().trim_start_matches('[').trim_end_matches(']').to_ascii_lowercase();
    match u.scheme_str() {
        Some("https") => Ok(()),
        Some("http") if matches!(host.as_str(), "127.0.0.1" | "::1" | "localhost") => Ok(()),
        _ => Err(anyhow::anyhow!("linkchain URL {base:?} is not https (http only for 127.0.0.1 or localhost)")),
    }
}

/// Reads iat and exp of a credential. The proxy does not check the
/// signature: linkchain checks it at each exchange.
fn parse_credential(tok: &str) -> Result<Held, String> {
    if tok.starts_with(MAGI1_PREFIX) {
        return Err("it has a magi1 token, not a linkchain credential. A magi1 token never goes to linkchain: put a linkchain credential in the file".into());
    }
    let parts: Vec<&str> = tok.split('.').collect();
    if parts.len() != 3 {
        return Err("not a token (want 3 parts)".into());
    }
    let b = base64::engine::general_purpose::URL_SAFE_NO_PAD.decode(parts[1]).map_err(|e| format!("token claims: {e}"))?;
    let c: serde_json::Value = serde_json::from_slice(&b).map_err(|e| format!("token claims: {e}"))?;
    match (c["iat"].as_u64(), c["exp"].as_u64()) {
        (Some(iat), Some(exp)) if exp > iat => Ok(Held { token: tok.to_string(), start_ms: iat * 1000, exp_ms: exp * 1000 }),
        _ => Err("the token has no iat and exp with exp after iat".into()),
    }
}

/// Writes data to a new file of mode 600 in the directory of path, and
/// renames it to path: a reader sees the old file or the new one, never a
/// part.
fn write_atomic(path: &Path, data: &[u8]) -> std::io::Result<()> {
    let dir = path.parent().filter(|d| !d.as_os_str().is_empty()).unwrap_or(Path::new("."));
    let name = path.file_name().map(|n| n.to_string_lossy().into_owned()).unwrap_or_default();
    let tmp = dir.join(format!(".{name}.tmp-{:016x}", rand::random::<u64>()));
    let res = (|| {
        let mut f = std::fs::OpenOptions::new().write(true).create_new(true).mode(0o600).open(&tmp)?;
        // The umask can only remove bits; set_permissions makes the mode exact.
        f.set_permissions(std::fs::Permissions::from_mode(0o600))?;
        f.write_all(data)?;
        f.sync_all()?;
        drop(f);
        std::fs::rename(&tmp, path)
    })();
    if res.is_err() {
        let _ = std::fs::remove_file(&tmp);
    }
    res
}

/// ExchangeRequest in canonical CBOR: the keys in length-first order, as
/// the generated codec of linkchain writes them.
pub fn encode_request(subject_token: &str, audience: &str) -> Vec<u8> {
    let v = Value::Map(vec![
        (Value::Text("audience".into()), Value::Text(audience.into())),
        (Value::Text("subject_token".into()), Value::Text(subject_token.into())),
        (Value::Text("subject_token_type".into()), Value::Text(CREDENTIAL_TYPE.into())),
    ]);
    crate::magi::encode(&v)
}

/// ExchangeResponse from CBOR. Each field of the contract is required.
pub fn decode_response(body: &[u8]) -> Result<Exchanged, String> {
    let v: Value = ciborium::from_reader(body).map_err(|e| e.to_string())?;
    let m = v.as_map().ok_or("not a map")?;
    let field = |k: &str| m.iter().find(|(key, _)| key.as_text() == Some(k)).map(|(_, v)| v).ok_or(format!("no {k}"));
    let text = |k: &str| field(k)?.as_text().map(str::to_string).ok_or(format!("{k} is not text"));
    let scope = field("scope")?
        .as_array()
        .ok_or("scope is not an array")?
        .iter()
        .map(|s| s.as_text().map(str::to_string).ok_or("scope has an item that is not text".to_string()))
        .collect::<Result<Vec<_>, _>>()?;
    let expires_ms = field("expires_ms")?
        .as_integer()
        .and_then(|i| u64::try_from(i).ok())
        .ok_or("expires_ms is not an unsigned integer")?;
    Ok(Exchanged { token: text("token")?, audience: text("audience")?, subject: text("subject")?, scope, expires_ms })
}

#[cfg(test)]
pub mod tests {
    use super::*;
    use std::collections::HashSet;
    use std::sync::Mutex;
    use std::sync::atomic::{AtomicU64, Ordering};

    /// The bytes of the generated Go codec of linkchain (api.EncodeExchangeRequest
    /// with subject_token "h.c.s", the credential type, and the audience magi).
    const GO_REQUEST: &str = "a36861756469656e6365646d6167696d7375626a6563745f746f6b656e65682e632e73727375626a6563745f746f6b656e5f74797065782375726e3a6c696e6b636861696e3a746f6b656e2d747970653a63726564656e7469616c";
    /// api.EncodeExchangeResponse of {token "h.t.s", audience magi, subject
    /// service:egress, scope [magi:egress], expires_ms 1767225600000}.
    const GO_RESPONSE: &str = "a56573636f7065816b6d6167693a65677265737365746f6b656e65682e742e73677375626a6563746e736572766963653a6567726573736861756469656e6365646d6167696a657870697265735f6d731b0000019b76daa800";

    /// ExchangeResponse in canonical CBOR, as the generated codec of
    /// linkchain writes it (the fake linkchain answers with it).
    pub fn encode_response(r: &Exchanged) -> Vec<u8> {
        let v = Value::Map(vec![
            (Value::Text("scope".into()), Value::Array(r.scope.iter().map(|s| Value::Text(s.clone())).collect())),
            (Value::Text("token".into()), Value::Text(r.token.clone())),
            (Value::Text("subject".into()), Value::Text(r.subject.clone())),
            (Value::Text("audience".into()), Value::Text(r.audience.clone())),
            (Value::Text("expires_ms".into()), Value::Integer(r.expires_ms.into())),
        ]);
        crate::magi::encode(&v)
    }

    /// ExchangeRequest from CBOR, as the codec of linkchain reads it: the
    /// three required text fields, and only the optional fields of the
    /// contract besides them.
    fn decode_request(body: &[u8]) -> Result<(String, String, String), String> {
        let v: Value = ciborium::from_reader(body).map_err(|e| e.to_string())?;
        let m = v.as_map().ok_or("not a map")?;
        for (k, _) in m {
            let k = k.as_text().ok_or("a key is not text")?;
            if !["subject_token", "subject_token_type", "audience", "scope", "actor_token", "actor_token_type"].contains(&k) {
                return Err(format!("unknown field {k}"));
            }
        }
        let text = |k: &str| {
            m.iter().find(|(key, _)| key.as_text() == Some(k)).and_then(|(_, v)| v.as_text()).map(str::to_string).ok_or(format!("missing field {k}"))
        };
        Ok((text("subject_token")?, text("subject_token_type")?, text("audience")?))
    }

    #[test]
    fn codec_is_the_codec_of_linkchain() {
        assert_eq!(hex::encode(encode_request("h.c.s", AUDIENCE)), GO_REQUEST);
        let want = Exchanged {
            token: "h.t.s".into(),
            audience: "magi".into(),
            subject: "service:egress".into(),
            scope: vec!["magi:egress".into()],
            expires_ms: 1767225600000,
        };
        assert_eq!(decode_response(&hex::decode(GO_RESPONSE).unwrap()).unwrap(), want);
        assert_eq!(hex::encode(encode_response(&want)), GO_RESPONSE);
        assert_eq!(decode_request(&hex::decode(GO_REQUEST).unwrap()).unwrap(), ("h.c.s".into(), CREDENTIAL_TYPE.into(), "magi".into()));
        // A response without a required field is not the contract.
        let mut m = ciborium::from_reader::<Value, _>(&hex::decode(GO_RESPONSE).unwrap()[..]).unwrap();
        if let Value::Map(e) = &mut m {
            e.retain(|(k, _)| k.as_text() != Some("expires_ms"));
        }
        assert_eq!(decode_response(&crate::magi::encode(&m)).unwrap_err(), "no expires_ms");
    }

    /// One exchange that the fake got.
    #[derive(Debug, Clone)]
    pub struct Seen {
        pub subject_token: String,
        pub audience: String,
        pub authorization: Option<String>,
    }

    #[derive(Default)]
    struct FakeState {
        valid: HashSet<String>,
        issued: Vec<String>,
        seen: Vec<Seen>,
        renewals: usize,
        minted: usize,
    }

    /// A fake linkchain on the loopback address. It answers
    /// TokenService/exchange with the CBOR of the contract, as
    /// lib/authn/tokens/tokenstest does for Go. It does not sign the tokens:
    /// the proxy does not check a signature, linkchain does.
    pub struct Fake {
        pub url: String,
        pub subject: String,
        /// False: the fake refuses a renewal with 403 (a service credential).
        pub renews: bool,
        pub token_life_ms: u64,
        pub credential_life_ms: u64,
        pub clock: Arc<AtomicU64>,
        st: Mutex<FakeState>,
    }

    fn jwt(claims: serde_json::Value) -> String {
        let e = |b: &[u8]| base64::engine::general_purpose::URL_SAFE_NO_PAD.encode(b);
        format!("{}.{}.c2ln", e(br#"{"alg":"ML-DSA-44","typ":"at+jwt"}"#), e(claims.to_string().as_bytes()))
    }

    impl Fake {
        pub async fn start(subject: &str, renews: bool, clock: Arc<AtomicU64>) -> Arc<Fake> {
            let l = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
            let fake = Arc::new(Fake {
                url: format!("http://{}", l.local_addr().unwrap()),
                subject: subject.into(),
                renews,
                token_life_ms: 3600_000,
                credential_life_ms: 30 * 24 * 3600_000,
                clock,
                st: Mutex::new(FakeState::default()),
            });
            let app = axum::Router::new().fallback(serve).with_state(fake.clone());
            tokio::spawn(async move { axum::serve(l, app).await.unwrap() });
            fake
        }

        fn now(&self) -> u64 {
            self.clock.load(Ordering::SeqCst)
        }

        /// A credential that the fake accepts, issued at iat_ms and valid
        /// until exp_ms, as an admin mints one.
        pub fn credential(&self, iat_ms: u64, exp_ms: u64) -> String {
            let mut st = self.st.lock().unwrap();
            self.mint(&mut st, iat_ms, exp_ms)
        }

        fn mint(&self, st: &mut FakeState, iat_ms: u64, exp_ms: u64) -> String {
            st.minted += 1;
            let tok = jwt(serde_json::json!({"iss": self.url, "sub": self.subject, "aud": CREDENTIAL_AUDIENCE,
                "iat": iat_ms / 1000, "exp": exp_ms / 1000, "jti": st.minted.to_string()}));
            st.valid.insert(tok.clone());
            tok
        }

        /// Writes a new credential to a file of mode 600 in dir.
        pub fn write_credential(&self, dir: &Path, iat_ms: u64, exp_ms: u64) -> PathBuf {
            let p = dir.join("credential");
            std::fs::write(&p, format!("{}\n", self.credential(iat_ms, exp_ms))).unwrap();
            std::fs::set_permissions(&p, std::fs::Permissions::from_mode(0o600)).unwrap();
            p
        }

        pub fn issued(&self) -> Vec<String> {
            self.st.lock().unwrap().issued.clone()
        }

        pub fn seen(&self) -> Vec<Seen> {
            self.st.lock().unwrap().seen.clone()
        }

        pub fn renewals(&self) -> usize {
            self.st.lock().unwrap().renewals
        }

        fn answer(&self, body: &[u8], authorization: Option<String>) -> axum::response::Response {
            use axum::response::IntoResponse as _;
            let (subject_token, kind, audience) = match decode_request(body) {
                Ok(r) => r,
                Err(e) => return fail(400, &format!("invalid request: {e}")),
            };
            let mut st = self.st.lock().unwrap();
            st.seen.push(Seen { subject_token: subject_token.clone(), audience: audience.clone(), authorization });
            if kind != CREDENTIAL_TYPE || !st.valid.contains(&subject_token) {
                return fail(401, "invalid_token: the credential is not valid");
            }
            let now = self.now();
            let r = if audience == CREDENTIAL_AUDIENCE {
                if !self.renews {
                    return fail(403, "subject_not_permitted: a service credential does not renew");
                }
                let exp = now + self.credential_life_ms;
                st.renewals += 1;
                Exchanged { token: self.mint(&mut st, now, exp), audience, subject: self.subject.clone(), scope: vec![], expires_ms: exp }
            } else {
                let exp = now + self.token_life_ms;
                let tok = jwt(serde_json::json!({"iss": self.url, "sub": self.subject, "aud": audience,
                    "iat": now / 1000, "exp": exp / 1000, "jti": format!("t{}", st.issued.len() + 1)}));
                st.issued.push(tok.clone());
                Exchanged { token: tok, audience, subject: self.subject.clone(), scope: vec!["magi:egress".into()], expires_ms: exp }
            };
            ([(http::header::CONTENT_TYPE, "application/cbor")], encode_response(&r)).into_response()
        }
    }

    async fn serve(axum::extract::State(fake): axum::extract::State<Arc<Fake>>, req: axum::extract::Request) -> axum::response::Response {
        if req.method() != http::Method::POST || req.uri().path() != "/rpc/TokenService/exchange" {
            return fail(404, &format!("not_found: {} {}", req.method(), req.uri().path()));
        }
        let auth = req.headers().get(http::header::AUTHORIZATION).map(|v| v.to_str().unwrap_or_default().to_string());
        let body = axum::body::to_bytes(req.into_body(), MAX_BODY).await.unwrap();
        fake.answer(&body, auth)
    }

    /// The JSON error body of linkchain.
    fn fail(code: u16, msg: &str) -> axum::response::Response {
        use axum::response::IntoResponse as _;
        (
            http::StatusCode::from_u16(code).unwrap(),
            [(http::header::CONTENT_TYPE, "application/json")],
            serde_json::json!({"code": code, "message": msg}).to_string(),
        )
            .into_response()
    }

    const T0: u64 = 1_800_000_000_000;
    const DAY: u64 = 24 * 3600_000;

    pub fn client() -> Client {
        crate::net::client(crate::net::roots(None).unwrap()).unwrap()
    }

    async fn setup(renews: bool, iat: u64, exp: u64) -> (Arc<Fake>, Linkchain, PathBuf, Arc<AtomicU64>, tempfile::TempDir) {
        let clock = Arc::new(AtomicU64::new(T0));
        let fake = Fake::start("service:egress", renews, clock.clone()).await;
        let dir = tempfile::tempdir().unwrap();
        let path = fake.write_credential(dir.path(), iat, exp);
        let c = clock.clone();
        let l = Linkchain::new(&fake.url, path.clone(), client()).unwrap().with_clock(Arc::new(move || c.load(Ordering::SeqCst)));
        (fake, l, path, clock, dir)
    }

    /// The proxy exchanges the credential for a token of the audience magi,
    /// with no bearer token, and keeps the token until 2/3 of its life.
    #[tokio::test]
    async fn exchange_and_cache() {
        let (fake, l, path, clock, _dir) = setup(true, T0, T0 + 30 * DAY).await;
        let cred = std::fs::read_to_string(&path).unwrap().trim().to_string();
        let t1 = l.token().await.unwrap();
        assert_eq!(fake.issued(), vec![t1.clone()]);
        let seen = fake.seen();
        assert_eq!(seen.len(), 1);
        assert_eq!((seen[0].subject_token.as_str(), seen[0].audience.as_str()), (cred.as_str(), AUDIENCE));
        assert_eq!(seen[0].authorization, None);
        // Kept: no second exchange before 2/3 of the life (40 of 60 minutes).
        clock.fetch_add(39 * 60_000, Ordering::SeqCst);
        assert_eq!(l.token().await.unwrap(), t1);
        assert_eq!(fake.seen().len(), 1);
        clock.fetch_add(60_000, Ordering::SeqCst);
        let t2 = l.token().await.unwrap();
        assert_ne!(t2, t1);
        assert_eq!(fake.issued(), vec![t1, t2]);
        // The credential is not due: no renewal, and the file is the same.
        assert_eq!(fake.renewals(), 0);
        assert_eq!(std::fs::read_to_string(&path).unwrap().trim(), cred);
    }

    /// At 2/3 of the life of the credential, the proxy renews it first,
    /// writes the new credential to the file (mode 600, atomic), and uses
    /// the new credential for the token.
    #[tokio::test]
    async fn renewal_writes_the_file() {
        let (fake, l, path, clock, dir) = setup(true, T0, T0 + 30 * DAY).await;
        let old = std::fs::read_to_string(&path).unwrap().trim().to_string();
        clock.store(T0 + 20 * DAY, Ordering::SeqCst);
        l.token().await.unwrap();
        assert_eq!(fake.renewals(), 1);
        let new = std::fs::read_to_string(&path).unwrap();
        assert!(new.ends_with('\n'));
        let new = new.trim().to_string();
        assert_ne!(new, old);
        assert_eq!(std::fs::metadata(&path).unwrap().permissions().mode() & 0o777, 0o600);
        let names: Vec<_> = std::fs::read_dir(dir.path()).unwrap().map(|e| e.unwrap().file_name().into_string().unwrap()).collect();
        assert_eq!(names, vec!["credential".to_string()], "no temporary file stays");
        let seen = fake.seen();
        assert_eq!(seen.len(), 2);
        assert_eq!((seen[0].subject_token.as_str(), seen[0].audience.as_str()), (old.as_str(), CREDENTIAL_AUDIENCE));
        assert_eq!((seen[1].subject_token.as_str(), seen[1].audience.as_str()), (new.as_str(), AUDIENCE));
        assert_eq!(l.credential().await.unwrap(), new);
        // A new start reads the renewed credential.
        assert!(Linkchain::new(&fake.url, path.clone(), client()).is_ok());
    }

    /// A service credential does not renew: the proxy keeps it while it is
    /// valid, and tries the renewal again only after REFUSED_RETRY.
    #[tokio::test]
    async fn refused_renewal_keeps_the_credential() {
        let (fake, l, path, clock, _dir) = setup(false, T0, T0 + 30 * DAY).await;
        let cred = std::fs::read_to_string(&path).unwrap().trim().to_string();
        clock.store(T0 + 21 * DAY, Ordering::SeqCst);
        l.token().await.unwrap();
        assert_eq!(fake.seen().iter().filter(|s| s.audience == CREDENTIAL_AUDIENCE).count(), 1);
        assert_eq!(std::fs::read_to_string(&path).unwrap().trim(), cred);
        clock.fetch_add(59 * 60_000, Ordering::SeqCst);
        assert_eq!(l.credential().await.unwrap(), cred);
        assert_eq!(fake.seen().iter().filter(|s| s.audience == CREDENTIAL_AUDIENCE).count(), 1);
        clock.fetch_add(60_000, Ordering::SeqCst);
        assert_eq!(l.credential().await.unwrap(), cred);
        assert_eq!(fake.seen().iter().filter(|s| s.audience == CREDENTIAL_AUDIENCE).count(), 2);
    }

    /// linkchain refuses a credential that it does not accept: the error
    /// tells it, with the code and the message of linkchain.
    #[tokio::test]
    async fn refused_exchange_is_a_clear_error() {
        let clock = Arc::new(AtomicU64::new(T0));
        let fake = Fake::start("service:egress", true, clock.clone()).await;
        let dir = tempfile::tempdir().unwrap();
        // A credential of the right form that this linkchain did not mint.
        let other = Fake::start("service:egress", true, clock.clone()).await;
        let path = other.write_credential(dir.path(), T0, T0 + 30 * DAY);
        let c = clock.clone();
        let l = Linkchain::new(&fake.url, path, client()).unwrap().with_clock(Arc::new(move || c.load(Ordering::SeqCst)));
        let e = l.token().await.unwrap_err();
        assert_eq!(e, "token of magi: linkchain refused the exchange: 401: invalid_token: the credential is not valid");
        assert_eq!(fake.seen().len(), 1);
        assert!(fake.issued().is_empty());
    }

    /// An expired credential gives an error and no exchange for a token.
    #[tokio::test]
    async fn expired_credential() {
        let (fake, l, _path, clock, _dir) = setup(false, T0, T0 + DAY).await;
        clock.store(T0 + DAY, Ordering::SeqCst);
        let e = l.token().await.unwrap_err();
        assert!(e.starts_with("the linkchain credential expired, and its renewal failed: linkchain refused the exchange: 403"), "{e}");
        assert!(fake.issued().is_empty());
    }

    /// A magi1 token in the credential file stops the start, and nothing
    /// goes to linkchain.
    #[tokio::test]
    async fn magi1_token_never_goes_to_linkchain() {
        let clock = Arc::new(AtomicU64::new(T0));
        let fake = Fake::start("service:egress", true, clock).await;
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("credential");
        let claims = base64::engine::general_purpose::URL_SAFE_NO_PAD.encode(br#"{"sub":"service:egress","iat":1800000000,"exp":1900000000}"#);
        std::fs::write(&path, format!("magi1.{claims}.c2ln\n")).unwrap();
        let e = Linkchain::new(&fake.url, path, client()).err().unwrap().to_string();
        assert!(e.contains("it has a magi1 token, not a linkchain credential"), "{e}");
        assert!(fake.seen().is_empty());
    }

    #[test]
    fn start_errors() {
        let dir = tempfile::tempdir().unwrap();
        let missing = dir.path().join("none");
        let e = Linkchain::new("https://linkchain.example.local", missing, client()).err().unwrap().to_string();
        assert!(e.starts_with("linkchain credential file ") && e.contains("none"), "{e}");
        let p = dir.path().join("bad");
        std::fs::write(&p, "not-a-token\n").unwrap();
        let e = Linkchain::new("https://linkchain.example.local", p.clone(), client()).err().unwrap().to_string();
        assert!(e.ends_with("not a token (want 3 parts)"), "{e}");
        for (url, want) in [
            ("http://linkchain.example.local", "is not https"),
            ("linkchain.example.local", "is not an absolute URL"),
            ("https://u@linkchain.example.local", "is not an absolute URL"),
            ("https://linkchain.example.local/?a=b", "is not an absolute URL"),
        ] {
            let e = check_url(url).unwrap_err().to_string();
            assert!(e.contains(want), "{url}: {e}");
        }
        for url in ["https://linkchain.example.local", "http://127.0.0.1:1", "http://localhost:1", "http://[::1]:1"] {
            check_url(url).unwrap();
        }
    }
}
