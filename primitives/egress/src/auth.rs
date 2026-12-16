//! The bearer tokens of lib/authn: magi1 tokens and linkchain tokens for
//! the audience magi. The verifier is the shared crate lib/authn-rs. This
//! module gives it the HTTP client of the proxy for the JWKS.

pub use magi_authn::*;

use bytes::Bytes;
use http_body_util::{BodyExt as _, Full, Limited};
use magi_authn::linkchain::{FETCH_TIMEOUT, MAX_SET_BYTES};

use crate::net::Client;

/// Gets the JWKS of linkchain with a client of `net::client`. That client
/// does not follow a redirect, so a 3xx answer is an error.
pub struct HttpFetch(pub Client);

impl Fetch for HttpFetch {
    fn get<'a>(&'a self, url: &'a str) -> FetchFuture<'a> {
        Box::pin(async move {
            let req = http::Request::get(url)
                .header(http::header::ACCEPT, "application/json")
                .body(Full::new(Bytes::new()))
                .map_err(|e| e.to_string())?;
            let get = async {
                let res = self.0.request(req).await.map_err(|e| e.to_string())?;
                if res.status() != http::StatusCode::OK {
                    return Err(format!("{url} gave HTTP {}", res.status().as_u16()));
                }
                let body = Limited::new(res.into_body(), MAX_SET_BYTES).collect().await.map_err(|e| e.to_string())?;
                Ok(body.to_bytes().to_vec())
            };
            tokio::time::timeout(FETCH_TIMEOUT, get).await.map_err(|_| format!("{url} did not answer in {} s", FETCH_TIMEOUT.as_secs()))?
        })
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    /// The fetch through a real HTTP server: the body of a 200 answer, and
    /// an error for another status and for a body that is too large.
    #[tokio::test]
    async fn fetch_over_http() {
        let big = vec![b' '; MAX_SET_BYTES + 1];
        let app = axum::Router::new()
            .route("/jwks.json", axum::routing::get(|| async { r#"{"keys":[]}"# }))
            .route("/moved", axum::routing::get(|| async { (http::StatusCode::FOUND, [(http::header::LOCATION, "/jwks.json")]) }))
            .route("/big", axum::routing::get(move || async move { big }));
        let l = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let base = format!("http://{}", l.local_addr().unwrap());
        tokio::spawn(async move { axum::serve(l, app).await.unwrap() });
        let f = HttpFetch(crate::net::client(crate::net::roots(None).unwrap()).unwrap());
        assert_eq!(f.get(&format!("{base}/jwks.json")).await.unwrap(), br#"{"keys":[]}"#);
        let e = f.get(&format!("{base}/moved")).await.unwrap_err();
        assert!(e.ends_with("gave HTTP 302"), "{e}");
        let e = f.get(&format!("{base}/big")).await.unwrap_err();
        assert!(e.contains("length limit"), "{e}");
    }
}
