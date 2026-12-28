//! Credential handlers matching `@actions/http-client/lib/auth`.
//!
//! Uses `reqwest::RequestBuilder`'s built-in `basic_auth` / `bearer_auth`
//! helpers instead of manual base64 encoding.

use reqwest::RequestBuilder;

/// Pre-request authentication handler applied to outgoing requests.
pub trait RequestHandler: Send + Sync {
    fn prepare_request(&self, builder: RequestBuilder) -> RequestBuilder;
}

/// HTTP Basic authentication handler (`Authorization: Basic ...`).
#[derive(Clone, Debug)]
pub struct BasicCredentialHandler {
    pub username: String,
    pub password: String,
}

impl BasicCredentialHandler {
    pub fn new(username: impl Into<String>, password: impl Into<String>) -> Self {
        Self {
            username: username.into(),
            password: password.into(),
        }
    }
}

impl RequestHandler for BasicCredentialHandler {
    fn prepare_request(&self, builder: RequestBuilder) -> RequestBuilder {
        builder.basic_auth(&self.username, Some(&self.password))
    }
}

/// HTTP Bearer token authentication handler (`Authorization: Bearer ...`).
#[derive(Clone, Debug)]
pub struct BearerCredentialHandler {
    pub token: String,
}

impl BearerCredentialHandler {
    pub fn new(token: impl Into<String>) -> Self {
        Self {
            token: token.into(),
        }
    }
}

impl RequestHandler for BearerCredentialHandler {
    fn prepare_request(&self, builder: RequestBuilder) -> RequestBuilder {
        builder.bearer_auth(&self.token)
    }
}

/// GitHub Personal Access Token handler (`Authorization: Basic base64("PAT:<token>")`).
#[derive(Clone, Debug)]
pub struct PersonalAccessTokenCredentialHandler {
    pub token: String,
}

impl PersonalAccessTokenCredentialHandler {
    pub fn new(token: impl Into<String>) -> Self {
        Self {
            token: token.into(),
        }
    }
}

impl RequestHandler for PersonalAccessTokenCredentialHandler {
    fn prepare_request(&self, builder: RequestBuilder) -> RequestBuilder {
        builder.basic_auth("PAT", Some(&self.token))
    }
}
