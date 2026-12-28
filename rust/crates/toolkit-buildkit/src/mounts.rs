//! BuildKit cache, secret, SSH, and read-only `needs` dependency mount specs.

use std::collections::BTreeMap;

use serde::{Deserialize, Serialize};
use sha2::{Digest, Sha256};

use crate::{DRAXEL_CACHE_DIR, DRAXEL_NEEDS_ROOT, DRAXEL_TOOL_CACHE_DIR};

/// BuildKit persistent cache sharing mode.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
pub enum CacheSharing {
    #[default]
    Shared,
    Private,
    Locked,
}

/// Specification for a BuildKit persistent cache mount.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
pub struct CacheMountSpec {
    pub id: String,
    pub target: String,
    pub sharing: CacheSharing,
    pub source_path: Option<String>,
}

impl CacheMountSpec {
    pub fn shared(id: impl Into<String>, target: impl Into<String>) -> Self {
        Self {
            id: id.into(),
            target: target.into(),
            sharing: CacheSharing::Shared,
            source_path: None,
        }
    }
}

/// Specification for a BuildKit secret mount.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
pub struct SecretMountSpec {
    pub secret_id: String,
    pub target: Option<String>,
    pub env_name: Option<String>,
    pub optional: bool,
}

/// Specification for a BuildKit SSH agent socket mount.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
pub struct SshMountSpec {
    pub id: String,
    pub target: Option<String>,
    pub optional: bool,
}

/// Compute the deterministic 12-hex-char SHA-256 suffix matching `hexDigestShort`
/// in `Draxel/transpiler/toolkit.go`.
pub fn hex_digest_short(input: &str) -> String {
    let sum = Sha256::digest(input.as_bytes());
    hex::encode(&sum[..6])
}

/// Compute the shared BuildKit cache ID for a job (`draxel-toolkit-cache-<sha256_12>`).
/// Strips matrix suffixes (`job[os=linux]` -> `job`) so matrix legs share the cache.
pub fn cache_id_for_job(job_id: &str) -> String {
    let base_job = job_id.split('[').next().unwrap_or(job_id);
    format!(
        "draxel-toolkit-cache-{}",
        hex_digest_short(&format!("cache:{base_job}"))
    )
}

/// Return the default persistent toolkit cache mounts (`/.draxel/cache` and `/.draxel/tool-cache`).
pub fn default_toolkit_mounts(job_id: &str) -> Vec<CacheMountSpec> {
    vec![
        CacheMountSpec::shared(cache_id_for_job(job_id), DRAXEL_CACHE_DIR),
        CacheMountSpec::shared("draxel-tool-cache", DRAXEL_TOOL_CACHE_DIR),
    ]
}

/// Read-only mount mapping for upstream job outputs at `/.draxel/needs/<job_id>/`.
#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct NeedsDepMounts {
    pub mounts: BTreeMap<String, String>,
}

impl NeedsDepMounts {
    pub fn from_job_ids<'a>(job_ids: impl IntoIterator<Item = &'a str>) -> Self {
        let mut mounts = BTreeMap::new();
        for id in job_ids {
            mounts.insert(id.to_string(), format!("{DRAXEL_NEEDS_ROOT}/{id}"));
        }
        Self { mounts }
    }

    pub fn artifacts_dir(&self, job_id: &str) -> Option<String> {
        self.mounts
            .get(job_id)
            .map(|root| format!("{root}/tmp/draxel_artifacts"))
    }
}
