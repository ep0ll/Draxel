//! Ports `InferToolkitOps` from `Draxel/transpiler/toolkit.go`.

use serde::{Deserialize, Serialize};

/// GitHub Actions Toolkit capabilities inferred from an action's metadata and JS bytes.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct ToolkitCapabilities {
    pub uses_core: bool,
    pub uses_cache: bool,
    pub uses_artifact: bool,
    pub uses_tool_cache: bool,
}

/// Inspect an action's `runs.using` value and optional JS entrypoint bytes to
/// infer which `@actions/toolkit` operations it performs.
pub fn infer_toolkit_ops(using: Option<&str>, script_data: &[u8]) -> ToolkitCapabilities {
    let mut caps = ToolkitCapabilities::default();
    if let Some(u) = using {
        let lower = u.to_ascii_lowercase();
        if lower.starts_with("node") {
            caps.uses_core = true;
        }
    }
    if script_data.is_empty() {
        return caps;
    }

    let src = String::from_utf8_lossy(script_data);
    if src.contains("@actions/core")
        || src.contains("GITHUB_STATE")
        || src.contains("GITHUB_OUTPUT")
        || src.contains("GITHUB_STEP_SUMMARY")
    {
        caps.uses_core = true;
    }
    if src.contains("@actions/cache")
        || src.contains("ACTIONS_CACHE_URL")
        || src.contains("_apis/artifactcache")
        || src.contains("cacheTwirpClient")
    {
        caps.uses_cache = true;
    }
    if src.contains("@actions/artifact")
        || src.contains("DefaultArtifactClient")
        || src.contains("artifact-twirp-client")
        || src.contains("ACTIONS_RESULTS_URL")
    {
        caps.uses_artifact = true;
    }
    if src.contains("@actions/tool-cache") || src.contains("RUNNER_TOOL_CACHE") {
        caps.uses_tool_cache = true;
    }
    caps
}
