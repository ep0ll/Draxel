package transpiler

import (
	"context"
	"fmt"
	"path"
	"strings"

	"github.com/moby/buildkit/client/llb"
	"github.com/nektos/act/pkg/exprparser"
	"github.com/nektos/act/pkg/model"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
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
			gitOpts := []llb.GitOption{llb.WithCustomName(fmt.Sprintf("[%s] git %s@%s", jobID, repo, ref))}
			if strings.EqualFold(resolvedWith["persist-credentials"], "true") || resolvedWith["fetch-depth"] == "0" || strings.EqualFold(resolvedWith["submodules"], "true") || strings.EqualFold(resolvedWith["submodules"], "recursive") {
				gitOpts = append(gitOpts, llb.KeepGitDir())
			}
			checkoutSrc = llb.Git(repoURL, ref, gitOpts...)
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

	// `actions/setup-{go,node,python}` -> persistent BuildKit cache mounts,
	// plus opt-in OCI toolchain provisioning via --build-arg DRAXEL_SETUP_TOOLCHAINS=true.
	if extraCaches := setupActionCacheMounts(jobID, step.Uses); len(extraCaches) > 0 {
		activeCaches = append(activeCaches, extraCaches...)
		if opts.SetupToolchains {
			st = applySetupToolchain(jobID, step.Uses, resolvedWith, st, opts)
		}
		return st, activeCaches, nil
	}

	// `actions/upload-artifact@*` -> pure LLB artifact dir (with globs & if-no-files-found).
	if strings.HasPrefix(step.Uses, "actions/upload-artifact") {
		artName := resolvedWith["name"]
		if artName == "" {
			artName = "artifact"
		}
		rawPath := resolvedWith["path"]
		if rawPath == "" {
			rawPath = "."
		}
		ifNoFiles := strings.ToLower(strings.TrimSpace(resolvedWith["if-no-files-found"]))
		st = st.Run(
			llb.Args([]string{"/bin/sh", "-e", "-c", buildUploadArtifactScript(artName, rawPath, workDir, ifNoFiles)}),
			llb.Dir(workDir),
			llb.WithCustomName(fmt.Sprintf("[%s] upload-artifact %s", jobID, artName)),
		).Root()
		return st, activeCaches, nil
	}

	// `actions/download-artifact@*` -> copy from upstream `needs` job states
	// (supports `name`, `pattern`, and `merge-multiple`).
	if strings.HasPrefix(step.Uses, "actions/download-artifact") {
		artName := resolvedWith["name"]
		pattern := resolvedWith["pattern"]
		mergeMultiple := strings.EqualFold(resolvedWith["merge-multiple"], "true")
		destDir := resolvePath(workDir, resolvedWith["path"])
		runOpts := []llb.RunOption{
			llb.Args([]string{"/bin/sh", "-e", "-c", buildDownloadArtifactScript(artName, pattern, mergeMultiple, destDir, depStates)}),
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
		actionImg := llb.Image(img, withMetaOpts(opts, fmt.Sprintf("[%s] pull %s", jobID, img))...)
		return transpileDockerActionStep(ctx, jobID, stepName, img, actionImg, nil, step, resolvedWith, st, workDir, mergedEnv, secretEnvBindings, interp, activeCaches, opts), activeCaches, nil
	}

	// Local composite, docker (image or Dockerfile), or JS actions (`uses: ./path`).
	if strings.HasPrefix(step.Uses, "./") && opts.ReadFile != nil {
		return transpileLocalActionStep(ctx, jobID, idx, stepName, step, resolvedWith, st, srcState, workDir, defaultShell, defaultTimeout, jobContinueOnErr, mergedEnv, interp, activeCaches, opts)
	}

	// Remote actions (`uses: owner/repo[/subpath]@ref`) fetched via BuildKit llb.Git.
	if step.Uses != "" && opts.ResolveRemoteFile != nil {
		return transpileRemoteActionStep(ctx, jobID, idx, stepName, step, resolvedWith, st, srcState, workDir, defaultShell, defaultTimeout, jobContinueOnErr, mergedEnv, interp, activeCaches, opts)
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
	ctx context.Context,
	jobID, stepName, imageRef string,
	actionImg llb.State,
	builtCfg *ocispecs.Image,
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
	var entryArgs, cmdArgs []string
	if ep := resolvedWith["entrypoint"]; ep != "" {
		entryArgs = []string{ep}
	}
	if rawArgs := resolvedWith["args"]; rawArgs != "" {
		cmdArgs = strings.Fields(rawArgs)
	}
	// Phase 2: inspect built Dockerfile or OCI image Entrypoint / Cmd when omitted.
	if len(entryArgs) == 0 {
		cfg := builtCfg
		if cfg == nil && imageRef != "" && opts.MetaResolver != nil {
			cfg = resolveOCIImageConfig(ctx, opts.MetaResolver, imageRef)
		}
		if cfg != nil {
			entryArgs = append(entryArgs, cfg.Config.Entrypoint...)
			if len(cmdArgs) == 0 {
				cmdArgs = append(cmdArgs, cfg.Config.Cmd...)
			}
		}
	}
	args := append(entryArgs, cmdArgs...)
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
	return executeActionSpec(ctx, jobID, idx, stepName, step, data, actionDir, srcState, resolvedWith, st, srcState, workDir, defaultShell, defaultTimeout, jobContinueOnErr, mergedEnv, interp, activeCaches, opts)
}

func transpileRemoteActionStep(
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
	ref, err := ParseRemoteRef(step.Uses)
	if err != nil {
		return st, activeCaches, err
	}
	var (
		data       []byte
		actionRepo llb.State
	)
	for _, name := range []string{"action.yml", "action.yaml"} {
		file := name
		if ref.Subpath != "" {
			file = path.Join(ref.Subpath, name)
		}
		data, actionRepo, err = opts.ResolveRemoteFile(ctx, ref.RepoURL, ref.Ref, file)
		if err == nil {
			break
		}
	}
	if err != nil {
		return st, activeCaches, fmt.Errorf("failed to resolve remote action %q: %w", step.Uses, err)
	}
	return executeActionSpec(ctx, jobID, idx, stepName, step, data, ref.Subpath, actionRepo, resolvedWith, st, srcState, workDir, defaultShell, defaultTimeout, jobContinueOnErr, mergedEnv, interp, activeCaches, opts)
}

func executeActionSpec(
	ctx context.Context,
	jobID string,
	idx int,
	stepName string,
	step *model.Step,
	actionYAML []byte,
	actionDir string,
	actionRepoState llb.State,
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
	spec, err := ParseActionMetadata(actionYAML)
	if err != nil {
		return st, activeCaches, fmt.Errorf("failed to parse action %q: %w", step.Uses, err)
	}

	inputs := make(map[string]any, len(spec.Inputs)+len(resolvedWith))
	for k, def := range spec.Inputs {
		if def.Default != "" {
			inputs[k] = def.Default
		}
	}
	for k, v := range resolvedWith {
		inputs[k] = v
	}

	switch {
	case spec.Using == model.ActionRunsUsingComposite:
		compEnv := mergeMaps(mergedEnv, spec.Env)
		for k, v := range inputs {
			compEnv["INPUT_"+strings.ToUpper(strings.ReplaceAll(k, "-", "_"))] = fmt.Sprint(v)
		}
		compInterp := exprparser.NewInterpeter(&exprparser.EvaluationEnvironment{
			Job:    &model.JobContext{Status: "success"},
			Env:    compEnv,
			Inputs: inputs,
			Vars:   opts.Vars,
		}, exprparser.Config{WorkingDir: workDir, Context: "step"})

		for j := range spec.Steps {
			sub := spec.Steps[j]
			if sub.Name == "" {
				sub.Name = fmt.Sprintf("%s (%d)", stepName, j+1)
			}
			st, activeCaches, err = transpileStep(ctx, jobID, idx*100+j, &sub, st, srcState, nil, compEnv, workDir, defaultShell, defaultTimeout, jobContinueOnErr, compInterp, activeCaches, opts)
			if err != nil {
				return st, activeCaches, err
			}
		}
		if step.ID != "" && len(spec.Outputs) > 0 {
			st = emitCompositeOutputs(jobID, step.ID, spec.Outputs, st, workDir)
		}
		return st, activeCaches, nil

	case spec.Using == model.ActionRunsUsingDocker:
		var (
			actionImg llb.State
			builtCfg  *ocispecs.Image
			imageRef  string
		)
		if strings.HasPrefix(spec.Image, "docker://") {
			imageRef = strings.TrimPrefix(spec.Image, "docker://")
			actionImg = llb.Image(imageRef, withMetaOpts(opts, fmt.Sprintf("[%s] pull %s", jobID, imageRef))...)
		} else if isDockerfileImage(spec.Image) && opts.BuildDockerfile != nil {
			actionImg, builtCfg, err = opts.BuildDockerfile(ctx, actionRepoState, actionDir, spec.Image)
			if err != nil {
				return st, activeCaches, fmt.Errorf("failed to build Dockerfile action %q: %w", step.Uses, err)
			}
		} else {
			st = st.Run(
				llb.Args([]string{"/bin/sh", "-c", fmt.Sprintf("echo 'draxel: docker action %s image %q unsupported'", strings.ReplaceAll(step.Uses, "'", ""), spec.Image)}),
				llb.WithCustomName(fmt.Sprintf("[%s] uses %s", jobID, step.Uses)),
			).Root()
			return st, activeCaches, nil
		}

		runDockerPhase := func(phaseName, entrypoint string, args []string) {
			phaseWith := mergeMaps(resolvedWith)
			if entrypoint != "" {
				phaseWith["entrypoint"] = entrypoint
			}
			if len(args) > 0 {
				phaseWith["args"] = strings.Join(args, " ")
			}
			st = transpileDockerActionStep(ctx, jobID, phaseName, imageRef, actionImg, builtCfg, step, phaseWith, st, workDir, mergedEnv, nil, interp, activeCaches, opts)
		}
		if spec.PreEntry != "" {
			runDockerPhase(stepName+" (pre)", spec.PreEntry, nil)
		}
		runDockerPhase(stepName, spec.Entrypoint, spec.Args)
		if spec.PostEntry != "" {
			runDockerPhase(stepName+" (post)", spec.PostEntry, nil)
		}
		return st, activeCaches, nil

	case isNodeUsing(spec.Using):
		return transpileNodeActionStep(jobID, stepName, spec, actionDir, actionRepoState, inputs, st, workDir, mergedEnv, interp, activeCaches, opts), activeCaches, nil
	}

	st = st.Run(
		llb.Args([]string{"/bin/sh", "-c", fmt.Sprintf("echo 'draxel: action %s (%s) not yet natively transpiled'", strings.ReplaceAll(step.Uses, "'", ""), spec.Using)}),
		llb.WithCustomName(fmt.Sprintf("[%s] uses %s", jobID, step.Uses)),
	).Root()
	return st, activeCaches, nil
}

func transpileNodeActionStep(
	jobID, stepName string,
	spec *ActionSpec,
	actionDir string,
	actionRepoState llb.State,
	inputs map[string]any,
	workspaceState llb.State,
	workDir string,
	mergedEnv map[string]string,
	interp exprparser.Interpreter,
	activeCaches []CacheMountSpec,
	opts Options,
) llb.State {
	nodeImgRef := nodeImageForUsing(spec.Using)
	nodeImg := llb.Image(nodeImgRef, withMetaOpts(opts, fmt.Sprintf("[%s] pull %s", jobID, nodeImgRef))...)

	actionEnv := mergeMaps(mergedEnv, spec.Env)
	for k, v := range inputs {
		actionEnv["INPUT_"+strings.ToUpper(strings.ReplaceAll(k, "-", "_"))] = fmt.Sprint(v)
	}
	actionEnv["GITHUB_WORKSPACE"] = workDir
	actionEnv["GITHUB_ENV"] = "/tmp/github_env"
	actionEnv["GITHUB_PATH"] = "/tmp/github_path"
	actionEnv["GITHUB_OUTPUT"] = "/tmp/github_output"
	actionEnv["GITHUB_STATE"] = "/tmp/github_state"
	actionEnv["GITHUB_STEP_SUMMARY"] = "/tmp/github_step_summary"

	st := workspaceState
	runPhase := func(phase, script, cond string) {
		if script == "" {
			return
		}
		if cond != "" && !evalBool(interp, cond) {
			return
		}
		scriptPath := path.Join("/.draxel/action", actionDir, script)
		runOpts := []llb.RunOption{
			llb.Args([]string{"node", scriptPath}),
			llb.Dir(workDir),
			llb.WithCustomName(fmt.Sprintf("[%s] %s (%s)", jobID, stepName, phase)),
			llb.AddMount(workDir, st),
			llb.AddMount("/.draxel/action", actionRepoState, llb.Readonly),
		}
		runOpts = appendSortedEnv(runOpts, actionEnv)
		runOpts = appendCacheMounts(runOpts, activeCaches)
		runOpts = appendSSH(runOpts, opts.SSH)
		st = nodeImg.Run(runOpts...).GetMount(workDir)
	}

	runPhase("pre", spec.Pre, spec.PreIf)
	runPhase("main", spec.Main, "")
	runPhase("post", spec.Post, spec.PostIf)
	return st
}

func applySetupToolchain(jobID, uses string, with map[string]string, st llb.State, opts Options) llb.State {
	switch {
	case strings.HasPrefix(uses, "actions/setup-go"):
		ver := strings.TrimSpace(with["go-version"])
		if ver == "" {
			ver = "alpine"
		} else {
			ver = strings.TrimPrefix(ver, "v") + "-alpine"
		}
		tcImg := llb.Image("golang:"+ver, withMetaOpts(opts, fmt.Sprintf("[%s] toolchain golang:%s", jobID, ver))...)
		return st.File(llb.Copy(tcImg, "/usr/local/go", "/usr/local/go", &llb.CopyInfo{CreateDestPath: true}),
			llb.WithCustomName(fmt.Sprintf("[%s] install go %s", jobID, ver)),
		).AddEnv("PATH", "/usr/local/go/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin")

	case strings.HasPrefix(uses, "actions/setup-node"):
		ver := strings.TrimSpace(with["node-version"])
		if ver == "" {
			ver = "22-alpine"
		} else {
			ver = strings.TrimPrefix(ver, "v") + "-alpine"
		}
		tcImg := llb.Image("node:"+ver, withMetaOpts(opts, fmt.Sprintf("[%s] toolchain node:%s", jobID, ver))...)
		return st.File(llb.Copy(tcImg, "/usr/local/bin/node", "/usr/local/bin/node", &llb.CopyInfo{CreateDestPath: true}),
			llb.WithCustomName(fmt.Sprintf("[%s] install node %s", jobID, ver)),
		)

	case strings.HasPrefix(uses, "actions/setup-python"):
		ver := strings.TrimSpace(with["python-version"])
		if ver == "" {
			ver = "3-alpine"
		} else {
			ver = ver + "-alpine"
		}
		tcImg := llb.Image("python:"+ver, withMetaOpts(opts, fmt.Sprintf("[%s] toolchain python:%s", jobID, ver))...)
		return st.File(llb.Copy(tcImg, "/usr/local", "/usr/local", &llb.CopyInfo{CopyDirContentsOnly: true, CreateDestPath: true}),
			llb.WithCustomName(fmt.Sprintf("[%s] install python %s", jobID, ver)),
		)
	}
	return st
}
