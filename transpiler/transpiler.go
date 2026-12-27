package transpiler

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/moby/buildkit/client/llb"
	"github.com/moby/buildkit/client/llb/sourceresolver"
	"github.com/moby/buildkit/solver/pb"
	"github.com/nektos/act/pkg/exprparser"
	"github.com/nektos/act/pkg/model"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
	"gopkg.in/yaml.v3"
)

var (
	secretRefPattern      = regexp.MustCompile(`\$\{\{\s*secrets\.([A-Za-z0-9_]+)\s*\}\}`)
	stepOutputRefPattern  = regexp.MustCompile(`\$\{\{\s*steps\.([A-Za-z0-9_-]+)\.outputs\.([A-Za-z0-9_-]+)\s*\}\}`)
	stepOutcomePattern    = regexp.MustCompile(`\$\{\{\s*steps\.([A-Za-z0-9_-]+)\.outcome\s*\}\}`)
	stepConclusionPattern = regexp.MustCompile(`\$\{\{\s*steps\.([A-Za-z0-9_-]+)\.conclusion\s*\}\}`)
	needsOutputPattern    = regexp.MustCompile(`\$\{\{\s*needs\.([A-Za-z0-9_-]+)\.outputs\.([A-Za-z0-9_-]+)\s*\}\}`)
	exprRefPattern        = regexp.MustCompile(`\$\{\{\s*(.*?)\s*\}\}`)
	decodeNodeMu          sync.Mutex
)

// WorkflowSummary contains inspected metadata for BuildKit subrequests
// (targets, outline, lint).
type WorkflowSummary struct {
	Name        string
	RunName     string
	Events      []string
	Concurrency *ConcurrencySpec
	Permissions map[string]string
	Jobs        []JobSummary
	Secrets     []string
	Inputs      map[string]string
	CacheMounts []CacheMountSpec
	Warnings    []string
}

// JobSummary summarizes a single job in a workflow.
type JobSummary struct {
	ID          string
	Name        string
	Image       string
	Needs       []string
	Uses        string
	Environment string
	Description string
}

// Result holds the transpiled LLB state plus optional resolved image metadata.
type Result struct {
	State       llb.State
	ImageConfig *ocispecs.Image
	JobID       string
	Image       string
}

// withDecodeGuard intercepts act's global OnDecodeNodeError hook so malformed
// YAML nodes return Go errors instead of calling log.Fatalf.
func withDecodeGuard(fn func() error) error {
	var decodeErr error
	decodeNodeMu.Lock()
	prev := model.OnDecodeNodeError
	model.OnDecodeNodeError = func(node yaml.Node, out any, err error) {
		decodeErr = fmt.Errorf("failed to decode YAML node at line %d into %T: %w", node.Line, out, err)
	}
	err := fn()
	model.OnDecodeNodeError = prev
	decodeNodeMu.Unlock()
	if err != nil {
		return err
	}
	return decodeErr
}

// ParseWorkflow parses a GitHub Actions workflow YAML document using act's model.
func ParseWorkflow(data []byte) (*model.Workflow, error) {
	return ParseWorkflowStrict(data, false)
}

// ParseWorkflowStrict parses a workflow YAML document with optional strict schema checks.
func ParseWorkflowStrict(data []byte, strict bool) (*model.Workflow, error) {
	var wf *model.Workflow
	err := withDecodeGuard(func() error {
		var rErr error
		wf, rErr = model.ReadWorkflow(bytes.NewReader(data), strict)
		return rErr
	})
	if err != nil {
		return nil, fmt.Errorf("failed to parse workflow YAML: %w", err)
	}
	if wf == nil {
		return nil, fmt.Errorf("workflow YAML is empty")
	}
	return wf, nil
}

// InspectWorkflow parses and inspects a workflow for BuildKit targets/outline/lint subrequests.
func InspectWorkflow(data []byte, opts Options) (*WorkflowSummary, error) {
	wf, err := ParseWorkflowStrict(data, opts.Strict)
	if err != nil {
		return nil, err
	}
	normalizeOptions(&opts)
	meta, _ := ParseWorkflowMeta(data)

	summary := &WorkflowSummary{
		Name:   wf.Name,
		Events: sortedEvents(wf),
		Inputs: collectWorkflowInputs(wf, nil),
	}
	if meta != nil {
		summary.RunName = meta.RunName
		summary.Concurrency = meta.Concurrency
		summary.Permissions = meta.Permissions
		if meta.Concurrency != nil {
			summary.Warnings = append(summary.Warnings, fmt.Sprintf("workflow concurrency group %q is metadata-only in pure BuildKit LLB", meta.Concurrency.Group))
		}
	}

	secretSet := make(map[string]bool)
	for _, id := range sortedJobIDs(wf) {
		job := wf.GetJob(id)
		if job == nil {
			continue
		}
		img := resolveJobImage(job, opts)
		needs := job.Needs()
		desc := job.Name
		if desc == "" {
			desc = id
		}
		if len(needs) > 0 {
			desc = fmt.Sprintf("%s (needs: %s)", desc, strings.Join(needs, ", "))
		}
		envName := ""
		if meta != nil {
			if jm, ok := meta.Jobs[id]; ok && jm.Environment != nil {
				envName = jm.Environment.Name
				desc = fmt.Sprintf("%s [env: %s]", desc, envName)
			}
		}
		summary.Jobs = append(summary.Jobs, JobSummary{
			ID:          id,
			Name:        job.Name,
			Image:       img,
			Needs:       needs,
			Uses:        job.Uses,
			Environment: envName,
			Description: desc,
		})

		if len(job.Services) > 0 {
			summary.Warnings = append(summary.Warnings, fmt.Sprintf("job %q declares services which are not started as sidecar daemons in pure LLB", id))
		}
		if c := job.Container(); c != nil && len(c.Ports) > 0 {
			summary.Warnings = append(summary.Warnings, fmt.Sprintf("job %q declares container.ports which are metadata-only in pure BuildKit LLB", id))
		}
		if job.Strategy != nil && job.Strategy.MaxParallelString != "" {
			summary.Warnings = append(summary.Warnings, fmt.Sprintf("job %q sets strategy.max-parallel=%s (BuildKit controls scheduling concurrency)", id, job.Strategy.MaxParallelString))
		}

		for _, s := range job.Steps {
			if s == nil {
				continue
			}
			for _, sec := range extractSecretRefs(s.Run) {
				secretSet[sec] = true
			}
			for _, v := range safeStepEnv(s) {
				for _, sec := range extractSecretRefs(v) {
					secretSet[sec] = true
				}
			}
			for _, v := range s.With {
				for _, sec := range extractSecretRefs(v) {
					secretSet[sec] = true
				}
			}
			if isCacheAction(s.Uses) {
				if p := s.With["path"]; p != "" {
					key := s.With["key"]
					if key == "" {
						key = "draxel-cache"
					}
					summary.CacheMounts = append(summary.CacheMounts, CacheMountSpec{
						ID:   sanitizeCacheID(id, key, p),
						Path: p,
					})
				}
			}
		}
	}

	for s := range secretSet {
		summary.Secrets = append(summary.Secrets, s)
	}
	sort.Strings(summary.Secrets)
	return summary, nil
}

// Transpile converts a GitHub Actions workflow YAML file into a BuildKit LLB State.
func Transpile(ctx context.Context, data []byte, srcState llb.State, opts Options) (llb.State, error) {
	res, err := TranspileWithResult(ctx, data, srcState, opts)
	if err != nil {
		return llb.Scratch(), err
	}
	return res.State, nil
}

// TranspileWithResult converts a GitHub Actions workflow YAML file into a BuildKit LLB State
// along with optional resolved OCI image metadata (when targeting a single job and MetaResolver is set).
func TranspileWithResult(ctx context.Context, data []byte, srcState llb.State, opts Options) (*Result, error) {
	wf, err := ParseWorkflowStrict(data, opts.Strict)
	if err != nil {
		return nil, err
	}
	normalizeOptions(&opts)
	meta, _ := ParseWorkflowMeta(data)

	// Evaluate `on.<event>` trigger filters using act/pkg/workflowpattern.
	if decision, err := ShouldRunWorkflow(wf, opts); err != nil {
		return nil, err
	} else if !decision.Run {
		st := llb.Image(opts.DefaultImage, withMetaOpts(opts, fmt.Sprintf("[draxel] skip (%s)", opts.Event))...).Run(
			llb.Args([]string{"/bin/sh", "-c", fmt.Sprintf("echo %q", "draxel: workflow skipped: "+decision.Reason)}),
			llb.WithCustomName(fmt.Sprintf("[draxel] skipped (%s)", decision.Reason)),
		).Root()
		return &Result{State: st, Image: opts.DefaultImage}, nil
	}

	opts.Inputs = collectWorkflowInputs(wf, opts.Inputs)

	stages, err := orderJobStages(wf, opts.TargetJob)
	if err != nil {
		return nil, err
	}
	if len(stages) == 0 {
		return nil, fmt.Errorf("workflow contains no runnable jobs")
	}

	jobStates := make(map[string]llb.State, len(wf.Jobs))
	jobImages := make(map[string]string, len(wf.Jobs))
	hasDependents := make(map[string]bool, len(wf.Jobs))
	for _, j := range wf.Jobs {
		if j == nil {
			continue
		}
		for _, dep := range j.Needs() {
			hasDependents[dep] = true
		}
	}

	for _, stage := range stages {
		for _, jobID := range stage {
			job := wf.GetJob(jobID)
			if job == nil {
				continue
			}

			jt, jtErr := job.Type()
			if jtErr != nil {
				return nil, fmt.Errorf("job %q: %w", jobID, jtErr)
			}

			if jt == model.JobTypeReusableWorkflowLocal {
				res, err := transpileReusableWorkflow(ctx, wf, jobID, job, srcState, jobStates, opts)
				if err != nil {
					return nil, fmt.Errorf("job %q (reusable workflow %s): %w", jobID, job.Uses, err)
				}
				jobStates[jobID] = res.State
				jobImages[jobID] = res.Image
				continue
			}

			matrices, err := getJobMatrixes(job)
			if err != nil {
				return nil, fmt.Errorf("job %q: invalid matrix: %w", jobID, err)
			}

			variantStates := make([]llb.State, 0, len(matrices))
			variantNames := make([]string, 0, len(matrices))
			primaryImage := ""

			for idx, matrix := range matrices {
				label := jobID
				if len(matrices) > 1 {
					label = fmt.Sprintf("%s[%d]", jobID, idx+1)
				}
				st, img, err := transpileJob(ctx, wf, meta, label, job, matrix, srcState, jobStates, opts)
				if err != nil {
					return nil, fmt.Errorf("job %q: %w", label, err)
				}
				if primaryImage == "" {
					primaryImage = img
				}
				variantStates = append(variantStates, st)
				variantNames = append(variantNames, label)
			}

			var finalJobState llb.State
			if len(variantStates) == 1 {
				finalJobState = variantStates[0]
			} else {
				aggImg := primaryImage
				if aggImg == "" {
					aggImg = opts.DefaultImage
				}
				finalJobState = aggregateParallelStates(aggImg, jobID, variantNames, variantStates, opts)
			}

			jobStates[jobID] = finalJobState
			jobImages[jobID] = primaryImage
		}
	}

	if opts.TargetJob != "" {
		st, ok := jobStates[opts.TargetJob]
		if !ok {
			return nil, fmt.Errorf("target job %q not found", opts.TargetJob)
		}
		img := jobImages[opts.TargetJob]
		return &Result{
			State:       st,
			ImageConfig: resolveOCIImageConfig(ctx, opts.MetaResolver, img),
			JobID:       opts.TargetJob,
			Image:       img,
		}, nil
	}

	var leafIDs []string
	for id := range jobStates {
		if !hasDependents[id] {
			leafIDs = append(leafIDs, id)
		}
	}
	sort.Strings(leafIDs)
	leafStates := make([]llb.State, 0, len(leafIDs))
	for _, id := range leafIDs {
		leafStates = append(leafStates, jobStates[id])
	}

	if len(leafStates) == 1 {
		img := jobImages[leafIDs[0]]
		return &Result{
			State:       leafStates[0],
			ImageConfig: resolveOCIImageConfig(ctx, opts.MetaResolver, img),
			JobID:       leafIDs[0],
			Image:       img,
		}, nil
	}

	aggImage := opts.DefaultImage
	if len(leafIDs) > 0 && jobImages[leafIDs[0]] != "" {
		aggImage = jobImages[leafIDs[0]]
	}
	return &Result{
		State: aggregateParallelStates(aggImage, "workflow", leafIDs, leafStates, opts),
		Image: aggImage,
	}, nil
}

// aggregateParallelStates joins independent parallel job/matrix states into a
// single LLB state by mounting each readonly into a lightweight barrier step.
// Unlike llb.Merge, this never fails with file conflicts when parallel jobs use
// different base images (e.g. alpine + ubuntu + busybox).
func aggregateParallelStates(baseImage, label string, names []string, states []llb.State, opts Options) llb.State {
	runOpts := []llb.RunOption{
		llb.Args([]string{"/bin/sh", "-e", "-c", buildAggregateScript(names)}),
		llb.WithCustomName(fmt.Sprintf("[draxel] finalize %s (%s)", label, strings.Join(names, ", "))),
	}
	for i, st := range states {
		runOpts = append(runOpts, llb.AddMount(
			fmt.Sprintf("/.draxel/results/%s", sanitizePathSegment(names[i])),
			st,
			llb.Readonly,
		))
	}
	return llb.Image(baseImage, withMetaOpts(opts, fmt.Sprintf("[draxel] aggregator %s", baseImage))...).Run(runOpts...).Root()
}

func buildAggregateScript(names []string) string {
	var b strings.Builder
	b.WriteString("mkdir -p /draxel-out\n")
	for _, n := range names {
		seg := sanitizePathSegment(n)
		fmt.Fprintf(&b, "mkdir -p '/draxel-out/%s'\n", seg)
		fmt.Fprintf(&b, "for f in github_step_summary github_output; do if [ -f '/.draxel/results/%s/tmp/'\"$f\" ]; then cp '/.draxel/results/%s/tmp/'\"$f\" '/draxel-out/%s/'\"$f\"; fi; done\n", seg, seg, seg)
		fmt.Fprintf(&b, "echo ok > '/draxel-out/%s/status'\n", seg)
	}
	return b.String()
}

func transpileReusableWorkflow(
	ctx context.Context,
	parentWF *model.Workflow,
	jobID string,
	job *model.Job,
	srcState llb.State,
	depStates map[string]llb.State,
	opts Options,
) (*Result, error) {
	if opts.ReadFile == nil {
		return nil, fmt.Errorf("reusable workflow %q requires ReadFile support", job.Uses)
	}
	wfPath := strings.TrimPrefix(path.Clean(job.Uses), "/")
	data, err := opts.ReadFile(ctx, wfPath)
	if err != nil {
		return nil, fmt.Errorf("failed to read reusable workflow %q: %w", wfPath, err)
	}

	parentEnv := mergeMaps(parentWF.Env, opts.Env, safeJobEnv(job))
	parentRun := &model.Run{Workflow: parentWF, JobID: jobID}
	parentInterp := exprparser.NewInterpeter(&exprparser.EvaluationEnvironment{
		Github: opts.GitHubContext,
		Job:    &model.JobContext{Status: "success"},
		Env:    parentEnv,
		Vars:   opts.Vars,
		Inputs: toAnyMap(opts.Inputs),
	}, exprparser.Config{Run: parentRun, WorkingDir: opts.WorkspaceDir, Context: "job"})

	childOpts := opts
	childOpts.WorkflowPath = wfPath
	childOpts.TargetJob = ""
	childOpts.EnforceTriggers = false
	childOpts.Branch = ""
	childOpts.Tag = ""
	childOpts.ChangedFiles = nil
	childOpts.EventAction = ""

	childInputs := make(map[string]string, len(job.With))
	for k, v := range job.With {
		childInputs[k] = interpolateString(parentInterp, fmt.Sprint(v))
	}
	childOpts.Inputs = childInputs

	if !job.InheritSecrets() {
		var childSecrets []string
		for k, v := range job.Secrets() {
			if refs := extractSecretRefs(v); len(refs) > 0 {
				childSecrets = append(childSecrets, refs...)
			} else {
				childSecrets = append(childSecrets, k)
			}
		}
		if len(childSecrets) > 0 {
			childOpts.Secrets = childSecrets
		}
	}

	// Propagate job-level `needs` barriers BEFORE the reusable workflow's root jobs run.
	if needs := job.Needs(); len(needs) > 0 {
		initial := make(map[string]llb.State, len(needs))
		for _, dep := range needs {
			if ds, ok := depStates[dep]; ok {
				initial[dep] = ds
			}
		}
		childOpts.initialDeps = initial
	} else {
		childOpts.initialDeps = nil
	}

	return TranspileWithResult(ctx, data, srcState, childOpts)
}

func getJobMatrixes(job *model.Job) ([]map[string]any, error) {
	if job.Strategy == nil || job.Strategy.RawMatrix.Kind == 0 {
		return []map[string]any{nil}, nil
	}
	var matrices []map[string]any
	err := withDecodeGuard(func() error {
		var mErr error
		matrices, mErr = job.GetMatrixes()
		return mErr
	})
	if err != nil {
		// Real-world workflows frequently use dynamic `${{ fromJSON(...) }}` matrix
		// axes that can only be resolved at runtime. Fall back to a single variant.
		if strings.Contains(err.Error(), "${{") {
			return []map[string]any{nil}, nil
		}
		return nil, err
	}
	if len(matrices) == 0 {
		return []map[string]any{nil}, nil
	}
	return matrices, nil
}

// orderJobStages performs a topological sort of jobs respecting `needs` so
// independent jobs in the same stage execute in parallel in BuildKit.
func orderJobStages(wf *model.Workflow, targetJob string) ([][]string, error) {
	included := make(map[string]bool)
	if targetJob != "" {
		if wf.GetJob(targetJob) == nil {
			return nil, fmt.Errorf("target job %q not found in workflow", targetJob)
		}
		var mark func(id string)
		mark = func(id string) {
			if included[id] {
				return
			}
			included[id] = true
			if job := wf.GetJob(id); job != nil {
				for _, dep := range job.Needs() {
					mark(dep)
				}
			}
		}
		mark(targetJob)
	} else {
		for id := range wf.Jobs {
			included[id] = true
		}
	}

	remaining := make(map[string]bool, len(included))
	for id := range included {
		remaining[id] = true
	}

	var stages [][]string
	done := make(map[string]bool, len(included))

	for len(remaining) > 0 {
		var stage []string
		for id := range remaining {
			job := wf.GetJob(id)
			ready := true
			if job != nil {
				for _, dep := range job.Needs() {
					if included[dep] && !done[dep] {
						ready = false
						break
					}
				}
			}
			if ready {
				stage = append(stage, id)
			}
		}
		if len(stage) == 0 {
			return nil, fmt.Errorf("cyclic dependency detected in workflow jobs")
		}
		sort.Strings(stage)
		for _, id := range stage {
			delete(remaining, id)
			done[id] = true
		}
		stages = append(stages, stage)
	}

	return stages, nil
}

func applyNeedsBarrier(st llb.State, jobID string, needs []string, depStates map[string]llb.State) llb.State {
	var runOpts []llb.RunOption
	var validNeeds []string
	for _, dep := range needs {
		if ds, ok := depStates[dep]; ok {
			validNeeds = append(validNeeds, dep)
			runOpts = append(runOpts, llb.AddMount(
				fmt.Sprintf("/.draxel/needs/%s", sanitizePathSegment(dep)),
				ds,
				llb.Readonly,
			))
		}
	}
	if len(validNeeds) == 0 {
		return st
	}
	runOpts = append(runOpts,
		llb.Args([]string{"/bin/sh", "-c", "true"}),
		llb.WithCustomName(fmt.Sprintf("[%s] wait for %s", jobID, strings.Join(validNeeds, ", "))),
	)
	return st.Run(runOpts...).Root()
}

func transpileJob(
	ctx context.Context,
	wf *model.Workflow,
	meta *WorkflowMeta,
	jobID string,
	job *model.Job,
	matrix map[string]any,
	srcState llb.State,
	depStates map[string]llb.State,
	opts Options,
) (llb.State, string, error) {
	env := mergeMaps(wf.Env, opts.Env, safeJobEnv(job))
	baseJobID := strings.Split(jobID, "[")[0]

	if meta != nil {
		if meta.RunName != "" {
			env["GITHUB_RUN_NAME"] = meta.RunName
		}
		if jm, ok := meta.Jobs[baseJobID]; ok {
			if jm.Environment != nil {
				env["GITHUB_ENVIRONMENT"] = jm.Environment.Name
				if jm.Environment.URL != "" {
					env["GITHUB_ENVIRONMENT_URL"] = jm.Environment.URL
				}
			}
			if jm.Concurrency != nil {
				env["GITHUB_CONCURRENCY_GROUP"] = jm.Concurrency.Group
			}
		} else if meta.Concurrency != nil {
			env["GITHUB_CONCURRENCY_GROUP"] = meta.Concurrency.Group
		}
	}

	ghCtx := buildGitHubContext(jobID, opts)
	env["CI"] = "true"
	env["GITHUB_ACTIONS"] = "true"
	env["GITHUB_EVENT_NAME"] = ghCtx.EventName
	env["GITHUB_JOB"] = jobID
	env["RUNNER_OS"] = "Linux"
	env["RUNNER_TEMP"] = "/tmp"
	if ghCtx.Repository != "" {
		env["GITHUB_REPOSITORY"] = ghCtx.Repository
	}
	if ghCtx.Ref != "" {
		env["GITHUB_REF"] = ghCtx.Ref
	}
	if ghCtx.Sha != "" {
		env["GITHUB_SHA"] = ghCtx.Sha
	}
	if ghCtx.Actor != "" {
		env["GITHUB_ACTOR"] = ghCtx.Actor
	}

	evalEnv := &exprparser.EvaluationEnvironment{
		Github: ghCtx,
		Job:    &model.JobContext{Status: "success"},
		Env:    env,
		Vars:   opts.Vars,
		Matrix: matrix,
		Inputs: toAnyMap(opts.Inputs),
		Runner: map[string]any{"os": "Linux", "temp": "/tmp"},
	}
	for _, j := range wf.Jobs {
		if j != nil && j.Result == "" {
			j.Result = "success"
		}
	}
	runCtx := &model.Run{Workflow: wf, JobID: baseJobID}
	jobInterp := exprparser.NewInterpeter(evalEnv, exprparser.Config{Run: runCtx, WorkingDir: opts.WorkspaceDir, Context: "job"})
	interp := exprparser.NewInterpeter(evalEnv, exprparser.Config{Run: runCtx, WorkingDir: opts.WorkspaceDir, Context: "step"})

	image := interpolateString(interp, resolveJobImage(job, opts))
	st := llb.Image(image, withMetaOpts(opts, fmt.Sprintf("[%s] pull %s", jobID, image))...)

	workDir := opts.WorkspaceDir
	if job.Defaults.Run.WorkingDirectory != "" {
		workDir = interpolateString(interp, job.Defaults.Run.WorkingDirectory)
	} else if wf.Defaults.Run.WorkingDirectory != "" {
		workDir = interpolateString(interp, wf.Defaults.Run.WorkingDirectory)
	}

	defaultShell := job.Defaults.Run.Shell
	if defaultShell == "" {
		defaultShell = wf.Defaults.Run.Shell
	}

	var activeCaches []CacheMountSpec
	var jobNetMode *pb.NetMode
	if opts.NetworkMode != "" {
		if nm, ok := parseNetMode(opts.NetworkMode); ok {
			jobNetMode = &nm
		}
	}
	if c := job.Container(); c != nil {
		for k, v := range c.Env {
			env[k] = interpolateString(interp, v)
		}
		copts := ParseContainerOptions(c.Options)
		if copts.User != "" {
			st = st.User(copts.User)
		}
		if copts.WorkDir != "" {
			workDir = copts.WorkDir
		}
		for k, v := range copts.Env {
			env[k] = interpolateString(interp, v)
		}
		if copts.NetworkMode != nil {
			jobNetMode = copts.NetworkMode
		}
		for _, vol := range c.Volumes {
			if name, target, ok := strings.Cut(vol, ":"); ok && target != "" {
				if t, _, hasMode := strings.Cut(target, ":"); hasMode {
					target = t
				}
				if path.IsAbs(target) {
					activeCaches = append(activeCaches, CacheMountSpec{
						ID:   sanitizeCacheID(jobID, name, target),
						Path: target,
					})
				}
			}
		}
	}
	if jobNetMode != nil {
		st = st.Network(*jobNetMode)
	}

	for k, v := range env {
		if !secretRefPattern.MatchString(v) {
			env[k] = interpolateString(interp, v)
		}
	}

	// Wait on `needs` job states (and caller reusable-workflow barriers) via readonly mounts.
	needs := job.Needs()
	if len(needs) == 0 && len(opts.initialDeps) > 0 {
		var initNames []string
		for k := range opts.initialDeps {
			initNames = append(initNames, k)
		}
		sort.Strings(initNames)
		st = applyNeedsBarrier(st, jobID, initNames, opts.initialDeps)
	} else if len(needs) > 0 {
		st = applyNeedsBarrier(st, jobID, needs, depStates)
	}

	st = st.Dir(workDir)

	// Evaluate job-level `if` condition if present.
	if rawIf := strings.TrimSpace(job.If.Value); rawIf != "" && rawIf != "success()" {
		if !evalBool(jobInterp, rawIf) {
			return st.Run(
				llb.Args([]string{"/bin/sh", "-c", fmt.Sprintf("echo 'draxel: job %s skipped (if: %s)'", jobID, strings.ReplaceAll(rawIf, "'", ""))}),
				llb.WithCustomName(fmt.Sprintf("[%s] skipped (if: %s)", jobID, rawIf)),
			).Root(), image, nil
		}
	}

	defaultTimeout := job.TimeoutMinutes
	for i, step := range job.Steps {
		if step == nil {
			continue
		}
		var err error
		st, activeCaches, err = transpileStep(ctx, jobID, i, step, st, srcState, depStates, env, workDir, defaultShell, defaultTimeout, interp, activeCaches, opts)
		if err != nil {
			return llb.Scratch(), image, err
		}
	}

	if len(job.Outputs) > 0 {
		st = emitJobOutputs(jobID, job.Outputs, st, workDir)
	}
	return st, image, nil
}

func transpileStep(
	ctx context.Context,
	jobID string,
	idx int,
	step *model.Step,
	st llb.State,
	srcState llb.State,
	depStates map[string]llb.State,
	jobEnv map[string]string,
	workDir string,
	defaultShell string,
	defaultTimeout string,
	interp exprparser.Interpreter,
	activeCaches []CacheMountSpec,
	opts Options,
) (llb.State, []CacheMountSpec, error) {
	if rawIf := strings.TrimSpace(step.If.Value); rawIf != "" {
		if !evalBool(interp, rawIf) {
			return st, activeCaches, nil
		}
	}

	stepName := step.Name
	if stepName == "" {
		if step.Uses != "" {
			stepName = step.Uses
		} else {
			stepName = fmt.Sprintf("step %d", idx+1)
		}
	}
	stepName = interpolateString(interp, stepName)

	stepEnv := safeStepEnv(step)
	mergedEnv := mergeMaps(jobEnv)
	secretEnvBindings := make(map[string]string)

	extractSecretBinding := func(k, v string) bool {
		if refs := extractSecretRefs(v); len(refs) == 1 && strings.TrimSpace(v) == "${{ secrets."+refs[0]+" }}" {
			secretEnvBindings[k] = refs[0]
			delete(mergedEnv, k)
			return true
		}
		return false
	}
	for k, v := range mergedEnv {
		extractSecretBinding(k, v)
	}
	for k, v := range stepEnv {
		if !extractSecretBinding(k, v) {
			mergedEnv[k] = interpolateString(interp, v)
		}
	}

	// `actions/checkout@*`
	if strings.HasPrefix(step.Uses, "actions/checkout") {
		destDir := resolvePath(workDir, interpolateString(interp, step.With["path"]))
		checkoutSrc := srcState
		if repo := interpolateString(interp, step.With["repository"]); repo != "" {
			ref := interpolateString(interp, step.With["ref"])
			repoURL := repo
			if !strings.Contains(repoURL, "://") {
				repoURL = "https://github.com/" + repo + ".git"
			}
			checkoutSrc = llb.Git(repoURL, ref, llb.WithCustomName(fmt.Sprintf("[%s] git %s@%s", jobID, repo, ref)))
		}
		st = st.File(
			llb.Copy(checkoutSrc, "/", destDir, &llb.CopyInfo{
				CopyDirContentsOnly: true,
				CreateDestPath:      true,
			}),
			llb.WithCustomName(fmt.Sprintf("[%s] %s", jobID, stepName)),
		)
		return st, activeCaches, nil
	}

	// `actions/cache@*` -> persistent BuildKit cache mounts.
	if isCacheAction(step.Uses) {
		rawPaths := interpolateString(interp, step.With["path"])
		key := interpolateString(interp, step.With["key"])
		if key == "" {
			key = "draxel-cache"
		}
		for _, p := range strings.Split(rawPaths, "\n") {
			if p = strings.TrimSpace(p); p != "" {
				target := resolvePath(workDir, p)
				activeCaches = append(activeCaches, CacheMountSpec{
					ID:   sanitizeCacheID(jobID, key, target),
					Path: target,
				})
			}
		}
		return st, activeCaches, nil
	}

	// `actions/setup-{go,node,python}` -> persistent BuildKit cache mounts.
	if extraCaches := setupActionCacheMounts(jobID, step.Uses); len(extraCaches) > 0 {
		activeCaches = append(activeCaches, extraCaches...)
		return st, activeCaches, nil
	}

	// `actions/upload-artifact@*` -> pure LLB artifact dir.
	if strings.HasPrefix(step.Uses, "actions/upload-artifact") {
		artName := interpolateString(interp, step.With["name"])
		if artName == "" {
			artName = "artifact"
		}
		rawPath := interpolateString(interp, step.With["path"])
		if rawPath == "" {
			rawPath = "."
		}
		st = st.Run(
			llb.Args([]string{"/bin/sh", "-e", "-c", buildUploadArtifactScript(artName, rawPath, workDir)}),
			llb.Dir(workDir),
			llb.WithCustomName(fmt.Sprintf("[%s] upload-artifact %s", jobID, artName)),
		).Root()
		return st, activeCaches, nil
	}

	// `actions/download-artifact@*` -> copy from upstream `needs` job states.
	if strings.HasPrefix(step.Uses, "actions/download-artifact") {
		artName := interpolateString(interp, step.With["name"])
		destDir := resolvePath(workDir, interpolateString(interp, step.With["path"]))
		runOpts := []llb.RunOption{
			llb.Args([]string{"/bin/sh", "-e", "-c", buildDownloadArtifactScript(artName, destDir, depStates)}),
			llb.Dir(workDir),
			llb.WithCustomName(fmt.Sprintf("[%s] download-artifact %s", jobID, artName)),
		}
		runOpts = appendDepMounts(runOpts, depStates, nil)
		st = st.Run(runOpts...).Root()
		return st, activeCaches, nil
	}

	// `run:` steps.
	if step.Run != "" {
		cmd := rewriteSecretRefsForShell(rewriteRuntimeRefsForShell(interpolateString(interp, step.Run)))
		continueOnErr := evalContinueOnError(interp, step.RawContinueOnError)
		timeoutRaw := step.TimeoutMinutes
		if timeoutRaw == "" {
			timeoutRaw = defaultTimeout
		}
		if mins, ok := parseTimeoutMinutes(timeoutRaw); ok {
			escaped := strings.ReplaceAll(cmd, "'", `'\''`)
			cmd = fmt.Sprintf("if command -v timeout >/dev/null 2>&1; then timeout %dm /bin/sh -e -c '%s'; else /bin/sh -e -c '%s'; fi", mins, escaped, escaped)
		}
		if step.ID != "" {
			cmd = wrapWithStepOutcome(step.ID, cmd, continueOnErr)
		} else if continueOnErr {
			cmd = fmt.Sprintf("(%s) || true", cmd)
		}

		shell := step.Shell
		if shell == "" {
			shell = defaultShell
		}

		stepDir := resolvePath(workDir, interpolateString(interp, step.WorkingDirectory))
		mergedEnv["GITHUB_WORKSPACE"] = workDir
		mergedEnv["GITHUB_ENV"] = "/tmp/github_env"
		mergedEnv["GITHUB_PATH"] = "/tmp/github_path"
		mergedEnv["GITHUB_OUTPUT"] = "/tmp/github_output"
		mergedEnv["GITHUB_STEP_SUMMARY"] = "/tmp/github_step_summary"

		runOpts := []llb.RunOption{
			llb.Args(shellArgs(shell, wrapWithGitHubEnv(cmd))),
			llb.Dir(stepDir),
			llb.WithCustomName(fmt.Sprintf("[%s] %s", jobID, stepName)),
		}
		runOpts = appendSortedEnv(runOpts, mergedEnv)
		runOpts = appendCacheMounts(runOpts, activeCaches)
		runOpts = appendDepMounts(runOpts, depStates, extractNeedsOutputJobs(step.Run, stepEnv))
		runOpts = appendSSH(runOpts, opts.SSH)
		runOpts = appendSecrets(runOpts, collectSecrets(step.Run, stepEnv, jobEnv, opts.Secrets), secretEnvBindings, opts.Secrets)

		st = st.Run(runOpts...).Root()
		return st, activeCaches, nil
	}

	// `uses: docker://<image>`
	if strings.HasPrefix(step.Uses, "docker://") {
		img := strings.TrimPrefix(step.Uses, "docker://")
		return transpileDockerActionStep(jobID, stepName, img, step, st, workDir, mergedEnv, secretEnvBindings, interp, activeCaches, opts), activeCaches, nil
	}

	// Local composite or docker actions (`uses: ./path/to/action`).
	if strings.HasPrefix(step.Uses, "./") && opts.ReadFile != nil {
		return transpileLocalActionStep(ctx, jobID, idx, stepName, step, st, srcState, workDir, defaultShell, defaultTimeout, mergedEnv, interp, activeCaches, opts)
	}

	if step.Uses != "" {
		st = st.Run(
			llb.Args([]string{"/bin/sh", "-c", fmt.Sprintf("echo 'draxel: remote action %s is not yet natively transpiled'", strings.ReplaceAll(step.Uses, "'", ""))}),
			llb.WithCustomName(fmt.Sprintf("[%s] uses %s", jobID, step.Uses)),
		).Root()
	}
	return st, activeCaches, nil
}

func transpileDockerActionStep(
	jobID, stepName, image string,
	step *model.Step,
	workspaceState llb.State,
	workDir string,
	mergedEnv map[string]string,
	secretEnvBindings map[string]string,
	interp exprparser.Interpreter,
	activeCaches []CacheMountSpec,
	opts Options,
) llb.State {
	actionImg := llb.Image(image, withMetaOpts(opts, fmt.Sprintf("[%s] pull %s", jobID, image))...)

	var args []string
	if ep := interpolateString(interp, step.With["entrypoint"]); ep != "" {
		args = append(args, ep)
	}
	if rawArgs := interpolateString(interp, step.With["args"]); rawArgs != "" {
		args = append(args, strings.Fields(rawArgs)...)
	}
	if len(args) == 0 {
		args = []string{"/bin/sh", "-c", "true"}
	}

	envCopy := mergeMaps(mergedEnv)
	for k, v := range safeStepGetEnv(step) {
		if _, ok := envCopy[k]; !ok {
			envCopy[k] = interpolateString(interp, v)
		}
	}

	runOpts := []llb.RunOption{
		llb.Args(args),
		llb.Dir(workDir),
		llb.WithCustomName(fmt.Sprintf("[%s] %s", jobID, stepName)),
		llb.AddMount(workDir, workspaceState),
	}
	runOpts = appendSortedEnv(runOpts, envCopy)
	runOpts = appendCacheMounts(runOpts, activeCaches)
	runOpts = appendSSH(runOpts, opts.SSH)
	runOpts = appendSecrets(runOpts, nil, secretEnvBindings, opts.Secrets)

	return actionImg.Run(runOpts...).GetMount(workDir)
}

func transpileLocalActionStep(
	ctx context.Context,
	jobID string,
	idx int,
	stepName string,
	step *model.Step,
	st llb.State,
	srcState llb.State,
	workDir string,
	defaultShell string,
	defaultTimeout string,
	mergedEnv map[string]string,
	interp exprparser.Interpreter,
	activeCaches []CacheMountSpec,
	opts Options,
) (llb.State, []CacheMountSpec, error) {
	actionDir := strings.TrimPrefix(path.Clean(step.Uses), "/")
	var data []byte
	var err error
	for _, name := range []string{"action.yml", "action.yaml"} {
		data, err = opts.ReadFile(ctx, path.Join(actionDir, name))
		if err == nil {
			break
		}
	}
	if err != nil {
		return st, activeCaches, fmt.Errorf("failed to read local action %q: %w", step.Uses, err)
	}

	action, err := model.ReadAction(bytes.NewReader(data))
	if err != nil {
		return st, activeCaches, fmt.Errorf("failed to parse local action %q: %w", step.Uses, err)
	}

	inputs := make(map[string]any, len(action.Inputs)+len(step.With))
	for k, def := range action.Inputs {
		if def.Default != "" {
			inputs[k] = def.Default
		}
	}
	for k, v := range step.With {
		inputs[k] = interpolateString(interp, v)
	}

	switch action.Runs.Using {
	case model.ActionRunsUsingComposite:
		compEnv := mergeMaps(mergedEnv, action.Runs.Env)
		for k, v := range inputs {
			compEnv["INPUT_"+strings.ToUpper(strings.ReplaceAll(k, "-", "_"))] = fmt.Sprint(v)
		}
		compInterp := exprparser.NewInterpeter(&exprparser.EvaluationEnvironment{
			Job:    &model.JobContext{Status: "success"},
			Env:    compEnv,
			Inputs: inputs,
			Vars:   opts.Vars,
		}, exprparser.Config{WorkingDir: workDir, Context: "step"})

		for j := range action.Runs.Steps {
			sub := action.Runs.Steps[j]
			if sub.Name == "" {
				sub.Name = fmt.Sprintf("%s (%d)", stepName, j+1)
			}
			st, activeCaches, err = transpileStep(ctx, jobID, idx*100+j, &sub, st, srcState, nil, compEnv, workDir, defaultShell, defaultTimeout, compInterp, activeCaches, opts)
			if err != nil {
				return st, activeCaches, err
			}
		}

		// Map composite action outputs back to the caller's step output file.
		if step.ID != "" && len(action.Outputs) > 0 {
			st = emitCompositeOutputs(jobID, step.ID, action.Outputs, st, workDir)
		}
		return st, activeCaches, nil

	case model.ActionRunsUsingDocker:
		if strings.HasPrefix(action.Runs.Image, "docker://") {
			img := strings.TrimPrefix(action.Runs.Image, "docker://")
			runDockerPhase := func(phaseName, entrypoint string, args []string) {
				dockerStep := *step
				dockerStep.With = mergeMaps(step.With)
				if entrypoint != "" {
					dockerStep.With["entrypoint"] = entrypoint
				}
				if len(args) > 0 {
					dockerStep.With["args"] = strings.Join(args, " ")
				}
				st = transpileDockerActionStep(jobID, phaseName, img, &dockerStep, st, workDir, mergedEnv, nil, interp, activeCaches, opts)
			}
			if action.Runs.PreEntrypoint != "" {
				runDockerPhase(stepName+" (pre)", action.Runs.PreEntrypoint, nil)
			}
			runDockerPhase(stepName, action.Runs.Entrypoint, action.Runs.Args)
			if action.Runs.PostEntrypoint != "" {
				runDockerPhase(stepName+" (post)", action.Runs.PostEntrypoint, nil)
			}
			return st, activeCaches, nil
		}
	}

	st = st.Run(
		llb.Args([]string{"/bin/sh", "-c", fmt.Sprintf("echo 'draxel: local action %s (%s) not yet natively transpiled'", strings.ReplaceAll(step.Uses, "'", ""), action.Runs.Using)}),
		llb.WithCustomName(fmt.Sprintf("[%s] uses %s", jobID, step.Uses)),
	).Root()
	return st, activeCaches, nil
}

// --- Shared DRY helpers ---

func normalizeOptions(opts *Options) {
	if opts.DefaultImage == "" {
		opts.DefaultImage = DefaultRunnerImage
	}
	if opts.WorkspaceDir == "" {
		opts.WorkspaceDir = DefaultWorkspaceDir
	}
	if opts.RunnerImageMap == nil {
		opts.RunnerImageMap = DefaultRunnerImages()
	}
	if opts.Event == "" {
		opts.Event = "push"
	}
}

func withMetaOpts(opts Options, customName string) []llb.ImageOption {
	imgOpts := []llb.ImageOption{llb.WithCustomName(customName)}
	if opts.MetaResolver != nil {
		imgOpts = append(imgOpts, llb.WithMetaResolver(opts.MetaResolver))
	}
	return imgOpts
}

func buildGitHubContext(jobID string, opts Options) *model.GithubContext {
	if opts.GitHubContext == nil {
		return &model.GithubContext{
			EventName: opts.Event,
			Workspace: opts.WorkspaceDir,
			Job:       jobID,
		}
	}
	cp := *opts.GitHubContext
	cp.Job = jobID
	if cp.EventName == "" {
		cp.EventName = opts.Event
	}
	if cp.Workspace == "" {
		cp.Workspace = opts.WorkspaceDir
	}
	return &cp
}

func collectWorkflowInputs(wf *model.Workflow, overrides map[string]string) map[string]string {
	out := make(map[string]string, len(overrides))
	if wd := wf.WorkflowDispatchConfig(); wd != nil {
		for k, v := range wd.Inputs {
			if v.Default != "" {
				out[k] = v.Default
			}
		}
	}
	if wc := wf.WorkflowCallConfig(); wc != nil {
		for k, v := range wc.Inputs {
			if v.Default.Kind == yaml.ScalarNode && v.Default.Value != "" {
				out[k] = v.Default.Value
			}
		}
	}
	for k, v := range overrides {
		out[k] = v
	}
	return out
}

func sortedJobIDs(wf *model.Workflow) []string {
	ids := wf.GetJobIDs()
	sort.Strings(ids)
	return ids
}

func mergeMaps(maps ...map[string]string) map[string]string {
	out := make(map[string]string)
	for _, m := range maps {
		for k, v := range m {
			out[k] = v
		}
	}
	return out
}

func safeJobEnv(j *model.Job) map[string]string {
	var env map[string]string
	_ = withDecodeGuard(func() error {
		env = j.Environment()
		return nil
	})
	return env
}

func safeStepEnv(s *model.Step) map[string]string {
	var env map[string]string
	_ = withDecodeGuard(func() error {
		env = s.Environment()
		return nil
	})
	return env
}

func safeStepGetEnv(s *model.Step) map[string]string {
	var env map[string]string
	_ = withDecodeGuard(func() error {
		env = s.GetEnv()
		return nil
	})
	return env
}

func resolvePath(base, p string) string {
	if p == "" {
		return base
	}
	if path.IsAbs(p) {
		return p
	}
	return path.Join(base, strings.TrimPrefix(p, "./"))
}

func appendSortedEnv(runOpts []llb.RunOption, env map[string]string) []llb.RunOption {
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		runOpts = append(runOpts, llb.AddEnv(k, env[k]))
	}
	return runOpts
}

func appendCacheMounts(runOpts []llb.RunOption, caches []CacheMountSpec) []llb.RunOption {
	for _, cm := range caches {
		runOpts = append(runOpts, llb.AddMount(
			cm.Path,
			llb.Scratch(),
			llb.AsPersistentCacheDir(cm.ID, llb.CacheMountShared),
		))
	}
	return runOpts
}

func appendDepMounts(runOpts []llb.RunOption, depStates map[string]llb.State, filter []string) []llb.RunOption {
	if len(depStates) == 0 {
		return runOpts
	}
	ids := filter
	if ids == nil {
		ids = make([]string, 0, len(depStates))
		for k := range depStates {
			ids = append(ids, k)
		}
		sort.Strings(ids)
	}
	for _, depID := range ids {
		if ds, ok := depStates[depID]; ok {
			runOpts = append(runOpts, llb.AddMount(
				fmt.Sprintf("/.draxel/needs/%s", sanitizePathSegment(depID)),
				ds,
				llb.Readonly,
			))
		}
	}
	return runOpts
}

func appendSSH(runOpts []llb.RunOption, sshIDs []string) []llb.RunOption {
	for _, sshID := range sshIDs {
		runOpts = append(runOpts, llb.AddSSHSocket(llb.SSHID(sshID), llb.SSHOptional))
	}
	return runOpts
}

func appendSecrets(runOpts []llb.RunOption, directIDs []string, bindings map[string]string, required []string) []llb.RunOption {
	add := func(secretID, envName string) {
		secOpts := []llb.SecretOption{
			llb.SecretID(secretID),
			llb.SecretAsEnvName(envName),
		}
		if !containsString(required, secretID) {
			secOpts = append(secOpts, llb.SecretOptional)
		}
		runOpts = append(runOpts, llb.AddSecret(fmt.Sprintf("/run/secrets/%s", envName), secOpts...))
	}
	for _, secretID := range directIDs {
		add(secretID, secretID)
	}
	var bindingKeys []string
	for k := range bindings {
		bindingKeys = append(bindingKeys, k)
	}
	sort.Strings(bindingKeys)
	for _, envName := range bindingKeys {
		add(bindings[envName], envName)
	}
	return runOpts
}

func wrapWithStepOutcome(stepID, cmd string, continueOnErr bool) string {
	seg := sanitizePathSegment(stepID)
	if continueOnErr {
		return fmt.Sprintf(`mkdir -p /tmp/draxel_steps/%s
if (
%s
); then
  echo success > /tmp/draxel_steps/%s/outcome
  echo success > /tmp/draxel_steps/%s/conclusion
else
  echo failure > /tmp/draxel_steps/%s/outcome
  echo success > /tmp/draxel_steps/%s/conclusion
fi
if [ -f /tmp/github_output ]; then cp /tmp/github_output /tmp/draxel_steps/%s/outputs; fi`, seg, cmd, seg, seg, seg, seg, seg)
	}
	return fmt.Sprintf(`mkdir -p /tmp/draxel_steps/%s
%s
echo success > /tmp/draxel_steps/%s/outcome
echo success > /tmp/draxel_steps/%s/conclusion
if [ -f /tmp/github_output ]; then cp /tmp/github_output /tmp/draxel_steps/%s/outputs; fi`, seg, cmd, seg, seg, seg)
}

func setupActionCacheMounts(jobID, uses string) []CacheMountSpec {
	switch {
	case strings.HasPrefix(uses, "actions/setup-go"):
		return []CacheMountSpec{
			{ID: sanitizeCacheID(jobID, "setup-go", "/go/pkg/mod"), Path: "/go/pkg/mod"},
			{ID: sanitizeCacheID(jobID, "setup-go", "/root/.cache/go-build"), Path: "/root/.cache/go-build"},
		}
	case strings.HasPrefix(uses, "actions/setup-node"):
		return []CacheMountSpec{
			{ID: sanitizeCacheID(jobID, "setup-node", "/root/.npm"), Path: "/root/.npm"},
		}
	case strings.HasPrefix(uses, "actions/setup-python"):
		return []CacheMountSpec{
			{ID: sanitizeCacheID(jobID, "setup-python", "/root/.cache/pip"), Path: "/root/.cache/pip"},
		}
	default:
		return nil
	}
}

func parseTimeoutMinutes(raw string) (int, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, false
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

func emitJobOutputs(jobID string, outputs map[string]string, st llb.State, workDir string) llb.State {
	var keys []string
	for k := range outputs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString("__draxel_kv() { [ -f \"$1\" ] && grep -E \"^$2=\" \"$1\" | tail -n1 | cut -d= -f2- || true; }\n")
	b.WriteString("touch /tmp/github_output\n")
	for _, k := range keys {
		fmt.Fprintf(&b, "printf '%%s=%%s\\n' %q \"%s\" >> /tmp/github_output\n", k, rewriteRuntimeRefsForShell(outputs[k]))
	}
	return st.Run(
		llb.Args([]string{"/bin/sh", "-e", "-c", b.String()}),
		llb.Dir(workDir),
		llb.WithCustomName(fmt.Sprintf("[%s] export job outputs", jobID)),
	).Root()
}

func emitCompositeOutputs(jobID, stepID string, outputs map[string]model.Output, st llb.State, workDir string) llb.State {
	seg := sanitizePathSegment(stepID)
	var keys []string
	for k := range outputs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString("__draxel_kv() { [ -f \"$1\" ] && grep -E \"^$2=\" \"$1\" | tail -n1 | cut -d= -f2- || true; }\n")
	fmt.Fprintf(&b, "mkdir -p '/tmp/draxel_steps/%s'\n", seg)
	for _, k := range keys {
		fmt.Fprintf(&b, "printf '%%s=%%s\\n' %q \"%s\" >> '/tmp/draxel_steps/%s/outputs'\n", k, rewriteRuntimeRefsForShell(outputs[k].Value), seg)
	}
	return st.Run(
		llb.Args([]string{"/bin/sh", "-e", "-c", b.String()}),
		llb.Dir(workDir),
		llb.WithCustomName(fmt.Sprintf("[%s] export %s outputs", jobID, stepID)),
	).Root()
}

func buildUploadArtifactScript(artName, rawPath, workDir string) string {
	seg := sanitizePathSegment(artName)
	var b strings.Builder
	fmt.Fprintf(&b, "DEST='/tmp/draxel_artifacts/%s'\nrm -rf \"$DEST\" && mkdir -p \"$DEST\"\n", seg)
	for _, p := range strings.Split(rawPath, "\n") {
		if p = strings.TrimSpace(p); p != "" {
			full := resolvePath(workDir, p)
			fmt.Fprintf(&b, "if [ -e %q ]; then cp -a %q \"$DEST/\"; fi\n", full, full)
		}
	}
	return b.String()
}

func buildDownloadArtifactScript(artName, destDir string, depStates map[string]llb.State) string {
	depIDs := make([]string, 0, len(depStates))
	for k := range depStates {
		depIDs = append(depIDs, k)
	}
	sort.Strings(depIDs)
	var b strings.Builder
	fmt.Fprintf(&b, "mkdir -p %q\n", destDir)
	for _, depID := range depIDs {
		seg := sanitizePathSegment(depID)
		if artName != "" {
			aseg := sanitizePathSegment(artName)
			fmt.Fprintf(&b, "if [ -d '/.draxel/needs/%s/tmp/draxel_artifacts/%s' ]; then cp -a '/.draxel/needs/%s/tmp/draxel_artifacts/%s/.' %q/; fi\n", seg, aseg, seg, aseg, destDir)
		} else {
			fmt.Fprintf(&b, "if [ -d '/.draxel/needs/%s/tmp/draxel_artifacts' ]; then cp -a '/.draxel/needs/%s/tmp/draxel_artifacts/.' %q/; fi\n", seg, seg, destDir)
		}
	}
	return b.String()
}

func rewriteRuntimeRefsForShell(s string) string {
	s = stepOutputRefPattern.ReplaceAllStringFunc(s, func(m string) string {
		sub := stepOutputRefPattern.FindStringSubmatch(m)
		return fmt.Sprintf("$(__draxel_kv /tmp/draxel_steps/%s/outputs %s)", sanitizePathSegment(sub[1]), sub[2])
	})
	s = stepOutcomePattern.ReplaceAllStringFunc(s, func(m string) string {
		sub := stepOutcomePattern.FindStringSubmatch(m)
		return fmt.Sprintf("$(cat /tmp/draxel_steps/%s/outcome 2>/dev/null || echo skipped)", sanitizePathSegment(sub[1]))
	})
	s = stepConclusionPattern.ReplaceAllStringFunc(s, func(m string) string {
		sub := stepConclusionPattern.FindStringSubmatch(m)
		return fmt.Sprintf("$(cat /tmp/draxel_steps/%s/conclusion 2>/dev/null || echo skipped)", sanitizePathSegment(sub[1]))
	})
	s = needsOutputPattern.ReplaceAllStringFunc(s, func(m string) string {
		sub := needsOutputPattern.FindStringSubmatch(m)
		return fmt.Sprintf("$(__draxel_kv /.draxel/needs/%s/tmp/github_output %s)", sanitizePathSegment(sub[1]), sub[2])
	})
	return s
}

func extractNeedsOutputJobs(script string, stepEnv map[string]string) []string {
	seen := make(map[string]bool)
	var out []string
	scan := func(s string) {
		for _, m := range needsOutputPattern.FindAllStringSubmatch(s, -1) {
			if !seen[m[1]] {
				seen[m[1]] = true
				out = append(out, m[1])
			}
		}
	}
	scan(script)
	for _, v := range stepEnv {
		scan(v)
	}
	sort.Strings(out)
	return out
}

func wrapWithGitHubEnv(cmd string) string {
	return `touch /tmp/github_env /tmp/github_path /tmp/github_output /tmp/github_step_summary
__draxel_kv() { [ -f "$1" ] && grep -E "^$2=" "$1" | tail -n1 | cut -d= -f2- || true; }
if [ -s /tmp/github_env ]; then
  set -a
  . /tmp/github_env
  set +a
fi
if [ -s /tmp/github_path ]; then
  PATH="$(tr '\n' ':' < /tmp/github_path)$PATH"
  export PATH
fi
` + cmd
}

func shellArgs(shell, cmd string) []string {
	switch strings.ToLower(strings.TrimSpace(shell)) {
	case "bash":
		return []string{"/bin/bash", "--noprofile", "--norc", "-eo", "pipefail", "-c", cmd}
	case "python", "python3":
		return []string{"python3", "-c", cmd}
	case "pwsh":
		return []string{"pwsh", "-Command", cmd}
	case "powershell":
		return []string{"powershell", "-Command", cmd}
	case "sh", "":
		return []string{"/bin/sh", "-e", "-c", cmd}
	default:
		if strings.Contains(shell, "{0}") {
			parts := strings.Fields(strings.ReplaceAll(shell, "{0}", ""))
			if len(parts) > 0 {
				return append(parts, "-c", cmd)
			}
		}
		return []string{"/bin/sh", "-e", "-c", cmd}
	}
}

func evalContinueOnError(interp exprparser.Interpreter, raw string) bool {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return false
	}
	if b, err := strconv.ParseBool(raw); err == nil {
		return b
	}
	return evalBool(interp, raw)
}

func evalBool(interp exprparser.Interpreter, expr string) bool {
	res, err := interp.Evaluate(expr, exprparser.DefaultStatusCheckSuccess)
	if err != nil {
		return true
	}
	if b, ok := res.(bool); ok {
		return b
	}
	return true
}

func resolveJobImage(job *model.Job, opts Options) string {
	if c := job.Container(); c != nil && c.Image != "" {
		return c.Image
	}
	for _, label := range job.RunsOn() {
		if img, ok := opts.RunnerImageMap[label]; ok {
			return img
		}
	}
	return opts.DefaultImage
}

func resolveOCIImageConfig(ctx context.Context, mr llb.ImageMetaResolver, ref string) *ocispecs.Image {
	if mr == nil || ref == "" {
		return nil
	}
	_, _, dt, err := mr.ResolveImageConfig(ctx, ref, sourceresolver.Opt{})
	if err != nil || len(dt) == 0 {
		return nil
	}
	var img ocispecs.Image
	if err := json.Unmarshal(dt, &img); err != nil {
		return nil
	}
	return &img
}

func collectSecrets(script string, stepEnv, jobEnv map[string]string, extra []string) []string {
	seen := make(map[string]bool)
	var out []string
	add := func(id string) {
		if id != "" && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	for _, id := range extra {
		add(id)
	}
	for _, id := range extractSecretRefs(script) {
		add(id)
	}
	for _, v := range stepEnv {
		for _, id := range extractSecretRefs(v) {
			add(id)
		}
	}
	for _, v := range jobEnv {
		for _, id := range extractSecretRefs(v) {
			add(id)
		}
	}
	sort.Strings(out)
	return out
}

func extractSecretRefs(s string) []string {
	matches := secretRefPattern.FindAllStringSubmatch(s, -1)
	if len(matches) == 0 {
		return nil
	}
	out := make([]string, 0, len(matches))
	for _, m := range matches {
		out = append(out, m[1])
	}
	return out
}

func rewriteSecretRefsForShell(s string) string {
	return secretRefPattern.ReplaceAllString(s, `${$1}`)
}

func isCacheAction(uses string) bool {
	return strings.HasPrefix(uses, "actions/cache")
}

func sanitizeCacheID(jobID, key, target string) string {
	sum := sha256.Sum256([]byte(jobID + ":" + key + ":" + target))
	return "draxel-" + hex.EncodeToString(sum[:8])
}

func sanitizePathSegment(s string) string {
	return strings.NewReplacer("/", "_", "[", "_", "]", "_", ":", "_", " ", "_").Replace(s)
}

func containsString(list []string, s string) bool {
	for _, item := range list {
		if item == s {
			return true
		}
	}
	return false
}

func toAnyMap(in map[string]string) map[string]any {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func interpolateString(interp exprparser.Interpreter, s string) string {
	if interp == nil || !strings.Contains(s, "${{") {
		return s
	}
	return exprRefPattern.ReplaceAllStringFunc(s, func(match string) string {
		if secretRefPattern.MatchString(match) ||
			stepOutputRefPattern.MatchString(match) ||
			stepOutcomePattern.MatchString(match) ||
			stepConclusionPattern.MatchString(match) ||
			needsOutputPattern.MatchString(match) {
			return match
		}
		res, err := interp.Evaluate(match, exprparser.DefaultStatusCheckNone)
		if err != nil || res == nil {
			return match
		}
		return fmt.Sprint(res)
	})
}
