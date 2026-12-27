# Draxel

Draxel is a **BuildKit frontend** that transpiles **GitHub Actions YAML** workflows into pure **BuildKit LLB** graphs. It never invokes the Docker CLI or `act/pkg/runner` — you keep familiar workflow syntax and execute everything on BuildKit with:

- **Smarter caching**: reuse results for steps whose inputs haven't changed (including `actions/cache` → persistent BuildKit cache mounts).
- **Parallel execution**: independent jobs and `strategy.matrix` variants execute concurrently across different base images without `llb.Merge` conflicts.
- **Portability**: run workflows anywhere BuildKit runs (`buildctl`, `docker buildx`, Lima BuildKit, remote BuildKit daemons).
- **Consistency**: isolated container-based execution.
- **Shareable cache**: import and export build cache between machines.

Draxel reuses:
- [`github.com/nektos/act`](https://github.com/nektos/act) (`pkg/model`, `pkg/exprparser`, `pkg/schema`) for workflow/action YAML parsing, matrix expansion, and `${{ }}` expression evaluation.
- [`github.com/dexnore/lumet`](https://github.com/dexnore/lumet) (`builder`, `frontend`, `gateway`, `solver`) for BuildKit frontend wiring (matching the `lumet-starlark` architecture).
- [`github.com/moby/buildkit`](https://github.com/moby/buildkit) (`client/llb`, `client/llb/sourceresolver`, `frontend/gateway/grpcclient`, `frontend/subrequests`, `exporter/containerimage/exptypes`) for LLB graph construction, OCI image config resolution, subrequests, and gateway execution.

## Supported GitHub Actions Syntax

- `on` triggers (`push`, `pull_request`, `workflow_dispatch` inputs + defaults, `workflow_call` inputs + defaults)
- `jobs.<id>.needs` topological DAG ordering with conflict-free readonly mount barriers (works across different base images like `alpine` + `busybox` + `ubuntu`)
- `jobs.<id>.runs-on` (string, list, or `{ group, labels }`) and `jobs.<id>.container` (`image`, `env`)
- `jobs.<id>.strategy.matrix` (cartesian product, `include`, `exclude`, `${{ matrix.* }}` interpolation; graceful fallback for dynamic `${{ fromJSON(...) }}` axes)
- `defaults.run.shell` / `steps[].shell` (`sh`, `bash`, `python`/`python3`, custom `{0}` templates) and `working-directory`
- `env` precedence (workflow → job → step → `--build-arg ENV_*`) plus `GITHUB_ENV`, `GITHUB_PATH`, `GITHUB_OUTPUT`, `GITHUB_STEP_SUMMARY` persistence across steps
- `if` conditionals at job and step levels via `act/pkg/exprparser` (`success()`, `failure()`, `always()`, `cancelled()`)
- `continue-on-error` (`RawContinueOnError`)
- `secrets` via BuildKit `--secret id=NAME` (both explicit and auto-detected `${{ secrets.NAME }}`, using `llb.SecretID` + `llb.SecretAsEnvName` + `llb.SecretOptional`)
- `actions/checkout` (BuildKit `context`, `with.path`, and `with.repository` → `llb.Git`)
- `actions/cache` → persistent BuildKit cache mounts (`llb.AsPersistentCacheDir(..., llb.CacheMountShared)`)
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

(Or build via Docker directly with `docker build -t local/draxel:dev .`.)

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

### Inspect targets & outline (BuildKit subrequests)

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
- `transpiler/` — GitHub Actions YAML → BuildKit LLB transpiler using `act/pkg/model` and `act/pkg/exprparser`.
- `examples/` — sample workflows (`ci.yml`, `full.yml`, `reusable.yml`, and local composite action `actions/greet/action.yml`).
- `version/` — build-time version metadata.
