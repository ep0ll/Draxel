//! Rust port of `@actions/github`.
//!
//! Hydrates workflow [`Context`] from `GITHUB_*` environment variables and
//! provides a lightweight REST / GraphQL [`GitHubClient`] backed by
//! `toolkit-http-client`.

pub mod context;

use std::sync::Arc;

use reqwest::header::{HeaderMap, HeaderValue, ACCEPT};
use serde::de::DeserializeOwned;
use serde::Serialize;
use serde_json::{json, Value};
use thiserror::Error;
use toolkit_http_client::{
    BearerCredentialHandler, HttpClient, HttpClientError, RequestHandler, RequestOptions,
    TypedResponse,
};

pub use context::{Context, Issue, Repo, DEFAULT_API_URL, DEFAULT_GRAPHQL_URL, DEFAULT_SERVER_URL};

/// Errors returned by `toolkit-github`.
#[derive(Debug, Error)]
pub enum GitHubError {
    #[error("context.repo requires a GITHUB_REPOSITORY environment variable like 'owner/repo'")]
    MissingRepository,

    #[error("context.issue requires a numeric issue or pull_request number in the webhook payload")]
    MissingIssueNumber,

    #[error(transparent)]
    Http(#[from] HttpClientError),
}

pub type Result<T> = std::result::Result<T, GitHubError>;

/// REST and GraphQL client configured for GitHub APIs via `toolkit-http-client`.
#[derive(Clone)]
pub struct GitHubClient {
    http: HttpClient,
    api_url: String,
    graphql_url: String,
}

impl GitHubClient {
    /// Construct a new client with optional bearer token and API base URL.
    pub fn new(
        token: Option<&str>,
        api_url: Option<&str>,
        graphql_url: Option<&str>,
    ) -> Result<Self> {
        let mut headers = HeaderMap::new();
        headers.insert(ACCEPT, HeaderValue::from_static("application/vnd.github+json"));

        let handlers: Vec<Arc<dyn RequestHandler>> = match token.filter(|t| !t.is_empty()) {
            Some(tok) => vec![Arc::new(BearerCredentialHandler::new(tok))],
            None => Vec::new(),
        };

        let options = RequestOptions {
            headers,
            allow_retries: true,
            max_retries: 2,
            ..RequestOptions::default()
        };

        let http = HttpClient::new(Some("draxel-toolkit-github"), handlers, options)?;
        let api_url = api_url
            .filter(|s| !s.is_empty())
            .map(|s| s.trim_end_matches('/').to_string())
            .or_else(|| std::env::var("GITHUB_API_URL").ok().filter(|s| !s.is_empty()))
            .unwrap_or_else(|| DEFAULT_API_URL.to_string());
        let graphql_url = graphql_url
            .filter(|s| !s.is_empty())
            .map(|s| s.trim_end_matches('/').to_string())
            .or_else(|| std::env::var("GITHUB_GRAPHQL_URL").ok().filter(|s| !s.is_empty()))
            .unwrap_or_else(|| DEFAULT_GRAPHQL_URL.to_string());

        Ok(Self {
            http,
            api_url,
            graphql_url,
        })
    }

    /// Returns the configured REST API base URL.
    pub fn api_url(&self) -> &str {
        &self.api_url
    }

    /// Returns the configured GraphQL endpoint URL.
    pub fn graphql_url(&self) -> &str {
        &self.graphql_url
    }

    fn resolve_url(&self, path: &str) -> String {
        if path.starts_with("http://") || path.starts_with("https://") {
            path.to_string()
        } else {
            format!("{}/{}", self.api_url, path.trim_start_matches('/'))
        }
    }

    /// GET a JSON resource relative to `api_url`.
    pub async fn get_json<T: DeserializeOwned>(&self, path: &str) -> Result<TypedResponse<T>> {
        Ok(self.http.get_json(&self.resolve_url(path), None).await?)
    }

    /// POST a JSON payload relative to `api_url`.
    pub async fn post_json<B: Serialize, T: DeserializeOwned>(
        &self,
        path: &str,
        body: &B,
    ) -> Result<TypedResponse<T>> {
        Ok(self
            .http
            .post_json(&self.resolve_url(path), body, None)
            .await?)
    }

    /// PUT a JSON payload relative to `api_url`.
    pub async fn put_json<B: Serialize, T: DeserializeOwned>(
        &self,
        path: &str,
        body: &B,
    ) -> Result<TypedResponse<T>> {
        Ok(self
            .http
            .put_json(&self.resolve_url(path), body, None)
            .await?)
    }

    /// PATCH a JSON payload relative to `api_url`.
    pub async fn patch_json<B: Serialize, T: DeserializeOwned>(
        &self,
        path: &str,
        body: &B,
    ) -> Result<TypedResponse<T>> {
        Ok(self
            .http
            .patch_json(&self.resolve_url(path), body, None)
            .await?)
    }

    /// Execute a GraphQL query against `graphql_url`.
    pub async fn graphql(&self, query: &str, variables: Option<Value>) -> Result<TypedResponse<Value>> {
        let payload = match variables {
            Some(vars) => json!({ "query": query, "variables": vars }),
            None => json!({ "query": query }),
        };
        Ok(self.http.post_json(&self.graphql_url, &payload, None).await?)
    }
}

/// Convenience constructor matching `@actions/github` `getOctokit(token, options)`.
pub fn get_octokit(token: &str, api_url: Option<&str>) -> Result<GitHubClient> {
    GitHubClient::new(Some(token), api_url, None)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn resolves_repo_and_issue_from_payload_fallback() {
        std::env::remove_var("GITHUB_REPOSITORY");
        let mut ctx = Context::from_env();
        ctx.payload = json!({
            "repository": {
                "name": "Draxel",
                "owner": { "login": "acme" }
            },
            "pull_request": {
                "number": 42
            }
        });

        assert_eq!(
            ctx.repo().unwrap(),
            Repo {
                owner: "acme".to_string(),
                repo: "Draxel".to_string(),
            }
        );
        assert_eq!(
            ctx.issue().unwrap(),
            Issue {
                owner: "acme".to_string(),
                repo: "Draxel".to_string(),
                number: 42,
            }
        );
    }

    #[test]
    fn errors_when_repo_or_issue_missing() {
        std::env::remove_var("GITHUB_REPOSITORY");
        let mut ctx = Context::from_env();
        ctx.payload = json!({});
        assert!(matches!(ctx.repo(), Err(GitHubError::MissingRepository)));
        assert!(matches!(ctx.issue(), Err(GitHubError::MissingRepository)));
    }

    #[test]
    fn resolves_relative_api_paths() {
        let client = get_octokit("tok", Some(DEFAULT_API_URL)).unwrap();
        let expected = format!("{DEFAULT_API_URL}/repos/acme/Draxel");
        assert_eq!(client.resolve_url("/repos/acme/Draxel"), expected);
        assert_eq!(client.resolve_url("repos/acme/Draxel"), expected);
    }
}
