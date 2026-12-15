//! Bearer tokens: the verifier of lib/authn-rs (magi1 tokens and linkchain
//! tokens for the audience magi), and the JWKS fetch of this service.

pub use magi_authn::*;

use bytes::Bytes;
use http_body_util::{BodyExt, Full, Limited};
use magi_authn::linkchain::{FETCH_TIMEOUT, MAX_JWKS_BYTES};

use crate::net::Client;

/// Gets the linkchain JWKS with the HTTP client of this service
/// (`net::client`). That client does not follow a redirect, so a fetch
/// cannot leave TLS.
pub struct Jwks(pub Client);

impl Fetch for Jwks {
    fn get<'a>(&'a self, url: &'a str) -> FetchFuture<'a> {
        Box::pin(async move {
            let req = http::Request::get(url).header(http::header::ACCEPT, "application/json").body(Full::new(Bytes::new())).map_err(|e| e.to_string())?;
            let read = async {
                let res = self.0.request(req).await.map_err(|e| e.to_string())?;
                if res.status() != http::StatusCode::OK {
                    return Err(format!("{url} gave HTTP {}", res.status().as_u16()));
                }
                let body = Limited::new(res.into_body(), MAX_JWKS_BYTES).collect().await.map_err(|e| format!("read {url}: {e}"))?;
                Ok(body.to_bytes().to_vec())
            };
            tokio::time::timeout(FETCH_TIMEOUT, read).await.map_err(|_| format!("{url} did not answer in {} s", FETCH_TIMEOUT.as_secs()))?
        })
    }
}
