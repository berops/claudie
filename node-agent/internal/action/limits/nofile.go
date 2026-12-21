package limits

import (
	"context"
	_ "embed"

	"github.com/berops/claudie/node-agent/internal/action"
	"github.com/berops/claudie/node-agent/internal/action/systemd"
	"github.com/berops/claudie/node-agent/internal/file"
	"github.com/berops/claudie/node-agent/internal/host"
)

const nofilePath = "/etc/security/limits.d/99-claudie.conf"

//go:embed templates/nofile.conf.tmpl
var nofileTemplateText string

//go:embed templates/systemd.conf.tmpl
var systemdTemplateText string

var (
	_ action.Action = (*SetSessionNofile)(nil)
	_ action.Action = (*SetServiceNofile)(nil)

	nofileTemplate  = file.Template("nofile.conf", nofileTemplateText)
	systemdTemplate = file.Template("systemd.conf", systemdTemplateText)

	systemdDefaultsPaths = []string{systemd.SystemDefaultsFile, systemd.UserDefaultsFile}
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

// SetServiceNofile keeps the open files limit systemd gives its services, no limit means no files.
// systemd picks it up with systemd.Reload.
type SetServiceNofile struct {
	files  host.Files
	nofile uint64
}

func NewSetServiceNofile(files host.Files, nofile uint64) *SetServiceNofile {
	return &SetServiceNofile{files: files, nofile: nofile}
}

func (s *SetServiceNofile) Name() string { return "set open files limit of services" }

func (s *SetServiceNofile) Check(context.Context) (bool, error) {
	return file.IsRendered(s.files, 0o644, systemdTemplate, s.nofile, systemdDefaultsPaths...)
}

func (s *SetServiceNofile) Apply(context.Context) error {
	return file.WriteRendered(s.files, 0o644, systemdTemplate, s.nofile, systemdDefaultsPaths...)
}
