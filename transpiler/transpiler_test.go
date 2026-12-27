package transpiler

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/moby/buildkit/client/llb"
	"github.com/moby/buildkit/solver/pb"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
)

func unmarshalOps(t *testing.T, st llb.State) []*pb.Op {
	t.Helper()
	def, err := st.Marshal(context.Background())
	if err != nil {
		t.Fatalf("Marshal failed: %v", err)
	}
	ops := make([]*pb.Op, 0, len(def.Def))
	for _, raw := range def.Def {
		var op pb.Op
		if err := op.UnmarshalVT(raw); err != nil {
			t.Fatalf("UnmarshalVT failed: %v", err)
		}
		ops = append(ops, &op)
	}
	return ops
}

func TestTranspileBasicWorkflow(t *testing.T) {
	const wf = `
name: CI
on: [push]
env:
  APP_ENV: ci
jobs:
  lint:
    runs-on: alpine-latest
    steps:
      - uses: actions/checkout@v4
      - name: Lint
        run: echo "linting with ${{ env.APP_ENV }}"
  test:
    runs-on: busybox
    needs: [lint]
    steps:
      - uses: actions/checkout@v4
      - name: Test
        run: echo "testing with ${{ secrets.API_TOKEN }}"
        env:
          MAPPED_TOKEN: ${{ secrets.PROD_TOKEN }}
`
	st, err := Transpile(context.Background(), []byte(wf), llb.Local("context"), Options{
		Event:   "push",
		Secrets: []string{"API_TOKEN"},
	})
	if err != nil {
		t.Fatalf("Transpile failed: %v", err)
	}
	ops := unmarshalOps(t, st)
	if len(ops) == 0 {
		t.Fatalf("expected non-empty LLB graph")
	}

	var sawSecretAPI, sawSecretMapped, sawEnvApp, sawRewrittenSecret bool
	for _, op := range ops {
		exec := op.GetExec()
		if exec == nil {
			continue
		}
		for _, env := range exec.Meta.Env {
			if env == "APP_ENV=ci" {
				sawEnvApp = true
			}
		}
		for _, sec := range exec.Secretenv {
			if sec.ID == "API_TOKEN" && sec.Name == "API_TOKEN" {
				sawSecretAPI = true
			}
			if sec.ID == "PROD_TOKEN" && sec.Name == "MAPPED_TOKEN" {
				sawSecretMapped = true
			}
		}
		for _, arg := range exec.Meta.Args {
			if strings.Contains(arg, "${API_TOKEN}") {
				sawRewrittenSecret = true
			}
		}
	}
	if !sawEnvApp {
		t.Errorf("expected APP_ENV=ci in exec env")
	}
	if !sawSecretAPI {
		t.Errorf("expected API_TOKEN secret env binding")
	}
	if !sawSecretMapped {
		t.Errorf("expected PROD_TOKEN -> MAPPED_TOKEN secret env binding")
	}
	if !sawRewrittenSecret {
		t.Errorf("expected ${{ secrets.API_TOKEN }} rewritten to ${API_TOKEN}")
	}
}

func TestTranspileParallelDifferentImages(t *testing.T) {
	const wf = `
name: Parallel
on: [push]
jobs:
  a:
    runs-on: alpine-latest
    steps:
      - run: echo "from alpine"
  b:
    runs-on: busybox
    steps:
      - run: echo "from busybox"
  final:
    runs-on: alpine-latest
    needs: [a, b]
    steps:
      - run: echo "both done"
`
	st, err := Transpile(context.Background(), []byte(wf), llb.Local("context"), Options{})
	if err != nil {
		t.Fatalf("Transpile failed: %v", err)
	}
	ops := unmarshalOps(t, st)
	var sawAlpine, sawBusybox bool
	for _, op := range ops {
		if src := op.GetSource(); src != nil {
			if strings.Contains(src.Identifier, "alpine") {
				sawAlpine = true
			}
			if strings.Contains(src.Identifier, "busybox") {
				sawBusybox = true
			}
		}
	}
	if !sawAlpine || !sawBusybox {
		t.Fatalf("expected both alpine and busybox sources, got alpine=%v busybox=%v", sawAlpine, sawBusybox)
	}
}

func TestTranspileMatrixExpansion(t *testing.T) {
	const wf = `
name: Matrix
on: [push]
jobs:
  build:
    runs-on: alpine-latest
    strategy:
      matrix:
        version: ["1", "2"]
        target: ["a", "b"]
        exclude:
          - version: "2"
            target: "b"
    steps:
      - name: Build ${{ matrix.version }}-${{ matrix.target }}
        run: echo "${{ matrix.version }}-${{ matrix.target }}"
`
	st, err := Transpile(context.Background(), []byte(wf), llb.Local("context"), Options{})
	if err != nil {
		t.Fatalf("Transpile matrix failed: %v", err)
	}
	def, err := st.Marshal(context.Background())
	if err != nil {
		t.Fatalf("Marshal failed: %v", err)
	}
	raw, _ := json.Marshal(def.Metadata)
	s := string(raw)
	for _, want := range []string{"1-a", "1-b", "2-a"} {
		if !strings.Contains(s, want) {
			t.Errorf("expected matrix variant %q in LLB metadata: %s", want, s)
		}
	}
	if strings.Contains(s, "2-b") {
		t.Errorf("did not expect excluded matrix variant 2-b in LLB metadata")
	}
}

func TestTranspileIfAndContinueOnError(t *testing.T) {
	const wf = `
name: Conds
on: [push]
jobs:
  run:
    runs-on: alpine-latest
    steps:
      - name: Skipped
        if: false
        run: echo "should-not-run"
      - name: AllowedFailure
        continue-on-error: true
        run: exit 1
`
	st, err := Transpile(context.Background(), []byte(wf), llb.Local("context"), Options{})
	if err != nil {
		t.Fatalf("Transpile failed: %v", err)
	}
	ops := unmarshalOps(t, st)
	var sawContinue bool
	for _, op := range ops {
		if exec := op.GetExec(); exec != nil {
			joined := strings.Join(exec.Meta.Args, " ")
			if strings.Contains(joined, "should-not-run") {
				t.Errorf("skipped step should not be in LLB graph")
			}
			if strings.Contains(joined, "(exit 1) || true") {
				sawContinue = true
			}
		}
	}
	if !sawContinue {
		t.Errorf("expected continue-on-error step wrapped with '|| true'")
	}
}

func TestTranspileCacheAndDockerAction(t *testing.T) {
	const wf = `
name: CacheAndDocker
on: [push]
jobs:
  build:
    runs-on: alpine-latest
    steps:
      - uses: actions/cache@v4
        with:
          path: /root/.cache/build
          key: cache-v1
      - name: Use cache
        run: ls /root/.cache/build
      - name: Docker step
        uses: docker://busybox:latest
        with:
          entrypoint: /bin/sh
          args: -c echo-hi
`
	st, err := Transpile(context.Background(), []byte(wf), llb.Local("context"), Options{})
	if err != nil {
		t.Fatalf("Transpile failed: %v", err)
	}
	ops := unmarshalOps(t, st)
	var sawCacheMount, sawBusybox bool
	for _, op := range ops {
		if exec := op.GetExec(); exec != nil {
			for _, m := range exec.Mounts {
				if m.MountType == pb.MountType_CACHE && m.Dest == "/root/.cache/build" {
					sawCacheMount = true
				}
			}
		}
		if src := op.GetSource(); src != nil && strings.Contains(src.Identifier, "busybox") {
			sawBusybox = true
		}
	}
	if !sawCacheMount {
		t.Errorf("expected persistent cache mount for /root/.cache/build")
	}
	if !sawBusybox {
		t.Errorf("expected busybox image source for docker:// step")
	}
}

func TestTranspileLocalCompositeActionAndReusableWorkflow(t *testing.T) {
	files := map[string][]byte{
		".github/actions/greet/action.yml": []byte(`
name: Greet
description: Prints a greeting
inputs:
  who:
    description: Who to greet
    default: world
runs:
  using: composite
  steps:
    - name: Say hello
      shell: sh
      run: echo "hello ${{ inputs.who }}"
`),
		".github/workflows/sub.yml": []byte(`
name: Sub
on:
  workflow_call:
    inputs:
      msg:
        type: string
        default: from-sub
jobs:
  subjob:
    runs-on: alpine-latest
    steps:
      - name: Print msg
        run: echo "${{ inputs.msg }}"
`),
	}
	readFile := func(_ context.Context, name string) ([]byte, error) {
		b, ok := files[name]
		if !ok {
			t.Fatalf("unexpected file read: %s", name)
		}
		return b, nil
	}

	const wf = `
name: Main
on: [push]
jobs:
  comp:
    runs-on: alpine-latest
    steps:
      - uses: ./.github/actions/greet
        with:
          who: draxel
  reuse:
    needs: [comp]
    uses: ./.github/workflows/sub.yml
    with:
      msg: reusable-ok
`
	st, err := Transpile(context.Background(), []byte(wf), llb.Local("context"), Options{
		ReadFile: readFile,
	})
	if err != nil {
		t.Fatalf("Transpile failed: %v", err)
	}
	ops := unmarshalOps(t, st)
	var sawGreet, sawSub bool
	for _, op := range ops {
		if exec := op.GetExec(); exec != nil {
			joined := strings.Join(exec.Meta.Args, " ")
			if strings.Contains(joined, "hello draxel") {
				sawGreet = true
			}
			if strings.Contains(joined, "reusable-ok") {
				sawSub = true
			}
		}
	}
	if !sawGreet {
		t.Errorf("expected composite action command 'hello draxel'")
	}
	if !sawSub {
		t.Errorf("expected reusable workflow command 'reusable-ok'")
	}
}

func TestTranspileTargetJob(t *testing.T) {
	const wf = `
name: CI
on: [push]
jobs:
  build:
    runs-on: alpine-latest
    steps:
      - run: echo "build-only"
  deploy:
    runs-on: alpine-latest
    needs: [build]
    steps:
      - run: echo "deploy-skipped"
`
	st, err := Transpile(context.Background(), []byte(wf), llb.Local("context"), Options{
		TargetJob: "build",
	})
	if err != nil {
		t.Fatalf("Transpile target build failed: %v", err)
	}
	ops := unmarshalOps(t, st)
	var sawBuild bool
	for _, op := range ops {
		if exec := op.GetExec(); exec != nil {
			joined := strings.Join(exec.Meta.Args, " ")
			if strings.Contains(joined, "build-only") {
				sawBuild = true
			}
			if strings.Contains(joined, "deploy-skipped") {
				t.Errorf("deploy job should be pruned when target=build")
			}
		}
	}
	if !sawBuild {
		t.Errorf("expected build job in LLB graph")
	}
}

func TestInspectWorkflowAndErrors(t *testing.T) {
	const wf = `
name: InspectMe
on:
  workflow_dispatch:
    inputs:
      env:
        default: staging
jobs:
  check:
    runs-on: alpine-latest
    steps:
      - uses: actions/cache@v4
        with:
          path: /cache
          key: mykey
      - run: echo "${{ secrets.MY_TOKEN }}"
`
	summary, err := InspectWorkflow([]byte(wf), Options{})
	if err != nil {
		t.Fatalf("InspectWorkflow failed: %v", err)
	}
	if summary.Name != "InspectMe" {
		t.Errorf("got name %q, want InspectMe", summary.Name)
	}
	if summary.Inputs["env"] != "staging" {
		t.Errorf("got input env=%q, want staging", summary.Inputs["env"])
	}
	if len(summary.Secrets) != 1 || summary.Secrets[0] != "MY_TOKEN" {
		t.Errorf("got secrets %v, want [MY_TOKEN]", summary.Secrets)
	}
	if len(summary.CacheMounts) != 1 {
		t.Errorf("expected 1 cache mount, got %d", len(summary.CacheMounts))
	}

	// Cyclic dependency should return an error.
	const cyclic = `
name: Cyclic
on: [push]
jobs:
  a:
    runs-on: alpine-latest
    needs: [b]
    steps:
      - run: echo a
  b:
    runs-on: alpine-latest
    needs: [a]
    steps:
      - run: echo b
`
	if _, err := Transpile(context.Background(), []byte(cyclic), llb.Local("context"), Options{}); err == nil {
		t.Errorf("expected error for cyclic job dependencies")
	}

	// Malformed YAML should return an error instead of crashing.
	if _, err := ParseWorkflow([]byte("jobs: [not-a-map")); err == nil {
		t.Errorf("expected error for malformed workflow YAML")
	}
}

func TestTranspileMetadataContainerOptsAndSetupCaches(t *testing.T) {
	const wf = `
name: FullSyntax
run-name: "Deploy ${{ inputs.env }}"
on:
  workflow_dispatch:
    inputs:
      env:
        default: prod
permissions:
  contents: read
concurrency:
  group: deploy-prod
  cancel-in-progress: true
jobs:
  deploy:
    runs-on: alpine-latest
    environment:
      name: production
      url: https://example.com
    container:
      image: alpine:latest
      options: --user 1000:1000 --workdir /app -e FOO=bar --network none
      volumes:
        - mycache:/data/cache
    steps:
      - uses: actions/setup-go@v5
        with:
          go-version: "1.26"
      - uses: actions/setup-node@v4
        with:
          node-version: "22"
      - id: build
        name: Build with timeout
        timeout-minutes: 5
        continue-on-error: true
        run: echo "ok"
`
	summary, err := InspectWorkflow([]byte(wf), Options{})
	if err != nil {
		t.Fatalf("InspectWorkflow failed: %v", err)
	}
	if summary.RunName != "Deploy ${{ inputs.env }}" {
		t.Errorf("got RunName %q", summary.RunName)
	}
	if summary.Concurrency == nil || summary.Concurrency.Group != "deploy-prod" {
		t.Errorf("expected concurrency group deploy-prod, got %+v", summary.Concurrency)
	}
	if summary.Permissions["contents"] != "read" {
		t.Errorf("expected permissions contents=read, got %+v", summary.Permissions)
	}
	if len(summary.Jobs) != 1 || summary.Jobs[0].Environment != "production" {
		t.Errorf("expected job environment production, got %+v", summary.Jobs)
	}

	st, err := Transpile(context.Background(), []byte(wf), llb.Local("context"), Options{
		SSH: []string{"default"},
	})
	if err != nil {
		t.Fatalf("Transpile failed: %v", err)
	}
	ops := unmarshalOps(t, st)
	var sawUser, sawWorkDir, sawEnvFoo, sawEnvProd, sawNetNone, sawGoCache, sawNodeCache, sawVolCache, sawTimeout, sawOutcome, sawSSH bool
	for _, op := range ops {
		exec := op.GetExec()
		if exec == nil {
			continue
		}
		if exec.Meta.User == "1000:1000" {
			sawUser = true
		}
		if exec.Meta.Cwd == "/app" {
			sawWorkDir = true
		}
		if exec.Network == pb.NetMode_NONE {
			sawNetNone = true
		}
		for _, e := range exec.Meta.Env {
			if e == "FOO=bar" {
				sawEnvFoo = true
			}
			if e == "GITHUB_ENVIRONMENT=production" {
				sawEnvProd = true
			}
		}
		for _, m := range exec.Mounts {
			if m.MountType == pb.MountType_CACHE && m.Dest == "/go/pkg/mod" {
				sawGoCache = true
			}
			if m.MountType == pb.MountType_CACHE && m.Dest == "/root/.npm" {
				sawNodeCache = true
			}
			if m.MountType == pb.MountType_CACHE && m.Dest == "/data/cache" {
				sawVolCache = true
			}
			if m.MountType == pb.MountType_SSH {
				sawSSH = true
			}
		}
		joined := strings.Join(exec.Meta.Args, " ")
		if strings.Contains(joined, "timeout 5m") {
			sawTimeout = true
		}
		if strings.Contains(joined, "/tmp/draxel_steps/build/outcome") {
			sawOutcome = true
		}
	}
	for name, ok := range map[string]bool{
		"user":      sawUser,
		"workdir":   sawWorkDir,
		"FOO=bar":   sawEnvFoo,
		"env_prod":  sawEnvProd,
		"net_none":  sawNetNone,
		"go_cache":  sawGoCache,
		"npm_cache": sawNodeCache,
		"vol_cache": sawVolCache,
		"timeout":   sawTimeout,
		"outcome":   sawOutcome,
		"ssh":       sawSSH,
	} {
		if !ok {
			t.Errorf("expected %s to be set in LLB exec op", name)
		}
	}
}

func TestTranspileArtifactsAndOutputs(t *testing.T) {
	const wf = `
name: ArtOut
on: [push]
jobs:
  build:
    runs-on: alpine-latest
    outputs:
      ver: ${{ steps.s1.outputs.ver }}
    steps:
      - id: s1
        run: echo "ver=2.0" >> "$GITHUB_OUTPUT"
      - uses: actions/upload-artifact@v4
        with:
          name: pkg
          path: dist/bin
  use:
    runs-on: busybox
    needs: [build]
    steps:
      - uses: actions/download-artifact@v4
        with:
          name: pkg
          path: out
      - run: echo "${{ needs.build.outputs.ver }}"
`
	st, err := Transpile(context.Background(), []byte(wf), llb.Local("context"), Options{})
	if err != nil {
		t.Fatalf("Transpile failed: %v", err)
	}
	ops := unmarshalOps(t, st)
	var sawUpload, sawDownload, sawExportOutputs, sawNeedsMount bool
	for _, op := range ops {
		exec := op.GetExec()
		if exec == nil {
			continue
		}
		joined := strings.Join(exec.Meta.Args, " ")
		if strings.Contains(joined, "/tmp/draxel_artifacts/pkg") && strings.Contains(joined, "cp -a") {
			sawUpload = true
		}
		if strings.Contains(joined, "/.draxel/needs/build/tmp/draxel_artifacts/pkg") {
			sawDownload = true
		}
		if strings.Contains(joined, "__draxel_kv /tmp/draxel_steps/s1/outputs ver") {
			sawExportOutputs = true
		}
		if strings.Contains(joined, "__draxel_kv /.draxel/needs/build/tmp/github_output ver") {
			for _, m := range exec.Mounts {
				if m.Dest == "/.draxel/needs/build" && m.Readonly {
					sawNeedsMount = true
				}
			}
		}
	}
	if !sawUpload || !sawDownload || !sawExportOutputs || !sawNeedsMount {
		t.Fatalf("missing expected artifact/output wiring: upload=%v download=%v export=%v needsMount=%v", sawUpload, sawDownload, sawExportOutputs, sawNeedsMount)
	}
}

func TestTriggerFilteringWithWorkflowPattern(t *testing.T) {
	const wf = `
name: Filtered
on:
  push:
    branches: [main, "release/**"]
    paths: ["src/**"]
    paths-ignore: ["src/**/*.md"]
  pull_request:
    types: [opened, synchronize]
jobs:
  build:
    runs-on: alpine-latest
    steps:
      - run: echo "triggered"
`
	parsed, err := ParseWorkflow([]byte(wf))
	if err != nil {
		t.Fatalf("ParseWorkflow failed: %v", err)
	}

	cases := []struct {
		name string
		opts Options
		want bool
	}{
		{"matching branch & path", Options{Event: "push", Branch: "main", ChangedFiles: []string{"src/app.go"}}, true},
		{"matching glob branch", Options{Event: "push", Branch: "release/v1", ChangedFiles: []string{"src/app.go"}}, true},
		{"non-matching branch", Options{Event: "push", Branch: "feature/foo", ChangedFiles: []string{"src/app.go"}}, false},
		{"ignored md path", Options{Event: "push", Branch: "main", ChangedFiles: []string{"src/README.md"}}, false},
		{"non-matching path", Options{Event: "push", Branch: "main", ChangedFiles: []string{"docs/guide.md"}}, false},
		{"matching pr type", Options{Event: "pull_request", EventAction: "opened"}, true},
		{"non-matching pr type", Options{Event: "pull_request", EventAction: "closed"}, false},
		{"unlisted event enforced", Options{Event: "schedule", EnforceTriggers: true}, false},
		{"default no-filter runs", Options{Event: "push"}, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dec, err := ShouldRunWorkflow(parsed, tc.opts)
			if err != nil {
				t.Fatalf("ShouldRunWorkflow error: %v", err)
			}
			if dec.Run != tc.want {
				t.Errorf("got Run=%v (%s), want %v", dec.Run, dec.Reason, tc.want)
			}
		})
	}
}

func TestStepConclusionAndCompositeOutputsAndDockerLifecycle(t *testing.T) {
	files := map[string][]byte{
		".github/actions/comp/action.yml": []byte(`
name: CompOut
description: composite with output
outputs:
  result:
    description: computed result
    value: "computed-ok"
runs:
  using: composite
  steps:
    - shell: sh
      run: echo "hi"
`),
		".github/actions/dock/action.yml": []byte(`
name: DockLife
description: docker action with pre/post
runs:
  using: docker
  image: docker://busybox:latest
  pre-entrypoint: /bin/echo
  entrypoint: /bin/echo
  post-entrypoint: /bin/echo
  args: ["main-run"]
`),
	}
	readFile := func(_ context.Context, name string) ([]byte, error) {
		return files[name], nil
	}

	const wf = `
name: Lifecycle
on: [push]
jobs:
  run:
    runs-on: alpine-latest
    timeout-minutes: 7
    steps:
      - id: soft
        continue-on-error: true
        run: exit 1
      - name: Check conclusion
        run: echo "out=${{ steps.soft.outcome }} conc=${{ steps.soft.conclusion }}"
      - id: c1
        uses: ./.github/actions/comp
      - uses: ./.github/actions/dock
`
	st, err := Transpile(context.Background(), []byte(wf), llb.Local("context"), Options{ReadFile: readFile})
	if err != nil {
		t.Fatalf("Transpile failed: %v", err)
	}
	ops := unmarshalOps(t, st)
	var sawConclusion, sawJobTimeout, sawCompOut, sawPre, sawPost bool
	for _, op := range ops {
		exec := op.GetExec()
		if exec == nil {
			continue
		}
		joined := strings.Join(exec.Meta.Args, " ")
		if strings.Contains(joined, "/tmp/draxel_steps/soft/conclusion") {
			sawConclusion = true
		}
		if strings.Contains(joined, "timeout 7m") {
			sawJobTimeout = true
		}
		if strings.Contains(joined, "/tmp/draxel_steps/c1/outputs") && strings.Contains(joined, "computed-ok") {
			sawCompOut = true
		}
	}
	def, _ := st.Marshal(context.Background())
	for _, m := range def.Metadata {
		if name, ok := m.Description["llb.customname"]; ok {
			if strings.Contains(name, "(pre)") {
				sawPre = true
			}
			if strings.Contains(name, "(post)") {
				sawPost = true
			}
		}
	}
	for k, ok := range map[string]bool{
		"conclusion": sawConclusion,
		"jobTimeout": sawJobTimeout,
		"compOut":    sawCompOut,
		"dockerPre":  sawPre,
		"dockerPost": sawPost,
	} {
		if !ok {
			t.Errorf("expected %s in LLB graph", k)
		}
	}
}

func TestRunsOnMatrixInterpolation(t *testing.T) {
	const wf = `
name: RunsOnMatrix
on: [push]
jobs:
  build:
    runs-on: ${{ matrix.os }}
    strategy:
      matrix:
        os: [alpine-latest, busybox]
    steps:
      - run: echo "${{ matrix.os }}"
`
	st, err := Transpile(context.Background(), []byte(wf), llb.Local("context"), Options{
		DefaultImage: "debian:bookworm",
	})
	if err != nil {
		t.Fatalf("Transpile failed: %v", err)
	}
	ops := unmarshalOps(t, st)
	var sawAlpine, sawBusybox, sawFallback bool
	for _, op := range ops {
		if src := op.GetSource(); src != nil {
			if strings.Contains(src.Identifier, "alpine:latest") {
				sawAlpine = true
			}
			if strings.Contains(src.Identifier, "busybox:latest") {
				sawBusybox = true
			}
			if strings.Contains(src.Identifier, "debian:bookworm") {
				sawFallback = true
			}
		}
	}
	if !sawAlpine || !sawBusybox {
		t.Fatalf("expected alpine and busybox from matrix runs-on, got alpine=%v busybox=%v", sawAlpine, sawBusybox)
	}
	if sawFallback {
		t.Errorf("did not expect fallback default image debian:bookworm")
	}
}

func TestTimeoutPreservesShell(t *testing.T) {
	const wf = `
name: TimeoutShell
on: [push]
jobs:
  run:
    runs-on: alpine-latest
    steps:
      - name: Bash timeout
        shell: bash
        timeout-minutes: 3
        run: echo "hi"
      - name: Python timeout
        shell: python
        timeout-minutes: 2
        run: print("hi")
`
	st, err := Transpile(context.Background(), []byte(wf), llb.Local("context"), Options{})
	if err != nil {
		t.Fatalf("Transpile failed: %v", err)
	}
	ops := unmarshalOps(t, st)
	var sawBash, sawPython bool
	for _, op := range ops {
		if exec := op.GetExec(); exec != nil {
			joined := strings.Join(exec.Meta.Args, " ")
			if strings.Contains(joined, "timeout 3m '/bin/bash'") {
				sawBash = true
			}
			if strings.Contains(joined, "timeout 2m 'python3'") {
				sawPython = true
			}
		}
	}
	if !sawBash || !sawPython {
		t.Fatalf("expected timeout to preserve shell: bash=%v python=%v", sawBash, sawPython)
	}
}

func TestGitHubEnvAndOutputHeredocParser(t *testing.T) {
	const wf = `
name: EnvHeredoc
on: [push]
jobs:
  env:
    runs-on: alpine-latest
    steps:
      - run: echo "ok"
`
	st, err := Transpile(context.Background(), []byte(wf), llb.Local("context"), Options{})
	if err != nil {
		t.Fatalf("Transpile failed: %v", err)
	}
	ops := unmarshalOps(t, st)
	var sawLoader, sawAwk, sawState bool
	for _, op := range ops {
		if exec := op.GetExec(); exec != nil {
			joined := strings.Join(exec.Meta.Args, " ")
			if strings.Contains(joined, "__draxel_load_env /tmp/github_env") {
				sawLoader = true
			}
			if strings.Contains(joined, "awk -v key=") {
				sawAwk = true
			}
			for _, e := range exec.Meta.Env {
				if e == "GITHUB_STATE=/tmp/github_state" {
					sawState = true
				}
			}
		}
	}
	if !sawLoader || !sawAwk || !sawState {
		t.Fatalf("expected POSIX env loader, awk heredoc parser, and GITHUB_STATE: loader=%v awk=%v state=%v", sawLoader, sawAwk, sawState)
	}
}

func TestRuntimeRefsInStepEnvAndWithAndDynamicIf(t *testing.T) {
	const wf = `
name: DynRefs
on: [push]
jobs:
  first:
    runs-on: alpine-latest
    outputs:
      tag: ${{ steps.gen.outputs.tag }}
    steps:
      - id: gen
        run: echo "tag=v9" >> "$GITHUB_OUTPUT"
  second:
    runs-on: alpine-latest
    needs: [first]
    steps:
      - id: check
        continue-on-error: true
        run: exit 1
      - name: Dynamic env and if
        if: steps.check.outcome == 'failure'
        env:
          TAG_FROM_NEED: ${{ needs.first.outputs.tag }}
        run: echo "$TAG_FROM_NEED"
      - name: Docker with runtime ref
        uses: docker://busybox:latest
        with:
          entrypoint: /bin/echo
          args: ${{ needs.first.outputs.tag }}
`
	st, err := Transpile(context.Background(), []byte(wf), llb.Local("context"), Options{})
	if err != nil {
		t.Fatalf("Transpile failed: %v", err)
	}
	ops := unmarshalOps(t, st)
	var sawDynEnv, sawDynIf, sawDockerRef bool
	for _, op := range ops {
		if exec := op.GetExec(); exec != nil {
			joined := strings.Join(exec.Meta.Args, " ")
			if strings.Contains(joined, `export TAG_FROM_NEED="$(__draxel_kv /.draxel/needs/first/tmp/github_output tag)"`) {
				sawDynEnv = true
			}
			if strings.Contains(joined, `if [ "$(cat /tmp/draxel_steps/check/outcome 2>/dev/null || echo skipped)" = "failure" ]; then`) {
				sawDynIf = true
			}
			if strings.Contains(joined, "/bin/echo $(__draxel_kv /.draxel/needs/first/tmp/github_output tag)") {
				sawDockerRef = true
			}
		}
	}
	if !sawDynEnv || !sawDynIf || !sawDockerRef {
		t.Fatalf("missing dynamic refs: dynEnv=%v dynIf=%v dockerRef=%v", sawDynEnv, sawDynIf, sawDockerRef)
	}
}

func TestJobLevelContinueOnErrorAndPlatformContexts(t *testing.T) {
	const wf = `
name: JobCOEAndPlatform
on: [push]
jobs:
  flaky:
    runs-on: alpine-latest
    continue-on-error: true
    steps:
      - run: echo "arch=${{ runner.arch }} os=${{ runner.os }} idx=${{ strategy.job-index }} total=${{ strategy.job-total }}"
      - run: exit 1
`
	st, err := Transpile(context.Background(), []byte(wf), llb.Local("context"), Options{
		Platform: "linux/arm64",
	})
	if err != nil {
		t.Fatalf("Transpile failed: %v", err)
	}
	ops := unmarshalOps(t, st)
	var sawCtx, sawCOE, sawRunnerArchEnv bool
	for _, op := range ops {
		if exec := op.GetExec(); exec != nil {
			joined := strings.Join(exec.Meta.Args, " ")
			if strings.Contains(joined, "arch=ARM64 os=Linux idx=0 total=1") {
				sawCtx = true
			}
			if strings.Contains(joined, "(exit 1) || true") {
				sawCOE = true
			}
			for _, e := range exec.Meta.Env {
				if e == "RUNNER_ARCH=ARM64" {
					sawRunnerArchEnv = true
				}
			}
		}
	}
	if !sawCtx || !sawCOE || !sawRunnerArchEnv {
		t.Fatalf("expected runner.arch/strategy context and job continue-on-error: ctx=%v coe=%v archEnv=%v", sawCtx, sawCOE, sawRunnerArchEnv)
	}
}

func TestParseRemoteRef(t *testing.T) {
	cases := []struct {
		in      string
		wantURL string
		wantSub string
		wantRef string
		wantErr bool
	}{
		{"actions/checkout@v4", "https://github.com/actions/checkout.git", "", "v4", false},
		{"org/repo/sub/action@main", "https://github.com/org/repo.git", "sub/action", "main", false},
		{"org/repo/.github/workflows/ci.yml@v1.2.3", "https://github.com/org/repo.git", ".github/workflows/ci.yml", "v1.2.3", false},
		{"./local/action", "", "", "", true},
		{"docker://busybox:latest", "", "", "", true},
		{"actions/checkout", "", "", "", true},
	}
	for _, tc := range cases {
		got, err := ParseRemoteRef(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("ParseRemoteRef(%q) expected error", tc.in)
			}
			continue
		}
		if err != nil {
			t.Fatalf("ParseRemoteRef(%q) unexpected error: %v", tc.in, err)
		}
		if got.RepoURL != tc.wantURL || got.Subpath != tc.wantSub || got.Ref != tc.wantRef {
			t.Errorf("ParseRemoteRef(%q) = %+v, want url=%s sub=%s ref=%s", tc.in, got, tc.wantURL, tc.wantSub, tc.wantRef)
		}
	}
}

func TestRemoteActionNode24PreMainPostAndDockerfileAction(t *testing.T) {
	remoteFiles := map[string][]byte{
		"https://github.com/acme/jsact.git@v1:action.yml": []byte(`
name: JSAct
description: node24 action with pre/main/post
inputs:
  msg:
    default: hi
runs:
  using: node24
  pre: pre.js
  main: index.js
  post: post.js
`),
	}
	localFiles := map[string][]byte{
		".github/actions/df/action.yml": []byte(`
name: DFAct
description: dockerfile action
runs:
  using: docker
  image: Dockerfile
  args: ["--flag"]
`),
	}
	var builtDockerfile string
	opts := Options{
		ReadFile: func(_ context.Context, name string) ([]byte, error) {
			return localFiles[name], nil
		},
		ResolveRemoteFile: func(_ context.Context, repoURL, ref, filename string) ([]byte, llb.State, error) {
			key := repoURL + "@" + ref + ":" + filename
			dt, ok := remoteFiles[key]
			if !ok {
				t.Fatalf("unexpected remote fetch: %s", key)
			}
			return dt, llb.Git(repoURL, ref), nil
		},
		BuildDockerfile: func(_ context.Context, _ llb.State, actionDir, dockerfile string) (llb.State, *ocispecs.Image, error) {
			builtDockerfile = actionDir + ":" + dockerfile
			return llb.Image("busybox:latest"), &ocispecs.Image{
				Config: ocispecs.ImageConfig{Entrypoint: []string{"/bin/echo"}},
			}, nil
		},
	}

	const wf = `
name: Phase2Actions
on: [push]
jobs:
  run:
    runs-on: alpine-latest
    steps:
      - name: Remote JS action
        uses: acme/jsact@v1
        with:
          msg: hello-node24
      - name: Local Dockerfile action
        uses: ./.github/actions/df
`
	st, err := Transpile(context.Background(), []byte(wf), llb.Local("context"), opts)
	if err != nil {
		t.Fatalf("Transpile failed: %v", err)
	}
	if builtDockerfile != ".github/actions/df:Dockerfile" {
		t.Errorf("expected BuildDockerfile call for .github/actions/df:Dockerfile, got %q", builtDockerfile)
	}
	ops := unmarshalOps(t, st)
	var sawNode24, sawPre, sawMain, sawPost, sawInput, sawDFArg bool
	for _, op := range ops {
		if src := op.GetSource(); src != nil && strings.Contains(src.Identifier, "node:24-alpine") {
			sawNode24 = true
		}
		if exec := op.GetExec(); exec != nil {
			joined := strings.Join(exec.Meta.Args, " ")
			if strings.Contains(joined, "/.draxel/action/pre.js") && strings.Contains(joined, "node -e") {
				sawPre = true
			}
			if strings.Contains(joined, "/.draxel/action/index.js") && strings.Contains(joined, "node -e") {
				sawMain = true
			}
			if strings.Contains(joined, "/.draxel/action/post.js") && strings.Contains(joined, "node -e") {
				sawPost = true
			}
			if strings.Contains(joined, "--flag") {
				sawDFArg = true
			}
			for _, e := range exec.Meta.Env {
				if e == "INPUT_MSG=hello-node24" {
					sawInput = true
				}
			}
		}
	}
	for k, ok := range map[string]bool{
		"node24": sawNode24,
		"pre":    sawPre,
		"main":   sawMain,
		"post":   sawPost,
		"input":  sawInput,
		"dfArg":  sawDFArg,
	} {
		if !ok {
			t.Errorf("expected %s in LLB graph", k)
		}
	}
}

func TestRemoteReusableWorkflowOutputsAndRequiredSecrets(t *testing.T) {
	remoteWF := []byte(`
name: RemoteSub
on:
  workflow_call:
    outputs:
      built_ver:
        value: ${{ jobs.compile.outputs.ver }}
    secrets:
      DEPLOY_TOKEN:
        required: true
jobs:
  compile:
    runs-on: alpine-latest
    outputs:
      ver: ${{ steps.s.outputs.ver }}
    steps:
      - id: s
        run: echo "ver=9.9.9" >> "$GITHUB_OUTPUT"
`)
	opts := Options{
		ResolveRemoteFile: func(_ context.Context, repoURL, ref, filename string) ([]byte, llb.State, error) {
			return remoteWF, llb.Git(repoURL, ref), nil
		},
	}

	const wfMissingSecret = `
name: CallerMissing
on: [push]
jobs:
  call:
    uses: acme/shared/.github/workflows/sub.yml@v2
`
	if _, err := Transpile(context.Background(), []byte(wfMissingSecret), llb.Local("context"), opts); err == nil {
		t.Fatalf("expected error when required workflow_call secret is missing")
	}

	const wfWithSecret = `
name: CallerOK
on: [push]
jobs:
  call:
    uses: acme/shared/.github/workflows/sub.yml@v2
    secrets:
      DEPLOY_TOKEN: ${{ secrets.DEPLOY_TOKEN }}
  after:
    runs-on: alpine-latest
    needs: [call]
    steps:
      - run: echo "${{ needs.call.outputs.built_ver }}"
`
	st, err := Transpile(context.Background(), []byte(wfWithSecret), llb.Local("context"), opts)
	if err != nil {
		t.Fatalf("Transpile failed: %v", err)
	}
	ops := unmarshalOps(t, st)
	var sawWCOOut bool
	for _, op := range ops {
		if exec := op.GetExec(); exec != nil {
			joined := strings.Join(exec.Meta.Args, " ")
			if strings.Contains(joined, "/draxel-out/compile/github_output") && strings.Contains(joined, "built_ver") {
				sawWCOOut = true
			}
		}
	}
	if !sawWCOOut {
		t.Errorf("expected workflow_call.outputs emission for built_ver")
	}
}

func TestDynamicMatrixFromJSON(t *testing.T) {
	const wf = `
name: DynMatrix
on:
  workflow_dispatch:
    inputs:
      targets:
        default: '["one","two","three"]'
jobs:
  build:
    runs-on: alpine-latest
    strategy:
      matrix:
        target: ${{ fromJSON(inputs.targets) }}
    steps:
      - name: Run ${{ matrix.target }}
        run: echo "${{ matrix.target }}"
`
	st, err := Transpile(context.Background(), []byte(wf), llb.Local("context"), Options{})
	if err != nil {
		t.Fatalf("Transpile failed: %v", err)
	}
	def, err := st.Marshal(context.Background())
	if err != nil {
		t.Fatalf("Marshal failed: %v", err)
	}
	raw, _ := json.Marshal(def.Metadata)
	s := string(raw)
	for _, want := range []string{"Run one", "Run two", "Run three"} {
		if !strings.Contains(s, want) {
			t.Errorf("expected dynamic matrix step %q in LLB metadata", want)
		}
	}
}

func TestHashFilesRunNameAndEventPath(t *testing.T) {
	const wf = `
name: HashAndEvent
run-name: "Run for ${{ inputs.env }}"
on:
  workflow_dispatch:
    inputs:
      env:
        default: staging
jobs:
  check:
    runs-on: alpine-latest
    steps:
      - run: echo "hash=${{ hashFiles('go.mod') }}"
`
	st, err := Transpile(context.Background(), []byte(wf), llb.Local("context"), Options{
		EventJSON: `{"custom":true}`,
		ReadFile: func(_ context.Context, name string) ([]byte, error) {
			if name == "go.mod" {
				return []byte("module example.com/test\n"), nil
			}
			return nil, context.DeadlineExceeded
		},
	})
	if err != nil {
		t.Fatalf("Transpile failed: %v", err)
	}
	ops := unmarshalOps(t, st)
	var sawHash, sawRunName, sawEventPath, sawMkfile bool
	for _, op := range ops {
		if fileOp := op.GetFile(); fileOp != nil {
			for _, a := range fileOp.Actions {
				if mk := a.GetMkfile(); mk != nil && mk.Path == "/tmp/github_event.json" && strings.Contains(string(mk.Data), `"custom":true`) {
					sawMkfile = true
				}
			}
		}
		if exec := op.GetExec(); exec != nil {
			joined := strings.Join(exec.Meta.Args, " ")
			if strings.Contains(joined, "hash=") && !strings.Contains(joined, "hash=${{") {
				sawHash = true
			}
			for _, e := range exec.Meta.Env {
				if e == "GITHUB_RUN_NAME=Run for staging" {
					sawRunName = true
				}
				if e == "GITHUB_EVENT_PATH=/tmp/github_event.json" {
					sawEventPath = true
				}
			}
		}
	}
	for k, ok := range map[string]bool{
		"hash":      sawHash,
		"runName":   sawRunName,
		"eventPath": sawEventPath,
		"mkfile":    sawMkfile,
	} {
		if !ok {
			t.Errorf("expected %s in LLB graph", k)
		}
	}
}

func TestSetupToolchainsArtifactGlobsAndLintLines(t *testing.T) {
	const wf = `
name: ToolchainsAndGlobs
on: [push]
concurrency:
  group: test-group
jobs:
  build:
    runs-on: alpine-latest
    steps:
      - uses: actions/setup-go@v5
        with:
          go-version: "1.24"
      - uses: actions/upload-artifact@v4
        with:
          name: logs
          path: "logs/*.log"
          if-no-files-found: error
`
	summary, err := InspectWorkflow([]byte(wf), Options{})
	if err != nil {
		t.Fatalf("InspectWorkflow failed: %v", err)
	}
	if len(summary.LintWarnings) == 0 || summary.LintWarnings[0].Line <= 0 {
		t.Fatalf("expected lint warning with positive YAML line number, got %+v", summary.LintWarnings)
	}

	st, err := Transpile(context.Background(), []byte(wf), llb.Local("context"), Options{
		SetupToolchains: true,
		Platform:        "linux/arm64",
	})
	if err != nil {
		t.Fatalf("Transpile failed: %v", err)
	}
	ops := unmarshalOps(t, st)
	var sawGoImg, sawGlob, sawIfNoFiles bool
	for _, op := range ops {
		if src := op.GetSource(); src != nil && strings.Contains(src.Identifier, "golang:1.24-alpine") {
			sawGoImg = true
		}
		if exec := op.GetExec(); exec != nil {
			joined := strings.Join(exec.Meta.Args, " ")
			if strings.Contains(joined, "for _m in /workspace/logs/*.log") {
				sawGlob = true
			}
			if strings.Contains(joined, "no files found for artifact logs") {
				sawIfNoFiles = true
			}
		}
	}
	for k, ok := range map[string]bool{
		"goImg":      sawGoImg,
		"glob":       sawGlob,
		"ifNoFiles":  sawIfNoFiles,
	} {
		if !ok {
			t.Errorf("expected %s in LLB graph", k)
		}
	}
}

func TestInferToolkitOpsAndNodeToolkitMounts(t *testing.T) {
	spec := &ActionSpec{Using: "node20", Main: "index.js"}
	caps := InferToolkitOps(spec, []byte(`
		const core = require('@actions/core');
		const cache = require('@actions/cache');
		const { DefaultArtifactClient } = require('@actions/artifact');
		const tc = require('@actions/tool-cache');
	`))
	if !caps.UsesCore || !caps.UsesCache || !caps.UsesArtifact || !caps.UsesToolCache {
		t.Fatalf("expected all toolkit capabilities inferred, got %+v", caps)
	}

	const wf = `
name: ToolkitMounts
on: [push]
jobs:
  producer:
    runs-on: alpine-latest
    steps:
      - run: echo ok
  consumer:
    runs-on: alpine-latest
    needs: [producer]
    steps:
      - uses: ./.github/actions/tk
`
	st, err := Transpile(context.Background(), []byte(wf), llb.Local("context"), Options{
		ReadFile: func(_ context.Context, name string) ([]byte, error) {
			return []byte("name: TK\nruns:\n  using: node20\n  main: index.js\n"), nil
		},
	})
	if err != nil {
		t.Fatalf("Transpile failed: %v", err)
	}
	ops := unmarshalOps(t, st)
	var sawCacheMount, sawToolCacheMount, sawNeedsMount, sawShim bool
	for _, op := range ops {
		exec := op.GetExec()
		if exec == nil {
			continue
		}
		for _, m := range exec.Mounts {
			if m.MountType == pb.MountType_CACHE && m.Dest == draxelToolkitCacheDir {
				sawCacheMount = true
			}
			if m.MountType == pb.MountType_CACHE && m.Dest == draxelToolCacheDir {
				sawToolCacheMount = true
			}
			if m.Dest == "/.draxel/needs/producer" && m.Readonly {
				sawNeedsMount = true
			}
		}
		joined := strings.Join(exec.Meta.Args, " ")
		if strings.Contains(joined, "draxelCacheModule") && strings.Contains(joined, "draxelArtifactModule") && strings.Contains(joined, "resolveDraxelRefs") {
			sawShim = true
		}
	}
	for k, ok := range map[string]bool{
		"cacheMount":     sawCacheMount,
		"toolCacheMount": sawToolCacheMount,
		"needsMount":     sawNeedsMount,
		"toolkitShim":    sawShim,
	} {
		if !ok {
			t.Errorf("expected %s in JS action LLB op", k)
		}
	}
}
