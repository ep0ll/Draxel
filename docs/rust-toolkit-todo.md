# Draxel Rust Toolkit Port — Detailed Todo List

Tracks implementation of the architecture described in [`docs/rust-toolkit-plan.md`](rust-toolkit-plan.md).

## Phase 0 — Workspace & Toolchain Setup
- [x] Decide workspace location (`Draxel/rust/` vs. sibling `actions-toolkit-rs` repo) and initialize Cargo workspace with `resolver = "2"`. (`Draxel/rust/`)
- [x] Pin shared workspace dependencies (`tokio`, `serde`, `serde_json`, `sha2`, `hex`, `thiserror`, `tracing`, `semver`, `globset`, `reqwest`, `fs2`, `tar`, `flate2`, `zip`).
- [x] Wire path dependencies to `lumet-rs` crates (`llb`, `solver`, `apicaps`, `sourcepolicy`, `sourceresolver`, `imagemetaresolver`, `gateway-client`, `gateway-container`).
- [x] Confirm `lumet-rs` `scripts/build-cabi.sh` builds unified `target/cabi/libllb_bundle.{dylib,so}` on macOS and Linux. (`libllb_bundle.dylib` 19M + `libllb_bundle.h` built on macOS arm64; `make test-lumet` passes after restoring committed `lumet-rs/sys/`.)
- [x] Define Cargo feature flags: `lumet-cabi`, `buildkit-llb`, `v8-runtime`, `attest-sigstore`. (`v8-runtime` / `attest-sigstore` documented for Phases 5–6.)
- [x] Add `Makefile` targets and `.cargo/config.toml` / docs for `LUMET_CABI_DIR` and `DYLD_LIBRARY_PATH` / `LD_LIBRARY_PATH`.
- [x] Create test harness: offline LLB protobuf assertions (`crates/toolkit-buildkit/tests/llb_definition_harness.rs`) + optional Lima BuildKit smoke test target (`make smoke-lima`).

## Phase 1 — Core Primitives (`toolkit-core`, `toolkit-io`, `toolkit-glob`)
### `toolkit-core` (`@actions/core`)
- [x] Input helpers: `get_input`, `get_multiline_input`, `get_boolean_input` with `INPUT_*` normalization and `required` validation.
- [x] File commands: `set_output`, `export_variable`, `add_path`, `save_state`, `get_state`.
- [x] Full GitHub Actions `KEY=VALUE` and `KEY<<DELIMITER ... DELIMITER` heredoc parser and writer (parity with `Draxel/transpiler/toolkit.go` and `toolkit/packages/core/src/file-command.ts`).
- [x] Legacy stdout workflow command parser (`::cmd::` and `##[cmd]`): `set-output`, `save-state`, `set-env`, `add-path`, `add-mask`, `error`, `warning`, `notice`, `debug`, `group`, `endgroup`.
- [x] `summary` builder (`GITHUB_STEP_SUMMARY`): Markdown headings, tables, code blocks, lists, quotes, `write`, `clear`, `stringify`.
- [x] Secret masking registry (`add_mask` + log redaction), `set_failed`, `is_debug`, `platform` metadata (`os`, `arch`, `version`), path helpers (`to_posix_path`, `to_win32_path`).
- [x] OIDC `get_id_token` client using `ACTIONS_ID_TOKEN_REQUEST_URL` / `ACTIONS_ID_TOKEN_REQUEST_TOKEN` (behind optional `oidc` feature).
- [x] Unit tests covering inputs, booleans, multiline, heredocs, stdout commands, summary, path utils, OIDC URL building, and secret masking.

### `toolkit-io` (`@actions/io`)
- [x] Implement `mkdir_p`, `rm_rf`, `cp` (recursive, symlink preservation, `copy_source_directory`, `force`).
- [x] Implement `mv` with `EXDEV` cross-device fallback (copy + unlink) for BuildKit overlay/cache mount boundaries.
- [x] Implement `which` (with `check` error mode) and `find_in_path`.

### `toolkit-glob` (`@actions/glob`)
- [x] Implement pattern parser: multi-line patterns, comments, `!` negation, `**` matching, `follow_symbolic_links`, `implicit_descendants`, `omit_broken_symbolic_links`, `match_directories`.
- [x] Implement `glob()` deterministic sorted traversal.
- [x] Implement deterministic SHA-256 `hash_files`.

## Phase 2 — Networking, GitHub Context & Execution (`toolkit-http-client`, `toolkit-github`, `toolkit-exec`)
### `toolkit-http-client` (`@actions/http-client`)
- [x] Implement async client on `reqwest` (`get`, `post`, `put`, `patch`, `del`, `head`, `get_json`, `post_json`, `put_json`, `patch_json`).
- [x] Add retry/exponential backoff, redirect handling (with HTTPS→HTTP downgrade guard), timeout config, and proxy env support (`HTTP_PROXY`, `HTTPS_PROXY`, `NO_PROXY`).
- [x] Implement credential handlers: `BearerCredentialHandler`, `BasicCredentialHandler`, `PersonalAccessTokenCredentialHandler`.

### `toolkit-github` (`@actions/github`)
- [x] Hydrate `Context` from `GITHUB_*` env vars and `GITHUB_EVENT_PATH` JSON (`repo`, `issue`, `payload`, `event_name`, `sha`, `ref`, `workflow`, `action`, `actor`, `job`, `run_number`, `run_id`, `api_url`, `server_url`, `graphql_url`).
- [x] Implement lightweight REST/GraphQL client wrapper (`get_octokit` equivalent) built on `toolkit-http-client`.

### `toolkit-exec` (`@actions/exec`)
- [x] Implement `ExecOptions` & `ExecListeners` (`stdout`, `stderr`, `stdline`, `errline`, `debug`), `cwd`, `env`, `ignore_return_code`, `silent`, `fail_on_std_err`, `input`.
- [x] Implement `ToolRunner` using `tokio::process::Command` and `get_exec_output`.
- [x] Implement `arg_string_to_array` quoting/escaping parity.
- [ ] Run Phase 2 test suite (`cargo test -p toolkit-glob -p toolkit-http-client -p toolkit-exec -p toolkit-github --all-targets`) and port additional Jest edge-case fixtures if needed.

## Phase 3 — BuildKit LLB Integration Layer (`toolkit-buildkit`)
- [ ] Build `StepExecBuilder` wrapping `lumet-rs` `llb::State::run` (`args`, env precedence, `working-directory`, `shell`, `valid_exit_codes`, `readonly_root_fs`, `tmpfs`, `ulimit`, `proxy_env`, `progress_group`, `with_custom_name`).
- [x] Build `CacheMountSpec` (`CacheSharing::{Shared, Private, Locked}`, `source_path`, `cache_id_for_job`, `default_toolkit_mounts`). (`lumet-cabi` `llb::add_mount` wiring pending.)
- [x] Build `SecretMountSpec` (`secret_id`, `target`, `env_name`, `optional`) and `SshMountSpec` (`id`, `target`, `optional`).
- [x] Build `NeedsDepMounts` exposing upstream job outputs read-only at `/.draxel/needs/<job_id>/` (zero `llb::Merge` conflicts across mixed base images).
- [x] Port `InferToolkitOps` from `Draxel/transpiler/toolkit.go` to detect `@actions/core`, `@actions/cache`, `@actions/artifact`, and `@actions/tool-cache` from `runs.using` + JS bytes.
- [ ] Build `GatewayProbe` mirroring `Draxel/frontend/toolkit_gateway.go` via `lumet-rs` `gateway-client` (`Container::{start, release}`, `ContainerProcess::wait`, `read_file`, `read_dir`, `stat_file`).
- [x] Implement `CacheConcurrencyPolicy`: atomic file writes (`write_atomic`), advisory file locking (`fs2` `flock`), bounded `tokio::sync::Semaphore` limits, and retry/backoff config.
- [ ] Add unit tests verifying deterministic `Definition` protobuf output and parallel branch independence. (`infer`, `mounts`, and `concurrency` unit tests added.)

## Phase 4 — BuildKit-Native Cache, Tool-Cache & Artifacts (`toolkit-cache`, `toolkit-tool-cache`, `toolkit-artifact`)
### `toolkit-cache` (`@actions/cache`)
- [ ] Define `CacheProvider` trait (`save_cache`, `restore_cache`, `is_feature_available`).
- [ ] Implement `BuildKitCacheProvider` targeting `/.draxel/cache` (`draxel-toolkit-cache-<sha256_12>`).
- [ ] Implement SHA-256 16-hex key directories, `manifest.json`, atomic `.index.json` updates under `flock`, exact-match lookup, and newest-prefix `restore_keys` fallback.
- [ ] Preserve symlinks, permissions, and missing-path tolerance.
- [ ] Port error types (`ValidationError`, `ReserveCacheError`, `CacheWriteDeniedError`, `CacheReadDeniedError`, `FinalizeCacheError`).
- [ ] Add optional cache-size / LRU pruning for local persistent mounts.
- [ ] Write concurrency stress tests simulating parallel matrix legs saving/restoring overlapping keys.

### `toolkit-tool-cache` (`@actions/tool-cache`)
- [ ] Implement `download_tool` using `toolkit-http-client` + exponential backoff `retry_helper`.
- [ ] Implement archive extractors (`extract_tar`, `extract_zip`, `extract_xar`, `extract_7z`).
- [ ] Implement `cache_dir`, `cache_file`, `find`, `find_all_versions` under `RUNNER_TOOL_CACHE` (`/.draxel/tool-cache`) with `semver` resolution.
- [ ] Add per-entry lockfiles so parallel matrix jobs downloading the same `(tool, version, arch)` do not collide.
- [ ] Port `find_from_manifest` / `get_manifest_from_repo` from `toolkit/packages/tool-cache/src/manifest.ts`.

### `toolkit-artifact` (`@actions/artifact`)
- [ ] Define `ArtifactClient` trait (`upload_artifact`, `download_artifact`, `list_artifacts`, `get_artifact`, `delete_artifact`).
- [ ] Implement `BuildKitArtifactClient` reading local `<tmp>/draxel_artifacts` and upstream read-only `/.draxel/needs/*/tmp/draxel_artifacts`.
- [ ] Implement artifact name sanitization, relative directory tree preservation, streaming SHA-256 digest calculation, and `expected_hash` `digest_mismatch` checks.
- [ ] Add unit + cross-job mount integration tests.

## Phase 5 — Attestations (`toolkit-attest`)
- [ ] Define in-toto statement, SLSA provenance predicate, and artifact metadata structs (`name`, `sha256` digest).
- [ ] Implement `build_intoto_statement`, `build_provenance_predicate`, and local JSON bundle writer.
- [ ] Add optional `attest-sigstore` feature stubs wired to `toolkit-http-client` and `toolkit-core` OIDC tokens.

## Phase 6 — Optional `rusty_v8` Action Host (`toolkit-v8`)
- [ ] Add `v8` (`rusty_v8`) dependency behind `v8-runtime` feature, defaulting to prebuilt archives (`RUSTY_V8_MIRROR`).
- [ ] Build isolate pool supporting `v8_enable_multi_cage` (parallel isolates across threads) and `v8_enable_sandbox` (memory cages for untrusted actions).
- [ ] Expose native Rust host callbacks inside V8 contexts for `@actions/core`, `@actions/cache`, `@actions/artifact`, `@actions/tool-cache`, `@actions/exec`, `@actions/io`, `@actions/glob`, and `@actions/http-client`.
- [ ] Implement minimal Node compatibility layer (`process.env`, `process.argv`, `process.cwd`, `fs`, `path`, `crypto`, `module` interception).
- [ ] Support `pre` → `main` → `post` action lifecycle with `STATE_*` propagation from `GITHUB_STATE`.
- [ ] Implement optional loopback Twirp/HTTP adapter (`ACTIONS_CACHE_URL` / `ACTIONS_RESULTS_URL`) for bundled/minified JS actions that bypass `require(...)` interception.
- [ ] Define automatic fallback to container Node execution inside BuildKit `ExecOp` for actions requiring native C++ Node addons.

## Phase 7 — Integration, Parity & Performance Validation
- [ ] Add Rust integration tests reproducing `Draxel/examples/` (`ci.yml`, `full.yml`, `artifacts_and_outputs.yml`, `reusable.yml`).
- [ ] Verify parallel execution of independent jobs & matrix legs across mixed base images (`alpine`, `busybox`, `ubuntu`) with zero `llb::Merge` conflicts.
- [ ] Benchmark cold vs. warm BuildKit cache reuse (`--export-cache` / `--import-cache`), matrix cache contention, and `rusty_v8` startup vs. container Node startup.
- [ ] Verify error semantics, heredoc/stdout workflow commands, and digest mismatch behavior against `@actions/toolkit` Jest test fixtures.
- [ ] Update `docs/roadmap.md` and `docs/syntax-matrix.md` as phases complete.
