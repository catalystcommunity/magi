//! Bearer tokens: the verifier of lib/authn-rs (magi1 tokens and linkchain
//! tokens for the audience magi), and the JWKS fetch of this service.

pub use magi_authn::*;

use std::sync::Arc;

use bytes::Bytes;
use http_body_util::{BodyExt, Empty, Limited};
use hyper_rustls::{ConfigBuilderExt, HttpsConnector};
use hyper_util::client::legacy::Client;
use hyper_util::client::legacy::connect::HttpConnector;
use hyper_util::rt::TokioExecutor;
use magi_authn::linkchain::{FETCH_TIMEOUT, MAX_JWKS_BYTES};

/// Gets the linkchain JWKS with the hyper client of the Kubernetes client
/// of this service. The reqwest of this service has no TLS, and its TLS
/// feature needs crates that the offline cargo cache of the runner does
/// not have.
pub struct Jwks(Client<HttpsConnector<HttpConnector>, Empty<Bytes>>);

impl Jwks {
    /// A client with the root certificates of the system, as the Go
    /// services use. It does not follow a redirect, so it cannot leave TLS.
    pub fn new() -> anyhow::Result<Self> {
        let tls = rustls::ClientConfig::builder_with_provider(Arc::new(rustls::crypto::ring::default_provider()))
            .with_safe_default_protocol_versions()?
            .with_native_roots()?
            .with_no_client_auth();
        let https = hyper_rustls::HttpsConnectorBuilder::new().with_tls_config(tls).https_or_http().enable_http1().build();
        Ok(Jwks(Client::builder(TokioExecutor::new()).build(https)))
    }
}

impl Fetch for Jwks {
    fn get<'a>(&'a self, url: &'a str) -> FetchFuture<'a> {
        Box::pin(async move {
            let req = http::Request::get(url).header(http::header::ACCEPT, "application/json").body(Empty::new()).map_err(|e| e.to_string())?;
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
