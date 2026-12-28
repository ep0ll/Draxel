use thiserror::Error;

/// Errors returned by `toolkit-core` operations.
#[derive(Debug, Error)]
pub enum CoreError {
    #[error("input required and not supplied: {0}")]
    MissingInput(String),

    #[error("invalid boolean input for {name}: {value:?}")]
    InvalidBooleanInput { name: String, value: String },

    #[error("unable to find environment variable for file command {0}")]
    MissingFileCommandEnv(String),

    #[error("missing file at path: {0}")]
    MissingFile(String),

    #[error("unexpected input: {context} should not contain the delimiter \"{delimiter}\"")]
    DelimiterCollision { context: &'static str, delimiter: String },

    #[error("i/o error: {0}")]
    Io(#[from] std::io::Error),

    #[error("oidc error: {0}")]
    Oidc(String),

    #[error("json error: {0}")]
    Json(#[from] serde_json::Error),
}

pub type Result<T> = std::result::Result<T, CoreError>;
