//! Rust port of `@actions/glob`.
//!
//! Provides multi-line pattern globbing (with comments, `!` negation, `**`,
//! implicit descendants, search paths, and symlink controls) plus deterministic
//! SHA-256 `hash_files` with workspace root checks and `exclude` patterns.

use std::collections::BTreeSet;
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

/// Options for `hash_files`, matching `@actions/glob` `HashFileOptions`.
#[derive(Clone, Debug)]
pub struct HashFilesOptions {
    pub follow_symbolic_links: bool,
    pub allow_files_outside_workspace: bool,
    pub exclude: Vec<String>,
    pub roots: Option<Vec<PathBuf>>,
}

impl Default for HashFilesOptions {
    fn default() -> Self {
        Self {
            follow_symbolic_links: true,
            allow_files_outside_workspace: false,
            exclude: Vec::new(),
            roots: None,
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
    search_paths: Vec<PathBuf>,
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
    let mut raw_search_paths = Vec::new();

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

        if !negated {
            raw_search_paths.push(extract_search_path(&base_dir, normalized));
        }

        let matcher = build_glob(normalized, pat_str)?;
        compiled.push(CompiledPattern { negated, matcher });

        let trailing_sep = normalized.ends_with('/');
        let ends_with_globstar = normalized == "**" || normalized.ends_with("/**");
        if options.implicit_descendants && (trailing_sep || !ends_with_globstar) {
            let desc = format!("{}/**", normalized.trim_end_matches('/'));
            if let Ok(desc_matcher) = build_glob(&desc, &desc) {
                compiled.push(CompiledPattern {
                    negated,
                    matcher: desc_matcher,
                });
            }
        }
    }

    Ok(Globber {
        base_dir,
        patterns: compiled,
        search_paths: dedupe_search_paths(raw_search_paths),
        options,
    })
}

fn build_glob(pattern: &str, display_pattern: &str) -> Result<GlobMatcher> {
    Ok(GlobBuilder::new(pattern)
        .literal_separator(false)
        .case_insensitive(cfg!(windows))
        .build()
        .map_err(|source| GlobError::InvalidPattern {
            pattern: display_pattern.to_string(),
            source,
        })?
        .compile_matcher())
}

fn extract_search_path(base_dir: &Path, normalized_pattern: &str) -> PathBuf {
    let mut prefix = Vec::new();
    for seg in normalized_pattern.split('/') {
        if seg.is_empty() || seg.contains(['*', '?', '[', ']']) {
            break;
        }
        prefix.push(seg);
    }
    let rel = prefix.join("/");
    if rel.is_empty() {
        base_dir.to_path_buf()
    } else if Path::new(normalized_pattern).has_root() {
        PathBuf::from(format!("/{rel}"))
    } else {
        base_dir.join(rel)
    }
}

fn dedupe_search_paths(mut paths: Vec<PathBuf>) -> Vec<PathBuf> {
    paths.sort();
    paths.dedup();
    let mut result: Vec<PathBuf> = Vec::new();
    for path in paths {
        if result.iter().any(|existing| path.starts_with(existing)) {
            continue;
        }
        result.push(path);
    }
    result
}

impl Globber {
    /// Returns the static search path preceding the first glob segment from each
    /// positive pattern, with duplicates and descendants filtered out.
    pub fn get_search_paths(&self) -> Vec<PathBuf> {
        self.search_paths.clone()
    }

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
                Err(e) => return Err(GlobError::Io(io::Error::other(e.to_string()))),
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
            .is_some_and(|s| s.starts_with('.') && s != "." && s != "..")
    })
}

fn is_in_resolved_roots(resolved_file: &Path, resolved_roots: &[PathBuf]) -> bool {
    resolved_roots.iter().any(|root| resolved_file.starts_with(root))
}

fn build_exclude_matchers(patterns: &[String]) -> Result<Vec<(GlobMatcher, GlobMatcher)>> {
    let mut out = Vec::with_capacity(patterns.len());
    for pattern in patterns {
        let normalized = pattern.replace('\\', "/");
        let is_basename = !normalized.contains('/');
        let abs_matcher = build_glob(&normalized, pattern)?;
        let rel_pattern = if is_basename {
            format!("**/{normalized}")
        } else {
            normalized
        };
        let rel_matcher = build_glob(&rel_pattern, pattern)?;
        out.push((abs_matcher, rel_matcher));
    }
    Ok(out)
}

fn is_excluded(
    resolved_file: &Path,
    exclude_matchers: &[(GlobMatcher, GlobMatcher)],
    roots_for_relative_match: &[PathBuf],
) -> bool {
    if exclude_matchers.is_empty() {
        return false;
    }
    let abs_str = resolved_file.to_string_lossy().replace('\\', "/");
    let rel_strs: Vec<String> = roots_for_relative_match
        .iter()
        .filter_map(|root| resolved_file.strip_prefix(root).ok())
        .map(|rel| rel.to_string_lossy().replace('\\', "/"))
        .collect();

    exclude_matchers.iter().any(|(abs_m, rel_m)| {
        abs_m.is_match(&abs_str) || rel_strs.iter().any(|rel| rel_m.is_match(rel))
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
    let workspace = current_directory.as_ref();
    let resolved_workspace = fs::canonicalize(workspace).unwrap_or_else(|_| workspace.to_path_buf());
    let exclude_matchers = build_exclude_matchers(&options.exclude)?;

    let mut resolved_roots_set = BTreeSet::new();
    let candidate_roots = options
        .roots
        .unwrap_or_else(|| vec![resolved_workspace.clone()]);

    for root in candidate_roots {
        let Ok(resolved_root) = fs::canonicalize(&root) else {
            continue;
        };
        if !options.allow_files_outside_workspace
            && !is_in_resolved_roots(&resolved_root, std::slice::from_ref(&resolved_workspace))
        {
            continue;
        }
        resolved_roots_set.insert(resolved_root);
    }

    let resolved_roots: Vec<PathBuf> = resolved_roots_set.into_iter().collect();
    if resolved_roots.is_empty() {
        return Ok(String::new());
    }

    let mut roots_for_rel = vec![resolved_workspace];
    for r in &resolved_roots {
        if !roots_for_rel.contains(r) {
            roots_for_rel.push(r.clone());
        }
    }

    let globber = create_in(
        patterns,
        workspace,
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

    let mut overall = Sha256::new();
    let mut buf = [0u8; 64 * 1024];
    let mut has_match = false;

    for file_path in files {
        let Ok(resolved_file) = fs::canonicalize(&file_path) else {
            continue;
        };
        if is_excluded(&resolved_file, &exclude_matchers, &roots_for_rel) {
            continue;
        }
        if !options.allow_files_outside_workspace
            && !is_in_resolved_roots(&resolved_file, &resolved_roots)
        {
            continue;
        }
        if !resolved_file.is_file() {
            continue;
        }

        let mut file_hasher = Sha256::new();
        let mut file = fs::File::open(&resolved_file)?;
        loop {
            let n = file.read(&mut buf)?;
            if n == 0 {
                break;
            }
            file_hasher.update(&buf[..n]);
        }
        overall.update(file_hasher.finalize());
        has_match = true;
    }

    if has_match {
        Ok(hex::encode(overall.finalize()))
    } else {
        Ok(String::new())
    }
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
    fn matches_include_negation_comments_and_search_paths() {
        let root = temp_root("negation");
        fs::create_dir_all(root.join("src")).unwrap();
        fs::create_dir_all(root.join("node_modules/pkg")).unwrap();
        fs::write(root.join("src/a.rs"), "fn a() {}").unwrap();
        fs::write(root.join("src/b.rs"), "fn b() {}").unwrap();
        fs::write(root.join("node_modules/pkg/x.js"), "ignored").unwrap();

        let globber = create_in(
            "# match rust files except b and node_modules\n**/*.rs\nsrc/*\n!src/b.rs\n!node_modules",
            &root,
            GlobOptions {
                match_directories: false,
                ..GlobOptions::default()
            },
        )
        .unwrap();

        // Deduplicated search paths: root covers root/src.
        assert_eq!(globber.get_search_paths(), vec![root.clone()]);

        let matched = globber.glob().unwrap();
        assert_eq!(matched.len(), 1);
        assert!(matched[0].ends_with("src/a.rs"));

        let _ = fs::remove_dir_all(&root);
    }

    #[test]
    fn hashes_files_deterministically_with_excludes() {
        let root = temp_root("hash");
        fs::write(root.join("a.lock"), "alpha").unwrap();
        fs::write(root.join("b.lock"), "beta").unwrap();
        fs::write(root.join("skip.lock"), "ignored").unwrap();

        let h_all = hash_files("*.lock", &root, HashFilesOptions::default()).unwrap();
        let h_excl = hash_files(
            "*.lock",
            &root,
            HashFilesOptions {
                exclude: vec!["skip.lock".to_string()],
                ..HashFilesOptions::default()
            },
        )
        .unwrap();
        assert_eq!(h_all.len(), 64);
        assert_eq!(h_excl.len(), 64);
        assert_ne!(h_all, h_excl);

        // Removing excluded file produces the same hash as excluding it.
        fs::remove_file(root.join("skip.lock")).unwrap();
        let h_after_rm = hash_files("*.lock", &root, HashFilesOptions::default()).unwrap();
        assert_eq!(h_excl, h_after_rm);

        let empty = hash_files("*.missing", &root, HashFilesOptions::default()).unwrap();
        assert_eq!(empty, "");

        let _ = fs::remove_dir_all(&root);
    }
}
