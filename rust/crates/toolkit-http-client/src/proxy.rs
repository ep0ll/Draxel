//! Proxy URL resolution and `NO_PROXY` bypass checks matching `@actions/http-client`.
//!
//! Uses `reqwest::Url` (already pulled in by `reqwest`).

use reqwest::Url;

/// Returns the proxy URL for `req_url` based on `http_proxy` / `https_proxy` /
/// `no_proxy` environment variables, or `None` if bypassed or unset.
pub fn get_proxy_url(req_url: &Url) -> Option<Url> {
    if check_bypass(req_url) {
        return None;
    }

    let using_ssl = req_url.scheme() == "https";
    let proxy_var = if using_ssl {
        std::env::var("https_proxy")
            .ok()
            .filter(|s| !s.is_empty())
            .or_else(|| std::env::var("HTTPS_PROXY").ok().filter(|s| !s.is_empty()))
    } else {
        std::env::var("http_proxy")
            .ok()
            .filter(|s| !s.is_empty())
            .or_else(|| std::env::var("HTTP_PROXY").ok().filter(|s| !s.is_empty()))
    }?;

    if let Ok(parsed) = Url::parse(&proxy_var) {
        return Some(parsed);
    }
    if !proxy_var.contains("://") {
        let mut with_scheme = String::from("http");
        with_scheme.push_str("://");
        with_scheme.push_str(&proxy_var);
        return Url::parse(&with_scheme).ok();
    }
    None
}

/// Returns `true` if `req_url` should bypass any configured HTTP proxy
/// (loopback addresses or entries matching `no_proxy` / `NO_PROXY`).
pub fn check_bypass(req_url: &Url) -> bool {
    let Some(host) = req_url.host_str() else {
        return false;
    };
    if is_loopback_address(host) {
        return true;
    }

    let no_proxy = std::env::var("no_proxy")
        .ok()
        .filter(|s| !s.is_empty())
        .or_else(|| std::env::var("NO_PROXY").ok())
        .unwrap_or_default();
    if no_proxy.is_empty() {
        return false;
    }

    let port = req_url.port().or_else(|| match req_url.scheme() {
        "http" => Some(80),
        "https" => Some(443),
        _ => None,
    });

    let upper_host = host.to_ascii_uppercase();
    let mut candidates = vec![upper_host.clone()];
    if let Some(p) = port {
        candidates.push(format!("{upper_host}:{p}"));
    }

    no_proxy
        .split(',')
        .map(|s| s.trim().to_ascii_uppercase())
        .filter(|s| !s.is_empty())
        .any(|item| {
            item == "*"
                || candidates.iter().any(|h| {
                    h == &item
                        || h.ends_with(&format!(".{item}"))
                        || (item.starts_with('.') && h.ends_with(&item))
                })
        })
}

fn is_loopback_address(host: &str) -> bool {
    let lower = host.to_ascii_lowercase();
    lower == "localhost"
        || lower.starts_with("127.")
        || lower.starts_with("[::1]")
        || lower.starts_with("[0:0:0:0:0:0:0:1]")
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn bypasses_loopback_hosts() {
        assert!(is_loopback_address("localhost"));
        assert!(is_loopback_address("127.0.0.1"));
        assert!(is_loopback_address("[::1]"));
        assert!(!is_loopback_address("example.com"));
    }
}
