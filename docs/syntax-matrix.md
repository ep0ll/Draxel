# Draxel — GitHub Actions Syntax Matrix

Comparison of Draxel against the official [GitHub Actions documentation](https://docs.github.com/en/actions.md).

Draxel transpiles GitHub Actions YAML into **pure BuildKit LLB** (zero Docker CLI, zero `act/pkg/runner`), reusing:
- `github.com/nektos/act/pkg/{model,exprparser,workflowpattern,schema,common}`
- `github.com/dexnore/lumet/{builder,frontend,gateway,solver}`
- `github.com/moby/buildkit/{client/llb,client/llb/sourceresolver,exporter/containerimage/exptypes,frontend/dockerfile/parser,frontend/gateway/client,frontend/gateway/grpcclient,frontend/subrequests/{lint,outline,targets},solver/pb,util/appcontext}`

Status: **Done** | **Partial** | **Todo** | **Meta** (metadata-only / warning in stateless LLB).

## Top-Level Workflow Keywords

| Keyword | Status | Notes |
|---|---|---|
| `name` | Done | Exposed in `frontend.outline` & `InspectWorkflow`. |
| `run-name` | Partial | Sets `GITHUB_RUN_NAME`; expression evaluation planned in Phase 3. |
| `on` (scalar / list / map) | Done | Parsed via `act/pkg/model.Workflow.On()`. |
| `on.<event>.branches` / `branches-ignore` | Done | Evaluated via `act/pkg/workflowpattern`. |
| `on.<event>.tags` / `tags-ignore` | Done | Evaluated via `act/pkg/workflowpattern`. |
| `on.<event>.paths` / `paths-ignore` | Done | Evaluated via `act/pkg/workflowpattern`. |
| `on.<event>.types` | Done | Evaluated in `ShouldRunWorkflow`. |
| `on.workflow_dispatch.inputs` | Done | Defaults merged & exposed in `frontend.outline` as `INPUT_*`. |
| `on.workflow_call.inputs` | Done | Defaults merged & overridden by caller `with:`. |
| `on.workflow_call.outputs` | Todo | Phase 2: return outputs from called workflow to caller `needs.<job>.outputs.*`. |
| `on.workflow_call.secrets` | Todo | Phase 2: validate `required: true` & list in `frontend.outline`. |
| `permissions` | Meta | Parsed (preset or map) into `WorkflowMeta.Permissions`. |
| `env` | Done | Merged into jobs & steps (workflow → job → step → `ENV_*`). |
| `defaults.run.shell` / `working-directory` | Done | Inherited by jobs and steps. |
| `concurrency` | Meta | Parsed (`group`, `cancel-in-progress`), sets `GITHUB_CONCURRENCY_GROUP`, warned in `frontend.lint`. |
| `jobs` | Done | Topological DAG sort + parallel BuildKit execution. |

## Job-Level Keywords (`jobs.<job_id>`)

| Keyword | Status | Notes |
|---|---|---|
| `name` | Done | Shown in `frontend.targets` and LLB custom names. |
| `needs` | Done | Conflict-free readonly mount barriers across heterogeneous base images. |
| `runs-on` (string / list / `{group,labels}`) | Done | Mapped after `${{ matrix.* }}` / `${{ inputs.* }}` interpolation (Phase 1 fix). |
| `environment` (string / `{name,url}`) | Done | Sets `GITHUB_ENVIRONMENT`, `GITHUB_ENVIRONMENT_URL`, shown in `frontend.targets`. |
| `permissions` / `concurrency` | Meta | Parsed into `JobMeta`. |
| `outputs` | Done | Written to `/tmp/github_output`, consumed via `needs.<job>.outputs.*` (multiline heredoc supported in Phase 1). |
| `env` | Done | Decoded via `model.Job.Environment()`. |
| `defaults.run` | Done | Overrides workflow defaults. |
| `if` | Partial | Static evaluation via `act/pkg/exprparser`. Dynamic runtime fallback planned. |
| `timeout-minutes` | Done | Inherited as default step timeout preserving configured shell (Phase 1 fix). |
| `strategy.matrix` (`include`, `exclude`) | Partial | Expanded via `act/pkg/model.Job.GetMatrixes()`. Dynamic `fromJSON(...)` evaluation in Phase 3. |
| `strategy.fail-fast` | Done | Exposed in `strategy.*` context; BuildKit fails on first error by default. |
| `strategy.max-parallel` | Meta | Exposed in `strategy.*` context; warned in `frontend.lint`. |
| `continue-on-error` (job-level) | Done | Parsed in `WorkflowMeta` and applied to job steps (Phase 1). |
| `container` (`image`, `env`, `options`, `volumes`) | Partial | `user`, `workdir`, `env`, `network`, named `volumes` → cache mounts. `ports` warned. |
| `services` | Meta | Warned in `frontend.lint`. |
| `uses` (local reusable workflow) | Done | With `with` interpolation, `secrets` / `secrets: inherit`, and `needs` barriers. |
| `uses` (remote reusable workflow) | Todo | Phase 2: fetch via BuildKit `llb.Git` + gateway `ReadFile`. |

## Step-Level Keywords (`jobs.<job_id>.steps[*]`)

| Keyword | Status | Notes |
|---|---|---|
| `id` | Done | Captures `outcome`, `conclusion`, and `outputs`. |
| `name` | Done | Interpolated and shown in LLB output. |
| `if` | Done | Static evaluation via `exprparser` + runtime shell gating for `steps.<id>.{outcome,conclusion,outputs.*}` (Phase 1). |
| `uses` | Partial | Built-ins, `docker://`, local composite & local docker supported. Remote actions, `Dockerfile` actions, and JS actions in Phase 2. |
| `run` | Done | Transpiled to `llb.Run`. |
| `working-directory` | Done | Interpolated and applied via `llb.Dir`. |
| `shell` | Done | `sh`, `bash`, `python`/`python3`, `pwsh`, `powershell`, custom `{0}` (preserved with `timeout-minutes`). |
| `with` | Done | Runtime `steps.*` / `needs.*` refs rewritten (Phase 1 fix). |
| `env` | Done | Secrets bound via `SecretAsEnvName`; runtime `steps.*` / `needs.*` refs rewritten (Phase 1 fix). |
| `continue-on-error` | Done | Sets `outcome=failure`, `conclusion=success`. |
| `timeout-minutes` | Done | Wraps command with `timeout <N>m` preserving the active shell (Phase 1 fix). |

## Actions, Runtime Files & Contexts

| Feature | Status | Notes |
|---|---|---|
| `actions/checkout` | Partial | `context` or `with.repository` → `llb.Git`. `with.ref`/`submodules`/auth in Phase 3. |
| `actions/cache` | Partial | Persistent BuildKit cache mounts (`CacheMountShared`). Split `restore`/`save` in Phase 3. |
| `actions/setup-{go,node,python}` | Partial | Persistent cache mounts by default. Opt-in OCI toolchain copy (`DRAXEL_SETUP_TOOLCHAINS=true`) in Phase 3. |
| `actions/upload-artifact` / `download-artifact` | Partial | Pure LLB `/tmp/draxel_artifacts/<name>`. Globs/`merge-multiple` in Phase 3. |
| `GITHUB_ENV` / `GITHUB_OUTPUT` | Done | Pure-POSIX parser supporting unquoted spaces and `KEY<<EOF ... EOF` heredocs (Phase 1 fix). |
| `GITHUB_PATH` / `GITHUB_STEP_SUMMARY` | Done | Persisted across steps and aggregated in `/draxel-out/<job>/`. |
| `GITHUB_STATE` | Done | Initialized & persisted per job for `pre`/`post` action hooks (`STATE_*` loaded in JS actions). |
| `@actions/core`, `@actions/cache`, `@actions/artifact`, `@actions/tool-cache` | Done | Inferred via `InferToolkitOps`; JS shim maps `@actions/cache` (exact + `restoreKeys` prefix) to persistent `/.draxel/cache`, `@actions/artifact` (`uploadArtifact`/`listArtifacts`/`getArtifact`/`downloadArtifact`/`deleteArtifact` with `sha256:` digest check) to `/.draxel/tmp/draxel_artifacts` & `/.draxel/needs/*`, and `RUNNER_TOOL_CACHE` to `/.draxel/tool-cache`. Caveat: `Module._load` interception covers unbundled `require(...)` calls only. |
| `GITHUB_EVENT_PATH` | Todo | Phase 3. |
| `hashFiles(...)` | Todo | Phase 3. |
| `strategy.*` & `runner.arch` | Done | Populated from matrix strategy & BuildKit target platform (Phase 1). |
| Multi-platform (`--platform`) | Todo | Phase 3: forward to `llb.Platform(...)`. |
| `DRAXEL_RESOLVE_DIGEST=true` | Todo | Phase 3: `llb.ResolveDigest(true)`. |
| Exact YAML line numbers in `frontend.lint` | Todo | Phase 3. |
