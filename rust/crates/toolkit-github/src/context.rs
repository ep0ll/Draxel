//! GitHub Actions workflow context hydrated from `GITHUB_*` environment variables.

use std::fs;

use serde::{Deserialize, Serialize};
use serde_json::Value;

use crate::{GitHubError, Result};

/// Default GitHub API, server, and GraphQL endpoints.
pub const DEFAULT_API_URL: &str = "https://api.github.com";
pub const DEFAULT_SERVER_URL: &str = "https://github.com";
pub const DEFAULT_GRAPHQL_URL: &str = "https://api.github.com/graphql";

/// Repository owner/name pair returned by [`Context::repo`].
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
pub struct Repo {
    pub owner: String,
    pub repo: String,
}

/// Issue or pull request identifier returned by [`Context::issue`].
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
pub struct Issue {
    pub owner: String,
    pub repo: String,
    pub number: u64,
}

/// Hydrated GitHub Actions context matching `@actions/github` `Context`.
#[derive(Clone, Debug, Serialize, Deserialize)]
pub struct Context {
    pub payload: Value,
    pub event_name: String,
    pub sha: String,
    pub r#ref: String,
    pub ref_name: String,
    pub ref_type: String,
    pub workflow: String,
    pub action: String,
    pub actor: String,
    pub job: String,
    pub run_attempt: Option<u64>,
    pub run_number: Option<u64>,
    pub run_id: Option<u64>,
    pub api_url: String,
    pub server_url: String,
    pub graphql_url: String,
    repository: Option<String>,
}

impl Default for Context {
    fn default() -> Self {
        Self::from_env()
    }
}

impl Context {
    /// Hydrate context from the current process environment.
    pub fn from_env() -> Self {
        let get = |k: &str| std::env::var(k).unwrap_or_default();
        let get_u64 = |k: &str| std::env::var(k).ok().and_then(|v| v.parse::<u64>().ok());

        let payload = std::env::var("GITHUB_EVENT_PATH")
            .ok()
            .filter(|p| !p.is_empty())
            .and_then(|p| fs::read_to_string(p).ok())
            .and_then(|s| serde_json::from_str(&s).ok())
            .unwrap_or_else(|| Value::Object(serde_json::Map::new()));

        let api_url = std::env::var("GITHUB_API_URL")
            .ok()
            .filter(|s| !s.is_empty())
            .unwrap_or_else(|| DEFAULT_API_URL.to_string());
        let server_url = std::env::var("GITHUB_SERVER_URL")
            .ok()
            .filter(|s| !s.is_empty())
            .unwrap_or_else(|| DEFAULT_SERVER_URL.to_string());
        let graphql_url = std::env::var("GITHUB_GRAPHQL_URL")
            .ok()
            .filter(|s| !s.is_empty())
            .unwrap_or_else(|| DEFAULT_GRAPHQL_URL.to_string());

        Self {
            payload,
            event_name: get("GITHUB_EVENT_NAME"),
            sha: get("GITHUB_SHA"),
            r#ref: get("GITHUB_REF"),
            ref_name: get("GITHUB_REF_NAME"),
            ref_type: get("GITHUB_REF_TYPE"),
            workflow: get("GITHUB_WORKFLOW"),
            action: get("GITHUB_ACTION"),
            actor: get("GITHUB_ACTOR"),
            job: get("GITHUB_JOB"),
            run_attempt: get_u64("GITHUB_RUN_ATTEMPT"),
            run_number: get_u64("GITHUB_RUN_NUMBER"),
            run_id: get_u64("GITHUB_RUN_ID"),
            api_url,
            server_url,
            graphql_url,
            repository: std::env::var("GITHUB_REPOSITORY").ok().filter(|s| !s.is_empty()),
        }
    }

    /// Resolve `{ owner, repo }` from `GITHUB_REPOSITORY` or `payload.repository`.
    pub fn repo(&self) -> Result<Repo> {
        if let Some(ref full) = self.repository {
            if let Some((owner, repo)) = full.split_once('/') {
                return Ok(Repo {
                    owner: owner.to_string(),
                    repo: repo.to_string(),
                });
            }
        }

        if let Some(repo_obj) = self.payload.get("repository") {
            let owner = repo_obj
                .get("owner")
                .and_then(|o| o.get("login"))
                .and_then(Value::as_str);
            let name = repo_obj.get("name").and_then(Value::as_str);
            if let (Some(owner), Some(name)) = (owner, name) {
                return Ok(Repo {
                    owner: owner.to_string(),
                    repo: name.to_string(),
                });
            }
        }

        Err(GitHubError::MissingRepository)
    }

    /// Resolve `{ owner, repo, number }` from `payload.issue`, `payload.pull_request`, or `payload`.
    pub fn issue(&self) -> Result<Issue> {
        let repo = self.repo()?;
        let number = self
            .payload
            .get("issue")
            .and_then(|o| o.get("number"))
            .or_else(|| self.payload.get("pull_request").and_then(|o| o.get("number")))
            .or_else(|| self.payload.get("number"))
            .and_then(Value::as_u64)
            .ok_or(GitHubError::MissingIssueNumber)?;

        Ok(Issue {
            owner: repo.owner,
            repo: repo.repo,
            number,
        })
    }
}
