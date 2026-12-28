//! Rust port of `@actions/glob`.
//!
//! Provides multi-line pattern globbing (with comments, `!` negation, `**`,
//! and symlink controls) plus deterministic SHA-256 `hash_files`.

use std::fs;
use std::io::{self, Read};
use std::path::{Path, PathBuf};

use globset::{GlobBuilder, GlobMatcher};
use sha2::{Digest, Sha256};
use thiserror::Error;
use walkdir::WalkDir;

/// Errors returned by `toolkit-glob` operations.
#[derive(Debug, Error)]
pub enum GlobError {
    #[error("invalid glob pattern {pattern:?}: {source}")]
    InvalidPattern {
        pattern: String,
        #[source]
        source: globset::Error,
    },

    #[error("i/o error: {0}")]
    Io(#[from] io::Error),
}

pub type Result<T> = std::result::Result<T, GlobError>;

/// Options controlling glob traversal, matching `@actions/glob` defaults.
#[derive(Clone, Copy, Debug)]
pub struct GlobOptions {
    pub follow_symbolic_links: bool,
    pub implicit_descendants: bool,
    pub omit_broken_symbolic_links: bool,
    pub match_directories: bool,
    pub exclude_hidden_files: bool,
}

impl Default for GlobOptions {
    fn default() -> Self {
        Self {
            follow_symbolic_links: true,
            implicit_descendants: true,
            omit_broken_symbolic_links: true,
            match_directories: true,
            exclude_hidden_files: false,
        }
    }
}

/// Options for `hash_files`.
#[derive(Clone, Copy, Debug)]
pub struct HashFilesOptions {
    pub follow_symbolic_links: bool,
}

impl Default for HashFilesOptions {
    fn default() -> Self {
        Self {
            follow_symbolic_links: false,
        }
    }
}

#[derive(Debug)]
struct CompiledPattern {
    negated: bool,
    matcher: GlobMatcher,
}

/// Compiled multi-pattern globber.
#[derive(Debug)]
pub struct Globber {
    base_dir: PathBuf,
    patterns: Vec<CompiledPattern>,
    options: GlobOptions,
}

/// Create a `Globber` from newline-separated patterns relative to the current directory.
pub fn create(patterns: &str, options: GlobOptions) -> Result<Globber> {
    let base_dir = std::env::current_dir()?;
    create_in(patterns, base_dir, options)
}

/// Create a `Globber` anchored at an explicit `base_dir`.
pub fn create_in(
    patterns: &str,
    base_dir: impl Into<PathBuf>,
    options: GlobOptions,
) -> Result<Globber> {
    let base_dir = base_dir.into();
    let mut compiled = Vec::new();

    for raw_line in patterns.lines() {
        let trimmed = raw_line.trim();
        if trimmed.is_empty() || trimmed.starts_with('#') {
            continue;
        }
        let (negated, pat_str) = match trimmed.strip_prefix('!') {
            Some(rest) => (true, rest.trim()),
            None => (false, trimmed),
        };
        if pat_str.is_empty() {
            continue;
        }
        let normalized = pat_str.replace('\\', "/");
        let normalized = normalized.strip_prefix("./").unwrap_or(&normalized);

        let matcher = GlobBuilder::new(normalized)
            .literal_separator(false)
            .build()
            .map_err(|source| GlobError::InvalidPattern {
                pattern: pat_str.to_string(),
                source,
            })?
            .compile_matcher();

        compiled.push(CompiledPattern { negated, matcher });

        if options.implicit_descendants && !negated && !normalized.ends_with("/**") {
            let desc = format!("{}/**", normalized.trim_end_matches('/'));
            if let Ok(desc_glob) = GlobBuilder::new(&desc).literal_separator(false).build() {
                compiled.push(CompiledPattern {
                    negated: false,
                    matcher: desc_glob.compile_matcher(),
                });
            }
        }
    }

    Ok(Globber {
        base_dir,
        patterns: compiled,
        options,
    })
}

impl Globber {
    /// Collect all matching paths in deterministic sorted order.
    pub fn glob(&self) -> Result<Vec<PathBuf>> {
        if self.patterns.is_empty() {
            return Ok(Vec::new());
        }

        let mut matches = Vec::new();
        for entry in WalkDir::new(&self.base_dir).follow_links(self.options.follow_symbolic_links) {
            let entry = match entry {
                Ok(e) => e,
                Err(_) if self.options.omit_broken_symbolic_links => continue,
                Err(e) => {
                    return Err(GlobError::Io(io::Error::new(
                        io::ErrorKind::Other,
                        e.to_string(),
                    )))
                }
            };

            let path = entry.path();
            let rel = match path.strip_prefix(&self.base_dir) {
                Ok(r) if !r.as_os_str().is_empty() => r,
                _ => continue,
            };

            if self.options.exclude_hidden_files && is_hidden(rel) {
                continue;
            }

            if entry.file_type().is_dir() && !self.options.match_directories {
                continue;
            }

            if self.options.omit_broken_symbolic_links
                && entry.path_is_symlink()
                && fs::metadata(path).is_err()
            {
                continue;
            }

            let rel_str = rel.to_string_lossy().replace('\\', "/");
            if self.is_match(&rel_str) {
                matches.push(path.to_path_buf());
            }
        }

        matches.sort();
        matches.dedup();
        Ok(matches)
    }

    fn is_match(&self, rel_path: &str) -> bool {
        let mut matched = false;
        for pat in &self.patterns {
            if pat.matcher.is_match(rel_path) {
                matched = !pat.negated;
            }
        }
        matched
    }
}

fn is_hidden(rel: &Path) -> bool {
    rel.components().any(|c| {
        c.as_os_str()
            .to_str()
            .map(|s| s.starts_with('.') && s != "." && s != "..")
            .unwrap_or(false)
    })
}

/// Compute a deterministic SHA-256 hex digest over all files matching `patterns`
/// (equivalent to GitHub Actions `hashFiles(...)`). Returns an empty string if
/// no files match.
pub fn hash_files(
    patterns: &str,
    current_directory: impl AsRef<Path>,
    options: HashFilesOptions,
) -> Result<String> {
    let globber = create_in(
        patterns,
        current_directory.as_ref(),
        GlobOptions {
            follow_symbolic_links: options.follow_symbolic_links,
            implicit_descendants: false,
            omit_broken_symbolic_links: true,
            match_directories: false,
            exclude_hidden_files: false,
        },
    )?;

    let mut files = globber.glob()?;
    files.sort();
    files.retain(|p| p.is_file());

    if files.is_empty() {
        return Ok(String::new());
    }

    let mut overall = Sha256::new();
    let mut buf = [0u8; 64 * 1024];

    for file_path in files {
        let mut file_hasher = Sha256::new();
        let mut file = fs::File::open(&file_path)?;
        loop {
            let n = file.read(&mut buf)?;
            if n == 0 {
                break;
            }
            file_hasher.update(&buf[..n]);
        }
        overall.update(file_hasher.finalize());
    }

    Ok(hex::encode(overall.finalize()))
}

#[cfg(test)]
mod tests {
    use super::*;

    fn temp_root(name: &str) -> PathBuf {
        let p = std::env::temp_dir().join(format!("toolkit_glob_{name}_{}", std::process::id()));
        let _ = fs::remove_dir_all(&p);
        fs::create_dir_all(&p).unwrap();
        p
    }

    #[test]
    fn matches_include_negation_and_comments() {
        let root = temp_root("negation");
        fs::create_dir_all(root.join("src")).unwrap();
        fs::write(root.join("src/a.rs"), "fn a() {}").unwrap();
        fs::write(root.join("src/b.rs"), "fn b() {}").unwrap();
        fs::write(root.join("src/ignore.txt"), "nope").unwrap();

        let globber = create_in(
            "# match rust files except b\nsrc/**/*.rs\n!src/b.rs",
            &root,
            GlobOptions {
                match_directories: false,
                ..GlobOptions::default()
            },
        )
        .unwrap();

        let matched = globber.glob().unwrap();
        assert_eq!(matched.len(), 1);
        assert!(matched[0].ends_with("src/a.rs"));

        let _ = fs::remove_dir_all(&root);
    }

    #[test]
    fn hashes_files_deterministically_and_returns_empty_on_no_match() {
        let root = temp_root("hash");
        fs::write(root.join("a.lock"), "alpha").unwrap();
        fs::write(root.join("b.lock"), "beta").unwrap();

        let h1 = hash_files("*.lock", &root, HashFilesOptions::default()).unwrap();
        let h2 = hash_files("*.lock", &root, HashFilesOptions::default()).unwrap();
        assert_eq!(h1, h2);
        assert_eq!(h1.len(), 64);

        let empty = hash_files("*.missing", &root, HashFilesOptions::default()).unwrap();
        assert_eq!(empty, "");

        let _ = fs::remove_dir_all(&root);
    }
}
