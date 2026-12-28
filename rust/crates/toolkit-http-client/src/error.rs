use thiserror::Error;

/// Error returned by `toolkit-http-client` operations.
#[derive(Debug, Error)]
pub enum HttpClientError {
    #[error("{message}")]
    Status {
        message: String,
        status_code: u16,
        result: Option<serde_json::Value>,
    },

    #[error("client has already been disposed")]
    Disposed,

    #[error("redirect from HTTPS to HTTP protocol is not allowed (set allow_redirect_downgrade = true to permit)")]
    RedirectDowngrade,

    #[error("invalid URL: {0}")]
    InvalidUrl(String),

    #[error("invalid header name or value: {0}")]
    InvalidHeader(String),

    #[error("http error: {0}")]
    Reqwest(#[from] reqwest::Error),
}

impl HttpClientError {
    /// Returns the HTTP status code if this error originated from an error response.
    pub fn status_code(&self) -> Option<u16> {
        match self {
            Self::Status { status_code, .. } => Some(*status_code),
            Self::Reqwest(e) => e.status().map(|s| s.as_u16()),
            _ => None,
        }
    }
}

pub type Result<T> = std::result::Result<T, HttpClientError>;
