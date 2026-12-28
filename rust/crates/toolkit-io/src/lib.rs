//! Rust port of `@actions/io`.
//!
//! Provides `mkdir_p`, `rm_rf`, `cp`, `mv` (with cross-device `EXDEV` fallback
//! for BuildKit overlayfs / persistent cache mount boundaries), `which`, and
//! `find_in_path`.

use std::fs;
use std::path::{Path, PathBuf};

use thiserror::Error;
use walkdir::WalkDir;

/// Errors returned by `toolkit-io` operations.
#[derive(Debug, Error)]
pub enum IoError {
    #[error("i/o error at {path}: {source}")]
    Io {
        path: String,
        #[source]
        source: std::io::Error,
    },

    #[error("source does not exist: {0}")]
    NotFound(String),

    #[error("unable to locate executable file: {0}")]
    ExecutableNotFound(String),

    #[error("destination already exists: {0}")]
    AlreadyExists(String),

    #[error("cannot copy or move directory {src} into itself or subdirectory {dest}")]
    SelfNested { src: String, dest: String },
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
    fs::create_dir_all(path).map_err(|e| io_err(path, e))
}

/// Recursively remove a file, symlink, or directory (no error if missing).
pub fn rm_rf(input_path: impl AsRef<Path>) -> Result<()> {
    let path = input_path.as_ref();
    let meta = match fs::symlink_metadata(path) {
        Ok(m) => m,
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => return Ok(()),
        Err(e) => return Err(io_err(path, e)),
    };

    if meta.file_type().is_symlink() || meta.is_file() {
        fs::remove_file(path).map_err(|e| io_err(path, e))?;
    } else if meta.is_dir() {
        fs::remove_dir_all(path).map_err(|e| io_err(path, e))?;
    }
    Ok(())
}

/// Copy a file, symlink, or directory tree from `source` to `dest`.
pub fn cp(source: impl AsRef<Path>, dest: impl AsRef<Path>, options: CopyOptions) -> Result<()> {
    let src = source.as_ref();
    let dst = dest.as_ref();

    let src_meta = fs::symlink_metadata(src).map_err(|e| {
        if e.kind() == std::io::ErrorKind::NotFound {
            IoError::NotFound(src.display().to_string())
        } else {
            io_err(src, e)
        }
    })?;

    if src_meta.is_dir() {
        if !options.recursive {
            return Err(io_err(
                src,
                std::io::Error::new(
                    std::io::ErrorKind::Other,
                    "cannot copy directory without recursive=true",
                ),
            ));
        }

        let target = if options.copy_source_directory && dst.exists() && dst.is_dir() {
            match src.file_name() {
                Some(name) => dst.join(name),
                None => dst.to_path_buf(),
            }
        } else {
            dst.to_path_buf()
        };

        let src_canon = fs::canonicalize(src).ok();
        let target_canon = fs::canonicalize(&target).ok();
        if let (Some(sc), Some(tc)) = (src_canon, target_canon) {
            if tc.starts_with(&sc) && tc != sc {
                return Err(IoError::SelfNested {
                    src: src.display().to_string(),
                    dest: target.display().to_string(),
                });
            }
        }

        mkdir_p(&target)?;
        for entry in WalkDir::new(src).follow_links(false) {
            let entry = entry.map_err(|e| {
                io_err(
                    e.path().unwrap_or(src),
                    std::io::Error::new(std::io::ErrorKind::Other, e.to_string()),
                )
            })?;
            let rel = entry.path().strip_prefix(src).unwrap_or(entry.path());
            if rel.as_os_str().is_empty() {
                continue;
            }
            let out_path = target.join(rel);
            let ft = entry.file_type();
            if ft.is_dir() {
                mkdir_p(&out_path)?;
            } else if ft.is_symlink() {
                copy_symlink(entry.path(), &out_path, options.force)?;
            } else {
                copy_single_file(entry.path(), &out_path, options.force)?;
            }
        }
        return Ok(());
    }

    let final_dst = if dst.exists() && dst.is_dir() {
        match src.file_name() {
            Some(name) => dst.join(name),
            None => dst.to_path_buf(),
        }
    } else {
        dst.to_path_buf()
    };

    if src_meta.file_type().is_symlink() {
        copy_symlink(src, &final_dst, options.force)
    } else {
        copy_single_file(src, &final_dst, options.force)
    }
}

fn copy_single_file(src: &Path, dst: &Path, force: bool) -> Result<()> {
    if dst.exists() {
        if !force {
            return Err(IoError::AlreadyExists(dst.display().to_string()));
        }
        if dst.is_dir() {
            rm_rf(dst)?;
        }
    }
    if let Some(parent) = dst.parent() {
        if !parent.as_os_str().is_empty() {
            mkdir_p(parent)?;
        }
    }
    fs::copy(src, dst).map_err(|e| io_err(dst, e))?;
    if let Ok(meta) = fs::metadata(src) {
        let _ = fs::set_permissions(dst, meta.permissions());
    }
    Ok(())
}

#[cfg(unix)]
fn copy_symlink(src: &Path, dst: &Path, force: bool) -> Result<()> {
    let link_target = fs::read_link(src).map_err(|e| io_err(src, e))?;
    if fs::symlink_metadata(dst).is_ok() {
        if !force {
            return Err(IoError::AlreadyExists(dst.display().to_string()));
        }
        rm_rf(dst)?;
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
    copy_single_file(src, dst, force)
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
    #[cfg(unix)]
    {
        err.raw_os_error() == Some(18) // EXDEV on Linux/macOS
    }
    #[cfg(not(unix))]
    {
        err.raw_os_error() == Some(17) // ERROR_NOT_SAME_DEVICE on Windows
    }
}

/// Returns all paths matching `tool` in `PATH`.
pub fn find_in_path(tool: &str) -> Vec<PathBuf> {
    if tool.is_empty() {
        return Vec::new();
    }
    let path_var = std::env::var_os("PATH").unwrap_or_default();
    let mut results = Vec::new();
    for dir in std::env::split_paths(&path_var) {
        let candidate = dir.join(tool);
        if is_executable(&candidate) {
            results.push(candidate);
        }
    }
    results
}

/// Returns the first path matching `tool` in `PATH` (or as a direct path if it contains a separator).
pub fn which(tool: &str, check: bool) -> Result<Option<PathBuf>> {
    if tool.contains('/') || (cfg!(windows) && tool.contains('\\')) {
        let candidate = PathBuf::from(tool);
        if is_executable(&candidate) {
            return Ok(Some(candidate));
        }
        return if check {
            Err(IoError::ExecutableNotFound(tool.to_string()))
        } else {
            Ok(None)
        };
    }

    if let Some(found) = find_in_path(tool).into_iter().next() {
        return Ok(Some(found));
    }

    if check {
        Err(IoError::ExecutableNotFound(tool.to_string()))
    } else {
        Ok(None)
    }
}

#[cfg(unix)]
fn is_executable(path: &Path) -> bool {
    use std::os::unix::fs::PermissionsExt;
    match fs::metadata(path) {
        Ok(meta) => meta.is_file() && (meta.permissions().mode() & 0o111 != 0),
        Err(_) => false,
    }
}

#[cfg(not(unix))]
fn is_executable(path: &Path) -> bool {
    path.is_file()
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
        let src_dir = root.join("src/nested");
        mkdir_p(&src_dir).unwrap();
        let file = src_dir.join("hello.txt");
        fs::write(&file, "world").unwrap();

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

        let moved = root.join("moved.txt");
        mv(copy_dst.join("nested/hello.txt"), &moved, MoveOptions::default()).unwrap();
        assert_eq!(fs::read_to_string(&moved).unwrap(), "world");
        assert!(!copy_dst.join("nested/hello.txt").exists());

        rm_rf(&root).unwrap();
        assert!(!root.exists());
    }

    #[test]
    fn which_handles_existing_and_missing_tools() {
        let missing = "definitely_nonexistent_tool_xyz_12345";
        assert_eq!(which(missing, false).unwrap(), None);
        assert!(which(missing, true).is_err());
        #[cfg(unix)]
        assert!(which("/bin/sh", true).unwrap().is_some());
    }
}
