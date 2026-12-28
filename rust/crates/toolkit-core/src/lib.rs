//! Rust port of `@actions/core`.
//!
//! Provides inputs, outputs, env/path/state file commands, legacy stdout
//! workflow commands, `set_command_echo`, `declare_artifact`, secret masking,
//! `GITHUB_STEP_SUMMARY`, platform details, path separator helpers, and OIDC
//! token support.

pub mod command;
pub mod error;
pub mod file_command;
pub mod oidc;
pub mod path_utils;
pub mod platform;
pub mod summary;

use std::future::Future;
use std::sync::{Mutex, OnceLock};

pub use command::{
    issue, issue_command, parse_workflow_command, Command, CommandProperties, ParsedCommand,
};
pub use error::{CoreError, Result};
pub use file_command::{
    issue_file_command, issue_file_command_to_path, parse_kv_file, parse_kv_str,
    prepare_key_value_message, prepare_key_value_message_with_delimiter,
};
pub use path_utils::{to_platform_path, to_posix_path, to_win32_path};
pub use platform::PlatformDetails;
pub use summary::{
    Summary, SummaryWriteOptions, TableCell, SUMMARY_DOCS_URL, SUMMARY_ENV_VAR,
};

/// Action exit codes matching `@actions/core`.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
#[repr(i32)]
pub enum ExitCode {
    Success = 0,
    Failure = 1,
}

/// Options for reading action inputs.
#[derive(Clone, Copy, Debug)]
pub struct InputOptions {
    pub required: bool,
    pub trim_whitespace: bool,
}

impl Default for InputOptions {
    fn default() -> Self {
        Self {
            required: false,
            trim_whitespace: true,
        }
    }
}

/// Annotation properties for `error`, `warning`, and `notice`.
#[derive(Clone, Debug, Default)]
pub struct AnnotationProperties {
    pub title: Option<String>,
    pub file: Option<String>,
    pub start_line: Option<u32>,
    pub end_line: Option<u32>,
    pub start_column: Option<u32>,
    pub end_column: Option<u32>,
}

impl AnnotationProperties {
    pub fn to_command_properties(&self) -> CommandProperties {
        to_command_properties(self)
    }
}

/// Convert `AnnotationProperties` into workflow command properties.
pub fn to_command_properties(props: &AnnotationProperties) -> CommandProperties {
    let mut out = CommandProperties::new();
    if let Some(ref v) = props.title {
        out.insert("title".to_string(), v.clone());
    }
    if let Some(ref v) = props.file {
        out.insert("file".to_string(), v.clone());
    }
    if let Some(v) = props.start_line {
        out.insert("line".to_string(), v.to_string());
    }
    if let Some(v) = props.end_line {
        out.insert("endLine".to_string(), v.to_string());
    }
    if let Some(v) = props.start_column {
        out.insert("col".to_string(), v.to_string());
    }
    if let Some(v) = props.end_column {
        out.insert("endColumn".to_string(), v.to_string());
    }
    out
}

/// Global registry for secrets registered via `set_secret` / `add-mask`.
#[derive(Default)]
pub struct MaskRegistry {
    secrets: Vec<String>,
}

impl MaskRegistry {
    pub fn add(&mut self, secret: impl Into<String>) {
        let s = secret.into();
        if !s.is_empty() && !self.secrets.contains(&s) {
            self.secrets.push(s);
        }
    }

    pub fn redact(&self, text: &str) -> String {
        let mut out = text.to_string();
        for secret in &self.secrets {
            out = out.replace(secret, "***");
        }
        out
    }

    pub fn clear(&mut self) {
        self.secrets.clear();
    }
}

fn global_masks() -> &'static Mutex<MaskRegistry> {
    static REGISTRY: OnceLock<Mutex<MaskRegistry>> = OnceLock::new();
    REGISTRY.get_or_init(|| Mutex::new(MaskRegistry::default()))
}

/// Redact any registered secrets from `text`.
pub fn redact_secrets(text: &str) -> String {
    global_masks()
        .lock()
        .map(|m| m.redact(text))
        .unwrap_or_else(|_| text.to_string())
}

/// Normalize an input name to its `INPUT_*` environment variable key.
pub fn input_env_key(name: &str) -> String {
    format!("INPUT_{}", name.replace(' ', "_").to_uppercase())
}

/// Read an action input from `INPUT_<NAME>`.
pub fn get_input(name: &str, options: InputOptions) -> Result<String> {
    let key = input_env_key(name);
    let raw = std::env::var(&key).unwrap_or_default();
    if options.required && raw.is_empty() {
        return Err(CoreError::MissingInput(name.to_string()));
    }
    Ok(if options.trim_whitespace {
        raw.trim().to_string()
    } else {
        raw
    })
}

/// Read a multi-line action input, filtering out empty lines.
pub fn get_multiline_input(name: &str, options: InputOptions) -> Result<Vec<String>> {
    let val = get_input(
        name,
        InputOptions {
            required: options.required,
            trim_whitespace: false,
        },
    )?;
    let lines = val
        .split('\n')
        .map(|l| l.strip_suffix('\r').unwrap_or(l))
        .filter(|l| !l.is_empty())
        .map(|l| {
            if options.trim_whitespace {
                l.trim().to_string()
            } else {
                l.to_string()
            }
        })
        .collect();
    Ok(lines)
}

/// Read a boolean action input following the YAML 1.2 Core Schema.
pub fn get_boolean_input(name: &str, options: InputOptions) -> Result<bool> {
    let val = get_input(name, options)?;
    match val.as_str() {
        "true" | "True" | "TRUE" => Ok(true),
        "false" | "False" | "FALSE" => Ok(false),
        _ => Err(CoreError::InvalidBooleanInput {
            name: name.to_string(),
            value: val,
        }),
    }
}

/// Export an environment variable for this step and subsequent steps (`GITHUB_ENV`).
pub fn export_variable(name: &str, val: &str) -> Result<()> {
    std::env::set_var(name, val);
    if std::env::var("GITHUB_ENV").ok().filter(|s| !s.is_empty()).is_some() {
        let msg = prepare_key_value_message(name, val)?;
        issue_file_command("ENV", &msg)?;
    } else {
        let mut props = CommandProperties::new();
        props.insert("name".to_string(), name.to_string());
        issue_command("set-env", props, val);
    }
    Ok(())
}

/// Export a JSON-serializable value as an environment variable (`to_command_value`).
pub fn export_variable_value(name: &str, val: &serde_json::Value) -> Result<()> {
    export_variable(name, &to_command_value(val))
}

/// Mask a secret value in logs and issue `::add-mask::`.
pub fn set_secret(secret: &str) {
    if let Ok(mut masks) = global_masks().lock() {
        masks.add(secret);
    }
    issue("add-mask", secret);
}

/// Prepend a directory to `PATH` for this step and subsequent steps (`GITHUB_PATH`).
pub fn add_path(input_path: &str) -> Result<()> {
    let current = std::env::var("PATH").unwrap_or_default();
    let sep = if cfg!(windows) { ";" } else { ":" };
    let next = if current.is_empty() {
        input_path.to_string()
    } else {
        format!("{input_path}{sep}{current}")
    };
    std::env::set_var("PATH", next);

    if std::env::var("GITHUB_PATH").ok().filter(|s| !s.is_empty()).is_some() {
        issue_file_command("PATH", input_path)?;
    } else {
        issue("add-path", input_path);
    }
    Ok(())
}

/// Set a step output (`GITHUB_OUTPUT`).
pub fn set_output(name: &str, value: &str) -> Result<()> {
    if std::env::var("GITHUB_OUTPUT").ok().filter(|s| !s.is_empty()).is_some() {
        let msg = prepare_key_value_message(name, value)?;
        issue_file_command("OUTPUT", &msg)?;
    } else {
        println!();
        let mut props = CommandProperties::new();
        props.insert("name".to_string(), name.to_string());
        issue_command("set-output", props, value);
    }
    Ok(())
}

/// Set a JSON-serializable value as a step output (`to_command_value`).
pub fn set_output_value(name: &str, value: &serde_json::Value) -> Result<()> {
    set_output(name, &to_command_value(value))
}

/// Enable or disable echoing of commands into stdout for the rest of the step.
pub fn set_command_echo(enabled: bool) {
    issue("echo", if enabled { "on" } else { "off" });
}

/// Save state for `post` execution (`GITHUB_STATE`).
pub fn save_state(name: &str, value: &str) -> Result<()> {
    if std::env::var("GITHUB_STATE").ok().filter(|s| !s.is_empty()).is_some() {
        let msg = prepare_key_value_message(name, value)?;
        issue_file_command("STATE", &msg)?;
    } else {
        let mut props = CommandProperties::new();
        props.insert("name".to_string(), name.to_string());
        issue_command("save-state", props, value);
    }
    Ok(())
}

/// Save a JSON-serializable value for `post` execution (`to_command_value`).
pub fn save_state_value(name: &str, value: &serde_json::Value) -> Result<()> {
    save_state(name, &to_command_value(value))
}

/// Retrieve state previously saved via `save_state` (`STATE_<name>`).
pub fn get_state(name: &str) -> String {
    std::env::var(format!("STATE_{name}")).unwrap_or_default()
}

/// Declare an artifact produced by the current step (`GITHUB_ARTIFACTS`).
///
/// Mirrors `@actions/core`'s `declareArtifact`: trims whitespace, rejects empty
/// strings, line breaks, and leading `#` comments. If `GITHUB_ARTIFACTS` is not
/// set, logs a debug message and skips without failing.
pub fn declare_artifact(artifact: &str) -> Result<()> {
    let value = artifact.trim();
    if value.is_empty() {
        return Err(CoreError::MissingInput("Artifact must not be empty".to_string()));
    }
    if value.contains('\r') || value.contains('\n') {
        return Err(CoreError::Oidc(format!(
            "Artifact must not contain line breaks: {value:?}"
        )));
    }
    if value.starts_with('#') {
        return Err(CoreError::Oidc(format!(
            "Artifact {value:?} would be ignored as a comment. To declare a file whose name starts with '#', prefix the path with 'file://'"
        )));
    }
    if std::env::var("GITHUB_ARTIFACTS")
        .ok()
        .filter(|s| !s.is_empty())
        .is_none()
    {
        debug(&format!(
            "Skipping artifact declaration {value:?}: $GITHUB_ARTIFACTS is not set. Artifact declarations require runner version 2.336.0 or later."
        ));
        return Ok(());
    }
    issue_file_command("ARTIFACTS", value)
}

/// Check whether runner debug logging is enabled (`RUNNER_DEBUG=1`).
pub fn is_debug() -> bool {
    std::env::var("RUNNER_DEBUG").ok().as_deref() == Some("1")
}

pub fn debug(message: &str) {
    issue("debug", &redact_secrets(message));
}

pub fn info(message: &str) {
    println!("{}", redact_secrets(message));
}

pub fn notice(message: &str, props: Option<&AnnotationProperties>) {
    issue_command(
        "notice",
        props.map(to_command_properties).unwrap_or_default(),
        &redact_secrets(message),
    );
}

pub fn warning(message: &str, props: Option<&AnnotationProperties>) {
    issue_command(
        "warning",
        props.map(to_command_properties).unwrap_or_default(),
        &redact_secrets(message),
    );
}

pub fn error(message: &str, props: Option<&AnnotationProperties>) {
    issue_command(
        "error",
        props.map(to_command_properties).unwrap_or_default(),
        &redact_secrets(message),
    );
}

/// Log an error message and return `ExitCode::Failure` (does not terminate the host process).
pub fn set_failed(message: &str) -> ExitCode {
    error(message, None);
    ExitCode::Failure
}

pub fn start_group(name: &str) {
    issue("group", name);
}

pub fn end_group() {
    issue("endgroup", "");
}

pub fn group<T, F: FnOnce() -> T>(name: &str, f: F) -> T {
    start_group(name);
    let result = f();
    end_group();
    result
}

/// Wrap an async future in a collapsible output group (`::group::` / `::endgroup::`).
pub async fn group_async<T, F>(name: &str, fut: F) -> T
where
    F: Future<Output = T>,
{
    start_group(name);
    let result = fut.await;
    end_group();
    result
}

/// Convert a JSON value into the string representation used by workflow commands.
pub fn to_command_value(value: &serde_json::Value) -> String {
    match value {
        serde_json::Value::Null => String::new(),
        serde_json::Value::String(s) => s.clone(),
        other => other.to_string(),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn normalizes_input_keys_and_reads_values() {
        assert_eq!(input_env_key("who-to-greet"), "INPUT_WHO-TO-GREET");
        assert_eq!(input_env_key("my input"), "INPUT_MY_INPUT");

        std::env::set_var("INPUT_TEST_TRIM", "  hello  ");
        assert_eq!(get_input("test_trim", InputOptions::default()).unwrap(), "hello");
        assert_eq!(
            get_input(
                "test_trim",
                InputOptions {
                    required: false,
                    trim_whitespace: false
                }
            )
            .unwrap(),
            "  hello  "
        );
        std::env::remove_var("INPUT_TEST_TRIM");

        assert!(get_input(
            "definitely_missing_input_xyz",
            InputOptions {
                required: true,
                trim_whitespace: true
            }
        )
        .is_err());
    }

    #[test]
    fn reads_boolean_and_multiline_inputs() {
        std::env::set_var("INPUT_TEST_BOOL", "TRUE");
        assert!(get_boolean_input("test_bool", InputOptions::default()).unwrap());
        std::env::set_var("INPUT_TEST_BOOL", "False");
        assert!(!get_boolean_input("test_bool", InputOptions::default()).unwrap());
        std::env::set_var("INPUT_TEST_BOOL", "yes");
        assert!(get_boolean_input("test_bool", InputOptions::default()).is_err());
        std::env::remove_var("INPUT_TEST_BOOL");

        std::env::set_var("INPUT_TEST_MULTI", " a \n\n b \r\n c ");
        assert_eq!(
            get_multiline_input("test_multi", InputOptions::default()).unwrap(),
            vec!["a", "b", "c"]
        );
        std::env::remove_var("INPUT_TEST_MULTI");
    }

    #[test]
    fn redacts_registered_secrets() {
        let mut reg = MaskRegistry::default();
        reg.add("top-secret-123");
        assert_eq!(reg.redact("token=top-secret-123 done"), "token=*** done");
    }

    #[test]
    fn declare_artifact_validates_and_writes() {
        assert!(declare_artifact("   ").is_err());
        assert!(declare_artifact("a\nb").is_err());
        assert!(declare_artifact("#comment").is_err());

        std::env::remove_var("GITHUB_ARTIFACTS");
        assert!(declare_artifact("dist/app.tar.gz").is_ok());

        let dir = std::env::temp_dir().join(format!("toolkit_artifact_decl_{}", std::process::id()));
        std::fs::create_dir_all(&dir).unwrap();
        let file = dir.join("artifacts.txt");
        std::fs::write(&file, "").unwrap();
        std::env::set_var("GITHUB_ARTIFACTS", &file);
        declare_artifact("  dist/app.tar.gz  ").unwrap();
        assert_eq!(std::fs::read_to_string(&file).unwrap(), "dist/app.tar.gz\n");
        std::env::remove_var("GITHUB_ARTIFACTS");
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn to_command_value_matches_core() {
        assert_eq!(to_command_value(&serde_json::Value::Null), "");
        assert_eq!(to_command_value(&serde_json::json!("hi")), "hi");
        assert_eq!(to_command_value(&serde_json::json!({"a": 1})), r#"{"a":1}"#);
    }
}
