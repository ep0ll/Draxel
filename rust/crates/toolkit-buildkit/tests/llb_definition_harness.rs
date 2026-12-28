//! Offline LLB protobuf test harness (Phase 0).
//!
//! Verifies `solver::proto::pb` round-trip encoding, persistent BuildKit cache
//! mount representation (`/.draxel/cache`, `/.draxel/tool-cache`), read-only
//! cross-job dependency mounts (`/.draxel/needs/*`), and `ProgressGroup`
//! metadata without requiring CGo (`libllb_bundle`) or a running BuildKit daemon.

#![cfg(feature = "buildkit-llb")]

use std::collections::HashMap;

use prost::Message;
use sha2::{Digest, Sha256};
use solver::proto::pb::{
    op::Op as OpKind, CacheOpt, CacheSharingOpt, Definition, ExecOp, Meta, Mount, MountType, Op,
    OpMetadata, ProgressGroup,
};
use toolkit_buildkit::{DRAXEL_CACHE_DIR, DRAXEL_NEEDS_ROOT, DRAXEL_TOOL_CACHE_DIR};

fn op_digest(op: &Op) -> String {
    let bytes = op.encode_to_vec();
    let hash = Sha256::digest(&bytes);
    format!("sha256:{}", hex::encode(hash))
}

fn cache_mount(input: i64, dest: &str, id: &str, sharing: CacheSharingOpt) -> Mount {
    Mount {
        input,
        selector: String::new(),
        dest: dest.to_string(),
        output: -1,
        readonly: false,
        mount_type: MountType::Cache as i32,
        tmpfs_opt: None,
        cache_opt: Some(CacheOpt {
            id: id.to_string(),
            sharing: sharing as i32,
        }),
        secret_opt: None,
        ssh_opt: None,
        result_id: String::new(),
        content_cache: 0,
    }
}

fn needs_mount(input: i64, job_id: &str) -> Mount {
    Mount {
        input,
        selector: String::new(),
        dest: format!("{DRAXEL_NEEDS_ROOT}/{job_id}"),
        output: -1,
        readonly: true,
        mount_type: MountType::Bind as i32,
        tmpfs_opt: None,
        cache_opt: None,
        secret_opt: None,
        ssh_opt: None,
        result_id: String::new(),
        content_cache: 0,
    }
}

#[test]
fn definition_roundtrip_with_draxel_cache_and_needs_mounts() {
    let exec_op = Op {
        inputs: vec![],
        platform: None,
        constraints: None,
        op: Some(OpKind::Exec(ExecOp {
            meta: Some(Meta {
                args: vec!["/bin/sh".into(), "-c".into(), "echo ok".into()],
                env: vec![format!("RUNNER_TOOL_CACHE={DRAXEL_TOOL_CACHE_DIR}")],
                cwd: "/workspace".into(),
                user: String::new(),
                proxy_env: None,
                extra_hosts: vec![],
                hostname: String::new(),
                ulimit: vec![],
                cgroup_parent: String::new(),
                remove_mount_stubs_recursive: false,
                valid_exit_codes: vec![0],
            }),
            mounts: vec![
                cache_mount(0, DRAXEL_CACHE_DIR, "draxel-toolkit-cache-test", CacheSharingOpt::Shared),
                cache_mount(0, DRAXEL_TOOL_CACHE_DIR, "draxel-tool-cache", CacheSharingOpt::Shared),
                needs_mount(1, "build"),
            ],
            network: 0,
            security: 0,
            secretenv: vec![],
            cdi_devices: vec![],
        })),
    };

    let digest = op_digest(&exec_op);
    let mut metadata = HashMap::new();
    metadata.insert(
        digest.clone(),
        OpMetadata {
            ignore_cache: false,
            description: HashMap::from([("com.docker.dockerfile.v1.command".into(), "RUN echo ok".into())]),
            export_cache: None,
            caps: HashMap::new(),
            progress_group: Some(ProgressGroup {
                id: "job:test".into(),
                name: "test job".into(),
                weak: false,
            }),
            linux_resources: None,
        },
    );

    let def = Definition {
        def: vec![exec_op.encode_to_vec()],
        metadata,
        source: None,
    };

    let encoded = def.encode_to_vec();
    let decoded = Definition::decode(encoded.as_slice()).expect("decode Definition");
    assert_eq!(decoded.def.len(), 1);

    let decoded_op = Op::decode(decoded.def[0].as_slice()).expect("decode Op");
    let Some(OpKind::Exec(exec)) = decoded_op.op else {
        panic!("expected ExecOp");
    };
    assert_eq!(exec.mounts.len(), 3);
    assert_eq!(exec.mounts[0].dest, DRAXEL_CACHE_DIR);
    assert_eq!(
        exec.mounts[0].cache_opt.as_ref().map(|c| c.sharing),
        Some(CacheSharingOpt::Shared as i32)
    );
    assert_eq!(exec.mounts[1].dest, DRAXEL_TOOL_CACHE_DIR);
    assert_eq!(exec.mounts[2].dest, format!("{DRAXEL_NEEDS_ROOT}/build"));
    assert!(exec.mounts[2].readonly);

    let meta = decoded.metadata.get(&digest).expect("op metadata");
    assert_eq!(
        meta.progress_group.as_ref().map(|pg| pg.id.as_str()),
        Some("job:test")
    );
}
