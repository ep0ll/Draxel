//! BuildKit LLB & `lumet-rs` integration layer for Draxel's Rust toolkit (Phase 3 stub).

/// Shared persistent BuildKit cache mount path for `@actions/cache`.
pub const DRAXEL_CACHE_DIR: &str = "/.draxel/cache";

/// Shared persistent BuildKit cache mount path for `@actions/tool-cache` (`RUNNER_TOOL_CACHE`).
pub const DRAXEL_TOOL_CACHE_DIR: &str = "/.draxel/tool-cache";

/// Read-only upstream job dependency mount prefix for zero-server `@actions/artifact` access.
pub const DRAXEL_NEEDS_ROOT: &str = "/.draxel/needs";
