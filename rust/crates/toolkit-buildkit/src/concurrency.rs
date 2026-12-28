//! Concurrency primitives for shared BuildKit persistent cache mounts.
//!
//! Reuses `fs2` for advisory file locking, `tokio::sync::Semaphore` for
//! bounded concurrency, and atomic temp-file + `rename` writes.

use std::fs::{self, File, OpenOptions};
use std::io::Write;
use std::path::Path;
use std::sync::Arc;
use std::time::{Duration, SystemTime, UNIX_EPOCH};

use fs2::FileExt;
use tokio::sync::{OwnedSemaphorePermit, Semaphore};

/// Policy controlling concurrent access to shared BuildKit cache mounts.
#[derive(Clone, Debug)]
pub struct CacheConcurrencyPolicy {
    semaphore: Arc<Semaphore>,
    pub lock_retries: u32,
    pub retry_backoff: Duration,
}

impl Default for CacheConcurrencyPolicy {
    fn default() -> Self {
        Self::new(8)
    }
}

impl CacheConcurrencyPolicy {
    pub fn new(max_parallel: usize) -> Self {
        Self {
            semaphore: Arc::new(Semaphore::new(max_parallel.max(1))),
            lock_retries: 10,
            retry_backoff: Duration::from_millis(50),
        }
    }

    /// Acquire a bounded concurrency permit for cache I/O.
    pub async fn acquire_permit(&self) -> Result<OwnedSemaphorePermit, tokio::sync::AcquireError> {
        Arc::clone(&self.semaphore).acquire_owned().await
    }
}

/// Run `f` while holding an exclusive advisory lock (`flock`) on `lock_path`.
pub fn with_exclusive_lock<T>(lock_path: &Path, f: impl FnOnce() -> std::io::Result<T>) -> std::io::Result<T> {
    if let Some(parent) = lock_path.parent() {
        if !parent.as_os_str().is_empty() {
            fs::create_dir_all(parent)?;
        }
    }
    let file = OpenOptions::new()
        .create(true)
        .read(true)
        .write(true)
        .truncate(false)
        .open(lock_path)?;
    file.lock_exclusive()?;
    let res = f();
    let _ = FileExt::unlock(&file);
    res
}

/// Run `f` while holding a shared advisory lock (`flock`) on `lock_path`.
pub fn with_shared_lock<T>(lock_path: &Path, f: impl FnOnce() -> std::io::Result<T>) -> std::io::Result<T> {
    if let Some(parent) = lock_path.parent() {
        if !parent.as_os_str().is_empty() {
            fs::create_dir_all(parent)?;
        }
    }
    let file = OpenOptions::new()
        .create(true)
        .read(true)
        .write(true)
        .truncate(false)
        .open(lock_path)?;
    file.lock_shared()?;
    let res = f();
    let _ = FileExt::unlock(&file);
    res
}

/// Atomically write `bytes` to `target` via a sibling temp file + `rename`.
pub fn write_atomic(target: &Path, bytes: &[u8]) -> std::io::Result<()> {
    let parent = target.parent().filter(|p| !p.as_os_str().is_empty()).unwrap_or_else(|| Path::new("."));
    fs::create_dir_all(parent)?;
    let nanos = SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .map(|d| d.as_nanos())
        .unwrap_or(0);
    let tmp_name = format!(
        ".{}.tmp.{}.{nanos}",
        target.file_name().and_then(|n| n.to_str()).unwrap_or("file"),
        std::process::id()
    );
    let tmp_path = parent.join(tmp_name);
    {
        let mut f = File::create(&tmp_path)?;
        f.write_all(bytes)?;
        f.sync_all()?;
    }
    fs::rename(&tmp_path, target)
}
