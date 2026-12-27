package transpiler

import (
	"fmt"
	"sort"
	"strings"

	"github.com/nektos/act/pkg/model"
	"github.com/nektos/act/pkg/workflowpattern"
)

// TriggerDecision describes whether a workflow should execute for the
// configured event, branch/tag, changed paths, and activity type.
type TriggerDecision struct {
	Run    bool
	Reason string
}

type eventFilter struct {
	Types          []string
	Branches       []string
	BranchesIgnore []string
	Tags           []string
	TagsIgnore     []string
	Paths          []string
	PathsIgnore    []string
}

// ShouldRunWorkflow evaluates GitHub Actions `on.<event>` trigger filters
// (branches, branches-ignore, tags, tags-ignore, paths, paths-ignore, types)
// using act's pkg/workflowpattern matcher.
func ShouldRunWorkflow(wf *model.Workflow, opts Options) (TriggerDecision, error) {
	if wf == nil {
		return TriggerDecision{Run: false, Reason: "workflow is nil"}, nil
	}
	// Only enforce trigger filtering when explicitly requested or when any
	// filter input (branch, tag, changed files, event action) is supplied.
	hasFilterInputs := opts.Branch != "" || opts.Tag != "" || len(opts.ChangedFiles) > 0 || opts.EventAction != ""
	if !opts.EnforceTriggers && !hasFilterInputs {
		return TriggerDecision{Run: true}, nil
	}

	events := wf.On()
	if len(events) == 0 {
		return TriggerDecision{Run: true}, nil
	}

	eventName := opts.Event
	if eventName == "" {
		eventName = "push"
	}

	if !containsString(events, eventName) {
		return TriggerDecision{
			Run:    false,
			Reason: fmt.Sprintf("event %q not in workflow triggers [%s]", eventName, strings.Join(events, ", ")),
		}, nil
	}

	f := parseEventFilter(wf.OnEvent(eventName))
	tw := &workflowpattern.EmptyTraceWriter{}

	if opts.EventAction != "" && len(f.Types) > 0 && !containsString(f.Types, opts.EventAction) {
		return TriggerDecision{
			Run:    false,
			Reason: fmt.Sprintf("event action %q not in %s.types [%s]", opts.EventAction, eventName, strings.Join(f.Types, ", ")),
		}, nil
	}

	if opts.Branch != "" {
		if skip, err := matchInclude(f.Branches, []string{opts.Branch}, tw); err != nil {
			return TriggerDecision{}, fmt.Errorf("invalid %s.branches pattern: %w", eventName, err)
		} else if skip {
			return TriggerDecision{Run: false, Reason: fmt.Sprintf("branch %q excluded by %s.branches", opts.Branch, eventName)}, nil
		}
		if ignore, err := matchIgnore(f.BranchesIgnore, []string{opts.Branch}, tw); err != nil {
			return TriggerDecision{}, fmt.Errorf("invalid %s.branches-ignore pattern: %w", eventName, err)
		} else if ignore {
			return TriggerDecision{Run: false, Reason: fmt.Sprintf("branch %q ignored by %s.branches-ignore", opts.Branch, eventName)}, nil
		}
	}

	if opts.Tag != "" {
		if skip, err := matchInclude(f.Tags, []string{opts.Tag}, tw); err != nil {
			return TriggerDecision{}, fmt.Errorf("invalid %s.tags pattern: %w", eventName, err)
		} else if skip {
			return TriggerDecision{Run: false, Reason: fmt.Sprintf("tag %q excluded by %s.tags", opts.Tag, eventName)}, nil
		}
		if ignore, err := matchIgnore(f.TagsIgnore, []string{opts.Tag}, tw); err != nil {
			return TriggerDecision{}, fmt.Errorf("invalid %s.tags-ignore pattern: %w", eventName, err)
		} else if ignore {
			return TriggerDecision{Run: false, Reason: fmt.Sprintf("tag %q ignored by %s.tags-ignore", opts.Tag, eventName)}, nil
		}
	}

	if len(opts.ChangedFiles) > 0 {
		if skip, err := matchInclude(f.Paths, opts.ChangedFiles, tw); err != nil {
			return TriggerDecision{}, fmt.Errorf("invalid %s.paths pattern: %w", eventName, err)
		} else if skip {
			return TriggerDecision{Run: false, Reason: fmt.Sprintf("changed files excluded by %s.paths", eventName)}, nil
		}
		if ignore, err := matchIgnore(f.PathsIgnore, opts.ChangedFiles, tw); err != nil {
			return TriggerDecision{}, fmt.Errorf("invalid %s.paths-ignore pattern: %w", eventName, err)
		} else if ignore {
			return TriggerDecision{Run: false, Reason: fmt.Sprintf("changed files ignored by %s.paths-ignore", eventName)}, nil
		}
	}

	return TriggerDecision{Run: true}, nil
}

func matchInclude(rawPatterns, inputs []string, tw workflowpattern.TraceWriter) (bool, error) {
	if len(rawPatterns) == 0 {
		return false, nil
	}
	compiled, err := workflowpattern.CompilePatterns(rawPatterns...)
	if err != nil {
		return false, err
	}
	return workflowpattern.Skip(compiled, inputs, tw), nil
}

func matchIgnore(rawPatterns, inputs []string, tw workflowpattern.TraceWriter) (bool, error) {
	if len(rawPatterns) == 0 {
		return false, nil
	}
	compiled, err := workflowpattern.CompilePatterns(rawPatterns...)
	if err != nil {
		return false, err
	}
	return workflowpattern.Filter(compiled, inputs, tw), nil
}

func parseEventFilter(raw any) eventFilter {
	m, ok := raw.(map[string]any)
	if !ok || m == nil {
		return eventFilter{}
	}
	return eventFilter{
		Types:          toStringSlice(m["types"]),
		Branches:       toStringSlice(m["branches"]),
		BranchesIgnore: toStringSlice(m["branches-ignore"]),
		Tags:           toStringSlice(m["tags"]),
		TagsIgnore:     toStringSlice(m["tags-ignore"]),
		Paths:          toStringSlice(m["paths"]),
		PathsIgnore:    toStringSlice(m["paths-ignore"]),
	}
}

func toStringSlice(raw any) []string {
	switch v := raw.(type) {
	case string:
		if v == "" {
			return nil
		}
		return []string{v}
	case []string:
		return v
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			out = append(out, fmt.Sprint(item))
		}
		return out
	default:
		return nil
	}
}

// sortedEvents returns a deterministic list of workflow trigger event names.
func sortedEvents(wf *model.Workflow) []string {
	events := wf.On()
	sort.Strings(events)
	return events
}
