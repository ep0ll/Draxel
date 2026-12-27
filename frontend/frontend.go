package frontend

import (
	"context"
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
	gwclient "github.com/moby/buildkit/frontend/gateway/client"
	"github.com/moby/buildkit/solver/pb"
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
// builder, gateway, and solver packages, transpiling GitHub Actions YAML
// workflows into BuildKit LLB.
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
			Build: func(ctx context.Context) (*gwclient.Result, error) {
				return buildWorkflow(ctx, c, src, data, opts)
			},
		})
		return res, err
	})
}

func buildWorkflow(ctx context.Context, c frontend.Client, src *Source, data []byte, opts map[string]string) (*gwclient.Result, error) {
	// Source context passed via --local context=. (or docker buildx build .)
	srcState := llb.Local("context",
		llb.SharedKeyHint("context"),
		llb.SessionID(c.BuildOpts().SessionID),
		llb.WithCustomName("[internal] load build context"),
	)

	trOpts := transpiler.OptionsFromBuildOpts(opts)
	if trOpts.WorkflowPath == "" {
		trOpts.WorkflowPath = src.Filename()
	}

	finalState, err := transpiler.Transpile(ctx, data, srcState, trOpts)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", src.Filename(), err)
	}

	def, err := finalState.Marshal(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal workflow LLB: %w", err)
	}

	return c.Solve(ctx, gwclient.SolveRequest{
		Definition: def.ToPB(),
	})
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
