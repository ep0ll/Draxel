use crate::error::{CoreError, Result};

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
    let client = reqwest::Client::new();
    let resp = client
        .get(&url)
        .bearer_auth(req_token)
        .send()
        .await
        .map_err(|e| CoreError::Oidc(e.to_string()))?;

    if !resp.status().is_success() {
        return Err(CoreError::Oidc(format!(
            "Failed to get ID token: HTTP {}",
            resp.status()
        )));
    }

    let body: serde_json::Value = resp
        .json()
        .await
        .map_err(|e| CoreError::Oidc(e.to_string()))?;
    body.get("value")
        .and_then(|v| v.as_str())
        .map(str::to_string)
        .ok_or_else(|| CoreError::Oidc("Response JSON missing string field `value`".to_string()))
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
