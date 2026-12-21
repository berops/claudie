package multipath

import (
	"context"
	_ "embed"

	"github.com/berops/claudie/node-agent/internal/action"
	"github.com/berops/claudie/node-agent/internal/file"
	"github.com/berops/claudie/node-agent/internal/host"
)

const blacklistPath = "/etc/multipath/conf.d/claudie.conf"

//go:embed templates/blacklist.conf.tmpl
var blacklistTemplateText string

var (
	_ action.Action = (*SetBlacklist)(nil)
	_ action.Action = (*Restart)(nil)

	blacklistTemplate = file.Template("blacklist.conf", blacklistTemplateText)
)

// SetBlacklist keeps multipath off the devices, no devices means no file.
type SetBlacklist struct {
	files    host.Files
	devnodes []string
}

func NewSetBlacklist(files host.Files, devnodes []string) *SetBlacklist {
	return &SetBlacklist{files: files, devnodes: devnodes}
}

func (s *SetBlacklist) Name() string { return "set multipath blacklist" }

func (s *SetBlacklist) Check(context.Context) (bool, error) {
	return file.IsRendered(s.files, 0o644, blacklistTemplate, s.devnodes, blacklistPath)
}

func (s *SetBlacklist) Apply(context.Context) error {
	return file.WriteRendered(s.files, 0o644, blacklistTemplate, s.devnodes, blacklistPath)
}

// Restart restarts multipathd once for every change of the blacklist.
type Restart struct {
	commands host.Commands
	trigger  action.Trigger
}

func NewRestart(host host.Host) *Restart {
	return &Restart{commands: host, trigger: action.NewTrigger(host, "multipathd", blacklistPath)}
}

func (r *Restart) Name() string { return "restart multipathd" }

func (r *Restart) Check(context.Context) (bool, error) { return r.trigger.IsDone() }

func (r *Restart) Apply(ctx context.Context) error { return r.trigger.Do(ctx, r.restart) }

func (r *Restart) restart(ctx context.Context) error {
	_, err := r.commands.Run(ctx, "systemctl", "try-restart", "multipathd.service")
	return err
}
