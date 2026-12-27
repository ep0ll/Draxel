# Draxel

Draxel is a **BuildKit frontend** that transpiles **GitHub Actions YAML** workflows into **BuildKit LLB** graphs. You keep familiar workflow syntax and run it on BuildKit with:

- **Smarter caching**: reuse results for steps whose inputs haven't changed.
- **Parallel execution**: independent jobs in the same stage execute concurrently.
- **Portability**: run workflows anywhere BuildKit runs (`buildctl`, `docker buildx`, remote BuildKit daemons).
- **Consistency**: isolated container-based execution.
- **Shareable cache**: import and export build cache between machines.

Draxel reuses:
- [`github.com/nektos/act`](https://github.com/nektos/act) (`pkg/model`, `pkg/exprparser`) for workflow YAML parsing and `${{ }}` expression evaluation.
- [`github.com/dexnore/lumet`](https://github.com/dexnore/lumet) (`builder`, `frontend`, `gateway`, `solver`) for BuildKit frontend wiring (following the same architecture as `lumet-starlark`).
- [`github.com/moby/buildkit`](https://github.com/moby/buildkit) (`client/llb`, `frontend/gateway/grpcclient`) for LLB graph construction and gateway execution.

## Usage

### Build the frontend image

```sh
docker build -t draxel:local .
```

### Run a workflow with `buildctl`

```sh
buildctl build \
  --frontend gateway.v0 \
  --opt source=draxel:local \
  --opt filename=.github/workflows/ci.yml \
  --local context=. \
  --local dockerfile=.
```

### Run a specific job with secrets

```sh
buildctl build \
  --frontend gateway.v0 \
  --opt source=draxel:local \
  --opt filename=.github/workflows/ci.yml \
  --opt target=build \
  --secret id=NPM_TOKEN,src=$HOME/.npm_token \
  --local context=. \
  --local dockerfile=.
```

### Run with `docker buildx build`

Add `# syntax=draxel:local` at the top of your workflow YAML, then:

```sh
docker buildx build -f .github/workflows/ci.yml .
```

### Shareable cache

```sh
buildctl build \
  --frontend gateway.v0 \
  --opt source=draxel:local \
  --opt filename=.github/workflows/ci.yml \
  --local context=. \
  --local dockerfile=. \
  --export-cache type=registry,ref=ghcr.io/you/draxel-cache:latest \
  --import-cache type=registry,ref=ghcr.io/you/draxel-cache:latest
```

### Dump LLB locally (without BuildKit)

```sh
./bin/draxel -dump-llb -file .github/workflows/ci.yml | buildctl debug dump-llb
```

## Layout

- `cmd/draxel/` — BuildKit frontend entrypoint (`grpcclient.RunFromEnvironment`) and `-dump-llb` CLI mode.
- `frontend/` — `lumet`-based BuildKit gateway frontend (`BuildFunc`, `Source`, `ParseSyntax`).
- `transpiler/` — GitHub Actions YAML → BuildKit LLB transpiler using `act/pkg/model` and `act/pkg/exprparser`.
- `version/` — build-time version metadata.
