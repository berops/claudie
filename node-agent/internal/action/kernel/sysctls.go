package kernel

import (
	"context"
	_ "embed"
	"path/filepath"
	"slices"
	"strings"

	"github.com/berops/claudie/node-agent/internal/action"
	"github.com/berops/claudie/node-agent/internal/file"
	"github.com/berops/claudie/node-agent/internal/host"
)

const (
	procSys     = "/proc/sys"
	sysctlsPath = "/etc/sysctl.d/99-claudie.conf"
)

//go:embed templates/sysctls.conf.tmpl
var sysctlsTemplateText string

var (
	_ action.Action = (*SetSysctls)(nil)
	_ action.Action = (*UnsetSysctls)(nil)

	sysctlsTemplate = file.Template("sysctls.conf", sysctlsTemplateText)
)

// SetSysctls sets the values now and on every boot, no values means no file.
type SetSysctls struct {
	host   host.Host
	values map[string]string
}

func NewSetSysctls(host host.Host, values map[string]string) *SetSysctls {
	return &SetSysctls{host: host, values: values}
}

func (s *SetSysctls) Name() string {
	return "set sysctls"
}

func (s *SetSysctls) Check(context.Context) (bool, error) {
	persisted, err := file.IsRendered(s.host, 0o644, sysctlsTemplate, s.values, sysctlsPath)
	return persisted && s.isInEffect(), err
}

func (s *SetSysctls) Apply(ctx context.Context) error {
	if err := file.WriteRendered(s.host, 0o644, sysctlsTemplate, s.values, sysctlsPath); err != nil || len(s.values) == 0 {
		return err
	}
	_, err := s.host.Run(ctx, "sysctl", "-p", sysctlsPath)
	return err
}

// UnsetSysctls takes the file of SetSysctls off the node, the values stay until the next boot.
type UnsetSysctls struct {
	files host.Files
}

func NewUnsetSysctls(files host.Files) *UnsetSysctls {
	return &UnsetSysctls{files: files}
}

func (u *UnsetSysctls) Name() string {
	return "unset sysctls"
}

func (u *UnsetSysctls) Check(context.Context) (bool, error) {
	return file.IsAbsent(u.files, sysctlsPath), nil
}

func (u *UnsetSysctls) Apply(context.Context) error {
	return file.Remove(u.files, sysctlsPath)
}

func (s *SetSysctls) isInEffect() bool {
	for key, want := range s.values {
		got, err := s.host.ReadFile(filepath.Join(procSys, strings.ReplaceAll(key, ".", "/")))
		if err != nil || !slices.Equal(strings.Fields(string(got)), strings.Fields(want)) {
			return false
		}
	}
	return true
}
