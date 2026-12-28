use std::collections::BTreeMap;
use std::fmt;
use std::io::{self, Write};
use std::sync::OnceLock;

use regex::Regex;

/// Properties attached to a workflow command (`::cmd k=v,k2=v2::msg`).
pub type CommandProperties = BTreeMap<String, String>;

/// A parsed workflow command from stdout (either `::cmd ...::msg` or `##[cmd ...]msg`).
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct ParsedCommand {
    pub command: String,
    pub properties: CommandProperties,
    pub message: String,
}

/// Structured workflow command emitter matching `@actions/core`.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Command {
    command: String,
    properties: CommandProperties,
    message: String,
}

impl Command {
    pub fn new(command: impl Into<String>, properties: CommandProperties, message: impl Into<String>) -> Self {
        let cmd = command.into();
        let command = if cmd.is_empty() {
            "missing.command".to_string()
        } else {
            cmd
        };
        Self {
            command,
            properties,
            message: message.into(),
        }
    }
}

impl fmt::Display for Command {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        write!(f, "::{}", self.command)?;
        let non_empty: Vec<(&String, &String)> = self
            .properties
            .iter()
            .filter(|(_, v)| !v.is_empty())
            .collect();
        if !non_empty.is_empty() {
            write!(f, " ")?;
            for (i, (k, v)) in non_empty.iter().enumerate() {
                if i > 0 {
                    write!(f, ",")?;
                }
                write!(f, "{k}={}", escape_property(v))?;
            }
        }
        write!(f, "::{}", escape_data(&self.message))
    }
}

pub fn escape_data(s: &str) -> String {
    s.replace('%', "%25")
        .replace('\r', "%0D")
        .replace('\n', "%0A")
}

pub fn unescape_data(s: &str) -> String {
    s.replace("%0A", "\n")
        .replace("%0D", "\r")
        .replace("%25", "%")
}

pub fn escape_property(s: &str) -> String {
    s.replace('%', "%25")
        .replace('\r', "%0D")
        .replace('\n', "%0A")
        .replace(':', "%3A")
        .replace(',', "%2C")
}

pub fn unescape_property(s: &str) -> String {
    s.replace("%2C", ",")
        .replace("%3A", ":")
        .replace("%0A", "\n")
        .replace("%0D", "\r")
        .replace("%25", "%")
}

/// Issue a formatted workflow command to stdout.
pub fn issue_command(command: &str, properties: CommandProperties, message: &str) {
    let cmd = Command::new(command, properties, message);
    let _ = writeln!(io::stdout(), "{cmd}");
}

/// Issue a property-less workflow command to stdout.
pub fn issue(command: &str, message: &str) {
    issue_command(command, CommandProperties::new(), message);
}

fn parse_properties(raw: &str) -> CommandProperties {
    let mut props = CommandProperties::new();
    let trimmed = raw.trim();
    if trimmed.is_empty() {
        return props;
    }
    for part in trimmed.split(',') {
        if let Some((k, v)) = part.split_once('=') {
            let k = k.trim();
            if !k.is_empty() {
                props.insert(k.to_string(), unescape_property(v));
            }
        }
    }
    props
}

/// Parse a legacy stdout workflow command (`::cmd k=v::msg` or `##[cmd k=v]msg`).
pub fn parse_workflow_command(line: &str) -> Option<ParsedCommand> {
    static COLON_RE: OnceLock<Regex> = OnceLock::new();
    static HASH_RE: OnceLock<Regex> = OnceLock::new();

    let colon_re = COLON_RE.get_or_init(|| Regex::new(r"^::([a-zA-Z0-9._-]+)(?:\s+([^:]*))?::(.*)$").unwrap());
    if let Some(caps) = colon_re.captures(line) {
        return Some(ParsedCommand {
            command: caps[1].to_string(),
            properties: caps.get(2).map(|m| parse_properties(m.as_str())).unwrap_or_default(),
            message: unescape_data(&caps[3]),
        });
    }

    let hash_re = HASH_RE.get_or_init(|| Regex::new(r"^##\[([a-zA-Z0-9._-]+)(?:\s+([^\]]*))?\](.*)$").unwrap());
    if let Some(caps) = hash_re.captures(line) {
        return Some(ParsedCommand {
            command: caps[1].to_string(),
            properties: caps.get(2).map(|m| parse_properties(m.as_str())).unwrap_or_default(),
            message: unescape_data(&caps[3]),
        });
    }

    None
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn formats_and_escapes_command() {
        let mut props = CommandProperties::new();
        props.insert("file".to_string(), "src/a:b,c.rs".to_string());
        props.insert("line".to_string(), "12".to_string());
        props.insert("empty".to_string(), String::new());
        let cmd = Command::new("warning", props, "100%\nboom");
        assert_eq!(
            cmd.to_string(),
            "::warning file=src/a%3Ab%2Cc.rs,line=12::100%25%0Aboom"
        );
    }

    #[test]
    fn parses_colon_and_hash_commands() {
        let c1 = parse_workflow_command("::set-output name=ver::1.2%25\n".trim_end()).unwrap();
        assert_eq!(c1.command, "set-output");
        assert_eq!(c1.properties.get("name").map(String::as_str), Some("ver"));
        assert_eq!(c1.message, "1.2%");

        let c2 = parse_workflow_command("##[add-mask]secret-value").unwrap();
        assert_eq!(c2.command, "add-mask");
        assert_eq!(c2.message, "secret-value");

        assert!(parse_workflow_command("normal log line").is_none());
    }
}
