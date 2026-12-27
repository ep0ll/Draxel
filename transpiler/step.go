package transpiler

import (
	"bytes"
	"context"
	"fmt"
	"path"
	"strings"

	"github.com/moby/buildkit/client/llb"
	"github.com/nektos/act/pkg/exprparser"
	"github.com/nektos/act/pkg/model"
)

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
	jobContinueOnErr bool,
	interp exprparser.Interpreter,
	activeCaches []CacheMountSpec,
	opts Options,
) (llb.State, []CacheMountSpec, error) {
	// Evaluate step `if:`: use runtime shell guard when referencing dynamic
	// step/needs outputs or outcomes, otherwise evaluate statically.
	runtimeIfGuard := ""
	if rawIf := strings.TrimSpace(step.If.Value); rawIf != "" {
		if hasRuntimeRef(rawIf) {
			runtimeIfGuard = buildRuntimeIfGuard(rawIf)
		} else if !evalBool(interp, rawIf) {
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

	// Phase 1 Bug 4 fix: track step env values that contain runtime refs
	// (`steps.*` / `needs.*`) so they are exported dynamically in the shell.
	var dynamicEnvExports []string
	for k, v := range stepEnv {
		if extractSecretBinding(k, v) {
			continue
		}
		interpVal := interpolateString(interp, v)
		if hasRuntimeRef(interpVal) {
			dynamicEnvExports = append(dynamicEnvExports, fmt.Sprintf("export %s=\"%s\"", k, rewriteRuntimeRefsForShell(interpVal)))
			delete(mergedEnv, k)
		} else {
			mergedEnv[k] = interpVal
		}
	}

	// Rewrite runtime refs inside `with:` values as well (Phase 1 Bug 4 fix).
	resolvedWith := make(map[string]string, len(step.With))
	for k, v := range step.With {
		resolvedWith[k] = rewriteRuntimeRefsForShell(interpolateString(interp, v))
	}

	// `actions/checkout@*`
	if strings.HasPrefix(step.Uses, "actions/checkout") {
		destDir := resolvePath(workDir, resolvedWith["path"])
		checkoutSrc := srcState
		if repo := resolvedWith["repository"]; repo != "" {
			ref := resolvedWith["ref"]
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
		rawPaths := resolvedWith["path"]
		key := resolvedWith["key"]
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
		artName := resolvedWith["name"]
		if artName == "" {
			artName = "artifact"
		}
		rawPath := resolvedWith["path"]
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
		artName := resolvedWith["name"]
		destDir := resolvePath(workDir, resolvedWith["path"])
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
		shell := step.Shell
		if shell == "" {
			shell = defaultShell
		}

		cmd := rewriteSecretRefsForShell(rewriteRuntimeRefsForShell(interpolateString(interp, step.Run)))
		if len(dynamicEnvExports) > 0 {
			cmd = strings.Join(dynamicEnvExports, "\n") + "\n" + cmd
		}

		continueOnErr := jobContinueOnErr || evalContinueOnError(interp, step.RawContinueOnError)
		timeoutRaw := step.TimeoutMinutes
		if timeoutRaw == "" {
			timeoutRaw = defaultTimeout
		}
		timeoutMins, hasTimeout := parseTimeoutMinutes(timeoutRaw)

		var runArgs []string
		if hasTimeout {
			// Phase 1 Bug 2 fix: preserve the configured shell when applying timeout.
			runArgs = buildTimeoutArgs(shell, wrapWithGitHubEnv(cmd), timeoutMins)
		} else {
			if step.ID != "" {
				cmd = wrapWithStepOutcome(step.ID, cmd, continueOnErr)
			} else if continueOnErr {
				cmd = fmt.Sprintf("(%s) || true", cmd)
			}
			if runtimeIfGuard != "" {
				cmd = fmt.Sprintf("if %s; then\n%s\nelse\n  echo 'draxel: step skipped (runtime if)'\nfi", runtimeIfGuard, cmd)
			}
			runArgs = shellArgs(shell, wrapWithGitHubEnv(cmd))
		}

		// When timeout is set AND we also need outcome/continue-on-error/runtime-if,
		// wrap the inner shell invocation cleanly so the configured shell is never lost.
		if hasTimeout && (step.ID != "" || continueOnErr || runtimeIfGuard != "") {
			inner := buildShellCmdString(shell, cmd)
			timeoutCmd := fmt.Sprintf("if command -v timeout >/dev/null 2>&1; then timeout %dm %s; else %s; fi", timeoutMins, inner, inner)
			if step.ID != "" {
				timeoutCmd = wrapWithStepOutcome(step.ID, timeoutCmd, continueOnErr)
			} else if continueOnErr {
				timeoutCmd = fmt.Sprintf("(%s) || true", timeoutCmd)
			}
			if runtimeIfGuard != "" {
				timeoutCmd = fmt.Sprintf("if %s; then\n%s\nelse\n  echo 'draxel: step skipped (runtime if)'\nfi", runtimeIfGuard, timeoutCmd)
			}
			runArgs = shellArgs("sh", wrapWithGitHubEnv(timeoutCmd))
		}

		stepDir := resolvePath(workDir, interpolateString(interp, step.WorkingDirectory))
		mergedEnv["GITHUB_WORKSPACE"] = workDir
		mergedEnv["GITHUB_ENV"] = "/tmp/github_env"
		mergedEnv["GITHUB_PATH"] = "/tmp/github_path"
		mergedEnv["GITHUB_OUTPUT"] = "/tmp/github_output"
		mergedEnv["GITHUB_STATE"] = "/tmp/github_state"
		mergedEnv["GITHUB_STEP_SUMMARY"] = "/tmp/github_step_summary"

		runOpts := []llb.RunOption{
			llb.Args(runArgs),
			llb.Dir(stepDir),
			llb.WithCustomName(fmt.Sprintf("[%s] %s", jobID, stepName)),
		}
		runOpts = appendSortedEnv(runOpts, mergedEnv)
		runOpts = appendCacheMounts(runOpts, activeCaches)
		runOpts = appendDepMounts(runOpts, depStates, extractNeedsOutputJobs(step.Run, stepEnv, step.With, step.If.Value))
		runOpts = appendSSH(runOpts, opts.SSH)
		runOpts = appendSecrets(runOpts, collectSecrets(step.Run, stepEnv, jobEnv, opts.Secrets), secretEnvBindings, opts.Secrets)

		st = st.Run(runOpts...).Root()
		return st, activeCaches, nil
	}

	// `uses: docker://<image>`
	if strings.HasPrefix(step.Uses, "docker://") {
		img := strings.TrimPrefix(step.Uses, "docker://")
		return transpileDockerActionStep(jobID, stepName, img, step, resolvedWith, st, workDir, mergedEnv, secretEnvBindings, interp, activeCaches, opts), activeCaches, nil
	}

	// Local composite or docker actions (`uses: ./path/to/action`).
	if strings.HasPrefix(step.Uses, "./") && opts.ReadFile != nil {
		return transpileLocalActionStep(ctx, jobID, idx, stepName, step, resolvedWith, st, srcState, workDir, defaultShell, defaultTimeout, jobContinueOnErr, mergedEnv, interp, activeCaches, opts)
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
	resolvedWith map[string]string,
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
	if ep := resolvedWith["entrypoint"]; ep != "" {
		args = append(args, ep)
	}
	if rawArgs := resolvedWith["args"]; rawArgs != "" {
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
	resolvedWith map[string]string,
	st llb.State,
	srcState llb.State,
	workDir string,
	defaultShell string,
	defaultTimeout string,
	jobContinueOnErr bool,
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

	inputs := make(map[string]any, len(action.Inputs)+len(resolvedWith))
	for k, def := range action.Inputs {
		if def.Default != "" {
			inputs[k] = def.Default
		}
	}
	for k, v := range resolvedWith {
		inputs[k] = v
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
			st, activeCaches, err = transpileStep(ctx, jobID, idx*100+j, &sub, st, srcState, nil, compEnv, workDir, defaultShell, defaultTimeout, jobContinueOnErr, compInterp, activeCaches, opts)
			if err != nil {
				return st, activeCaches, err
			}
		}

		if step.ID != "" && len(action.Outputs) > 0 {
			st = emitCompositeOutputs(jobID, step.ID, action.Outputs, st, workDir)
		}
		return st, activeCaches, nil

	case model.ActionRunsUsingDocker:
		if strings.HasPrefix(action.Runs.Image, "docker://") {
			img := strings.TrimPrefix(action.Runs.Image, "docker://")
			runDockerPhase := func(phaseName, entrypoint string, args []string) {
				phaseWith := mergeMaps(resolvedWith)
				if entrypoint != "" {
					phaseWith["entrypoint"] = entrypoint
				}
				if len(args) > 0 {
					phaseWith["args"] = strings.Join(args, " ")
				}
				st = transpileDockerActionStep(jobID, phaseName, img, step, phaseWith, st, workDir, mergedEnv, nil, interp, activeCaches, opts)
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
