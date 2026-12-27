package frontend

import (
	"context"

	"github.com/moby/buildkit/client/llb"
	gwclient "github.com/moby/buildkit/frontend/gateway/client"
)

// Source wraps a GitHub Actions workflow YAML file and its BuildKit SourceMap
// and satisfies github.com/dexnore/lumet/gateway.Source.
type Source struct {
	filename string
	data     []byte
	sm       *llb.SourceMap
	client   gwclient.Client
}

// NewSource creates a Source for the given workflow filename and YAML contents.
func NewSource(client gwclient.Client, filename string, data []byte) *Source {
	return &Source{
		filename: filename,
		data:     data,
		sm:       llb.NewSourceMap(nil, filename, "yaml", data),
		client:   client,
	}
}

// Filename returns the workflow filename.
func (s *Source) Filename() string {
	return s.filename
}

// Data returns the raw workflow YAML bytes.
func (s *Source) Data() []byte {
	return s.data
}

// Sources returns the underlying LLB SourceMap.
func (s *Source) Sources() *llb.SourceMap {
	if s == nil {
		return nil
	}
	return s.sm
}

// WarnSources forwards source warnings to BuildKit when supported by the client.
func (s *Source) WarnSources(ctx context.Context, msg string, opts gwclient.WarnOpts) {
	if s == nil || s.client == nil || s.sm == nil || s.sm.Definition == nil {
		return
	}
	dgst, err := s.sm.Definition.Head()
	if err != nil {
		return
	}
	_ = s.client.Warn(ctx, dgst, msg, opts)
}
