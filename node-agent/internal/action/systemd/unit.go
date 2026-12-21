package systemd

import (
	"context"

	"github.com/berops/claudie/node-agent/internal/action"
	"github.com/berops/claudie/node-agent/internal/facts"
	"github.com/berops/claudie/node-agent/internal/host"
)

var (
	_ action.Action = (*Enable)(nil)
	_ action.Action = (*Disable)(nil)
)

type Enable struct {
	commands host.Commands
	unit     string
}

func NewEnable(commands host.Commands, unit string) *Enable {
	return &Enable{commands: commands, unit: unit}
}

func (e *Enable) Name() string { return "enable " + e.unit }

func (e *Enable) Check(ctx context.Context) (bool, error) {
	return facts.IsUnitEnabled(ctx, e.commands, e.unit), nil
}

func (e *Enable) Apply(ctx context.Context) error {
	_, err := e.commands.Run(ctx, "systemctl", "enable", e.unit)
	return err
}

// A unit that doesn't exist counts as disabled.
type Disable struct {
	commands host.Commands
	unit     string
}

func NewDisable(commands host.Commands, unit string) *Disable {
	return &Disable{commands: commands, unit: unit}
}

func (d *Disable) Name() string { return "disable " + d.unit }

func (d *Disable) Check(ctx context.Context) (bool, error) {
	return !facts.IsUnitEnabled(ctx, d.commands, d.unit) && !facts.IsUnitActive(ctx, d.commands, d.unit), nil
}

func (d *Disable) Apply(ctx context.Context) error {
	_, err := d.commands.Run(ctx, "systemctl", "disable", "--now", d.unit)
	return err
}
