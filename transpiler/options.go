package transpiler

import "strings"

const (
	// DefaultWorkspaceDir is the container directory where the repo is checked out.
	DefaultWorkspaceDir = "/workspace"

	// DefaultRunnerImage is used when a job's runs-on label has no explicit mapping
	// and no container.image is specified.
	DefaultRunnerImage = "ubuntu:24.04"
)

// Options configures how a GitHub Actions workflow is transpiled into BuildKit LLB.
type Options struct {
	// WorkflowPath is the relative path of the workflow file (used for diagnostics).
	WorkflowPath string

	// Event is the GitHub event name to plan (e.g., "push", "pull_request").
	// Defaults to "push".
	Event string

	// TargetJob restricts the output LLB graph to a single job (and its needs).
	// Mapped from BuildKit's --target / opt "target".
	TargetJob string

	// DefaultImage overrides DefaultRunnerImage when no container.image is set.
	DefaultImage string

	// WorkspaceDir is the working directory inside job containers.
	WorkspaceDir string

	// Secrets lists secret IDs passed via BuildKit (--secret id=NAME).
	// Any `${{ secrets.NAME }}` reference in a step is also automatically mounted.
	Secrets []string

	// Env holds extra environment variables passed via --build-arg ENV_FOO=bar.
	Env map[string]string

	// Inputs holds workflow_dispatch inputs passed via --build-arg INPUT_FOO=bar.
	Inputs map[string]string

	// BuildArgs holds all raw build-arg key/value pairs.
	BuildArgs map[string]string

	// RunnerImageMap maps GitHub Actions runs-on labels to container images.
	RunnerImageMap map[string]string
}

// DefaultRunnerImages returns standard mappings from GitHub-hosted runner labels
// to OCI container images.
func DefaultRunnerImages() map[string]string {
	return map[string]string{
		"ubuntu-latest": "ubuntu:24.04",
		"ubuntu-24.04":  "ubuntu:24.04",
		"ubuntu-22.04":  "ubuntu:22.04",
		"ubuntu-20.04":  "ubuntu:20.04",
		"debian-latest": "debian:bookworm",
		"alpine-latest": "alpine:3.21",
	}
}

// OptionsFromBuildOpts extracts transpiler Options from BuildKit BuildOpts.Opts.
func OptionsFromBuildOpts(opts map[string]string) Options {
	o := Options{
		Event:          opts["event"],
		TargetJob:      opts["target"],
		DefaultImage:   opts["build-arg:DRAXEL_DEFAULT_IMAGE"],
		WorkspaceDir:   opts["build-arg:DRAXEL_WORKSPACE"],
		Env:            make(map[string]string),
		Inputs:         make(map[string]string),
		BuildArgs:      make(map[string]string),
		RunnerImageMap: DefaultRunnerImages(),
	}
	if o.Event == "" {
		o.Event = "push"
	}
	if o.DefaultImage == "" {
		o.DefaultImage = DefaultRunnerImage
	}
	if o.WorkspaceDir == "" {
		o.WorkspaceDir = DefaultWorkspaceDir
	}

	for k, v := range opts {
		switch {
		case strings.HasPrefix(k, "build-arg:INPUT_"):
			o.Inputs[strings.TrimPrefix(k, "build-arg:INPUT_")] = v
		case strings.HasPrefix(k, "build-arg:ENV_"):
			o.Env[strings.TrimPrefix(k, "build-arg:ENV_")] = v
		case strings.HasPrefix(k, "build-arg:"):
			o.BuildArgs[strings.TrimPrefix(k, "build-arg:")] = v
		case k == "secrets":
			for _, id := range strings.Split(v, ",") {
				if trimmed := strings.TrimSpace(id); trimmed != "" {
					o.Secrets = append(o.Secrets, trimmed)
				}
			}
		}
	}

	return o
}
