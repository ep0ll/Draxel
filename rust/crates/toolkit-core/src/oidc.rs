use crate::error::{CoreError, Result};

#[cfg(feature = "oidc")]
use crate::{debug, set_secret};

/// Build the OIDC token request URL from `ACTIONS_ID_TOKEN_REQUEST_URL` and optional audience.
pub fn build_id_token_url(base_url: &str, audience: Option<&str>) -> String {
    match audience.filter(|a| !a.is_empty()) {
        Some(aud) => {
            let sep = if base_url.contains('?') { '&' } else { '?' };
            format!("{base_url}{sep}audience={}", url_encode_component(aud))
        }
        None => base_url.to_string(),
    }
}

fn url_encode_component(s: &str) -> String {
    let mut out = String::with_capacity(s.len());
    for b in s.bytes() {
        if b.is_ascii_alphanumeric() || matches!(b, b'-' | b'_' | b'.' | b'~') {
            out.push(b as char);
        } else {
            out.push_str(&format!("%{b:02X}"));
        }
    }
    out
}

/// Request an OIDC JWT token from the GitHub Actions runtime (requires `oidc` feature).
///
/// Mirrors `@actions/core`'s `OidcClient.getIDToken`: retries transient failures
/// up to 10 times, sends `User-Agent: actions/oidc-client`, logs the request URL
/// via `debug`, and automatically registers the returned token with `set_secret`.
#[cfg(feature = "oidc")]
pub async fn get_id_token(audience: Option<&str>) -> Result<String> {
    let req_url = std::env::var("ACTIONS_ID_TOKEN_REQUEST_URL")
        .ok()
        .filter(|s| !s.is_empty())
        .ok_or_else(|| {
            CoreError::Oidc(
                "Unable to get ACTIONS_ID_TOKEN_REQUEST_URL env variable".to_string(),
            )
        })?;
    let req_token = std::env::var("ACTIONS_ID_TOKEN_REQUEST_TOKEN")
        .ok()
        .filter(|s| !s.is_empty())
        .ok_or_else(|| {
            CoreError::Oidc(
                "Unable to get ACTIONS_ID_TOKEN_REQUEST_TOKEN env variable".to_string(),
            )
        })?;

    let url = build_id_token_url(&req_url, audience);
    debug(&format!("ID token url is {url}"));

    let client = reqwest::Client::builder()
        .user_agent("actions/oidc-client")
        .build()
        .map_err(|e| CoreError::Oidc(e.to_string()))?;

    let max_retries = 10u32;
    let mut last_err = String::new();
    for attempt in 0..=max_retries {
        match client.get(&url).bearer_auth(&req_token).send().await {
            Ok(resp) if resp.status().is_success() => {
                let body: serde_json::Value = resp
                    .json()
                    .await
                    .map_err(|e| CoreError::Oidc(e.to_string()))?;
                let id_token = body
                    .get("value")
                    .and_then(|v| v.as_str())
                    .filter(|s| !s.is_empty())
                    .map(str::to_string)
                    .ok_or_else(|| {
                        CoreError::Oidc(
                            "Response json body do not have ID Token field".to_string(),
                        )
                    })?;
                set_secret(&id_token);
                return Ok(id_token);
            }
            Ok(resp) => {
                let status = resp.status();
                last_err = format!("Failed to get ID token: HTTP {status}");
                if !status.is_server_error() && status.as_u16() != 429 {
                    return Err(CoreError::Oidc(last_err));
                }
            }
            Err(e) => {
                last_err = format!("Failed to get ID token: {e}");
            }
        }
        if attempt < max_retries {
            let delay_ms = 200u64.saturating_mul(1u64 << attempt.min(5));
            tokio::time::sleep(std::time::Duration::from_millis(delay_ms)).await;
        }
    }

    Err(CoreError::Oidc(last_err))
}

/// Non-async placeholder error when compiled without `--features oidc`.
#[cfg(not(feature = "oidc"))]
pub fn get_id_token(_audience: Option<&str>) -> Result<String> {
    Err(CoreError::Oidc(
        "toolkit-core compiled without the `oidc` feature".to_string(),
    ))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn builds_oidc_url_with_audience() {
        assert_eq!(
            build_id_token_url("https://example.test/token", None),
            "https://example.test/token"
        );
        assert_eq!(
            build_id_token_url("https://example.test/token?version=1", Some("sigstore/cosign")),
            "https://example.test/token?version=1&audience=sigstore%2Fcosign"
        );
    }
}
