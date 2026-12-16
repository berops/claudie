package file

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"

	"github.com/berops/claudie/node-agent/internal/action"
	"github.com/berops/claudie/node-agent/internal/host"
)

var _ action.Action = (*Present)(nil)

// ContentFunc produces the desired content when the action runs, not when it is planned.
type ContentFunc func(ctx context.Context) ([]byte, error)

func StaticContent(content []byte) ContentFunc {
	return func(context.Context) ([]byte, error) { return content, nil }
}

type Present struct {
	path    string
	mode    fs.FileMode
	content ContentFunc
}

func NewPresent(path string, mode fs.FileMode, content ContentFunc) *Present {
	return &Present{path: path, mode: mode, content: content}
}

func (p *Present) Name() string { return "new file " + p.path }

func (p *Present) Check(ctx context.Context) (bool, error) {
	want, err := p.content(ctx)
	if err != nil {
		return false, err
	}
	info, err := os.Stat(p.path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	got, err := os.ReadFile(p.path)
	return bytes.Equal(got, want) && info.Mode().Perm() == p.mode, err
}

func (p *Present) Apply(ctx context.Context) error {
	content, err := p.content(ctx)
	if err != nil {
		return err
	}
	return host.WriteFile(p.path, content, p.mode)
}
