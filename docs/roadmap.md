# Draxel Roadmap

Design decisions locked in for full GitHub Actions YAML support on pure BuildKit LLB:

1. **Remote actions & reusable workflows**: fetch via BuildKit `llb.Git` + gateway `ReadFile`.
2. **`actions/setup-{go,node,python}`**: persistent cache mounts by default; opt-in OCI toolchain copy via `--build-arg DRAXEL_SETUP_TOOLCHAINS=true`.
3. **JavaScript actions (`node16` / `node20` / `node24`)**: run `pre`/`main`/`post` inside `node:<ver>-alpine` LLB steps with `INPUT_*`, `GITHUB_*`, and `GITHUB_STATE`.
4. **Docs**: track matrix & roadmap in `docs/syntax-matrix.md` and `docs/roadmap.md`.
5. **Phasing**: Phase 1 first, verify thoroughly, then Phases 2–4.

## Phase 1 — Modularity, Bug Fixes & Runtime Fidelity
- [x] Split `transpiler/transpiler.go` into `parse.go`, `dag.go`, `job.go`, `step.go`, `shell.go`, `llbutil.go`
- [x] Fix `runs-on: ${{ matrix.os }}` interpolation before `RunnerImageMap` lookup
- [x] Fix `timeout-minutes` preserving configured shell (`bash`, `python`, `pwsh`, custom `{0}`)
- [x] Replace `. /tmp/github_env` with pure-POSIX parser handling unquoted spaces & `KEY<<EOF ... EOF` heredocs (for both `GITHUB_ENV` and `GITHUB_OUTPUT`)
- [x] Rewrite `steps.<id>.*` and `needs.<job>.outputs.*` in step `env:` and `with:` values
- [x] Job-level `continue-on-error` (parsed in `WorkflowMeta`)
- [x] Dynamic runtime `if:` shell gating for `steps.<id>.{outcome,conclusion,outputs.*}`
- [x] `strategy.{fail-fast,job-index,job-total,max-parallel}` and `runner.arch` contexts
- [x] `GITHUB_STATE` persistence across steps

## Phase 2 — Full Action & Reusable Workflow Resolution (Pure BuildKit)
- [x] Remote actions (`owner/repo@ref` and subpaths) via BuildKit `llb.Git` + gateway `ReadFile`
- [x] Remote reusable workflows (`owner/repo/.github/workflows/*.yml@ref`) via BuildKit `llb.Git`
- [x] `workflow_call.outputs` mapped back to caller `needs.<job>.outputs.*`
- [x] `workflow_call.secrets` (`required: true`) validation & `frontend.outline` listing
- [x] Local Docker `image: Dockerfile` actions via BuildKit `dockerfile.v0` frontend
- [x] Docker action OCI `Entrypoint`/`Cmd` inspection via `sourceresolver.NewImageMetaResolver` and `exptypes.ExporterImageConfigKey`
- [x] JavaScript actions (`node12`, `node16`, `node20`, `node24`) with `pre`/`main`/`post` + `pre-if`/`post-if`

## Phase 3 — Toolchain Setup, Contexts & BuildKit Ergonomics
- [x] Opt-in OCI toolchain copy for `actions/setup-{go,node,python}` (`DRAXEL_SETUP_TOOLCHAINS=true`)
- [x] `actions/checkout` `with.ref` (remote), `with.submodules` / `fetch-depth: 0` (`llb.KeepGitDir()`)
- [x] `actions/cache/restore` & `actions/cache/save` split actions
- [x] `actions/upload-artifact` / `download-artifact` globs, `if-no-files-found`, `merge-multiple`, `pattern`
- [x] `hashFiles(...)` expression wired to BuildKit source context
- [x] `GITHUB_EVENT_PATH` JSON payload materialization (`DRAXEL` default JSON + `--build-arg GITHUB_EVENT_JSON`)
- [x] Dynamic matrix `${{ fromJSON(...) }}` evaluation against `inputs`/`vars`/`env`
- [x] Expression-evaluated `run-name`
- [x] Multi-platform forwarding (`--platform` → `llb.Platform`) & `DRAXEL_RESOLVE_DIGEST=true`
- [x] Exact YAML line numbers (`yaml.Node.Line`) in `frontend.lint` warnings

## Phase 4 — E2E Automation & Toolkit Integration
- [x] Add `make e2e-lima` target covering all examples (including `external_verify.yml`, `external_reusable_verify.yml`, and `toolkit_verify.yml`), `frontend.lint`, secrets, matrix, trigger skip, `dockerfile.v0`, `workflow_call.outputs`, `hashFiles`, `GITHUB_EVENT_PATH`, and artifact globs
- [x] Infer GitHub Actions Toolkit operations (`@actions/core`, `@actions/cache`, `@actions/artifact`, `@actions/tool-cache`) into BuildKit LLB persistent cache dirs, `RUNNER_TOOL_CACHE`, and cross-job `/.draxel/needs/*` artifact mounts (`transpiler/toolkit.go`)
- [x] Add `frontend/toolkit_gateway.go` (`RunInGatewayContainer`) reusing `gwclient.Client.{NewContainer,Start,Release}`
- [x] Expand `needs.*.outputs.*` / `steps.*` runtime refs in JS action `INPUT_*` env vars inside `nodeToolkitShim` (with `/tmp/` remapping to `/.draxel/tmp/`)
- [ ] Caveat: bundled/minified JS actions that inline `@actions/cache` or `@actions/artifact` instead of calling `require(...)` bypass `Module._load` interception
