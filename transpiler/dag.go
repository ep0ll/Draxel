package transpiler

import (
	"fmt"
	"sort"
	"strings"

	"github.com/moby/buildkit/client/llb"
	"github.com/nektos/act/pkg/model"
)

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

// applyNeedsBarrier attaches upstream job states as readonly mounts on a no-op
// step so BuildKit enforces DAG ordering without file conflicts across images.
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
