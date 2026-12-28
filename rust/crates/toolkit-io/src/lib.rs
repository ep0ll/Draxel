//! Rust port of `@actions/io`.
//!
//! Provides 1:1 parity with `@actions/io` (`mkdir_p`, `rm_rf`, `cp`, `mv`,
//! `which`, `find_in_path`) plus a cross-device `EXDEV` fallback in `mv` for
//! BuildKit overlayfs and persistent cache mount boundaries.

use std::fs;
use std::path::{Path, PathBuf};
use std::thread;
use std::time::Duration;

use thiserror::Error;

const MAX_COPY_DEPTH: usize = 255;

/// Errors returned by `toolkit-io` operations.
#[derive(Debug, Error)]
pub enum IoError {
    #[error("i/o error at {path}: {source}")]
    Io {
        path: String,
        #[source]
        source: std::io::Error,
    },

    #[error("a path argument must be provided")]
    EmptyPath,

    #[error("parameter 'tool' is required")]
    EmptyTool,

    #[error("no such file or directory: {0}")]
    NotFound(String),

    #[error("unable to locate executable file: {0}")]
    ExecutableNotFound(String),

    #[error("destination already exists: {0}")]
    AlreadyExists(String),

    #[error("'{dest}' and '{src}' are the same file")]
    SameFile { src: String, dest: String },

    #[error("cannot copy or move directory {src} into itself or subdirectory {dest}")]
    SelfNested { src: String, dest: String },

    #[error("file path must not contain `*`, `\"`, `<`, `>` or `|` on Windows")]
    InvalidWindowsPath(String),
}

pub type Result<T> = std::result::Result<T, IoError>;

fn io_err(path: &Path, source: std::io::Error) -> IoError {
    IoError::Io {
        path: path.display().to_string(),
        source,
    }
}

/// Options for `cp`.
#[derive(Clone, Copy, Debug)]
pub struct CopyOptions {
    pub recursive: bool,
    pub force: bool,
    pub copy_source_directory: bool,
}

impl Default for CopyOptions {
    fn default() -> Self {
        Self {
            recursive: false,
            force: true,
            copy_source_directory: true,
        }
    }
}

/// Options for `mv`.
#[derive(Clone, Copy, Debug)]
pub struct MoveOptions {
    pub force: bool,
}

impl Default for MoveOptions {
    fn default() -> Self {
        Self { force: true }
    }
}

/// Create a directory and any missing parent directories.
pub fn mkdir_p(fs_path: impl AsRef<Path>) -> Result<()> {
    let path = fs_path.as_ref();
    if path.as_os_str().is_empty() {
        return Err(IoError::EmptyPath);
    }
    fs::create_dir_all(path).map_err(|e| io_err(path, e))
}

/// Recursively remove a file, symlink, or directory (no error if missing).
/// Retries up to 3 times with a 300ms delay, matching `@actions/io`.
pub fn rm_rf(input_path: impl AsRef<Path>) -> Result<()> {
    let path = input_path.as_ref();
    if cfg!(windows) {
        let s = path.to_string_lossy();
        if s.chars().any(|c| matches!(c, '*' | '"' | '<' | '>' | '|')) {
            return Err(IoError::InvalidWindowsPath(s.into_owned()));
        }
    }

    let mut last_err = None;
    for attempt in 0..=3 {
        let meta = match fs::symlink_metadata(path) {
            Ok(m) => m,
            Err(e) if e.kind() == std::io::ErrorKind::NotFound => return Ok(()),
            Err(e) => return Err(io_err(path, e)),
        };

        let res = if meta.file_type().is_symlink() || meta.is_file() {
            fs::remove_file(path)
        } else if meta.is_dir() {
            fs::remove_dir_all(path)
        } else {
            return Ok(());
        };

        match res {
            Ok(()) => return Ok(()),
            Err(e) if e.kind() == std::io::ErrorKind::NotFound => return Ok(()),
            Err(e) => {
                last_err = Some(e);
                if attempt < 3 {
                    thread::sleep(Duration::from_millis(300));
                }
            }
        }
    }

    Err(io_err(path, last_err.unwrap()))
}

/// Copy a file, symlink, or directory tree from `source` to `dest`.
pub fn cp(source: impl AsRef<Path>, dest: impl AsRef<Path>, options: CopyOptions) -> Result<()> {
    let src = source.as_ref();
    let dst = dest.as_ref();

    let dest_meta = fs::metadata(dst).ok();
    if let Some(ref dm) = dest_meta {
        if dm.is_file() && !options.force {
            return Ok(());
        }
    }

    let target = if dest_meta.as_ref().is_some_and(|m| m.is_dir()) && options.copy_source_directory
    {
        match src.file_name() {
            Some(name) => dst.join(name),
            None => dst.to_path_buf(),
        }
    } else {
        dst.to_path_buf()
    };

    let src_lmeta = fs::symlink_metadata(src).map_err(|e| {
        if e.kind() == std::io::ErrorKind::NotFound {
            IoError::NotFound(src.display().to_string())
        } else {
            io_err(src, e)
        }
    })?;

    if src_lmeta.is_dir() {
        if !options.recursive {
            return Err(io_err(
                src,
                std::io::Error::other(format!(
                    "Failed to copy. {} is a directory, but tried to copy without recursive flag.",
                    src.display()
                )),
            ));
        }

        if let (Ok(sc), Ok(tc)) = (fs::canonicalize(src), fs::canonicalize(&target)) {
            if tc.starts_with(&sc) && tc != sc {
                return Err(IoError::SelfNested {
                    src: src.display().to_string(),
                    dest: target.display().to_string(),
                });
            }
        }

        cp_dir_recursive(src, &target, 0, options.force)
    } else {
        if is_same_file(src, &target) {
            return Err(IoError::SameFile {
                src: src.display().to_string(),
                dest: target.display().to_string(),
            });
        }
        copy_file(src, &target, options.force)
    }
}

fn is_same_file(src: &Path, dst: &Path) -> bool {
    if src == dst {
        return true;
    }
    if let (Ok(sc), Ok(dc)) = (fs::canonicalize(src), fs::canonicalize(dst)) {
        return sc == dc;
    }
    false
}

fn cp_dir_recursive(src_dir: &Path, dst_dir: &Path, depth: usize, force: bool) -> Result<()> {
    if depth >= MAX_COPY_DEPTH {
        return Ok(());
    }
    mkdir_p(dst_dir)?;

    let entries = fs::read_dir(src_dir).map_err(|e| io_err(src_dir, e))?;
    for entry in entries {
        let entry = entry.map_err(|e| io_err(src_dir, e))?;
        let name = entry.file_name();
        let src_file = src_dir.join(&name);
        let dst_file = dst_dir.join(&name);
        let src_lmeta = fs::symlink_metadata(&src_file).map_err(|e| io_err(&src_file, e))?;

        if src_lmeta.is_dir() {
            cp_dir_recursive(&src_file, &dst_file, depth + 1, force)?;
        } else {
            copy_file(&src_file, &dst_file, force)?;
        }
    }

    if let Ok(meta) = fs::metadata(src_dir) {
        let _ = fs::set_permissions(dst_dir, meta.permissions());
    }
    Ok(())
}

fn copy_file(src: &Path, dst: &Path, force: bool) -> Result<()> {
    let lmeta = fs::symlink_metadata(src).map_err(|e| io_err(src, e))?;
    if lmeta.file_type().is_symlink() {
        return copy_symlink(src, dst, force);
    }

    if !dst.exists() || force {
        if let Some(parent) = dst.parent() {
            if !parent.as_os_str().is_empty() {
                mkdir_p(parent)?;
            }
        }
        fs::copy(src, dst).map_err(|e| io_err(dst, e))?;
        if let Ok(meta) = fs::metadata(src) {
            let _ = fs::set_permissions(dst, meta.permissions());
        }
    }
    Ok(())
}

#[cfg(unix)]
fn copy_symlink(src: &Path, dst: &Path, _force: bool) -> Result<()> {
    let link_target = fs::read_link(src).map_err(|e| io_err(src, e))?;
    if fs::symlink_metadata(dst).is_ok() {
        let _ = fs::remove_file(dst);
    }
    if let Some(parent) = dst.parent() {
        if !parent.as_os_str().is_empty() {
            mkdir_p(parent)?;
        }
    }
    std::os::unix::fs::symlink(link_target, dst).map_err(|e| io_err(dst, e))
}

#[cfg(not(unix))]
fn copy_symlink(src: &Path, dst: &Path, force: bool) -> Result<()> {
    if let Some(parent) = dst.parent() {
        if !parent.as_os_str().is_empty() {
            mkdir_p(parent)?;
        }
    }
    if !dst.exists() || force {
        fs::copy(src, dst).map_err(|e| io_err(dst, e))?;
    }
    Ok(())
}

/// Move a file or directory from `source` to `dest`.
///
/// Falls back to recursive copy + remove when `rename` fails across devices
/// (common with BuildKit persistent cache mounts and overlayfs).
pub fn mv(source: impl AsRef<Path>, dest: impl AsRef<Path>, options: MoveOptions) -> Result<()> {
    let src = source.as_ref();
    let dst = dest.as_ref();

    if fs::symlink_metadata(src).is_err() {
        return Err(IoError::NotFound(src.display().to_string()));
    }

    let final_dst = if dst.exists() && dst.is_dir() && src.file_name().is_some() {
        dst.join(src.file_name().unwrap())
    } else {
        dst.to_path_buf()
    };

    if fs::symlink_metadata(&final_dst).is_ok() {
        if !options.force {
            return Err(IoError::AlreadyExists(final_dst.display().to_string()));
        }
        rm_rf(&final_dst)?;
    }

    if let Some(parent) = final_dst.parent() {
        if !parent.as_os_str().is_empty() {
            mkdir_p(parent)?;
        }
    }

    match fs::rename(src, &final_dst) {
        Ok(()) => Ok(()),
        Err(e) if is_cross_device(&e) => {
            cp(
                src,
                &final_dst,
                CopyOptions {
                    recursive: true,
                    force: options.force,
                    copy_source_directory: false,
                },
            )?;
            rm_rf(src)
        }
        Err(e) => Err(io_err(&final_dst, e)),
    }
}

fn is_cross_device(err: &std::io::Error) -> bool {
    err.kind() == std::io::ErrorKind::CrossesDevices
}

/// True if `p` is rooted (leading `/` on Unix; drive letter or leading `\` on Windows).
pub fn is_rooted(p: &str) -> Result<bool> {
    if p.is_empty() {
        return Err(IoError::EmptyPath);
    }
    if cfg!(windows) {
        let normalized = p.replace('/', "\\");
        let bytes = normalized.as_bytes();
        let has_drive = bytes.len() >= 2 && bytes[0].is_ascii_alphabetic() && bytes[1] == b':';
        Ok(normalized.starts_with('\\') || has_drive)
    } else {
        Ok(Path::new(p).has_root())
    }
}

/// Returns all occurrences of `tool` on `PATH` (or `[tool]` if rooted and executable).
/// Relative paths containing a path separator return an empty list, matching `@actions/io`.
pub fn find_in_path(tool: &str) -> Result<Vec<PathBuf>> {
    if tool.is_empty() {
        return Err(IoError::EmptyTool);
    }

    let extensions = windows_path_extensions();

    if is_rooted(tool)? {
        let candidate = PathBuf::from(tool);
        return Ok(try_get_executable_path(&candidate, &extensions)
            .into_iter()
            .collect());
    }

    if tool.contains(std::path::MAIN_SEPARATOR) {
        return Ok(Vec::new());
    }

    let path_var = std::env::var_os("PATH").unwrap_or_default();
    let mut matches = Vec::new();
    for dir in std::env::split_paths(&path_var) {
        if dir.as_os_str().is_empty() {
            continue;
        }
        let candidate = dir.join(tool);
        if let Some(found) = try_get_executable_path(&candidate, &extensions) {
            matches.push(found);
        }
    }
    Ok(matches)
}

/// Returns the first path matching `tool` on `PATH` (or as a rooted path).
/// When `check` is `true`, returns `IoError::ExecutableNotFound` if missing.
pub fn which(tool: &str, check: bool) -> Result<Option<PathBuf>> {
    if tool.is_empty() {
        return Err(IoError::EmptyTool);
    }

    if let Some(found) = find_in_path(tool)?.into_iter().next() {
        return Ok(Some(found));
    }

    if check {
        Err(IoError::ExecutableNotFound(tool.to_string()))
    } else {
        Ok(None)
    }
}

fn windows_path_extensions() -> Vec<String> {
    if !cfg!(windows) {
        return Vec::new();
    }
    std::env::var("PATHEXT")
        .unwrap_or_default()
        .split(';')
        .filter(|s| !s.is_empty())
        .map(str::to_string)
        .collect()
}

fn try_get_executable_path(file_path: &Path, extensions: &[String]) -> Option<PathBuf> {
    if is_executable(file_path, extensions) {
        return Some(file_path.to_path_buf());
    }
    for ext in extensions {
        let mut s = file_path.as_os_str().to_os_string();
        s.push(ext);
        let candidate = PathBuf::from(s);
        if is_executable(&candidate, extensions) {
            return Some(candidate);
        }
    }
    None
}

#[cfg(unix)]
fn is_executable(path: &Path, _extensions: &[String]) -> bool {
    use std::os::unix::fs::PermissionsExt;
    match fs::metadata(path) {
        Ok(meta) => meta.is_file() && (meta.permissions().mode() & 0o111 != 0),
        Err(_) => false,
    }
}

#[cfg(not(unix))]
fn is_executable(path: &Path, extensions: &[String]) -> bool {
    if !path.is_file() {
        return false;
    }
    let ext = path
        .extension()
        .and_then(|e| e.to_str())
        .map(|e| format!(".{}", e.to_uppercase()))
        .unwrap_or_default();
    extensions.iter().any(|valid| valid.to_uppercase() == ext)
}

#[cfg(test)]
mod tests {
    use super::*;

    fn temp_root(name: &str) -> PathBuf {
        let p = std::env::temp_dir().join(format!("toolkit_io_{name}_{}", std::process::id()));
        let _ = fs::remove_dir_all(&p);
        fs::create_dir_all(&p).unwrap();
        p
    }

    #[test]
    fn mkdir_cp_mv_rm_roundtrip() {
        let root = temp_root("roundtrip");
        assert!(mkdir_p("").is_err());

        let src_dir = root.join("src/nested");
        mkdir_p(&src_dir).unwrap();
        let file = src_dir.join("hello.txt");
        fs::write(&file, "world").unwrap();

        // Copying a file to itself errors.
        assert!(matches!(
            cp(&file, &file, CopyOptions::default()),
            Err(IoError::SameFile { .. })
        ));

        // Copying directory without recursive=true errors.
        assert!(cp(root.join("src"), root.join("bad"), CopyOptions::default()).is_err());

        let copy_dst = root.join("copy");
        cp(
            root.join("src"),
            &copy_dst,
            CopyOptions {
                recursive: true,
                force: true,
                copy_source_directory: false,
            },
        )
        .unwrap();
        assert_eq!(
            fs::read_to_string(copy_dst.join("nested/hello.txt")).unwrap(),
            "world"
        );

        // force=false on existing file leaves it intact without error.
        let other = root.join("other.txt");
        fs::write(&other, "new").unwrap();
        let target_file = copy_dst.join("nested/hello.txt");
        cp(
            &other,
            &target_file,
            CopyOptions {
                force: false,
                ..CopyOptions::default()
            },
        )
        .unwrap();
        assert_eq!(fs::read_to_string(&target_file).unwrap(), "world");

        let moved = root.join("moved.txt");
        mv(&target_file, &moved, MoveOptions::default()).unwrap();
        assert_eq!(fs::read_to_string(&moved).unwrap(), "world");
        assert!(!target_file.exists());

        rm_rf(&root).unwrap();
        assert!(!root.exists());
    }

    #[test]
    fn which_and_find_in_path_match_actions_io() {
        assert!(matches!(which("", false), Err(IoError::EmptyTool)));
        assert!(matches!(find_in_path(""), Err(IoError::EmptyTool)));

        let missing = "definitely_nonexistent_tool_xyz_12345";
        assert_eq!(which(missing, false).unwrap(), None);
        assert!(matches!(which(missing, true), Err(IoError::ExecutableNotFound(_))));

        // Relative path with separator returns empty list.
        assert!(find_in_path("relative/bin/sh").unwrap().is_empty());

        #[cfg(unix)]
        {
            assert!(is_rooted("/bin/sh").unwrap());
            assert!(!is_rooted("bin/sh").unwrap());
            assert!(which("/bin/sh", true).unwrap().is_some());
        }
    }
}
