package transpiler

import (
	"bytes"
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/moby/buildkit/client/llb"
	"github.com/nektos/act/pkg/exprparser"
	"github.com/nektos/act/pkg/model"
	"gopkg.in/yaml.v3"
)

var (
	secretRefPattern = regexp.MustCompile(`\$\{\{\s*secrets\.([A-Za-z0-9_]+)\s*\}\}`)
	exprRefPattern   = regexp.MustCompile(`\$\{\{\s*(.*?)\s*\}\}`)
)

// ParseWorkflow parses a GitHub Actions workflow YAML document using act's model.
func ParseWorkflow(data []byte) (*model.Workflow, error) {
	wf, err := model.ReadWorkflow(bytes.NewReader(data), false)
	if err != nil {
		return nil, fmt.Errorf("failed to parse workflow YAML: %w", err)
	}
	return wf, nil
}

// Transpile converts a GitHub Actions workflow YAML file into a BuildKit LLB State.
//
// It reuses act/pkg/model for workflow parsing and job dependency ordering,
// act/pkg/exprparser for `${{ }}` expression evaluation, and BuildKit's llb
// package for constructing a cacheable, parallel DAG.
func Transpile(_ context.Context, data []byte, srcState llb.State, opts Options) (llb.State, error) {
	wf, err := ParseWorkflow(data)
	if err != nil {
		return llb.Scratch(), err
	}

	if opts.DefaultImage == "" {
		opts.DefaultImage = DefaultRunnerImage
	}
	if opts.WorkspaceDir == "" {
		opts.WorkspaceDir = DefaultWorkspaceDir
	}
	if opts.RunnerImageMap == nil {
		opts.RunnerImageMap = DefaultRunnerImages()
	}

	stages, err := orderJobStages(wf, opts.TargetJob)
	if err != nil {
		return llb.Scratch(), err
	}
	if len(stages) == 0 {
		return llb.Scratch(), fmt.Errorf("workflow contains no runnable jobs")
	}

	jobStates := make(map[string]llb.State, len(wf.Jobs))
	var lastStageStates []llb.State

	for _, stage := range stages {
		stageStates := make([]llb.State, 0, len(stage))
		for _, jobID := range stage {
			job := wf.GetJob(jobID)
			if job == nil {
				continue
			}

			st, err := transpileJob(wf, jobID, job, srcState, jobStates, opts)
			if err != nil {
				return llb.Scratch(), fmt.Errorf("job %q: %w", jobID, err)
			}
			jobStates[jobID] = st
			stageStates = append(stageStates, st)
		}
		lastStageStates = stageStates
	}

	if opts.TargetJob != "" {
		if st, ok := jobStates[opts.TargetJob]; ok {
			return st, nil
		}
		return llb.Scratch(), fmt.Errorf("target job %q not found", opts.TargetJob)
	}

	if len(lastStageStates) == 1 {
		return lastStageStates[0], nil
	}
	return llb.Merge(lastStageStates, llb.WithCustomName("[draxel] merge parallel jobs")), nil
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
			job := wf.GetJob(id)
			if job == nil {
				return
			}
			for _, dep := range job.Needs() {
				mark(dep)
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

func transpileJob(
	wf *model.Workflow,
	jobID string,
	job *model.Job,
	srcState llb.State,
	depStates map[string]llb.State,
	opts Options,
) (llb.State, error) {
	image := resolveJobImage(job, opts)
	st := llb.Image(image, llb.WithCustomName(fmt.Sprintf("[%s] pull %s", jobID, image)))

	// Merge workflow-level, option-level, and job-level env.
	env := make(map[string]string)
	for k, v := range wf.Env {
		env[k] = v
	}
	for k, v := range opts.Env {
		env[k] = v
	}
	for k, v := range decodeEnvNode(job.Env) {
		env[k] = v
	}

	workDir := opts.WorkspaceDir
	if job.Defaults.Run.WorkingDirectory != "" {
		workDir = job.Defaults.Run.WorkingDirectory
	} else if wf.Defaults.Run.WorkingDirectory != "" {
		workDir = wf.Defaults.Run.WorkingDirectory
	}

	st = st.Dir(workDir)

	// Wait on `needs` job states to preserve DAG ordering.
	if needs := job.Needs(); len(needs) > 0 {
		deps := make([]llb.State, 0, len(needs))
		for _, dep := range needs {
			if ds, ok := depStates[dep]; ok {
				deps = append(deps, ds)
			}
		}
		if len(deps) > 0 {
			st = llb.Merge(append([]llb.State{st}, deps...), llb.WithCustomName(fmt.Sprintf("[%s] wait for %s", jobID, strings.Join(needs, ","))))
		}
	}

	evalEnv := &exprparser.EvaluationEnvironment{
		Env:    env,
		Inputs: toAnyMap(opts.Inputs),
	}
	interp := exprparser.NewInterpeter(evalEnv, exprparser.Config{
		WorkingDir: workDir,
	})

	for i, step := range job.Steps {
		if step == nil {
			continue
		}
		stepName := step.Name
		if stepName == "" {
			if step.Uses != "" {
				stepName = step.Uses
			} else {
				stepName = fmt.Sprintf("step %d", i+1)
			}
		}

		// Handle `actions/checkout` by copying the BuildKit context into the workspace.
		if strings.HasPrefix(step.Uses, "actions/checkout") {
			st = st.File(
				llb.Copy(srcState, "/", workDir, &llb.CopyInfo{
					CopyDirContentsOnly: true,
					CreateDestPath:      true,
				}),
				llb.WithCustomName(fmt.Sprintf("[%s] %s", jobID, stepName)),
			)
			continue
		}

		if step.Run != "" {
			cmd := interpolateString(interp, step.Run)
			runOpts := []llb.RunOption{
				llb.Args([]string{"/bin/sh", "-e", "-c", cmd}),
				llb.WithCustomName(fmt.Sprintf("[%s] %s", jobID, stepName)),
			}

			stepDir := workDir
			if step.WorkingDirectory != "" {
				stepDir = step.WorkingDirectory
			}
			runOpts = append(runOpts, llb.Dir(stepDir))

			// Apply merged env + step env deterministically.
			stepEnv := decodeEnvNode(step.Env)
			mergedEnv := make(map[string]string, len(env)+len(stepEnv))
			for k, v := range env {
				mergedEnv[k] = v
			}
			for k, v := range stepEnv {
				mergedEnv[k] = v
			}
			keys := make([]string, 0, len(mergedEnv))
			for k := range mergedEnv {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				runOpts = append(runOpts, llb.AddEnv(k, mergedEnv[k]))
			}

			// Mount any referenced or configured BuildKit secrets.
			for _, secretID := range collectSecrets(step.Run, stepEnv, opts.Secrets) {
				runOpts = append(runOpts, llb.AddSecret(
					fmt.Sprintf("/run/secrets/%s", secretID),
					llb.SecretID(secretID),
					llb.SecretAsEnv(true),
				))
			}

			st = st.Run(runOpts...).Root()
			continue
		}

		if step.Uses != "" {
			// Emit an explicit, cacheable step noting external action usage.
			st = st.Run(
				llb.Args([]string{"/bin/sh", "-c", fmt.Sprintf("echo 'draxel: action %s is not yet natively transpiled'", step.Uses)}),
				llb.WithCustomName(fmt.Sprintf("[%s] uses %s", jobID, step.Uses)),
			).Root()
		}
	}

	return st, nil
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

func collectSecrets(script string, stepEnv map[string]string, extra []string) []string {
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
	for _, m := range secretRefPattern.FindAllStringSubmatch(script, -1) {
		add(m[1])
	}
	for _, v := range stepEnv {
		for _, m := range secretRefPattern.FindAllStringSubmatch(v, -1) {
			add(m[1])
		}
	}
	sort.Strings(out)
	return out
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

func decodeEnvNode(node yaml.Node) map[string]string {
	if node.Kind == 0 {
		return nil
	}
	var out map[string]string
	if err := node.Decode(&out); err != nil {
		return nil
	}
	return out
}

func interpolateString(interp exprparser.Interpreter, s string) string {
	if interp == nil || !strings.Contains(s, "${{") {
		return s
	}
	return exprRefPattern.ReplaceAllStringFunc(s, func(match string) string {
		if secretRefPattern.MatchString(match) {
			return match
		}
		res, err := interp.Evaluate(match, exprparser.DefaultStatusCheckNone)
		if err != nil || res == nil {
			return match
		}
		return fmt.Sprint(res)
	})
}
