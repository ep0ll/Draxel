# Draxel

Draxel is a **BuildKit frontend** that transpiles **GitHub Actions YAML** workflows into pure **BuildKit LLB** graphs. It never invokes the Docker CLI or `act/pkg/runner` — you keep familiar workflow syntax and execute everything on BuildKit with:

- **Smarter caching**: reuse results for steps whose inputs haven't changed (`actions/cache`, `actions/setup-go`, `actions/setup-node`, `actions/setup-python`, and named `container.volumes` → persistent BuildKit cache mounts).
- **Parallel execution**: independent jobs and `strategy.matrix` variants execute concurrently across different base images without `llb.Merge` conflicts.
- **Portability**: run workflows wherever BuildKit runs (`buildctl`, `docker buildx`, Lima BuildKit, remote BuildKit daemons).
- **Consistency**: isolated container-based execution.
- **Shareable cache**: import and export build cache between machines.

Draxel reuses:
- [`github.com/nektos/act`](https://github.com/nektos/act) (`pkg/model`, `pkg/exprparser`, `pkg/workflowpattern`, `pkg/schema`, `pkg/common`) for workflow/action YAML parsing, trigger pattern matching, matrix expansion, and `${{ }}` expression evaluation.
- [`github.com/dexnore/lumet`](https://github.com/dexnore/lumet) (`builder`, `frontend`, `gateway`, `solver`) for BuildKit frontend wiring (matching the `lumet-starlark` architecture).
- [`github.com/moby/buildkit`](https://github.com/moby/buildkit) (`client/llb`, `client/llb/sourceresolver`, `frontend/gateway/client`, `frontend/gateway/grpcclient`, `frontend/dockerfile/parser`, `frontend/subrequests/{lint,outline,targets}`, `exporter/containerimage/exptypes`, `solver/pb`) for LLB graph construction, OCI image config resolution, subrequests, and gateway execution.

## Supported GitHub Actions Syntax

- `name`, `run-name`, `permissions`, `concurrency` (workflow & job levels)
- `on` triggers (`push`, `pull_request`, `workflow_dispatch` inputs + defaults, `workflow_call` inputs + defaults)
- `jobs.<id>.needs` topological DAG ordering with conflict-free readonly mount barriers (works across different base images like `alpine` + `busybox` + `ubuntu`)
- `jobs.<id>.environment` (string or `{ name, url }` → `GITHUB_ENVIRONMENT`, `GITHUB_ENVIRONMENT_URL`)
- `jobs.<id>.runs-on` (string, list, or `{ group, labels }`) and `jobs.<id>.container` (`image`, `env`, `options`, `volumes`)
- `jobs.<id>.strategy.matrix` (cartesian product, `include`, `exclude`, `${{ matrix.* }}` interpolation; graceful fallback for dynamic `${{ fromJSON(...) }}` axes)
- `jobs.<id>.outputs` & `${{ needs.<job>.outputs.<key> }}`
- `steps[].id`, `${{ steps.<id>.outputs.<key> }}`, and `${{ steps.<id>.outcome }}`
- `defaults.run.shell` / `steps[].shell` (`sh`, `bash`, `python`/`python3`, custom `{0}` templates) and `working-directory`
- `env` precedence (workflow → job → step → `--build-arg ENV_*`) plus `GITHUB_ENV`, `GITHUB_PATH`, `GITHUB_OUTPUT`, `GITHUB_STEP_SUMMARY` persistence across steps
- `if` conditionals at job and step levels via `act/pkg/exprparser` (`success()`, `failure()`, `always()`, `cancelled()`)
- `continue-on-error` (`RawContinueOnError`) and `timeout-minutes`
- `secrets` via BuildKit `--secret id=NAME` (both explicit and auto-detected `${{ secrets.NAME }}`, using `llb.SecretID` + `llb.SecretAsEnvName` + `llb.SecretOptional`)
- SSH agent forwarding (`--build-arg DRAXEL_SSH=default` → `llb.AddSSHSocket`) and network modes (`--build-arg DRAXEL_NETWORK=none|host|sandbox` or `container.options: --network none`)
- `github.*` context overrides via `--build-arg GITHUB_REPOSITORY|GITHUB_REF|GITHUB_SHA|GITHUB_ACTOR=...`
- `actions/checkout` (BuildKit `context`, `with.path`, and `with.repository` → `llb.Git`)
- `actions/cache`, `actions/setup-go`, `actions/setup-node`, `actions/setup-python` → persistent BuildKit cache mounts (`llb.AsPersistentCacheDir(..., llb.CacheMountShared)`)
- `actions/upload-artifact` & `actions/download-artifact` purely inside BuildKit LLB (zero external artifact server)
- GitHub Actions Toolkit integration (`@actions/core`, `@actions/cache`, `@actions/artifact`, `@actions/tool-cache`) inferred into BuildKit LLB mounts for JS actions (`pre`/`main`/`post` with `STATE_*`, `GITHUB_ENV`/`PATH`/`OUTPUT`/`STATE` heredocs, persistent `/.draxel/cache` & `RUNNER_TOOL_CACHE=/.draxel/tool-cache`, and cross-job `/.draxel/needs/*` artifact access with `sha256:` digest checks). Note: runtime `Module._load` interception applies to unbundled `require('@actions/cache')` and `require('@actions/artifact')` calls; actions that inline/bundle those libraries won't hit the shim.
- Gateway container helper (`frontend/toolkit_gateway.go`) reusing `gwclient.Client.{NewContainer,Start,Release}`
- `docker://<image>` action steps natively via `llb.Image` + workspace bind mount
- Local composite and docker actions (`uses: ./path/to/action`) via `act/pkg/model.ReadAction`
- Local reusable workflows (`uses: ./.github/workflows/*.yml`) with parent input interpolation, secrets forwarding, and `needs` barrier propagation
- BuildKit subrequests: `frontend.targets`, `frontend.outline`, `frontend.lint`

## Build & Load into Lima BuildKit

Build locally from a static `linux/arm64` binary and load directly into Lima's BuildKit image store (`containerd-worker-namespace=default`):

```sh
make docker-build-local
make load-lima
```

Confirm inside the VM:

```sh
limactl shell buildkit -- nerdctl images | grep draxel
```

Or build directly with Docker:

```sh
docker build -t local/draxel:dev .
```

## Usage

### Run a workflow with `buildctl`

```sh
buildctl build \
  --frontend=gateway.v0 \
  --opt source=local/draxel:dev \
  --opt filename=examples/ci.yml \
  --local context=. \
  --local dockerfile=.
```

### Run with `docker buildx build`

```sh
docker buildx build \
  --build-arg BUILDKIT_SYNTAX=local/draxel:dev \
  -f examples/ci.yml .
```

### Run with secrets, matrix, cache, actions & reusable workflows

```sh
API_TOKEN=super-secret-value-123 buildctl build \
  --frontend=gateway.v0 \
  --opt source=local/draxel:dev \
  --opt filename=examples/full.yml \
  --secret id=API_TOKEN,env=API_TOKEN \
  --local context=. \
  --local dockerfile=.
```

### Run cross-job artifacts & outputs

```sh
buildctl build \
  --frontend=gateway.v0 \
  --opt source=local/draxel:dev \
  --opt filename=examples/artifacts_and_outputs.yml \
  --local context=. \
  --local dockerfile=.
```

### Target a single job

```sh
buildctl build \
  --frontend=gateway.v0 \
  --opt source=local/draxel:dev \
  --opt filename=examples/ci.yml \
  --opt target=parallel_check \
  --local context=. \
  --local dockerfile=.
```

### Inspect targets, outline & lint (BuildKit subrequests)

```sh
buildctl build \
  --frontend=gateway.v0 \
  --opt source=local/draxel:dev \
  --opt filename=examples/full.yml \
  --opt requestid=frontend.targets \
  --local context=. \
  --local dockerfile=.

buildctl build \
  --frontend=gateway.v0 \
  --opt source=local/draxel:dev \
  --opt filename=examples/full.yml \
  --opt requestid=frontend.outline \
  --local context=. \
  --local dockerfile=.

buildctl build \
  --frontend=gateway.v0 \
  --opt source=local/draxel:dev \
  --opt filename=examples/full.yml \
  --opt requestid=frontend.lint \
  --local context=. \
  --local dockerfile=.
```

### Shareable cache

```sh
buildctl build \
  --frontend=gateway.v0 \
  --opt source=local/draxel:dev \
  --opt filename=examples/ci.yml \
  --local context=. \
  --local dockerfile=. \
  --export-cache type=registry,ref=ghcr.io/you/draxel-cache:latest \
  --import-cache type=registry,ref=ghcr.io/you/draxel-cache:latest
```

### Dump LLB locally (without BuildKit)

```sh
go run -mod=vendor ./cmd/draxel -dump-llb -file examples/ci.yml | buildctl debug dump-llb
```

### Run unit tests

```sh
make test
```

## Layout

- `cmd/draxel/` — BuildKit frontend entrypoint (`grpcclient.RunFromEnvironment`) and `-dump-llb` CLI mode.
- `frontend/` — `lumet`-based BuildKit gateway frontend (`BuildFunc`, `Source`, `ParseSyntax`, `ListTargets`, `Outline`, `Lint`).
- `transpiler/` — GitHub Actions YAML → BuildKit LLB transpiler using `act/pkg/model`, `act/pkg/exprparser`, and BuildKit `llb`/`sourceresolver`.
- `examples/` — sample workflows (`ci.yml`, `full.yml`, `artifacts_and_outputs.yml`, `reusable.yml`, and local composite action `actions/greet/action.yml`).
- `version/` — build-time version metadata.
