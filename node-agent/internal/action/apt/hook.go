package apt

import (
	"context"

	"github.com/berops/claudie/node-agent/internal/action"
	"github.com/berops/claudie/node-agent/internal/file"
	"github.com/berops/claudie/node-agent/internal/host"
)

const confDir = "/etc/apt/apt.conf.d"

var (
	_ action.Action = (*DisableHooks)(nil)

	distributionHooks = []string{
		confDir + "/99update-notifier",
		confDir + "/50command-not-found",
		confDir + "/20apt-esm-hook.conf",
		confDir + "/20packagekit",
	}
)

// DisableHooks removes the hooks the distribution ships in the configuration of apt.
type DisableHooks struct {
	files host.Files
}

func NewDisableHooks(files host.Files) *DisableHooks {
	return &DisableHooks{files: files}
}

func (d *DisableHooks) Name() string { return "apt disable hooks" }

func (d *DisableHooks) Check(context.Context) (bool, error) {
	return file.IsAbsent(d.files, distributionHooks...), nil
}

func (d *DisableHooks) Apply(context.Context) error {
	return file.Remove(d.files, distributionHooks...)
}
