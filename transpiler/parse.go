package transpiler

import (
	"bytes"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/moby/buildkit/client/llb"
	"github.com/nektos/act/pkg/model"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
	"gopkg.in/yaml.v3"
)

var decodeNodeMu sync.Mutex

// LintWarning carries a human-readable compatibility warning plus optional
// 1-based YAML line number.
type LintWarning struct {
	Message string
	Line    int
}

// WorkflowSummary contains inspected metadata for BuildKit subrequests
// (targets, outline, lint).
type WorkflowSummary struct {
	Name            string
	RunName         string
	Events          []string
	Concurrency     *ConcurrencySpec
	Permissions     map[string]string
	Jobs            []JobSummary
	Secrets         []string
	RequiredSecrets map[string]bool
	Inputs          map[string]string
	CacheMounts     []CacheMountSpec
	Warnings        []string
	LintWarnings    []LintWarning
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
			msg := fmt.Sprintf("workflow concurrency group %q is metadata-only in pure BuildKit LLB", meta.Concurrency.Group)
			summary.Warnings = append(summary.Warnings, msg)
			summary.LintWarnings = append(summary.LintWarnings, LintWarning{Message: msg, Line: meta.Concurrency.Line})
		}
	}

	secretSet := make(map[string]bool)
	reqSecrets := make(map[string]bool)
	if meta != nil {
		for k, spec := range meta.WorkflowCallSecrets {
			secretSet[k] = true
			if spec.Required {
				reqSecrets[k] = true
			}
		}
	}
	for _, id := range sortedJobIDs(wf) {
		job := wf.GetJob(id)
		if job == nil {
			continue
		}
		img := resolveJobImage(job, nil, opts)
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

		addWarn := func(msg string, line int) {
			summary.Warnings = append(summary.Warnings, msg)
			summary.LintWarnings = append(summary.LintWarnings, LintWarning{Message: msg, Line: line})
		}
		if len(job.Services) > 0 {
			addWarn(fmt.Sprintf("job %q declares services which are not started as sidecar daemons in pure LLB", id), job.If.Line)
		}
		if c := job.Container(); c != nil && len(c.Ports) > 0 {
			addWarn(fmt.Sprintf("job %q declares container.ports which are metadata-only in pure BuildKit LLB", id), job.RawContainer.Line)
		}
		if job.Strategy != nil && job.Strategy.MaxParallelString != "" {
			addWarn(fmt.Sprintf("job %q sets strategy.max-parallel=%s (BuildKit controls scheduling concurrency)", id, job.Strategy.MaxParallelString), job.Strategy.RawMatrix.Line)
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
	if len(reqSecrets) > 0 {
		summary.RequiredSecrets = reqSecrets
	}
	return summary, nil
}
