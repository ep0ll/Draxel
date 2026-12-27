package transpiler

import (
	"context"
	"strings"

	"github.com/moby/buildkit/client/llb"
	"github.com/nektos/act/pkg/model"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
)

const (
	// DefaultWorkspaceDir is the container directory where the repo is checked out.
	DefaultWorkspaceDir = "/workspace"

	// DefaultRunnerImage is used when a job's runs-on label has no explicit mapping
	// and no container.image is specified.
	DefaultRunnerImage = "ubuntu:24.04"
)

// ReadFileFunc reads a file relative to the workflow source context (e.g., for
// local composite/docker actions and local reusable workflows).
type ReadFileFunc func(ctx context.Context, filename string) ([]byte, error)

// ResolveRemoteFileFunc fetches a remote git repository via BuildKit llb.Git,
// reads filename inside it, and returns both the file contents and the repo LLB state.
type ResolveRemoteFileFunc func(ctx context.Context, repoURL, ref, filename string) ([]byte, llb.State, error)

// BuildDockerfileFunc compiles an action's Dockerfile into an LLB State using
// BuildKit's native dockerfile.v0 frontend (zero Docker CLI), returning the
// built state and optional OCI image config (for Entrypoint / Cmd).
type BuildDockerfileFunc func(ctx context.Context, srcState llb.State, actionDir, dockerfile string) (llb.State, *ocispecs.Image, error)

// CacheMountSpec describes a BuildKit persistent cache mount attached by
// an `actions/cache` step.
type CacheMountSpec struct {
	ID   string
	Path string
}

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

	// Vars holds repository variables passed via --build-arg VAR_FOO=bar.
	Vars map[string]string

	// Inputs holds workflow_dispatch / workflow_call inputs passed via --build-arg INPUT_FOO=bar.
	Inputs map[string]string

	// BuildArgs holds all raw build-arg key/value pairs.
	BuildArgs map[string]string

	// RunnerImageMap maps GitHub Actions runs-on labels to container images.
	RunnerImageMap map[string]string

	// Strict enables act's strict YAML schema validation.
	Strict bool

	// ReadFile resolves local actions (./...) and local reusable workflows.
	ReadFile ReadFileFunc

	// ResolveRemoteFile resolves remote actions (owner/repo@ref) and remote
	// reusable workflows via BuildKit llb.Git.
	ResolveRemoteFile ResolveRemoteFileFunc

	// BuildDockerfile compiles local/remote Docker actions whose `runs.image`
	// points to a Dockerfile using BuildKit's dockerfile.v0 frontend.
	BuildDockerfile BuildDockerfileFunc

	// MetaResolver resolves OCI image configs directly through BuildKit
	// (via sourceresolver.NewImageMetaResolver(client)).
	MetaResolver llb.ImageMetaResolver

	// GitHubContext overrides the synthesized `github.*` expression context.
	GitHubContext *model.GithubContext

	// SSH lists BuildKit SSH agent socket IDs to forward into run steps
	// (configured via --build-arg DRAXEL_SSH=default or opt "ssh").
	SSH []string

	// NetworkMode overrides BuildKit network mode ("none", "host", "sandbox").
	NetworkMode string

	// Platform is the target OCI platform (e.g. "linux/amd64", "linux/arm64"),
	// used to populate `runner.arch` / `runner.os` and forward llb.Platform.
	Platform string

	// SetupToolchains enables copying requested toolchains (Go/Node/Python)
	// from official OCI images when actions/setup-* is used.
	SetupToolchains bool

	// ResolveDigest pins resolved image references to immutable digests via
	// llb.ResolveDigest(true).
	ResolveDigest bool

	// EventJSON holds an optional raw GitHub event payload JSON materialized
	// to /tmp/github_event.json and exposed via GITHUB_EVENT_PATH.
	EventJSON string

	// EnforceTriggers enables `on.<event>` trigger matching via act/pkg/workflowpattern.
	// Also enabled automatically when Branch, Tag, ChangedFiles, or EventAction is set.
	EnforceTriggers bool

	// Branch, Tag, ChangedFiles, and EventAction are used to evaluate `on.<event>`
	// filters (branches, branches-ignore, tags, tags-ignore, paths, paths-ignore, types).
	Branch       string
	Tag          string
	ChangedFiles []string
	EventAction  string

	// initialDeps attaches upstream LLB states as barriers before every root job
	// (used when invoking a reusable workflow with job-level `needs`).
	initialDeps map[string]llb.State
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
		"alpine-latest": "alpine:latest",
		"busybox":       "busybox:latest",
	}
}

// OptionsFromBuildOpts extracts transpiler Options from BuildKit BuildOpts.Opts.
func OptionsFromBuildOpts(opts map[string]string) Options {
	o := Options{
		Event:          opts["event"],
		TargetJob:      opts["target"],
		DefaultImage:   opts["build-arg:DRAXEL_DEFAULT_IMAGE"],
		WorkspaceDir:   opts["build-arg:DRAXEL_WORKSPACE"],
		NetworkMode:    opts["build-arg:DRAXEL_NETWORK"],
		Platform:       opts["platform"],
		EventJSON:      opts["build-arg:GITHUB_EVENT_JSON"],
		Branch:         opts["build-arg:DRAXEL_BRANCH"],
		Tag:            opts["build-arg:DRAXEL_TAG"],
		EventAction:    opts["build-arg:DRAXEL_EVENT_ACTION"],
		Env:            make(map[string]string),
		Vars:           make(map[string]string),
		Inputs:         make(map[string]string),
		BuildArgs:      make(map[string]string),
		RunnerImageMap: DefaultRunnerImages(),
	}
	if strings.EqualFold(opts["build-arg:DRAXEL_SETUP_TOOLCHAINS"], "true") {
		o.SetupToolchains = true
	}
	if strings.EqualFold(opts["build-arg:DRAXEL_RESOLVE_DIGEST"], "true") {
		o.ResolveDigest = true
	}
	if strings.EqualFold(opts["build-arg:DRAXEL_ENFORCE_TRIGGERS"], "true") {
		o.EnforceTriggers = true
	}
	if files := opts["build-arg:DRAXEL_CHANGED_FILES"]; files != "" {
		for _, f := range strings.Split(files, ",") {
			if trimmed := strings.TrimSpace(f); trimmed != "" {
				o.ChangedFiles = append(o.ChangedFiles, trimmed)
			}
		}
	}
	if sshRaw := opts["build-arg:DRAXEL_SSH"]; sshRaw != "" {
		for _, id := range strings.Split(sshRaw, ",") {
			if trimmed := strings.TrimSpace(id); trimmed != "" {
				o.SSH = append(o.SSH, trimmed)
			}
		}
	}
	if opts["build-arg:GITHUB_REPOSITORY"] != "" || opts["build-arg:GITHUB_REF"] != "" || opts["build-arg:GITHUB_SHA"] != "" || opts["build-arg:GITHUB_ACTOR"] != "" {
		o.GitHubContext = &model.GithubContext{
			EventName:  o.Event,
			Repository: opts["build-arg:GITHUB_REPOSITORY"],
			Ref:        opts["build-arg:GITHUB_REF"],
			Sha:        opts["build-arg:GITHUB_SHA"],
			Actor:      opts["build-arg:GITHUB_ACTOR"],
			Workspace:  o.WorkspaceDir,
		}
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
	if strings.EqualFold(opts["build-arg:DRAXEL_STRICT"], "true") {
		o.Strict = true
	}

	for k, v := range opts {
		switch {
		case strings.HasPrefix(k, "build-arg:INPUT_"):
			o.Inputs[strings.TrimPrefix(k, "build-arg:INPUT_")] = v
		case strings.HasPrefix(k, "build-arg:ENV_"):
			o.Env[strings.TrimPrefix(k, "build-arg:ENV_")] = v
		case strings.HasPrefix(k, "build-arg:VAR_"):
			o.Vars[strings.TrimPrefix(k, "build-arg:VAR_")] = v
		case strings.HasPrefix(k, "build-arg:RUNNER_"):
			label := strings.ToLower(strings.ReplaceAll(strings.TrimPrefix(k, "build-arg:RUNNER_"), "_", "-"))
			o.RunnerImageMap[label] = v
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
