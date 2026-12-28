use std::fs::{self, OpenOptions};
use std::io::Write;
use std::path::PathBuf;

use crate::error::{CoreError, Result};

/// Environment variable pointing at the job step summary Markdown file.
pub const SUMMARY_ENV_VAR: &str = "GITHUB_STEP_SUMMARY";

/// Documentation URL for job step summaries.
pub const SUMMARY_DOCS_URL: &str =
    "https://docs.github.com/actions/using-workflows/workflow-commands-for-github-actions#adding-a-job-summary";

/// A cell inside a GitHub Actions job summary table.
#[derive(Clone, Debug, PartialEq, Eq)]
pub enum TableCell {
    Text(String),
    Object {
        data: String,
        header: bool,
        colspan: Option<u32>,
        rowspan: Option<u32>,
    },
}

impl From<&str> for TableCell {
    fn from(s: &str) -> Self {
        Self::Text(s.to_string())
    }
}

impl From<String> for TableCell {
    fn from(s: String) -> Self {
        Self::Text(s)
    }
}

/// Options for writing a job summary.
#[derive(Clone, Copy, Debug, Default)]
pub struct SummaryWriteOptions {
    pub overwrite: bool,
}

/// Fluent Markdown builder for `GITHUB_STEP_SUMMARY`.
#[derive(Clone, Debug, Default)]
pub struct Summary {
    buffer: String,
    file_path: Option<PathBuf>,
}

impl Summary {
    pub fn new() -> Self {
        Self::default()
    }

    pub fn with_path(path: impl Into<PathBuf>) -> Self {
        Self {
            buffer: String::new(),
            file_path: Some(path.into()),
        }
    }

    fn resolve_path(&self) -> Result<PathBuf> {
        if let Some(ref p) = self.file_path {
            if !p.exists() {
                return Err(CoreError::MissingFile(p.display().to_string()));
            }
            return Ok(p.clone());
        }
        let env_val = std::env::var(SUMMARY_ENV_VAR)
            .ok()
            .filter(|s| !s.is_empty())
            .ok_or_else(|| CoreError::MissingFileCommandEnv("STEP_SUMMARY".to_string()))?;
        let path = PathBuf::from(env_val);
        if !path.exists() {
            return Err(CoreError::MissingFile(path.display().to_string()));
        }
        Ok(path)
    }

    pub fn add_raw(&mut self, text: &str, add_eol: bool) -> &mut Self {
        self.buffer.push_str(text);
        if add_eol {
            self.add_eol();
        }
        self
    }

    pub fn add_eol(&mut self) -> &mut Self {
        self.buffer.push('\n');
        self
    }

    pub fn add_code_block(&mut self, code: &str, lang: Option<&str>) -> &mut Self {
        let lang_attr = lang
            .filter(|l| !l.is_empty())
            .map(|l| format!(r#" lang="{l}""#))
            .unwrap_or_default();
        self.add_raw(&format!("<pre{lang_attr}><code>{code}</code></pre>"), true)
    }

    pub fn add_list(&mut self, items: &[&str], ordered: bool) -> &mut Self {
        let tag = if ordered { "ol" } else { "ul" };
        let body: String = items.iter().map(|item| format!("<li>{item}</li>")).collect();
        self.add_raw(&format!("<{tag}>{body}</{tag}>"), true)
    }

    pub fn add_table(&mut self, rows: &[Vec<TableCell>]) -> &mut Self {
        let mut html = String::from("<table>");
        for row in rows {
            html.push_str("<tr>");
            for cell in row {
                match cell {
                    TableCell::Text(t) => html.push_str(&format!("<td>{t}</td>")),
                    TableCell::Object {
                        data,
                        header,
                        colspan,
                        rowspan,
                    } => {
                        let tag = if *header { "th" } else { "td" };
                        let mut attrs = String::new();
                        if let Some(cs) = colspan {
                            attrs.push_str(&format!(r#" colspan="{cs}""#));
                        }
                        if let Some(rs) = rowspan {
                            attrs.push_str(&format!(r#" rowspan="{rs}""#));
                        }
                        html.push_str(&format!("<{tag}{attrs}>{data}</{tag}>"));
                    }
                }
            }
            html.push_str("</tr>");
        }
        html.push_str("</table>");
        self.add_raw(&html, true)
    }

    pub fn add_details(&mut self, label: &str, content: &str) -> &mut Self {
        self.add_raw(&format!("<details><summary>{label}</summary>{content}</details>"), true)
    }

    pub fn add_image(
        &mut self,
        src: &str,
        alt: &str,
        width: Option<&str>,
        height: Option<&str>,
    ) -> &mut Self {
        let mut attrs = format!(r#"src="{src}" alt="{alt}""#);
        if let Some(w) = width {
            attrs.push_str(&format!(r#" width="{w}""#));
        }
        if let Some(h) = height {
            attrs.push_str(&format!(r#" height="{h}""#));
        }
        self.add_raw(&format!("<img {attrs}>"), true)
    }

    pub fn add_heading(&mut self, text: &str, level: u8) -> &mut Self {
        let lvl = if (1..=6).contains(&level) { level } else { 1 };
        self.add_raw(&format!("<h{lvl}>{text}</h{lvl}>"), true)
    }

    pub fn add_separator(&mut self) -> &mut Self {
        self.add_raw("<hr>", true)
    }

    pub fn add_break(&mut self) -> &mut Self {
        self.add_raw("<br>", true)
    }

    pub fn add_quote(&mut self, text: &str, cite: Option<&str>) -> &mut Self {
        let cite_attr = cite
            .filter(|c| !c.is_empty())
            .map(|c| format!(r#" cite="{c}""#))
            .unwrap_or_default();
        self.add_raw(&format!("<blockquote{cite_attr}>{text}</blockquote>"), true)
    }

    pub fn add_link(&mut self, text: &str, href: &str) -> &mut Self {
        self.add_raw(&format!(r#"<a href="{href}">{text}</a>"#), true)
    }

    pub fn stringify(&self) -> &str {
        &self.buffer
    }

    pub fn is_empty_buffer(&self) -> bool {
        self.buffer.is_empty()
    }

    pub fn empty_buffer(&mut self) -> &mut Self {
        self.buffer.clear();
        self
    }

    pub fn write(&mut self, options: SummaryWriteOptions) -> Result<()> {
        let path = self.resolve_path()?;
        if options.overwrite {
            fs::write(&path, &self.buffer)?;
        } else {
            let mut file = OpenOptions::new().append(true).open(&path)?;
            file.write_all(self.buffer.as_bytes())?;
        }
        self.empty_buffer();
        Ok(())
    }

    pub fn clear(&mut self) -> Result<()> {
        self.empty_buffer();
        self.write(SummaryWriteOptions { overwrite: true })
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn builds_html_summary_and_writes_file() {
        let dir = std::env::temp_dir().join(format!("toolkit_summary_test_{}", std::process::id()));
        fs::create_dir_all(&dir).unwrap();
        let file = dir.join("summary.md");
        fs::write(&file, "").unwrap();

        let mut s = Summary::with_path(&file);
        s.add_heading("Build Report", 2)
            .add_table(&[vec![
                TableCell::Object {
                    data: "Job".to_string(),
                    header: true,
                    colspan: None,
                    rowspan: None,
                },
                TableCell::from("Status"),
            ]])
            .add_code_block("cargo test", Some("sh"));
        assert!(!s.is_empty_buffer());
        s.write(SummaryWriteOptions::default()).unwrap();
        assert!(s.is_empty_buffer());

        let written = fs::read_to_string(&file).unwrap();
        assert!(written.contains("<h2>Build Report</h2>"));
        assert!(written.contains("<th>Job</th><td>Status</td>"));
        assert!(written.contains(r#"<pre lang="sh"><code>cargo test</code></pre>"#));

        s.clear().unwrap();
        assert_eq!(fs::read_to_string(&file).unwrap(), "");
        let _ = fs::remove_dir_all(&dir);
    }
}
