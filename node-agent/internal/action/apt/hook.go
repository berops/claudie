package apt

import (
	"context"

	"github.com/berops/claudie/node-agent/internal/action"
	"github.com/berops/claudie/node-agent/internal/file"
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
	files action.Files
}

func NewDisableHooks(files action.Files) *DisableHooks {
	return &DisableHooks{files: files}
}

func (d *DisableHooks) Name() string { return "apt disable hooks" }

func (d *DisableHooks) Check(context.Context) (bool, error) {
	return file.IsAbsent(d.files, distributionHooks...), nil
}

func (d *DisableHooks) Apply(context.Context) error {
	return file.Remove(d.files, distributionHooks...)
}
