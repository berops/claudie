package limits

import (
	"context"
	_ "embed"

	"github.com/berops/claudie/node-agent/internal/action"
	"github.com/berops/claudie/node-agent/internal/file"
	"github.com/berops/claudie/node-agent/internal/host"
)

const nofilePath = "/etc/security/limits.d/99-claudie.conf"

//go:embed templates/nofile.conf.tmpl
var nofileTemplateText string

var (
	_ action.Action = (*SetSessionNofile)(nil)

	nofileTemplate = file.Template("nofile.conf", nofileTemplateText)
)

// SetSessionNofile keeps the open files limit of the sessions PAM opens, e.g. SSH logins and cron
// jobs, in its own file, no limit means no file.
type SetSessionNofile struct {
	files  host.Files
	nofile uint64
}

func NewSetSessionNofile(files host.Files, nofile uint64) *SetSessionNofile {
	return &SetSessionNofile{files: files, nofile: nofile}
}

func (s *SetSessionNofile) Name() string { return "set open files limit of sessions" }

func (s *SetSessionNofile) Check(context.Context) (bool, error) {
	return file.IsRendered(s.files, 0o644, nofileTemplate, s.nofile, nofilePath)
}

func (s *SetSessionNofile) Apply(context.Context) error {
	return file.WriteRendered(s.files, 0o644, nofileTemplate, s.nofile, nofilePath)
}
