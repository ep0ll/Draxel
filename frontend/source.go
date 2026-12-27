package frontend

import (
	"github.com/dexnore/lumet/frontend"
	"github.com/moby/buildkit/client/llb"
	"github.com/moby/buildkit/solver/pb"
)

// Source wraps a GitHub Actions workflow YAML file and its BuildKit SourceMap
// so errors can point back to exact lines in the workflow file.
type Source struct {
	filename string
	data     []byte
	sm       *llb.SourceMap
}

// NewSource creates a Source for the given workflow filename and YAML contents.
func NewSource(c frontend.Client, filename string, data []byte) *Source {
	return &Source{
		filename: filename,
		data:     data,
		sm: &llb.SourceMap{
			Data:     data,
			Filename: filename,
			Language: "yaml",
			Definition: &pb.Definition{
				Source: &pb.Source{
					Infos: []*pb.SourceInfo{
						{
							Filename: filename,
							Language: "yaml",
							Data:     data,
						},
					},
				},
			},
		},
	}
}

// Filename implements gateway.Source.
func (s *Source) Filename() string {
	return s.filename
}

// Data implements gateway.Source.
func (s *Source) Data() []byte {
	return s.data
}

// Sources returns the underlying LLB SourceMap.
func (s *Source) Sources() *llb.SourceMap {
	return s.sm
}
