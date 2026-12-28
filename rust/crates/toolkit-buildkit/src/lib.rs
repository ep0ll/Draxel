//! BuildKit LLB & `lumet-rs` integration layer for Draxel's Rust toolkit.

pub mod concurrency;
pub mod infer;
pub mod mounts;

/// Shared persistent BuildKit cache mount path for `@actions/cache`.
pub const DRAXEL_CACHE_DIR: &str = "/.draxel/cache";

/// Shared persistent BuildKit cache mount path for `@actions/tool-cache` (`RUNNER_TOOL_CACHE`).
pub const DRAXEL_TOOL_CACHE_DIR: &str = "/.draxel/tool-cache";

/// Read-only upstream job dependency mount prefix for zero-server `@actions/artifact` access.
pub const DRAXEL_NEEDS_ROOT: &str = "/.draxel/needs";

pub use concurrency::{with_exclusive_lock, with_shared_lock, write_atomic, CacheConcurrencyPolicy};
pub use infer::{infer_toolkit_ops, ToolkitCapabilities};
pub use mounts::{
    cache_id_for_job, default_toolkit_mounts, hex_digest_short, CacheMountSpec, CacheSharing,
    NeedsDepMounts, SecretMountSpec, SshMountSpec,
};

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn infers_capabilities_from_using_and_js_source() {
        let caps = infer_toolkit_ops(
            Some("node20"),
            b"const cache = require('@actions/cache'); const art = require('@actions/artifact');",
        );
        assert!(caps.uses_core);
        assert!(caps.uses_cache);
        assert!(caps.uses_artifact);
        assert!(!caps.uses_tool_cache);
    }

    #[test]
    fn matrix_legs_share_cache_id_and_needs_paths() {
        assert_eq!(cache_id_for_job("build[os=ubuntu]"), cache_id_for_job("build[os=alpine]"));
        assert!(cache_id_for_job("build").starts_with("draxel-toolkit-cache-"));
        assert_eq!(default_toolkit_mounts("build").len(), 2);

        let needs = NeedsDepMounts::from_job_ids(["build", "lint"]);
        assert_eq!(
            needs.artifacts_dir("build").as_deref(),
            Some("/.draxel/needs/build/tmp/draxel_artifacts")
        );
    }

    #[test]
    fn atomic_write_and_flock_work() {
        let dir = std::env::temp_dir().join(format!("toolkit_bk_test_{}", std::process::id()));
        let lock = dir.join(".lock");
        let target = dir.join("data.json");

        with_exclusive_lock(&lock, || write_atomic(&target, br#"{"ok":true}"#)).unwrap();
        let content = with_shared_lock(&lock, || std::fs::read_to_string(&target)).unwrap();
        assert_eq!(content, r#"{"ok":true}"#);

        let _ = std::fs::remove_dir_all(&dir);
    }
}
