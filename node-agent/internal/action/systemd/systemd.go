package systemd

import (
	"context"

	"github.com/berops/claudie/node-agent/internal/action"
	"github.com/berops/claudie/node-agent/internal/host"
)

// The defaults of the system manager and of the user managers.
const (
	SystemDefaultsFile = "/etc/systemd/system.conf.d/99-claudie.conf"
	UserDefaultsFile   = "/etc/systemd/user.conf.d/99-claudie.conf"
)

var _ action.Action = (*Reload)(nil)

// Reload makes systemd read its defaults again once for every change of them.
type Reload struct {
	commands host.Commands
	trigger  action.Trigger
}

func NewReload(host host.Host) *Reload {
	return &Reload{commands: host, trigger: action.NewTrigger(host, "systemd-defaults", SystemDefaultsFile, UserDefaultsFile)}
}

func (r *Reload) Name() string { return "reload systemd" }

func (r *Reload) Check(context.Context) (bool, error) { return r.trigger.IsDone() }

func (r *Reload) Apply(ctx context.Context) error { return r.trigger.Do(ctx, r.reload) }

func (r *Reload) reload(ctx context.Context) error {
	_, err := r.commands.Run(ctx, "systemctl", "daemon-reload")
	return err
}
