package transpiler

import (
	"context"
	"testing"

	"github.com/moby/buildkit/client/llb"
)

func TestTranspileBasicWorkflow(t *testing.T) {
	const wf = `
name: CI
on: [push]
env:
  GO_VERSION: "1.24"
jobs:
  lint:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v4
      - name: Lint
        run: echo "linting with ${{ env.GO_VERSION }}"
  test:
    runs-on: ubuntu-latest
    needs: [lint]
    steps:
      - uses: actions/checkout@v4
      - name: Test
        run: echo "testing with $API_TOKEN"
        env:
          API_TOKEN: ${{ secrets.API_TOKEN }}
`
	ctx := context.Background()
	st, err := Transpile(ctx, []byte(wf), llb.Local("context"), Options{
		Event: "push",
	})
	if err != nil {
		t.Fatalf("Transpile failed: %v", err)
	}
	def, err := st.Marshal(ctx)
	if err != nil {
		t.Fatalf("Marshal failed: %v", err)
	}
	if len(def.Def) == 0 {
		t.Fatalf("expected non-empty LLB definition")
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
      - run: echo "build"
  deploy:
    runs-on: alpine-latest
    needs: [build]
    steps:
      - run: echo "deploy"
`
	ctx := context.Background()
	st, err := Transpile(ctx, []byte(wf), llb.Local("context"), Options{
		TargetJob: "build",
	})
	if err != nil {
		t.Fatalf("Transpile target build failed: %v", err)
	}
	def, err := st.Marshal(ctx)
	if err != nil {
		t.Fatalf("Marshal failed: %v", err)
	}
	if len(def.Def) == 0 {
		t.Fatalf("expected non-empty LLB definition for target build")
	}
}
