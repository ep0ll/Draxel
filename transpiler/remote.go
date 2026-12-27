package transpiler

import (
	"bytes"
	"fmt"
	"strings"

	"github.com/nektos/act/pkg/model"
	"gopkg.in/yaml.v3"
)

// RemoteActionRef represents a parsed GitHub Actions remote reference such as
// `owner/repo@ref`, `owner/repo/sub/path@ref`, or `owner/repo/.github/workflows/ci.yml@ref`.
type RemoteActionRef struct {
	Owner   string
	Repo    string
	Subpath string
	Ref     string
	RepoURL string
}

// ParseRemoteRef parses a remote action or reusable workflow `uses:` reference.
func ParseRemoteRef(uses string) (*RemoteActionRef, error) {
	uses = strings.TrimSpace(uses)
	if uses == "" || strings.HasPrefix(uses, "./") || strings.HasPrefix(uses, "docker://") {
		return nil, fmt.Errorf("not a remote reference: %q", uses)
	}
	repoAndPath, ref, ok := strings.Cut(uses, "@")
	if !ok || strings.TrimSpace(ref) == "" {
		return nil, fmt.Errorf("remote reference %q is missing @<ref>", uses)
	}
	parts := strings.Split(strings.Trim(repoAndPath, "/"), "/")
	if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
		return nil, fmt.Errorf("invalid remote reference %q: expected owner/repo[/path]@ref", uses)
	}
	subpath := ""
	if len(parts) > 2 {
		subpath = strings.Join(parts[2:], "/")
	}
	return &RemoteActionRef{
		Owner:   parts[0],
		Repo:    parts[1],
		Subpath: subpath,
		Ref:     strings.TrimSpace(ref),
		RepoURL: fmt.Sprintf("https://github.com/%s/%s.git", parts[0], parts[1]),
	}, nil
}

// ActionSpec wraps parsed `action.yml` metadata, reusing act's model.Action
// while also allowing newer `runs.using: node24` runtimes.
type ActionSpec struct {
	Name        string
	Description string
	Inputs      map[string]model.Input
	Outputs     map[string]model.Output
	Using       string
	Env         map[string]string
	Main        string
	Pre         string
	PreIf       string
	Post        string
	PostIf      string
	Image       string
	PreEntry    string
	Entrypoint  string
	PostEntry   string
	Args        []string
	Steps       []model.Step
}

// ParseActionMetadata parses an action.yml / action.yaml file using act/pkg/model.ReadAction
// with a fallback decoder for newer node runtimes (e.g. `node24`) not yet listed in act.
func ParseActionMetadata(data []byte) (*ActionSpec, error) {
	if act, err := model.ReadAction(bytes.NewReader(data)); err == nil && act != nil {
		return &ActionSpec{
			Name:        act.Name,
			Description: act.Description,
			Inputs:      act.Inputs,
			Outputs:     act.Outputs,
			Using:       string(act.Runs.Using),
			Env:         act.Runs.Env,
			Main:        act.Runs.Main,
			Pre:         act.Runs.Pre,
			PreIf:       act.Runs.PreIf,
			Post:        act.Runs.Post,
			PostIf:      act.Runs.PostIf,
			Image:       act.Runs.Image,
			PreEntry:    act.Runs.PreEntrypoint,
			Entrypoint:  act.Runs.Entrypoint,
			PostEntry:   act.Runs.PostEntrypoint,
			Args:        act.Runs.Args,
			Steps:       act.Runs.Steps,
		}, nil
	} else if err != nil && !strings.Contains(strings.ToLower(err.Error()), "node") {
		return nil, err
	}

	var raw struct {
		Name        string                  `yaml:"name"`
		Description string                  `yaml:"description"`
		Inputs      map[string]model.Input  `yaml:"inputs"`
		Outputs     map[string]model.Output `yaml:"outputs"`
		Runs        struct {
			Using          string            `yaml:"using"`
			Env            map[string]string `yaml:"env"`
			Main           string            `yaml:"main"`
			Pre            string            `yaml:"pre"`
			PreIf          string            `yaml:"pre-if"`
			Post           string            `yaml:"post"`
			PostIf         string            `yaml:"post-if"`
			Image          string            `yaml:"image"`
			PreEntrypoint  string            `yaml:"pre-entrypoint"`
			Entrypoint     string            `yaml:"entrypoint"`
			PostEntrypoint string            `yaml:"post-entrypoint"`
			Args           []string          `yaml:"args"`
			Steps          []model.Step      `yaml:"steps"`
		} `yaml:"runs"`
	}
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return nil, err
	}
	preIf := raw.Runs.PreIf
	if preIf == "" {
		preIf = "always()"
	}
	postIf := raw.Runs.PostIf
	if postIf == "" {
		postIf = "always()"
	}
	return &ActionSpec{
		Name:        raw.Name,
		Description: raw.Description,
		Inputs:      raw.Inputs,
		Outputs:     raw.Outputs,
		Using:       strings.ToLower(strings.TrimSpace(raw.Runs.Using)),
		Env:         raw.Runs.Env,
		Main:        raw.Runs.Main,
		Pre:         raw.Runs.Pre,
		PreIf:       preIf,
		Post:        raw.Runs.Post,
		PostIf:      postIf,
		Image:       raw.Runs.Image,
		PreEntry:    raw.Runs.PreEntrypoint,
		Entrypoint:  raw.Runs.Entrypoint,
		PostEntry:   raw.Runs.PostEntrypoint,
		Args:        raw.Runs.Args,
		Steps:       raw.Runs.Steps,
	}, nil
}

func isNodeUsing(using string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(using)), "node")
}

func nodeImageForUsing(using string) string {
	ver := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(using)), "node")
	switch ver {
	case "12", "16", "18", "20", "22", "24":
		return fmt.Sprintf("node:%s-alpine", ver)
	default:
		return "node:20-alpine"
	}
}

func isDockerfileImage(img string) bool {
	l := strings.ToLower(strings.TrimSpace(img))
	return l == "dockerfile" || strings.HasSuffix(l, "/dockerfile") || strings.HasPrefix(l, "dockerfile.")
}
