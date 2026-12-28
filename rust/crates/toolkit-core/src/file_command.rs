use std::collections::HashMap;
use std::fs::{self, OpenOptions};
use std::io::Write;
use std::path::Path;
use std::sync::atomic::{AtomicU64, Ordering};
use std::time::{SystemTime, UNIX_EPOCH};

use crate::error::{CoreError, Result};

static DELIMITER_COUNTER: AtomicU64 = AtomicU64::new(0);

#[cfg(windows)]
const EOL: &str = "\r\n";
#[cfg(not(windows))]
const EOL: &str = "\n";

/// Generate a unique heredoc delimiter matching the `ghadelimiter_*` convention.
pub fn next_delimiter() -> String {
    let nanos = SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .map(|d| d.as_nanos())
        .unwrap_or(0);
    let seq = DELIMITER_COUNTER.fetch_add(1, Ordering::Relaxed);
    let pid = std::process::id();
    format!("ghadelimiter_{pid:x}_{nanos:x}_{seq:x}")
}

/// Append a formatted message to the file pointed to by `GITHUB_<command>`.
pub fn issue_file_command(command: &str, message: &str) -> Result<()> {
    let env_name = format!("GITHUB_{command}");
    let file_path = std::env::var(&env_name)
        .ok()
        .filter(|s| !s.is_empty())
        .ok_or_else(|| CoreError::MissingFileCommandEnv(command.to_string()))?;

    issue_file_command_to_path(Path::new(&file_path), message)
}

/// Append a formatted message directly to a specific file command path.
pub fn issue_file_command_to_path(path: &Path, message: &str) -> Result<()> {
    if !path.exists() {
        return Err(CoreError::MissingFile(path.display().to_string()));
    }
    let mut file = OpenOptions::new().create(false).append(true).open(path)?;
    write!(file, "{message}{EOL}")?;
    Ok(())
}

/// Format a key-value entry using a unique heredoc delimiter.
pub fn prepare_key_value_message(key: &str, value: &str) -> Result<String> {
    let delimiter = next_delimiter();
    prepare_key_value_message_with_delimiter(key, value, &delimiter)
}

/// Format a key-value entry using an explicit heredoc delimiter (useful for deterministic tests).
pub fn prepare_key_value_message_with_delimiter(
    key: &str,
    value: &str,
    delimiter: &str,
) -> Result<String> {
    if key.contains(delimiter) {
        return Err(CoreError::DelimiterCollision {
            context: "name",
            delimiter: delimiter.to_string(),
        });
    }
    if value.contains(delimiter) {
        return Err(CoreError::DelimiterCollision {
            context: "value",
            delimiter: delimiter.to_string(),
        });
    }
    Ok(format!("{key}<<{delimiter}{EOL}{value}{EOL}{delimiter}"))
}

/// Parse a GitHub Actions key-value file (`KEY=VALUE` and `KEY<<DELIM ... DELIM` heredocs).
pub fn parse_kv_str(content: &str) -> HashMap<String, String> {
    let mut out = HashMap::new();
    let mut delim: Option<String> = None;
    let mut key = String::new();
    let mut val_lines: Vec<&str> = Vec::new();

    for raw_line in content.split('\n') {
        let line = raw_line.strip_suffix('\r').unwrap_or(raw_line);
        if let Some(ref d) = delim {
            if line == d.as_str() {
                out.insert(std::mem::take(&mut key), val_lines.join("\n"));
                val_lines.clear();
                delim = None;
            } else {
                val_lines.push(line);
            }
            continue;
        }
        if let Some(hd) = line.find("<<") {
            if hd > 0 {
                key = line[..hd].to_string();
                delim = Some(line[hd + 2..].to_string());
                val_lines.clear();
                continue;
            }
        }
        if let Some(eq) = line.find('=') {
            if eq > 0 {
                out.insert(line[..eq].to_string(), line[eq + 1..].to_string());
            }
        }
    }

    out
}

/// Read and parse a GitHub Actions key-value file if it exists.
pub fn parse_kv_file(path: &Path) -> Result<HashMap<String, String>> {
    if !path.exists() {
        return Ok(HashMap::new());
    }
    let content = fs::read_to_string(path)?;
    Ok(parse_kv_str(&content))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn parses_kv_and_multiline_heredocs() {
        let raw = "FOO=bar\nMULTI<<ghadelimiter_1\nline 1\nline 2\nghadelimiter_1\nEMPTY=\nSPACED=hello world\r\n";
        let map = parse_kv_str(raw);
        assert_eq!(map.get("FOO").map(String::as_str), Some("bar"));
        assert_eq!(map.get("MULTI").map(String::as_str), Some("line 1\nline 2"));
        assert_eq!(map.get("EMPTY").map(String::as_str), Some(""));
        assert_eq!(map.get("SPACED").map(String::as_str), Some("hello world"));
    }

    #[test]
    fn prepares_heredoc_and_rejects_collisions() {
        let msg = prepare_key_value_message_with_delimiter("OUT", "a\nb", "DELIM").unwrap();
        assert_eq!(msg, format!("OUT<<DELIM{EOL}a\nb{EOL}DELIM"));

        assert!(prepare_key_value_message_with_delimiter("DELIM_KEY", "v", "DELIM").is_err());
        assert!(prepare_key_value_message_with_delimiter("k", "has DELIM inside", "DELIM").is_err());
    }
}
