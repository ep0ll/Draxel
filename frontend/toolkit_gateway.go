package frontend

import (
	"bytes"
	"context"
	"fmt"

	"github.com/moby/buildkit/client/llb"
	gwclient "github.com/moby/buildkit/frontend/gateway/client"
	"github.com/moby/buildkit/solver/pb"
)

// RunInGatewayContainer executes a short read-only probe command inside a
// BuildKit gateway container (via gwclient.Client.NewContainer / Start / Release),
// avoiding any Docker CLI usage while supporting dynamic inspection of action
// repositories or toolkits when static YAML parsing is insufficient.
func RunInGatewayContainer(ctx context.Context, c gwclient.Client, rootState llb.State, args []string, cwd string) (string, error) {
	def, err := rootState.Marshal(ctx)
	if err != nil {
		return "", fmt.Errorf("marshal container state: %w", err)
	}
	res, err := c.Solve(ctx, gwclient.SolveRequest{
		Definition: def.ToPB(),
	})
	if err != nil {
		return "", fmt.Errorf("solve container state: %w", err)
	}
	ref, err := res.SingleRef()
	if err != nil {
		return "", err
	}

	ctr, err := c.NewContainer(ctx, gwclient.NewContainerRequest{
		Mounts: []gwclient.Mount{
			{
				Dest:      "/",
				Ref:       ref,
				Readonly:  true,
				MountType: pb.MountType_BIND,
			},
		},
		NetMode: pb.NetMode_NONE,
	})
	if err != nil {
		return "", fmt.Errorf("new gateway container: %w", err)
	}
	defer ctr.Release(ctx)

	var stdout, stderr bytes.Buffer
	proc, err := ctr.Start(ctx, gwclient.StartRequest{
		Args:   args,
		Cwd:    cwd,
		Stdout: nopWriteCloser{&stdout},
		Stderr: nopWriteCloser{&stderr},
	})
	if err != nil {
		return "", fmt.Errorf("start gateway container: %w", err)
	}
	if err := proc.Wait(); err != nil {
		return "", fmt.Errorf("gateway container failed (%s): %w", stderr.String(), err)
	}
	return stdout.String(), nil
}

type nopWriteCloser struct {
	*bytes.Buffer
}

func (nopWriteCloser) Close() error { return nil }
