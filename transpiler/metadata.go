package transpiler

import (
	"fmt"
	"strings"

	"github.com/google/shlex"
	"github.com/moby/buildkit/solver/pb"
	"gopkg.in/yaml.v3"
)

// WorkflowMeta captures official GitHub Actions YAML fields that act's
// pkg/model.Workflow struct does not expose directly.
type WorkflowMeta struct {
	RunName             string
	Permissions         map[string]string
	Concurrency         *ConcurrencySpec
	WorkflowCallSecrets map[string]WorkflowCallSecretSpec
	Jobs                map[string]JobMeta
}

// WorkflowCallSecretSpec describes a secret declared under `on.workflow_call.secrets`.
type WorkflowCallSecretSpec struct {
	Description string `yaml:"description"`
	Required    bool   `yaml:"required"`
}

// ConcurrencySpec represents workflow- or job-level `concurrency:`.
type ConcurrencySpec struct {
	Group            string
	CancelInProgress string
	Line             int
}

// EnvironmentSpec represents job-level `environment:`.
type EnvironmentSpec struct {
	Name string
	URL  string
}

// JobMeta captures extended per-job GitHub Actions YAML fields.
type JobMeta struct {
	Permissions     map[string]string
	Concurrency     *ConcurrencySpec
	Environment     *EnvironmentSpec
	ContinueOnError string
}

// ContainerOptions holds parsed Docker-style flags from `container.options`.
type ContainerOptions struct {
	User        string
	WorkDir     string
	Env         map[string]string
	NetworkMode *pb.NetMode
	Entrypoint  string
}

// ParseWorkflowMeta parses `run-name`, `permissions`, `concurrency`, and
// per-job `environment`/`permissions`/`concurrency` from raw workflow YAML.
func ParseWorkflowMeta(data []byte) (*WorkflowMeta, error) {
	var root struct {
		RunName     string    `yaml:"run-name"`
		On          yaml.Node `yaml:"on"`
		Permissions yaml.Node `yaml:"permissions"`
		Concurrency yaml.Node `yaml:"concurrency"`
		Jobs        map[string]struct {
			Permissions     yaml.Node `yaml:"permissions"`
			Concurrency     yaml.Node `yaml:"concurrency"`
			Environment     yaml.Node `yaml:"environment"`
			ContinueOnError yaml.Node `yaml:"continue-on-error"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(data, &root); err != nil {
		return nil, fmt.Errorf("failed to parse workflow metadata: %w", err)
	}

	meta := &WorkflowMeta{
		RunName:             root.RunName,
		Permissions:         decodePermissions(root.Permissions),
		Concurrency:         decodeConcurrency(root.Concurrency),
		WorkflowCallSecrets: decodeWorkflowCallSecrets(root.On),
		Jobs:                make(map[string]JobMeta, len(root.Jobs)),
	}
	for id, j := range root.Jobs {
		meta.Jobs[id] = JobMeta{
			Permissions:     decodePermissions(j.Permissions),
			Concurrency:     decodeConcurrency(j.Concurrency),
			Environment:     decodeEnvironment(j.Environment),
			ContinueOnError: strings.TrimSpace(j.ContinueOnError.Value),
		}
	}
	return meta, nil
}

func decodePermissions(n yaml.Node) map[string]string {
	switch n.Kind {
	case yaml.ScalarNode:
		if n.Value != "" {
			return map[string]string{"_preset": n.Value}
		}
	case yaml.MappingNode:
		var m map[string]string
		if err := n.Decode(&m); err == nil {
			return m
		}
	}
	return nil
}

func decodeConcurrency(n yaml.Node) *ConcurrencySpec {
	switch n.Kind {
	case yaml.ScalarNode:
		if n.Value != "" {
			return &ConcurrencySpec{Group: n.Value, Line: n.Line}
		}
	case yaml.MappingNode:
		var raw struct {
			Group            string    `yaml:"group"`
			CancelInProgress yaml.Node `yaml:"cancel-in-progress"`
		}
		if err := n.Decode(&raw); err == nil && raw.Group != "" {
			return &ConcurrencySpec{
				Group:            raw.Group,
				CancelInProgress: raw.CancelInProgress.Value,
				Line:             n.Line,
			}
		}
	}
	return nil
}

func decodeWorkflowCallSecrets(onNode yaml.Node) map[string]WorkflowCallSecretSpec {
	if onNode.Kind != yaml.MappingNode {
		return nil
	}
	var onMap map[string]yaml.Node
	if err := onNode.Decode(&onMap); err != nil {
		return nil
	}
	wcNode, ok := onMap["workflow_call"]
	if !ok || wcNode.Kind != yaml.MappingNode {
		return nil
	}
	var wc struct {
		Secrets map[string]WorkflowCallSecretSpec `yaml:"secrets"`
	}
	if err := wcNode.Decode(&wc); err != nil {
		return nil
	}
	return wc.Secrets
}

func decodeEnvironment(n yaml.Node) *EnvironmentSpec {
	switch n.Kind {
	case yaml.ScalarNode:
		if n.Value != "" {
			return &EnvironmentSpec{Name: n.Value}
		}
	case yaml.MappingNode:
		var raw EnvironmentSpec
		if err := n.Decode(&raw); err == nil && raw.Name != "" {
			return &raw
		}
	}
	return nil
}

// ParseContainerOptions parses common flags from GitHub Actions `container.options`
// into BuildKit-native LLB settings.
func ParseContainerOptions(raw string) ContainerOptions {
	out := ContainerOptions{Env: make(map[string]string)}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return out
	}
	tokens, err := shlex.Split(raw)
	if err != nil {
		tokens = strings.Fields(raw)
	}
	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		next := func() (string, bool) {
			if i+1 < len(tokens) {
				i++
				return tokens[i], true
			}
			return "", false
		}
		switch {
		case tok == "-u" || tok == "--user":
			if v, ok := next(); ok {
				out.User = v
			}
		case strings.HasPrefix(tok, "--user="):
			out.User = strings.TrimPrefix(tok, "--user=")
		case tok == "-w" || tok == "--workdir":
			if v, ok := next(); ok {
				out.WorkDir = v
			}
		case strings.HasPrefix(tok, "--workdir="):
			out.WorkDir = strings.TrimPrefix(tok, "--workdir=")
		case tok == "-e" || tok == "--env":
			if v, ok := next(); ok {
				if k, val, found := strings.Cut(v, "="); found {
					out.Env[k] = val
				}
			}
		case strings.HasPrefix(tok, "--env="):
			kv := strings.TrimPrefix(tok, "--env=")
			if k, val, found := strings.Cut(kv, "="); found {
				out.Env[k] = val
			}
		case tok == "--network" || tok == "--net":
			if v, ok := next(); ok {
				if nm, ok := parseNetMode(v); ok {
					out.NetworkMode = &nm
				}
			}
		case strings.HasPrefix(tok, "--network="):
			if nm, ok := parseNetMode(strings.TrimPrefix(tok, "--network=")); ok {
				out.NetworkMode = &nm
			}
		case tok == "--entrypoint":
			if v, ok := next(); ok {
				out.Entrypoint = v
			}
		case strings.HasPrefix(tok, "--entrypoint="):
			out.Entrypoint = strings.TrimPrefix(tok, "--entrypoint=")
		}
	}
	return out
}

func parseNetMode(s string) (pb.NetMode, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "none":
		return pb.NetMode_NONE, true
	case "host":
		return pb.NetMode_HOST, true
	case "sandbox", "bridge", "default":
		return pb.NetMode_UNSET, true
	default:
		return pb.NetMode_UNSET, false
	}
}
