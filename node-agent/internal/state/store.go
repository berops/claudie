package state

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"google.golang.org/protobuf/encoding/protojson"

	"github.com/berops/claudie/node-agent/internal/host"
	pb "github.com/berops/claudie/proto/pb/spec/nodeagent"
)

const desiredFile = "desired.json"

// Store keeps the latest spec the agent received, so a restart converges without the
// dispatcher. It is JSON so that somebody on the node can read it.
type Store struct {
	dir string
}

func New(dir string) *Store {
	return &Store{dir: dir}
}

func (s *Store) Save(spec *pb.NodeSpec) error {
	content, err := protojson.MarshalOptions{Multiline: true}.Marshal(spec)
	if err != nil {
		return err
	}
	return host.WriteFile(filepath.Join(s.dir, desiredFile), content, 0o600)
}

// Desired returns nil when the agent has never received a spec.
func (s *Store) Desired() (*pb.NodeSpec, error) {
	path := filepath.Join(s.dir, desiredFile)
	content, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	spec := &pb.NodeSpec{}
	// A newer agent may have saved fields this one does not know.
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(content, spec); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return spec, nil
}
