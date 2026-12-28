//! Rust port of `@actions/http-client`.
//!
//! Thin wrapper over `reqwest` preserving `@actions/http-client` conventions:
//! `HttpCodes`, `ACTIONS_ORCHESTRATION_ID` user-agent suffix, `RequestHandler`
//! auth handlers, redirect downgrade protection, read-only exponential backoff
//! retries on `502`/`503`/`504`, and `TypedResponse<T>` (`404` -> `None`).

pub mod auth;
pub mod error;
pub mod proxy;

use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::Arc;
use std::time::Duration;

use reqwest::header::{HeaderMap, HeaderName, HeaderValue, ACCEPT, CONTENT_TYPE};
use reqwest::{Method, Response, StatusCode, Url};
use serde::de::DeserializeOwned;
use serde::Serialize;

pub use auth::{
    BasicCredentialHandler, BearerCredentialHandler, PersonalAccessTokenCredentialHandler,
    RequestHandler,
};
pub use error::{HttpClientError, Result};
pub use proxy::{check_bypass, get_proxy_url};

/// HTTP status codes matching `@actions/http-client` `HttpCodes`.
pub mod http_codes {
    pub const OK: u16 = 200;
    pub const MULTIPLE_CHOICES: u16 = 300;
    pub const MOVED_PERMANENTLY: u16 = 301;
    pub const RESOURCE_MOVED: u16 = 302;
    pub const SEE_OTHER: u16 = 303;
    pub const NOT_MODIFIED: u16 = 304;
    pub const USE_PROXY: u16 = 305;
    pub const SWITCH_PROXY: u16 = 306;
    pub const TEMPORARY_REDIRECT: u16 = 307;
    pub const PERMANENT_REDIRECT: u16 = 308;
    pub const BAD_REQUEST: u16 = 400;
    pub const UNAUTHORIZED: u16 = 401;
    pub const PAYMENT_REQUIRED: u16 = 402;
    pub const FORBIDDEN: u16 = 403;
    pub const NOT_FOUND: u16 = 404;
    pub const METHOD_NOT_ALLOWED: u16 = 405;
    pub const NOT_ACCEPTABLE: u16 = 406;
    pub const PROXY_AUTHENTICATION_REQUIRED: u16 = 407;
    pub const REQUEST_TIMEOUT: u16 = 408;
    pub const CONFLICT: u16 = 409;
    pub const GONE: u16 = 410;
    pub const TOO_MANY_REQUESTS: u16 = 429;
    pub const INTERNAL_SERVER_ERROR: u16 = 500;
    pub const NOT_IMPLEMENTED: u16 = 501;
    pub const BAD_GATEWAY: u16 = 502;
    pub const SERVICE_UNAVAILABLE: u16 = 503;
    pub const GATEWAY_TIMEOUT: u16 = 504;
}

const RETRY_CODES: [u16; 3] = [
    http_codes::BAD_GATEWAY,
    http_codes::SERVICE_UNAVAILABLE,
    http_codes::GATEWAY_TIMEOUT,
];
const EXPONENTIAL_BACKOFF_CEILING: u32 = 10;
const EXPONENTIAL_BACKOFF_TIME_SLICE_MS: u64 = 5;

/// Common MIME type constants matching `@actions/http-client`.
pub const APPLICATION_JSON: &str = "application/json";

/// Returns `true` if `request_url` uses the `https:` scheme.
pub fn is_https(request_url: &str) -> Result<bool> {
    let parsed = Url::parse(request_url).map_err(|e| HttpClientError::InvalidUrl(e.to_string()))?;
    Ok(parsed.scheme() == "https")
}

/// Configuration options for [`HttpClient`], matching `@actions/http-client` `RequestOptions`.
#[derive(Clone, Debug)]
pub struct RequestOptions {
    pub headers: HeaderMap,
    pub socket_timeout: Option<Duration>,
    pub ignore_ssl_error: bool,
    pub allow_redirects: bool,
    pub allow_redirect_downgrade: bool,
    pub max_redirects: usize,
    pub allow_retries: bool,
    pub max_retries: u32,
}

impl Default for RequestOptions {
    fn default() -> Self {
        Self {
            headers: HeaderMap::new(),
            socket_timeout: Some(Duration::from_secs(180)),
            ignore_ssl_error: false,
            allow_redirects: true,
            allow_redirect_downgrade: false,
            max_redirects: 50,
            allow_retries: false,
            max_retries: 1,
        }
    }
}

/// Response wrapper for JSON helper methods (`get_json`, `post_json`, etc.).
#[derive(Clone, Debug)]
pub struct TypedResponse<T> {
    pub status_code: u16,
    pub result: Option<T>,
    pub headers: HeaderMap,
}

/// High-level HTTP client backed by `reqwest::Client`.
#[derive(Clone)]
pub struct HttpClient {
    client: reqwest::Client,
    user_agent: String,
    handlers: Vec<Arc<dyn RequestHandler>>,
    options: RequestOptions,
    disposed: Arc<AtomicBool>,
}

impl HttpClient {
    /// Create a new `HttpClient` with optional user-agent, auth handlers, and request options.
    pub fn new(
        user_agent: Option<&str>,
        handlers: Vec<Arc<dyn RequestHandler>>,
        options: RequestOptions,
    ) -> Result<Self> {
        let user_agent = build_user_agent(user_agent);
        let mut builder = reqwest::Client::builder()
            .user_agent(&user_agent)
            .danger_accept_invalid_certs(options.ignore_ssl_error);

        if let Some(timeout) = options.socket_timeout {
            builder = builder.timeout(timeout);
        }

        if !options.allow_redirects {
            builder = builder.redirect(reqwest::redirect::Policy::none());
        } else {
            let max_redirects = options.max_redirects;
            let allow_downgrade = options.allow_redirect_downgrade;
            builder = builder.redirect(reqwest::redirect::Policy::custom(move |attempt| {
                if attempt.previous().len() >= max_redirects {
                    return attempt.error("too many redirects");
                }
                if !allow_downgrade {
                    if let Some(prev) = attempt.previous().last() {
                        if prev.scheme() == "https" && attempt.url().scheme() == "http" {
                            return attempt.error(HttpClientError::RedirectDowngrade);
                        }
                    }
                }
                attempt.follow()
            }));
        }

        let client = builder.build()?;
        Ok(Self {
            client,
            user_agent,
            handlers,
            options,
            disposed: Arc::new(AtomicBool::new(false)),
        })
    }

    /// Returns the effective `User-Agent` (including `actions_orchestration_id/...` if set).
    pub fn user_agent(&self) -> &str {
        &self.user_agent
    }

    /// Mark the client as disposed so subsequent requests fail with [`HttpClientError::Disposed`].
    pub fn dispose(&self) {
        self.disposed.store(true, Ordering::SeqCst);
    }

    pub async fn get(&self, url: &str, headers: Option<HeaderMap>) -> Result<Response> {
        self.request(Method::GET, url, None, headers).await
    }

    pub async fn options(&self, url: &str, headers: Option<HeaderMap>) -> Result<Response> {
        self.request(Method::OPTIONS, url, None, headers).await
    }

    pub async fn del(&self, url: &str, headers: Option<HeaderMap>) -> Result<Response> {
        self.request(Method::DELETE, url, None, headers).await
    }

    pub async fn head(&self, url: &str, headers: Option<HeaderMap>) -> Result<Response> {
        self.request(Method::HEAD, url, None, headers).await
    }

    pub async fn post(
        &self,
        url: &str,
        body: impl Into<String>,
        headers: Option<HeaderMap>,
    ) -> Result<Response> {
        self.request(Method::POST, url, Some(body.into()), headers)
            .await
    }

    pub async fn put(
        &self,
        url: &str,
        body: impl Into<String>,
        headers: Option<HeaderMap>,
    ) -> Result<Response> {
        self.request(Method::PUT, url, Some(body.into()), headers)
            .await
    }

    pub async fn patch(
        &self,
        url: &str,
        body: impl Into<String>,
        headers: Option<HeaderMap>,
    ) -> Result<Response> {
        self.request(Method::PATCH, url, Some(body.into()), headers)
            .await
    }

    /// Issue a raw HTTP request with configured headers, auth handlers, and
    /// read-only retry backoff on `502` / `503` / `504`.
    pub async fn request(
        &self,
        method: Method,
        url: &str,
        body: Option<String>,
        additional_headers: Option<HeaderMap>,
    ) -> Result<Response> {
        if self.disposed.load(Ordering::SeqCst) {
            return Err(HttpClientError::Disposed);
        }

        let merged_headers = self.merge_headers(additional_headers);
        let max_tries = if self.options.allow_retries && is_retryable_method(&method) {
            self.options.max_retries.saturating_add(1)
        } else {
            1
        };

        let mut attempt = 0u32;
        loop {
            let mut req = self
                .client
                .request(method.clone(), url)
                .headers(merged_headers.clone());

            if let Some(ref payload) = body {
                req = req.body(payload.clone());
            }

            for handler in &self.handlers {
                req = handler.prepare_request(req);
            }

            let res = req.send().await?;
            let status = res.status().as_u16();
            attempt += 1;

            if RETRY_CODES.contains(&status) && attempt < max_tries {
                let _ = res.bytes().await;
                let exp = attempt.min(EXPONENTIAL_BACKOFF_CEILING);
                let delay_ms = EXPONENTIAL_BACKOFF_TIME_SLICE_MS.saturating_mul(1u64 << exp);
                tokio::time::sleep(Duration::from_millis(delay_ms)).await;
                continue;
            }

            return Ok(res);
        }
    }

    /// GET JSON and deserialize into `T`. Returns `result: None` on `404 Not Found`.
    pub async fn get_json<T: DeserializeOwned>(
        &self,
        url: &str,
        additional_headers: Option<HeaderMap>,
    ) -> Result<TypedResponse<T>> {
        let headers = with_default_header(additional_headers, ACCEPT, APPLICATION_JSON);
        let res = self.get(url, Some(headers)).await?;
        process_json_response(res).await
    }

    /// POST JSON body and deserialize the response into `T`.
    pub async fn post_json<B: Serialize, T: DeserializeOwned>(
        &self,
        url: &str,
        body: &B,
        additional_headers: Option<HeaderMap>,
    ) -> Result<TypedResponse<T>> {
        let payload = serde_json::to_string_pretty(body).unwrap_or_else(|_| "null".to_string());
        let mut headers = with_default_header(additional_headers, ACCEPT, APPLICATION_JSON);
        if !headers.contains_key(CONTENT_TYPE) {
            headers.insert(CONTENT_TYPE, HeaderValue::from_static(APPLICATION_JSON));
        }
        let res = self.post(url, payload, Some(headers)).await?;
        process_json_response(res).await
    }

    /// PUT JSON body and deserialize the response into `T`.
    pub async fn put_json<B: Serialize, T: DeserializeOwned>(
        &self,
        url: &str,
        body: &B,
        additional_headers: Option<HeaderMap>,
    ) -> Result<TypedResponse<T>> {
        let payload = serde_json::to_string_pretty(body).unwrap_or_else(|_| "null".to_string());
        let mut headers = with_default_header(additional_headers, ACCEPT, APPLICATION_JSON);
        if !headers.contains_key(CONTENT_TYPE) {
            headers.insert(CONTENT_TYPE, HeaderValue::from_static(APPLICATION_JSON));
        }
        let res = self.put(url, payload, Some(headers)).await?;
        process_json_response(res).await
    }

    /// PATCH JSON body and deserialize the response into `T`.
    pub async fn patch_json<B: Serialize, T: DeserializeOwned>(
        &self,
        url: &str,
        body: &B,
        additional_headers: Option<HeaderMap>,
    ) -> Result<TypedResponse<T>> {
        let payload = serde_json::to_string_pretty(body).unwrap_or_else(|_| "null".to_string());
        let mut headers = with_default_header(additional_headers, ACCEPT, APPLICATION_JSON);
        if !headers.contains_key(CONTENT_TYPE) {
            headers.insert(CONTENT_TYPE, HeaderValue::from_static(APPLICATION_JSON));
        }
        let res = self.patch(url, payload, Some(headers)).await?;
        process_json_response(res).await
    }

    fn merge_headers(&self, additional: Option<HeaderMap>) -> HeaderMap {
        let mut merged = self.options.headers.clone();
        if let Some(extra) = additional {
            for (k, v) in extra {
                if let Some(name) = k {
                    merged.insert(name, v);
                }
            }
        }
        merged
    }
}

fn is_retryable_method(method: &Method) -> bool {
    matches!(
        *method,
        Method::OPTIONS | Method::GET | Method::DELETE | Method::HEAD
    )
}

fn with_default_header(
    headers: Option<HeaderMap>,
    name: HeaderName,
    default_value: &'static str,
) -> HeaderMap {
    let mut map = headers.unwrap_or_default();
    if !map.contains_key(&name) {
        map.insert(name, HeaderValue::from_static(default_value));
    }
    map
}

fn build_user_agent(user_agent: Option<&str>) -> String {
    let base = user_agent.unwrap_or("actions/http-client");
    match std::env::var("ACTIONS_ORCHESTRATION_ID") {
        Ok(orch_id) if !orch_id.is_empty() => {
            let sanitized: String = orch_id
                .chars()
                .map(|c| {
                    if c.is_ascii_alphanumeric() || matches!(c, '_' | '-' | '.') {
                        c
                    } else {
                        '_'
                    }
                })
                .collect();
            format!("{base} actions_orchestration_id/{sanitized}")
        }
        _ => base.to_string(),
    }
}

async fn process_json_response<T: DeserializeOwned>(res: Response) -> Result<TypedResponse<T>> {
    let status = res.status();
    let status_code = status.as_u16();
    let headers = res.headers().clone();

    if status == StatusCode::NOT_FOUND {
        return Ok(TypedResponse {
            status_code,
            result: None,
            headers,
        });
    }

    let body = res.text().await?;
    let json_value: Option<serde_json::Value> = if body.is_empty() {
        None
    } else {
        serde_json::from_str(&body).ok()
    };

    if status_code > 299 {
        let message = json_value
            .as_ref()
            .and_then(|v| v.get("message"))
            .and_then(|m| m.as_str())
            .map(str::to_string)
            .or_else(|| if !body.is_empty() { Some(body) } else { None })
            .unwrap_or_else(|| format!("Failed request: ({status_code})"));

        return Err(HttpClientError::Status {
            message,
            status_code,
            result: json_value,
        });
    }

    let result = match json_value {
        Some(v) => serde_json::from_value::<T>(v).ok(),
        None => None,
    };

    Ok(TypedResponse {
        status_code,
        result,
        headers,
    })
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn builds_sanitized_orchestration_user_agent() {
        std::env::set_var("ACTIONS_ORCHESTRATION_ID", "run/123:abc.def-4_5");
        let ua = build_user_agent(Some("my-app/1.0"));
        assert_eq!(ua, "my-app/1.0 actions_orchestration_id/run_123_abc.def-4_5");
        std::env::remove_var("ACTIONS_ORCHESTRATION_ID");
    }

    #[test]
    fn detects_retryable_methods() {
        assert!(is_retryable_method(&Method::GET));
        assert!(is_retryable_method(&Method::HEAD));
        assert!(is_retryable_method(&Method::OPTIONS));
        assert!(is_retryable_method(&Method::DELETE));
        assert!(!is_retryable_method(&Method::POST));
        assert!(!is_retryable_method(&Method::PUT));
        assert!(!is_retryable_method(&Method::PATCH));
    }

    #[test]
    fn rejects_requests_after_dispose() {
        let client = HttpClient::new(None, vec![], RequestOptions::default()).unwrap();
        client.dispose();
        let rt = tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .unwrap();
        let err = rt
            .block_on(client.get("https://example.com", None))
            .unwrap_err();
        assert!(matches!(err, HttpClientError::Disposed));
    }
}
