package frontend

import (
	"context"
	"encoding/json"
	"fmt"
	"path"
	"strings"

	"github.com/dexnore/lumet/builder"
	"github.com/dexnore/lumet/frontend"
	"github.com/dexnore/lumet/gateway"
	"github.com/dexnore/lumet/solver"
	"github.com/draxel/draxel/transpiler"
	"github.com/draxel/draxel/version"
	"github.com/moby/buildkit/client/llb"
	"github.com/moby/buildkit/client/llb/sourceresolver"
	"github.com/moby/buildkit/exporter/containerimage/exptypes"
	gwclient "github.com/moby/buildkit/frontend/gateway/client"
	"github.com/moby/buildkit/frontend/subrequests/lint"
	"github.com/moby/buildkit/frontend/subrequests/outline"
	"github.com/moby/buildkit/frontend/subrequests/targets"
	"github.com/moby/buildkit/solver/pb"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
)

const (
	defaultWorkflowFile = ".github/workflows/ci.yml"
)

func cleanSnapshotPath(name string) (string, error) {
	cleaned := strings.TrimPrefix(path.Clean("/"+name), "/")
	if cleaned == "" || cleaned == "." {
		return "", fmt.Errorf("invalid filename %q", name)
	}
	return cleaned, nil
}

// BuildFunc returns a BuildKit gwclient.BuildFunc wired through lumet's
// builder, gateway, and solver packages, BuildKit's sourceresolver, and
// transpiling GitHub Actions YAML workflows into pure BuildKit LLB.
func BuildFunc() gwclient.BuildFunc {
	return builder.NewBuildFunc(func(ctx context.Context, c frontend.Client) (*gwclient.Result, error) {
		opts := c.BuildOpts().Opts
		rawFilename := opts["filename"]
		if rawFilename == "" {
			rawFilename = defaultWorkflowFile
		}
		filename, err := cleanSnapshotPath(rawFilename)
		if err != nil {
			return nil, err
		}

		// Load the workflow definition from the BuildKit "dockerfile" local context
		// (matching buildctl --local dockerfile=. and docker buildx build -f ...).
		defSt := llb.Local("dockerfile",
			llb.SharedKeyHint("dockerfile"),
			llb.SessionID(c.BuildOpts().SessionID),
			llb.WithCustomName("[internal] load workflow definition"),
		)
		def, err := defSt.Marshal(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal local dockerfile context: %w", err)
		}
		defRes, err := c.Solve(ctx, gwclient.SolveRequest{
			Definition: def.ToPB(),
		})
		if err != nil {
			return nil, fmt.Errorf("failed to resolve local dockerfile context: %w", err)
		}
		ref, err := defRes.SingleRef()
		if err != nil {
			return nil, err
		}

		data, err := ref.ReadFile(ctx, gwclient.ReadRequest{
			Filename: filename,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to read %q from local dockerfile context: %w", filename, err)
		}

		src := NewSource(c, filename, data)
		resolveMode := opts["image-resolve-mode"]

		gw := gateway.New(c,
			gateway.WithFrontendDetector(gateway.NewSyntaxDetector(
				"",
				ParseSyntax,
				gateway.IsExternalByAnnotation(RevisionAnnotationKey, version.Revision, resolveMode),
			)),
		)

		res, _, err := gw.HandleRequest(ctx, src, gateway.RequestHandler{
			ExternalFrontend: func(ctx context.Context, ref string) (*gwclient.Result, error) {
				return solver.ForwardGateway(ctx, c, ref)
			},
			ListTargets: func(ctx context.Context) (*targets.List, error) {
				return handleListTargets(data, opts)
			},
			Outline: func(ctx context.Context) (*outline.Outline, error) {
				return handleOutline(data, opts)
			},
			Lint: func(ctx context.Context) (*lint.LintResults, error) {
				return handleLint(src, data, opts)
			},
			Build: func(ctx context.Context) (*gwclient.Result, error) {
				return buildWorkflow(ctx, c, src, ref, data, opts)
			},
		})
		return res, err
	})
}

func buildWorkflow(ctx context.Context, c frontend.Client, src *Source, defRef gwclient.Reference, data []byte, opts map[string]string) (*gwclient.Result, error) {
	// Source context passed via --local context=. (or docker buildx build .)
	srcState := llb.Local("context",
		llb.SharedKeyHint("context"),
		llb.SessionID(c.BuildOpts().SessionID),
		llb.WithCustomName("[internal] load build context"),
	)

	// Read local actions / reusable workflows from the BuildKit dockerfile/source ref.
	readFile := func(ctx context.Context, name string) ([]byte, error) {
		cleaned, err := cleanSnapshotPath(name)
		if err != nil {
			return nil, err
		}
		return defRef.ReadFile(ctx, gwclient.ReadRequest{
			Filename: cleaned,
		})
	}

	imr := sourceresolver.NewImageMetaResolver(c)

	trOpts := transpiler.OptionsFromBuildOpts(opts)
	if trOpts.WorkflowPath == "" {
		trOpts.WorkflowPath = src.Filename()
	}
	trOpts.ReadFile = readFile
	trOpts.MetaResolver = imr

	// Cache solved git refs per build request so multiple actions/files from the
	// same repo@ref share one BuildKit llb.Git solve.
	gitRefs := make(map[string]struct {
		state llb.State
		ref   gwclient.Reference
	})
	trOpts.ResolveRemoteFile = func(ctx context.Context, repoURL, gitRef, filename string) ([]byte, llb.State, error) {
		key := repoURL + "@" + gitRef
		cached, ok := gitRefs[key]
		if !ok {
			gitSt := llb.Git(repoURL, gitRef, llb.WithCustomName(fmt.Sprintf("[internal] git %s", key)))
			gitDef, err := gitSt.Marshal(ctx)
			if err != nil {
				return nil, llb.Scratch(), err
			}
			gitRes, err := c.Solve(ctx, gwclient.SolveRequest{
				Definition: gitDef.ToPB(),
			})
			if err != nil {
				return nil, llb.Scratch(), err
			}
			ref, err := gitRes.SingleRef()
			if err != nil {
				return nil, llb.Scratch(), err
			}
			cached = struct {
				state llb.State
				ref   gwclient.Reference
			}{state: gitSt, ref: ref}
			gitRefs[key] = cached
		}
		cleaned, err := cleanSnapshotPath(filename)
		if err != nil {
			return nil, llb.Scratch(), err
		}
		dt, err := cached.ref.ReadFile(ctx, gwclient.ReadRequest{
			Filename: cleaned,
		})
		if err != nil {
			return nil, llb.Scratch(), err
		}
		return dt, cached.state, nil
	}

	// Build local/remote Docker actions whose `runs.image` is a Dockerfile via
	// BuildKit's built-in `dockerfile.v0` frontend (zero Docker CLI).
	trOpts.BuildDockerfile = func(ctx context.Context, actionRepo llb.State, actionDir, dockerfile string) (llb.State, *ocispecs.Image, error) {
		ctxState := actionRepo
		if actionDir != "" && actionDir != "." {
			ctxState = llb.Scratch().File(llb.Copy(actionRepo, actionDir, "/", &llb.CopyInfo{
				CopyDirContentsOnly: true,
			}))
		}
		ctxDef, err := ctxState.Marshal(ctx)
		if err != nil {
			return llb.Scratch(), nil, err
		}
		dfName := path.Base(dockerfile)
		res, err := c.Solve(ctx, gwclient.SolveRequest{
			Frontend: "dockerfile.v0",
			FrontendOpt: map[string]string{
				"filename": dfName,
			},
			FrontendInputs: map[string]*pb.Definition{
				"context":    ctxDef.ToPB(),
				"dockerfile": ctxDef.ToPB(),
			},
		})
		if err != nil {
			return llb.Scratch(), nil, err
		}
		ref, err := res.SingleRef()
		if err != nil {
			return llb.Scratch(), nil, err
		}
		st, err := ref.ToState()
		if err != nil {
			return llb.Scratch(), nil, err
		}
		var cfg *ocispecs.Image
		if dt, ok := res.Metadata[exptypes.ExporterImageConfigKey]; ok && len(dt) > 0 {
			var parsed ocispecs.Image
			if json.Unmarshal(dt, &parsed) == nil {
				cfg = &parsed
			}
		}
		return st, cfg, nil
	}

	trRes, err := transpiler.TranspileWithResult(ctx, data, srcState, trOpts)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", src.Filename(), err)
	}

	def, err := trRes.State.Marshal(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal workflow LLB: %w", err)
	}

	res, err := c.Solve(ctx, gwclient.SolveRequest{
		Definition: def.ToPB(),
	})
	if err != nil {
		return nil, err
	}

	if trRes.ImageConfig != nil {
		cfgBytes, err := json.Marshal(trRes.ImageConfig)
		if err == nil {
			res.AddMeta(exptypes.ExporterImageConfigKey, cfgBytes)
		}
	}

	return res, nil
}

func handleListTargets(data []byte, opts map[string]string) (*targets.List, error) {
	summary, err := transpiler.InspectWorkflow(data, transpiler.OptionsFromBuildOpts(opts))
	if err != nil {
		return nil, err
	}
	list := &targets.List{
		Targets: make([]targets.Target, 0, len(summary.Jobs)),
	}
	for i, j := range summary.Jobs {
		list.Targets = append(list.Targets, targets.Target{
			Name:        j.ID,
			Default:     i == len(summary.Jobs)-1,
			Description: j.Description,
			Base:        j.Image,
		})
	}
	return list, nil
}

func handleOutline(data []byte, opts map[string]string) (*outline.Outline, error) {
	summary, err := transpiler.InspectWorkflow(data, transpiler.OptionsFromBuildOpts(opts))
	if err != nil {
		return nil, err
	}
	out := &outline.Outline{
		Name:        summary.Name,
		Description: fmt.Sprintf("GitHub Actions workflow (%d jobs)", len(summary.Jobs)),
	}
	for k, v := range summary.Inputs {
		out.Args = append(out.Args, outline.Arg{
			Name:  "INPUT_" + k,
			Value: v,
		})
	}
	for _, s := range summary.Secrets {
		out.Secrets = append(out.Secrets, outline.Secret{
			Name:     s,
			Required: summary.RequiredSecrets[s],
		})
	}
	for _, c := range summary.CacheMounts {
		out.Cache = append(out.Cache, outline.CacheMount{
			ID: c.ID,
		})
	}
	return out, nil
}

func handleLint(src *Source, data []byte, opts map[string]string) (*lint.LintResults, error) {
	results := &lint.LintResults{}
	sm := src.Sources()
	srcIdx := 0
	if sm != nil {
		if sm.Definition != nil {
			srcIdx = results.AddSource(sm)
		} else {
			results.Sources = append(results.Sources, &pb.SourceInfo{
				Filename: sm.Filename,
				Language: sm.Language,
				Data:     sm.Data,
			})
		}
	}

	trOpts := transpiler.OptionsFromBuildOpts(opts)
	trOpts.Strict = true
	summary, err := transpiler.InspectWorkflow(data, trOpts)
	if err != nil {
		results.Error = &lint.BuildError{
			Message: err.Error(),
			Location: pb.Location{
				SourceIndex: int32(srcIdx),
			},
		}
		return results, nil
	}
	for _, lw := range summary.LintWarnings {
		results.Warnings = append(results.Warnings, lint.Warning{
			RuleName: "DraxelCompatibility",
			Detail:   lw.Message,
			Location: &pb.Location{
				SourceIndex: int32(srcIdx),
				Ranges:      WrapRange(lw.Line),
			},
		})
	}
	return results, nil
}

// WrapRange converts a 1-based line number into a pb.Range slice.
func WrapRange(line int) []*pb.Range {
	if line <= 0 {
		return nil
	}
	return []*pb.Range{
		{
			Start: &pb.Position{Line: int32(line)},
			End:   &pb.Position{Line: int32(line)},
		},
	}
}
