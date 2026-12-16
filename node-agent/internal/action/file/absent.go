package file

import (
	"context"

	"github.com/berops/claudie/node-agent/internal/action"
	"github.com/berops/claudie/node-agent/internal/host"
)

var _ action.Action = (*Absent)(nil)

type Absent struct {
	path string
}

func NewAbsent(path string) *Absent {
	return &Absent{path: path}
}

func (a *Absent) Name() string { return "remove file " + a.path }

func (a *Absent) Check(context.Context) (bool, error) {
	return !host.Exists(a.path), nil
}

func (a *Absent) Apply(context.Context) error {
	return host.RemoveFile(a.path)
}
