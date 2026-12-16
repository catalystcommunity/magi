//! The bearer tokens of lib/authn: magi1 tokens and linkchain tokens for
//! the audience magi. The verifier is the shared crate lib/authn-rs. This
//! module gives it the HTTP client of the controller for the JWKS.

pub use magi_authn::*;

use magi_authn::linkchain::{FETCH_TIMEOUT, MAX_SET_BYTES};

/// Gets the JWKS of linkchain with reqwest.
pub struct HttpFetch(reqwest::Client);

impl HttpFetch {
    pub fn new() -> anyhow::Result<Self> {
        crate::install_tls_provider();
        // No redirect: a redirect could leave TLS, and reqwest follows
        // redirects by default. A 3xx answer is an error.
        let c = reqwest::Client::builder().timeout(FETCH_TIMEOUT).redirect(reqwest::redirect::Policy::none()).build()?;
        Ok(HttpFetch(c))
    }
}

impl Fetch for HttpFetch {
    fn get<'a>(&'a self, url: &'a str) -> FetchFuture<'a> {
        Box::pin(async move {
            let mut r = self.0.get(url).header(reqwest::header::ACCEPT, "application/json").send().await.map_err(|e| e.to_string())?;
            if r.status() != reqwest::StatusCode::OK {
                return Err(format!("{url} gave HTTP {}", r.status().as_u16()));
            }
            let mut body = Vec::new();
            while let Some(chunk) = r.chunk().await.map_err(|e| e.to_string())? {
                body.extend_from_slice(&chunk);
                if body.len() > MAX_SET_BYTES {
                    return Err(format!("the JWK set is larger than {MAX_SET_BYTES} bytes"));
                }
            }
            Ok(body)
        })
    }
}
