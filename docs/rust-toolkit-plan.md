# Draxel Rust Toolkit Port — Architecture & Plan

Porting `@actions/toolkit` (all 10 packages) into Rust on top of `lumet-rs` and BuildKit LLB, reusing Draxel's BuildKit-native caching, artifact, and DAG concurrency model, with an optional `rusty_v8` runtime for executing JavaScript/TypeScript GitHub Actions natively.

## 1. Goals

1. Provide a native Rust equivalent (`actions-toolkit-rs`) of all 10 `@actions/toolkit` packages (`core`, `exec`, `glob`, `http-client`, `io`, `tool-cache`, `github`, `artifact`, `cache`, `attest`).
2. Reuse BuildKit LLB primitives via `lumet-rs` (pinned to BuildKit v0.35.1) for persistent caching, secret/SSH forwarding, and parallel DAG/matrix execution—with zero external cache or artifact servers.
3. Preserve Draxel's established filesystem and mount conventions (`/.draxel/cache`, `/.draxel/tool-cache`, `/.draxel/needs/<dep>/tmp/draxel_artifacts`, and `GITHUB_*` file commands) so Rust and Go components interoperate seamlessly.
4. Close the bundled-JS limitation of Draxel's current Node `Module._load` shim by supporting both:
   - Direct Rust host bindings inside optional `rusty_v8` isolates (`toolkit-v8`).
   - An optional in-process loopback Twirp/HTTP adapter for bundled actions using `ACTIONS_CACHE_URL` / `ACTIONS_RESULTS_URL`.

## 2. How the Repositories Fit Together

| Repository | Role in This Architecture |
|---|---|
| `toolkit` (`@actions/toolkit`) | Reference API surface, behavior, error types, and Jest test fixtures across all 10 packages (`core`, `exec`, `glob`, `http-client`, `io`, `tool-cache`, `github`, `artifact`, `cache`, `attest`). |
| `Draxel` | Reference BuildKit frontend design: `transpiler/toolkit.go` (`InferToolkitOps`, `/.draxel/cache`, `/.draxel/tool-cache`, `/.draxel/needs/*`, `GITHUB_*` heredocs, `STATE_*`), `frontend/toolkit_gateway.go` (`RunInGatewayContainer`), DAG barrier isolation across mixed base images, and E2E workflows in `examples/`. |
| `lumet-rs` | Safe Rust bindings over BuildKit's unified Go C ABI (`libllb_bundle.{dylib,so}`) and generated Prost protobuf crates (`apicaps`, `sourcepolicy`, `solver`, `gateway`, `result`, `fsutil`, `types`). Exposes `llb`, `llbbuild`, `sourceresolver`, `imagemetaresolver`, `gateway-client`, `gateway-container`, and `grpcclient`. |
| `buildkit` | Underlying execution engine: content-addressed layer cache, persistent cache mounts (`CacheMountShared`/`Private`/`Locked`), secrets/SSH, `ProgressGroup`, `SourcePolicy`, parallel vertex solver, and `frontend/gateway/client` container probes. |
| `rusty_v8` | V8 15.8.62.23 Rust bindings for fast, isolated JS action execution with `v8_enable_sandbox` (memory cages) and `v8_enable_multi_cage` (parallel isolates across threads without hitting the 4GB shared cage limit). |

## 3. High-Level Architecture

```mermaid
flowchart TB
    GHA["GitHub Actions YAML / JS Action"] --> RT["toolkit-v8 (rusty_v8 Isolate Host, optional)"]
    GHA --> CLI["Rust Runner / Transpiler (Draxel-rs / act-rs)"]
    RT --> TK["actions-toolkit-rs Facade"]
    CLI --> TK
    TK --> Core["core / io / glob / http-client / exec / github / attest"]
    TK --> BK["toolkit-buildkit (cache / tool-cache / artifact / exec-llb)"]
    BK --> Lumet["lumet-rs (llb, sourceresolver, gateway-client, gateway-container)"]
    Lumet --> Lib["libllb_bundle (BuildKit v0.35.1 LLB + Cache Mounts + Parallel DAG)"]
```

## 4. Target Workspace Layout

Create a Cargo workspace (either inside `Draxel` or as a sibling `actions-toolkit-rs` workspace) with one crate per toolkit package plus the BuildKit adapter and optional V8 host:

| Crate | Equivalent | Responsibility |
|---|---|---|
| `toolkit-core` | `@actions/core` | `INPUT_*` parsing, `GITHUB_ENV`/`PATH`/`OUTPUT`/`STATE`/`STEP_SUMMARY` file commands & heredocs, legacy `::cmd::` / `##[cmd]` parser, secret masking, `platform`, OIDC token helper. |
| `toolkit-io` | `@actions/io` | `mkdir_p`, `rm_rf`, `cp` (recursive + symlink-safe), `mv` (cross-device fallback for overlay/cache mounts), `which`, `find_in_path`. |
| `toolkit-glob` | `@actions/glob` | Multi-line globber with negation (`!`), `**`, symlink rules, and deterministic SHA-256 `hash_files`. |
| `toolkit-http-client` | `@actions/http-client` | Async `reqwest`-based client with retry/backoff, redirects, proxy env support, typed JSON helpers, and Bearer/Basic/PAT auth handlers. |
| `toolkit-exec` | `@actions/exec` | `LocalExecRunner` (`tokio::process::Command`), `ToolRunner` quoting, stdout/stderr line listeners, and BuildKit `ExecOp` emitter hook. |
| `toolkit-cache` | `@actions/cache` | `CacheProvider` trait backed by BuildKit `as_persistent_cache_dir` (`/.draxel/cache`), SHA-256 key dirs, `manifest.json`, atomic `.index.json`, and prefix fallback. |
| `toolkit-tool-cache` | `@actions/tool-cache` | `RUNNER_TOOL_CACHE` (`/.draxel/tool-cache`) shared persistent mount, `download_tool` with retries, archive extraction (`tar`/`zip`/`xar`/`7z`), semver matching, manifest lookup. |
| `toolkit-artifact` | `@actions/artifact` | Zero-server `ArtifactClient` reading local `<tmp>/draxel_artifacts` and upstream read-only `/.draxel/needs/<dep>/tmp/draxel_artifacts` with `sha256:` digest checks. |
| `toolkit-github` | `@actions/github` | `Context` hydrated from `GITHUB_*` env + `GITHUB_EVENT_PATH` JSON, thin REST/GraphQL client built on `toolkit-http-client`. |
| `toolkit-attest` | `@actions/attest` | in-toto statements, SLSA provenance predicates, artifact metadata digests, local JSON bundle writer, optional `attest-sigstore` feature. |
| `toolkit-buildkit` | Draxel + `lumet-rs` | `StepExecBuilder`, `CacheMountSpec`, `SecretMountSpec`, `SshMountSpec`, `NeedsDepMounts`, `InferToolkitOps`, `GatewayProbe`, `CacheConcurrencyPolicy`. |
| `toolkit-v8` *(opt-in)* | JS action host | `rusty_v8` isolate pool with `pre`/`main`/`post` lifecycle, native Rust `@actions/*` bindings, and minimal Node compatibility shim. |

## 5. BuildKit Cache & Concurrency Design

### Persistent Cache Mounts (`@actions/cache` & `@actions/tool-cache`)
- Mount per-job cache scope `draxel-toolkit-cache-<sha256_12>` at `/.draxel/cache` using `llb::add_mount` + `llb::as_persistent_cache_dir(id, CacheSharing::Shared)`.
- Mount global tool cache `draxel-tool-cache` at `/.draxel/tool-cache` (`RUNNER_TOOL_CACHE`) with `CacheSharing::Shared`.
- Provide `CacheSharing::Locked` opt-in for non-thread-safe package managers or tooling.
- Make `.index.json` updates atomic (write temp file → `fsync` → rename) guarded by advisory file locks (`flock`) so concurrent matrix legs sharing a cache ID cannot corrupt metadata.
- Deduplicate parallel `tool-cache` downloads/extractions of the same `(tool, version, arch)` using per-entry lockfiles inside `/.draxel/tool-cache`.

### Zero-Server Cross-Job Artifacts (`@actions/artifact`)
- Store uploaded artifacts under `<step_tmp>/draxel_artifacts/<sanitized_name>` with deterministic `sha256:` digests.
- Expose upstream job states read-only at `/.draxel/needs/<job_id>/` via `llb::add_mount` with `llb::source_path(...)`. This avoids `llb::Merge` conflicts when parallel jobs use different base images (e.g. `alpine`, `busybox`, `ubuntu`).

### DAG & Intra-Step Concurrency
- Emit independent `jobs.<id>` and `strategy.matrix` variants as parallel `llb::State` branches connected only by `State::requires` or readonly dependency mounts.
- Annotate vertices with `llb::progress_group(id, name, weak)` and `llb::with_custom_name(...)` for readable BuildKit progress output.
- Inside Rust crates (`toolkit-exec`, `toolkit-glob`, `toolkit-cache`), use `tokio` with bounded `Semaphore` limits for parallel file hashing, archive extraction, and read-only `gateway-client` probes.

### Secrets, SSH & Network Isolation
- Map `${{ secrets.NAME }}` to `llb::add_secret` with `secret_id`, `secret_as_env_name`, and `secret_optional`.
- Map SSH agent forwarding to `llb::add_ssh_socket`.
- Map network modes (`none` / `host` / `sandbox`) to `State::network`.

### Single Go Runtime Rule (`lumet-rs`)
- `lumet-rs` uses one unified Go shared library (`target/cabi/libllb_bundle.{dylib,so}`) because its opaque handle table is process-local.
- All `lumet-rs` FFI calls must flow through `toolkit-buildkit` so handles returned by one namespace (`llb`, `sourceresolver`, `gateway-client`, `gateway-container`) remain valid across calls.

## 6. Feature Flags

- `lumet-cabi` — enables live `lumet-rs` C ABI calls (`libllb_bundle`).
- `buildkit-llb` — pure protobuf `solver::proto::pb::Definition` helpers without requiring CGo (useful for offline unit tests and lightweight tooling).
- `v8-runtime` — enables `toolkit-v8` (`rusty_v8`), kept opt-in to avoid heavy build times/binary sizes for pure-Rust consumers.
- `attest-sigstore` — enables optional remote attestation signing/storage hooks.

## 7. Key Risks & Decisions

1. **`lumet-rs` opaque handle boundary**: `crates/grpcclient` and `crates/gateway-client` cannot turn arbitrary Rust closures into Go `client.BuildFunc` handles. Decision needed: keep the BuildKit frontend entrypoint as a thin Go `lumet` shell calling into Rust, or build a pure-Rust gRPC BuildKit bridge client for `gateway.v0`.
2. **Bundled JS actions**: `require()` interception misses actions bundled with `ncc`/`esbuild`. Pair `toolkit-v8` with an optional loopback HTTP/Twirp server bound to `ACTIONS_CACHE_URL` / `ACTIONS_RESULTS_URL` that routes directly to `toolkit-cache` / `toolkit-artifact`.
3. **`rusty_v8` distribution**: Default to prebuilt archives (`RUSTY_V8_MIRROR` / release downloads) rather than `V8_FROM_SOURCE=1`, and isolate `toolkit-v8` behind the `v8-runtime` feature flag.
4. **Cross-device moves**: BuildKit cache mounts and overlayfs root filesystems sit on different mounts; `toolkit-io::mv` must handle `EXDEV` with copy + remove fallback.
