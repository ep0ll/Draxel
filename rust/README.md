# Draxel Rust Toolkit (`actions-toolkit-rs`)

Native Rust port of `@actions/toolkit` wired to `lumet-rs` / BuildKit LLB (see [`../docs/rust-toolkit-plan.md`](../docs/rust-toolkit-plan.md) and [`../docs/rust-toolkit-todo.md`](../docs/rust-toolkit-todo.md)).

## Prerequisites

- Rust stable toolchain (`rustup`)
- For `--features lumet-cabi`: Go 1.27+, CGo enabled, and `../../lumet-rs` built via `make cabi`

## Feature Flags (`toolkit-buildkit`)

- `buildkit-llb` (default): pure protobuf/LLB planning structs without CGo (`libllb_bundle`).
- `lumet-cabi`: live `lumet-rs` bindings (`llb`, `sourceresolver`, `gateway-client`, `gateway-container`).
- `v8-runtime` *(planned Phase 6)*: optional `rusty_v8` isolate host.
- `attest-sigstore` *(planned Phase 5)*: optional remote attestation signing hooks.

## Common Commands

```sh
make check       # cargo check (no CGo required)
make test        # run unit tests (offline LLB assertions)
make cabi        # build ../../lumet-rs/target/cabi/libllb_bundle.{dylib,so}
make test-lumet  # run toolkit-buildkit tests with live lumet-rs C ABI
```
