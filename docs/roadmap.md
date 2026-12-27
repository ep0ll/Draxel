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
- [ ] Opt-in OCI toolchain copy for `actions/setup-{go,node,python}` (`DRAXEL_SETUP_TOOLCHAINS=true`)
- [ ] `actions/checkout` `with.ref` (without `repository`), `with.submodules`, private-repo secret auth
- [ ] `actions/cache/restore` & `actions/cache/save` split actions + `restore-keys`
- [ ] `actions/upload-artifact` / `download-artifact` globs, `if-no-files-found`, `merge-multiple`, `pattern`
- [ ] `hashFiles(...)` expression wired to BuildKit source context
- [ ] `GITHUB_EVENT_PATH` JSON payload materialization
- [ ] Dynamic matrix `${{ fromJSON(...) }}` evaluation against `inputs`/`vars`/`env`
- [ ] Multi-platform forwarding (`--platform` → `llb.Platform`) & `DRAXEL_RESOLVE_DIGEST=true`
- [ ] Exact YAML line numbers (`yaml.Node.Line`) in `frontend.lint` & build error locations
- [ ] Workflow commands shim (`::add-mask::`, `::group::`, `::warning::`, `::error::`, `::notice::`, `::debug::`)

## Phase 4 — E2E Automation
- [ ] Add `make e2e-lima` target covering all examples, subrequests, secrets, matrix, trigger skip, cache hits, and `docker buildx build`
