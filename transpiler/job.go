package transpiler

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"path"
	"sort"
	"strings"

	"github.com/moby/buildkit/client/llb"
	"github.com/moby/buildkit/solver/pb"
	"github.com/nektos/act/pkg/exprparser"
	"github.com/nektos/act/pkg/model"
	"gopkg.in/yaml.v3"
)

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

			if jt == model.JobTypeReusableWorkflowLocal || jt == model.JobTypeReusableWorkflowRemote {
				res, err := transpileReusableWorkflow(ctx, wf, jobID, job, jt, srcState, jobStates, opts)
				if err != nil {
					return nil, fmt.Errorf("job %q (reusable workflow %s): %w", jobID, job.Uses, err)
				}
				jobStates[jobID] = res.State
				jobImages[jobID] = res.Image
				continue
			}

			matrices, err := getJobMatrixes(ctx, wf, job, opts)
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
				st, img, err := transpileJob(ctx, wf, meta, label, job, matrix, idx, len(matrices), srcState, jobStates, opts)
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

func transpileReusableWorkflow(
	ctx context.Context,
	parentWF *model.Workflow,
	jobID string,
	job *model.Job,
	jt model.JobType,
	srcState llb.State,
	depStates map[string]llb.State,
	opts Options,
) (*Result, error) {
	var (
		wfPath        string
		data          []byte
		childSrcState = srcState
		err           error
	)

	if jt == model.JobTypeReusableWorkflowRemote {
		if opts.ResolveRemoteFile == nil {
			return nil, fmt.Errorf("remote reusable workflow %q requires ResolveRemoteFile support", job.Uses)
		}
		ref, parseErr := ParseRemoteRef(job.Uses)
		if parseErr != nil {
			return nil, parseErr
		}
		if ref.Subpath == "" {
			return nil, fmt.Errorf("remote reusable workflow %q is missing workflow file path", job.Uses)
		}
		wfPath = ref.Subpath
		data, childSrcState, err = opts.ResolveRemoteFile(ctx, ref.RepoURL, ref.Ref, ref.Subpath)
		if err != nil {
			return nil, fmt.Errorf("failed to resolve remote reusable workflow %q: %w", job.Uses, err)
		}
	} else {
		if opts.ReadFile == nil {
			return nil, fmt.Errorf("reusable workflow %q requires ReadFile support", job.Uses)
		}
		wfPath = strings.TrimPrefix(path.Clean(job.Uses), "/")
		data, err = opts.ReadFile(ctx, wfPath)
		if err != nil {
			return nil, fmt.Errorf("failed to read reusable workflow %q: %w", wfPath, err)
		}
	}

	childMeta, _ := ParseWorkflowMeta(data)
	childWF, childParseErr := ParseWorkflowStrict(data, opts.Strict)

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

	// Build secret list passed to child workflow.
	providedSecrets := make(map[string]bool)
	for _, s := range opts.Secrets {
		providedSecrets[s] = true
	}
	if !job.InheritSecrets() {
		var childSecrets []string
		providedSecrets = make(map[string]bool)
		for k, v := range job.Secrets() {
			providedSecrets[k] = true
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

	// Validate required `on.workflow_call.secrets`.
	if childMeta != nil {
		for secName, spec := range childMeta.WorkflowCallSecrets {
			if spec.Required && !providedSecrets[secName] {
				return nil, fmt.Errorf("missing required secret %q for reusable workflow %q", secName, job.Uses)
			}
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

	res, err := TranspileWithResult(ctx, data, childSrcState, childOpts)
	if err != nil {
		return nil, err
	}

	// Emit declared `on.workflow_call.outputs` into /tmp/github_output so caller
	// jobs can read them via `${{ needs.<jobID>.outputs.<name> }}`.
	if childParseErr == nil && childWF != nil {
		if wc := childWF.WorkflowCallConfig(); wc != nil && len(wc.Outputs) > 0 {
			res.State = emitWorkflowCallOutputs(jobID, wc.Outputs, res.State, opts.WorkspaceDir)
		}
	}
	return res, nil
}

func getJobMatrixes(ctx context.Context, wf *model.Workflow, job *model.Job, opts Options) ([]map[string]any, error) {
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
		// Phase 3: try evaluating dynamic `${{ fromJSON(...) }}` matrix axes
		// against workflow inputs/vars/env before falling back to a single variant.
		if strings.Contains(err.Error(), "${{") {
			if evaluated := evalDynamicMatrix(ctx, wf, job, opts); len(evaluated) > 0 {
				return evaluated, nil
			}
			return []map[string]any{nil}, nil
		}
		return nil, err
	}
	if len(matrices) == 0 {
		return []map[string]any{nil}, nil
	}
	return matrices, nil
}

func evalDynamicMatrix(ctx context.Context, wf *model.Workflow, job *model.Job, opts Options) []map[string]any {
	raw := make(map[string]yaml.Node)
	if err := job.Strategy.RawMatrix.Decode(&raw); err != nil {
		return nil
	}
	interp := exprparser.NewInterpeter(&exprparser.EvaluationEnvironment{
		Github:    buildGitHubContext("", opts),
		Env:       mergeMaps(wf.Env, opts.Env),
		Vars:      opts.Vars,
		Inputs:    toAnyMap(opts.Inputs),
		HashFiles: makeHashFilesFunc(ctx, opts.ReadFile),
	}, exprparser.Config{Run: &model.Run{Workflow: wf}, WorkingDir: opts.WorkspaceDir, Context: "job"})

	axes := make(map[string][]any, len(raw))
	var axisNames []string
	for k, node := range raw {
		if k == "include" || k == "exclude" {
			continue
		}
		if node.Kind == yaml.ScalarNode && strings.Contains(node.Value, "${{") {
			res, err := interp.Evaluate(node.Value, exprparser.DefaultStatusCheckNone)
			if err != nil {
				return nil
			}
			if list, ok := res.([]any); ok {
				axes[k] = list
				axisNames = append(axisNames, k)
				continue
			}
			return nil
		}
		var list []any
		if err := node.Decode(&list); err != nil {
			return nil
		}
		axes[k] = list
		axisNames = append(axisNames, k)
	}
	if len(axisNames) == 0 {
		return nil
	}
	sort.Strings(axisNames)
	out := []map[string]any{{}}
	for _, name := range axisNames {
		var next []map[string]any
		for _, base := range out {
			for _, v := range axes[name] {
				cp := make(map[string]any, len(base)+1)
				for k, bv := range base {
					cp[k] = bv
				}
				cp[name] = v
				next = append(next, cp)
			}
		}
		out = next
	}
	return out
}

func transpileJob(
	ctx context.Context,
	wf *model.Workflow,
	meta *WorkflowMeta,
	jobID string,
	job *model.Job,
	matrix map[string]any,
	matrixIdx, matrixTotal int,
	srcState llb.State,
	depStates map[string]llb.State,
	opts Options,
) (llb.State, string, error) {
	env := mergeMaps(wf.Env, opts.Env, safeJobEnv(job))
	baseJobID := strings.Split(jobID, "[")[0]

	jobContinueOnErrRaw := ""
	if meta != nil {
		if meta.RunName != "" {
			env["GITHUB_RUN_NAME"] = meta.RunName
		}
		if jm, ok := meta.Jobs[baseJobID]; ok {
			jobContinueOnErrRaw = jm.ContinueOnError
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

	runnerOS, runnerArch := parseRunnerPlatform(opts.Platform)
	ghCtx := buildGitHubContext(jobID, opts)
	if ghCtx.Workflow == "" && wf.Name != "" {
		ghCtx.Workflow = wf.Name
	}
	env["CI"] = "true"
	env["GITHUB_ACTIONS"] = "true"
	env["GITHUB_EVENT_NAME"] = ghCtx.EventName
	env["GITHUB_JOB"] = jobID
	if ghCtx.Workflow != "" {
		env["GITHUB_WORKFLOW"] = ghCtx.Workflow
	}
	env["RUNNER_OS"] = runnerOS
	env["RUNNER_ARCH"] = runnerArch
	env["RUNNER_TEMP"] = "/tmp"
	env["RUNNER_TOOL_CACHE"] = draxelToolCacheDir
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

	strategyCtx := map[string]any{
		"fail-fast":    true,
		"job-index":    matrixIdx,
		"job-total":    matrixTotal,
		"max-parallel": matrixTotal,
	}
	if job.Strategy != nil {
		strategyCtx["fail-fast"] = job.Strategy.GetFailFast()
		if job.Strategy.MaxParallelString != "" {
			strategyCtx["max-parallel"] = job.Strategy.GetMaxParallel()
		}
	}

	evalEnv := &exprparser.EvaluationEnvironment{
		Github:    ghCtx,
		Job:       &model.JobContext{Status: "success"},
		Env:       env,
		Vars:      opts.Vars,
		Strategy:  strategyCtx,
		Matrix:    matrix,
		Inputs:    toAnyMap(opts.Inputs),
		Runner:    map[string]any{"os": runnerOS, "arch": runnerArch, "temp": "/tmp"},
		HashFiles: makeHashFilesFunc(ctx, opts.ReadFile),
	}
	for _, j := range wf.Jobs {
		if j != nil && j.Result == "" {
			j.Result = "success"
		}
	}
	runCtx := &model.Run{Workflow: wf, JobID: baseJobID}
	jobInterp := exprparser.NewInterpeter(evalEnv, exprparser.Config{Run: runCtx, WorkingDir: opts.WorkspaceDir, Context: "job"})
	interp := exprparser.NewInterpeter(evalEnv, exprparser.Config{Run: runCtx, WorkingDir: opts.WorkspaceDir, Context: "step"})

	// Phase 3: evaluate `run-name` expression now that github/inputs/vars are populated.
	if meta != nil && meta.RunName != "" {
		env["GITHUB_RUN_NAME"] = interpolateString(jobInterp, meta.RunName)
	}

	// Materialize GITHUB_EVENT_PATH payload JSON.
	eventJSON := opts.EventJSON
	if eventJSON == "" {
		if dt, err := json.Marshal(map[string]any{
			"event_name": ghCtx.EventName,
			"repository": map[string]any{"full_name": ghCtx.Repository},
			"ref":        ghCtx.Ref,
			"sha":        ghCtx.Sha,
			"actor":      ghCtx.Actor,
			"inputs":     opts.Inputs,
		}); err == nil {
			eventJSON = string(dt)
		}
	}
	env["GITHUB_EVENT_PATH"] = "/tmp/github_event.json"

	// Phase 1 Bug 1 fix: interpolate runs-on labels BEFORE RunnerImageMap lookup.
	image := resolveJobImage(job, interp, opts)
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
	// Ensure workspace directory and /tmp/draxel_steps exist so SourcePath mounts
	// for Docker/JS actions always succeed even before actions/checkout runs.
	st = st.File(llb.Mkdir(workDir, 0755, llb.WithParents(true)), llb.WithCustomName(fmt.Sprintf("[%s] mkdir %s", jobID, workDir)))
	st = st.File(llb.Mkdir("/tmp/draxel_steps", 0755, llb.WithParents(true)), llb.WithCustomName(fmt.Sprintf("[%s] init /tmp", jobID)))
	// Write /tmp/github_event.json once per job so steps reading $GITHUB_EVENT_PATH work.
	if eventJSON != "" {
		var buf bytes.Buffer
		buf.WriteString(eventJSON)
		st = st.File(llb.Mkfile("/tmp/github_event.json", 0644, buf.Bytes()), llb.WithCustomName(fmt.Sprintf("[%s] write GITHUB_EVENT_PATH", jobID)))
	}

	// Evaluate job-level `if` condition if present.
	if rawIf := strings.TrimSpace(job.If.Value); rawIf != "" && rawIf != "success()" {
		if !evalBool(jobInterp, rawIf) {
			return st.Run(
				llb.Args([]string{"/bin/sh", "-c", fmt.Sprintf("echo 'draxel: job %s skipped (if: %s)'", jobID, strings.ReplaceAll(rawIf, "'", ""))}),
				llb.WithCustomName(fmt.Sprintf("[%s] skipped (if: %s)", jobID, rawIf)),
			).Root(), image, nil
		}
	}

	jobContinueOnErr := evalContinueOnError(jobInterp, jobContinueOnErrRaw)
	defaultTimeout := job.TimeoutMinutes

	for i, step := range job.Steps {
		if step == nil {
			continue
		}
		var err error
		st, activeCaches, err = transpileStep(ctx, jobID, i, step, st, srcState, depStates, env, workDir, defaultShell, defaultTimeout, jobContinueOnErr, ghCtx, interp, activeCaches, nil, "", opts)
		if err != nil {
			return llb.Scratch(), image, err
		}
	}

	if len(job.Outputs) > 0 {
		st = emitJobOutputs(jobID, job.Outputs, st, workDir)
	}
	return st, image, nil
}
