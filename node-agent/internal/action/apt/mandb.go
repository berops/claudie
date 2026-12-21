package apt

import (
	"context"

	"github.com/berops/claudie/node-agent/internal/action"
	"github.com/berops/claudie/node-agent/internal/host"
)

var _ action.Action = (*DisableManDBAutoUpdate)(nil)

const manDBAutoUpdate = "/var/lib/man-db/auto-update"

// DisableManDBAutoUpdate stops dpkg from rebuilding the man page index after every package run.
type DisableManDBAutoUpdate struct {
	host host.Host
}

func NewDisableManDBAutoUpdate(host host.Host) *DisableManDBAutoUpdate {
	return &DisableManDBAutoUpdate{host: host}
}

func (d *DisableManDBAutoUpdate) Name() string { return "apt disable man-db auto-update" }

func (d *DisableManDBAutoUpdate) Check(context.Context) (bool, error) {
	return !d.host.Exists(manDBAutoUpdate), nil
}

func (d *DisableManDBAutoUpdate) Apply(ctx context.Context) error {
	if _, err := d.host.Run(ctx, "sh", "-c", `echo "man-db man-db/auto-update boolean false" | debconf-set-selections`); err != nil {
		return err
	}
	return d.host.RemoveFile(manDBAutoUpdate)
}
