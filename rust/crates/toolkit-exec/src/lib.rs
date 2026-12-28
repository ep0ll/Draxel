//! Rust port of `@actions/exec`.
//!
//! Wraps `tokio::process::Command` and `toolkit-io` (`which`, `is_rooted`) to
//! provide `exec`, `get_exec_output`, `ToolRunner`, and `arg_string_to_array`
//! with `@actions/exec` semantics (`cwd`, `env`, `input`, `silent`,
//! `fail_on_std_err`, `ignore_return_code`, `delay`, and streaming listeners).

use std::collections::HashMap;
use std::io::Write;
use std::path::{Path, PathBuf};
use std::process::Stdio;
use std::sync::Arc;
use std::time::Duration;

use thiserror::Error;
use tokio::io::{AsyncReadExt, AsyncWriteExt};
use tokio::process::Command;

/// Errors returned by `toolkit-exec` operations.
#[derive(Debug, Error)]
pub enum ExecError {
    #[error("parameter '{0}' cannot be null or empty")]
    EmptyParameter(&'static str),

    #[error("the cwd: {0} does not exist")]
    MissingCwd(String),

    #[error("unable to locate executable: {0}")]
    ExecutableNotFound(String),

    #[error("there was an error when attempting to execute the process '{tool}': {source}")]
    Spawn {
        tool: String,
        #[source]
        source: std::io::Error,
    },

    #[error("the process '{tool}' failed with exit code {code}")]
    NonZeroExit { tool: String, code: i32 },

    #[error("the process '{tool}' failed because one or more lines were written to the STDERR stream")]
    StderrNotEmpty { tool: String },

    #[error("i/o error: {0}")]
    Io(#[from] std::io::Error),
}

pub type Result<T> = std::result::Result<T, ExecError>;

/// Callback listeners for streaming process output and debug logs.
#[derive(Clone, Default)]
pub struct ExecListeners {
    pub stdout: Option<Arc<dyn Fn(&[u8]) + Send + Sync>>,
    pub stderr: Option<Arc<dyn Fn(&[u8]) + Send + Sync>>,
    pub stdline: Option<Arc<dyn Fn(&str) + Send + Sync>>,
    pub errline: Option<Arc<dyn Fn(&str) + Send + Sync>>,
    pub debug: Option<Arc<dyn Fn(&str) + Send + Sync>>,
}

/// Options controlling process execution, matching `@actions/exec` `ExecOptions`.
#[derive(Clone)]
pub struct ExecOptions {
    pub cwd: Option<PathBuf>,
    pub env: Option<HashMap<String, String>>,
    pub silent: bool,
    pub fail_on_std_err: bool,
    pub ignore_return_code: bool,
    pub delay: Duration,
    pub input: Option<Vec<u8>>,
    pub listeners: ExecListeners,
}

impl Default for ExecOptions {
    fn default() -> Self {
        Self {
            cwd: None,
            env: None,
            silent: false,
            fail_on_std_err: false,
            ignore_return_code: false,
            delay: Duration::from_secs(10),
            input: None,
            listeners: ExecListeners::default(),
        }
    }
}

/// Output returned by [`get_exec_output`].
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct ExecOutput {
    pub exit_code: i32,
    pub stdout: String,
    pub stderr: String,
}

/// Execute a command line (splitting `command_line` via [`arg_string_to_array`])
/// and return its exit code.
pub async fn exec(command_line: &str, args: &[&str], options: ExecOptions) -> Result<i32> {
    let mut parsed = arg_string_to_array(command_line);
    if parsed.is_empty() {
        return Err(ExecError::EmptyParameter("commandLine"));
    }
    let tool = parsed.remove(0);
    parsed.extend(args.iter().map(|s| (*s).to_string()));
    ToolRunner::new(tool, parsed, options)?.exec().await
}

/// Execute a command line and collect its `exit_code`, `stdout`, and `stderr`.
pub async fn get_exec_output(
    command_line: &str,
    args: &[&str],
    mut options: ExecOptions,
) -> Result<ExecOutput> {
    let stdout_buf = Arc::new(std::sync::Mutex::new(Vec::<u8>::new()));
    let stderr_buf = Arc::new(std::sync::Mutex::new(Vec::<u8>::new()));

    let orig_stdout = options.listeners.stdout.take();
    let orig_stderr = options.listeners.stderr.take();

    let out_capture = Arc::clone(&stdout_buf);
    options.listeners.stdout = Some(Arc::new(move |chunk: &[u8]| {
        if let Ok(mut buf) = out_capture.lock() {
            buf.extend_from_slice(chunk);
        }
        if let Some(ref cb) = orig_stdout {
            cb(chunk);
        }
    }));

    let err_capture = Arc::clone(&stderr_buf);
    options.listeners.stderr = Some(Arc::new(move |chunk: &[u8]| {
        if let Ok(mut buf) = err_capture.lock() {
            buf.extend_from_slice(chunk);
        }
        if let Some(ref cb) = orig_stderr {
            cb(chunk);
        }
    }));

    let exit_code = exec(command_line, args, options).await?;
    let stdout = String::from_utf8_lossy(&stdout_buf.lock().unwrap_or_else(|e| e.into_inner()))
        .into_owned();
    let stderr = String::from_utf8_lossy(&stderr_buf.lock().unwrap_or_else(|e| e.into_inner()))
        .into_owned();

    Ok(ExecOutput {
        exit_code,
        stdout,
        stderr,
    })
}

/// Runner for executing a tool with streaming stdout/stderr line dispatch.
pub struct ToolRunner {
    tool_path: String,
    args: Vec<String>,
    options: ExecOptions,
}

impl ToolRunner {
    pub fn new(
        tool_path: impl Into<String>,
        args: Vec<String>,
        options: ExecOptions,
    ) -> Result<Self> {
        let tool_path = tool_path.into();
        if tool_path.is_empty() {
            return Err(ExecError::EmptyParameter("toolPath"));
        }
        Ok(Self {
            tool_path,
            args,
            options,
        })
    }

    pub async fn exec(mut self) -> Result<i32> {
        let cwd = match self.options.cwd.as_deref() {
            Some(dir) if !dir.exists() => {
                return Err(ExecError::MissingCwd(dir.display().to_string()));
            }
            Some(dir) => dir.to_path_buf(),
            None => std::env::current_dir()?,
        };

        // Resolve relative paths containing a separator against cwd before calling `which`.
        let is_rooted = toolkit_io::is_rooted(&self.tool_path).unwrap_or(false);
        let has_sep = self.tool_path.contains('/') || (cfg!(windows) && self.tool_path.contains('\\'));
        if !is_rooted && has_sep {
            self.tool_path = cwd.join(&self.tool_path).to_string_lossy().into_owned();
        }

        let resolved = toolkit_io::which(&self.tool_path, true)
            .map_err(|_| ExecError::ExecutableNotFound(self.tool_path.clone()))?
            .ok_or_else(|| ExecError::ExecutableNotFound(self.tool_path.clone()))?;
        let tool_display = resolved.display().to_string();

        self.debug(&format!("exec tool: {tool_display}"));
        if !self.options.silent {
            let cmd_line = if self.args.is_empty() {
                format!("[command]{tool_display}\n")
            } else {
                format!("[command]{tool_display} {}\n", self.args.join(" "))
            };
            let _ = std::io::stdout().write_all(cmd_line.as_bytes());
        }

        let mut cmd = Command::new(&resolved);
        cmd.args(&self.args)
            .current_dir(&cwd)
            .stdout(Stdio::piped())
            .stderr(Stdio::piped());

        if self.options.input.is_some() {
            cmd.stdin(Stdio::piped());
        } else {
            cmd.stdin(Stdio::null());
        }

        if let Some(ref env_map) = self.options.env {
            cmd.env_clear().envs(env_map);
        }

        let mut child = cmd.spawn().map_err(|source| ExecError::Spawn {
            tool: tool_display.clone(),
            source,
        })?;

        if let Some(input_bytes) = self.options.input.take() {
            if let Some(mut stdin) = child.stdin.take() {
                tokio::spawn(async move {
                    let _ = stdin.write_all(&input_bytes).await;
                    let _ = stdin.shutdown().await;
                });
            }
        }

        let stdout_task = child.stdout.take().map(|stdout| {
            let silent = self.options.silent;
            let cb_raw = self.options.listeners.stdout.clone();
            let cb_line = self.options.listeners.stdline.clone();
            tokio::spawn(async move {
                pump_stream(stdout, silent, false, cb_raw, cb_line).await
            })
        });

        let stderr_task = child.stderr.take().map(|stderr| {
            let silent = self.options.silent;
            let fail_on_stderr = self.options.fail_on_std_err;
            let cb_raw = self.options.listeners.stderr.clone();
            let cb_line = self.options.listeners.errline.clone();
            tokio::spawn(async move {
                pump_stream(stderr, silent, fail_on_stderr, cb_raw, cb_line).await
            })
        });

        let status = child.wait().await.map_err(|source| ExecError::Spawn {
            tool: tool_display.clone(),
            source,
        })?;
        let exit_code = status.code().unwrap_or(1);

        let delay = self.options.delay;
        if let Some(task) = stdout_task {
            let _ = tokio::time::timeout(delay, task).await;
        }
        let saw_stderr = match stderr_task {
            Some(task) => tokio::time::timeout(delay, task)
                .await
                .ok()
                .and_then(std::result::Result::ok)
                .unwrap_or(false),
            None => false,
        };

        if exit_code != 0 && !self.options.ignore_return_code {
            return Err(ExecError::NonZeroExit {
                tool: tool_display,
                code: exit_code,
            });
        }
        if saw_stderr && self.options.fail_on_std_err {
            return Err(ExecError::StderrNotEmpty { tool: tool_display });
        }

        Ok(exit_code)
    }

    fn debug(&self, msg: &str) {
        if let Some(ref cb) = self.options.listeners.debug {
            cb(msg);
        }
    }
}

async fn pump_stream<R: AsyncReadExt + Unpin>(
    mut reader: R,
    silent: bool,
    to_stderr: bool,
    cb_raw: Option<Arc<dyn Fn(&[u8]) + Send + Sync>>,
    cb_line: Option<Arc<dyn Fn(&str) + Send + Sync>>,
) -> bool {
    let mut saw_bytes = false;
    let mut buf = [0u8; 8192];
    let mut line_buf = String::new();

    while let Ok(n) = reader.read(&mut buf).await {
        if n == 0 {
            break;
        }
        saw_bytes = true;
        let chunk = &buf[..n];

        if let Some(ref cb) = cb_raw {
            cb(chunk);
        }

        if !silent {
            if to_stderr {
                let _ = std::io::stderr().write_all(chunk);
            } else {
                let _ = std::io::stdout().write_all(chunk);
            }
        }

        if let Some(ref on_line) = cb_line {
            line_buf.push_str(&String::from_utf8_lossy(chunk));
            while let Some(pos) = line_buf.find('\n') {
                let line = line_buf[..pos].strip_suffix('\r').unwrap_or(&line_buf[..pos]);
                on_line(line);
                line_buf.drain(..=pos);
            }
        }
    }

    if !line_buf.is_empty() {
        if let Some(ref on_line) = cb_line {
            on_line(line_buf.strip_suffix('\r').unwrap_or(&line_buf));
        }
    }

    saw_bytes
}

/// Convert a command-line argument string to a vector of arguments, matching
/// `@actions/exec`'s `argStringToArray` quoting rules.
pub fn arg_string_to_array(arg_string: &str) -> Vec<String> {
    let mut args = Vec::new();
    let mut in_quotes = false;
    let mut escaped = false;
    let mut arg = String::new();

    let append = |arg: &mut String, escaped: &mut bool, c: char| {
        if *escaped && c != '"' {
            arg.push('\\');
        }
        arg.push(c);
        *escaped = false;
    };

    for c in arg_string.chars() {
        if c == '"' {
            if !escaped {
                in_quotes = !in_quotes;
            } else {
                append(&mut arg, &mut escaped, c);
            }
            continue;
        }

        if c == '\\' && escaped {
            append(&mut arg, &mut escaped, c);
            continue;
        }

        if c == '\\' && in_quotes {
            escaped = true;
            continue;
        }

        if c == ' ' && !in_quotes {
            if !arg.is_empty() {
                args.push(std::mem::take(&mut arg));
            }
            continue;
        }

        append(&mut arg, &mut escaped, c);
    }

    if !arg.is_empty() {
        args.push(arg.trim().to_string());
    }

    args
}

/// Convenience helper for setting `cwd` to a `Path`.
pub fn exec_in_dir(cwd: impl AsRef<Path>) -> ExecOptions {
    ExecOptions {
        cwd: Some(cwd.as_ref().to_path_buf()),
        silent: true,
        ..ExecOptions::default()
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn splits_arg_strings_like_actions_exec() {
        assert_eq!(
            arg_string_to_array(r#"echo "hello world" foo\bar "a\"b""#),
            vec!["echo", "hello world", r"foo\bar", r#"a"b"#]
        );
        assert!(arg_string_to_array("   ").is_empty());
    }

    #[cfg(unix)]
    #[test]
    fn captures_stdout_stdin_and_exit_codes() {
        let rt = tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .unwrap();

        rt.block_on(async {
            let out = get_exec_output(
                "cat",
                &[],
                ExecOptions {
                    silent: true,
                    input: Some(b"hello stdin".to_vec()),
                    ..ExecOptions::default()
                },
            )
            .await
            .unwrap();
            assert_eq!(out.exit_code, 0);
            assert_eq!(out.stdout, "hello stdin");

            let err = exec(
                "sh",
                &["-c", "exit 7"],
                ExecOptions {
                    silent: true,
                    ..ExecOptions::default()
                },
            )
            .await
            .unwrap_err();
            assert!(matches!(err, ExecError::NonZeroExit { code: 7, .. }));

            let code = exec(
                "sh",
                &["-c", "exit 7"],
                ExecOptions {
                    silent: true,
                    ignore_return_code: true,
                    ..ExecOptions::default()
                },
            )
            .await
            .unwrap();
            assert_eq!(code, 7);
        });
    }
}
