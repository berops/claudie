package apt

import (
	"context"
	"path"
	"slices"
	"strings"

	"github.com/berops/claudie/node-agent/internal/action"
	"github.com/berops/claudie/node-agent/internal/facts"
	"github.com/berops/claudie/node-agent/internal/host"
	pb "github.com/berops/claudie/proto/pb/spec/nodeagent"
)

var (
	_ action.Action = (*Install)(nil)
	_ action.Action = (*Uninstall)(nil)
	_ action.Action = (*Hold)(nil)
	_ action.Action = (*Unhold)(nil)

	// The agent has no terminal to answer the questions that package scripts ask through debconf.
	noninteractive = []string{"DEBIAN_FRONTEND=noninteractive"}
)

// Install installs the packages in one apt run, so apt resolves their dependencies together.
type Install struct {
	commands host.Commands
	packages []*pb.AptPackage
}

func NewInstall(commands host.Commands, packages []*pb.AptPackage) *Install {
	return &Install{commands: commands, packages: packages}
}

func (i *Install) Name() string { return "apt install" }

func (i *Install) Check(ctx context.Context) (bool, error) {
	installed, err := facts.InstalledPackages(ctx, i.commands)
	if err != nil {
		return false, err
	}
	for _, pkg := range i.packages {
		version, ok := installed[pkg.GetName()]
		if !ok || !i.isWantedVersion(pkg, version) {
			return false, nil
		}
	}
	return true, nil
}

func (i *Install) Apply(ctx context.Context) error {
	// A killed apt run leaves dpkg interrupted, after which every apt call fails.
	if _, err := i.commands.RunWithEnv(ctx, noninteractive, "dpkg", "--force-confdef", "--force-confold", "--configure", "-a"); err != nil {
		return err
	}
	if _, err := i.commands.Run(ctx, "apt-get", "update"); err != nil {
		return err
	}
	_, err := i.commands.RunWithEnv(ctx, noninteractive, "apt-get", i.installArgs()...)
	return err
}

// Uninstall removes the packages in one apt run.
type Uninstall struct {
	commands host.Commands
	names    []string
}

func NewUninstall(commands host.Commands, names []string) *Uninstall {
	return &Uninstall{commands: commands, names: names}
}

func (u *Uninstall) Name() string {
	return strings.TrimSpace("apt uninstall " + strings.Join(u.names, ","))
}

func (u *Uninstall) Check(ctx context.Context) (bool, error) {
	installed, err := facts.InstalledPackages(ctx, u.commands)
	if err != nil {
		return false, err
	}
	for _, name := range u.names {
		if _, ok := installed[name]; ok {
			return false, nil
		}
	}
	return true, nil
}

func (u *Uninstall) Apply(ctx context.Context) error {
	_, err := u.commands.RunWithEnv(ctx, noninteractive, "apt-get", u.removeArgs()...)
	return err
}

// Hold stops apt from upgrading the packages the spec holds.
type Hold struct {
	commands host.Commands
	packages []*pb.AptPackage
}

func NewHold(commands host.Commands, packages []*pb.AptPackage) *Hold {
	return &Hold{commands: commands, packages: packages}
}

func (h *Hold) Name() string { return "apt hold" }

func (h *Hold) Check(ctx context.Context) (bool, error) {
	held, err := facts.HeldPackages(ctx, h.commands)
	if err != nil {
		return false, err
	}
	for _, name := range h.names() {
		if !slices.Contains(held, name) {
			return false, nil
		}
	}
	return true, nil
}

func (h *Hold) Apply(ctx context.Context) error {
	_, err := h.commands.Run(ctx, "apt-mark", slices.Concat([]string{"hold"}, h.names())...)
	return err
}

// Unhold lets apt upgrade the packages the spec does not hold.
type Unhold struct {
	commands host.Commands
	packages []*pb.AptPackage
}

func NewUnhold(commands host.Commands, packages []*pb.AptPackage) *Unhold {
	return &Unhold{commands: commands, packages: packages}
}

func (u *Unhold) Name() string { return "apt unhold" }

func (u *Unhold) Check(ctx context.Context) (bool, error) {
	held, err := facts.HeldPackages(ctx, u.commands)
	if err != nil {
		return false, err
	}
	for _, name := range u.names() {
		if slices.Contains(held, name) {
			return false, nil
		}
	}
	return true, nil
}

func (u *Unhold) Apply(ctx context.Context) error {
	_, err := u.commands.Run(ctx, "apt-mark", slices.Concat([]string{"unhold"}, u.names())...)
	return err
}

// DPkg::Lock::Timeout waits for another apt on the node, e.g. unattended upgrades.
func (i *Install) installArgs() []string {
	args := []string{"-y", "--allow-change-held-packages", "-o", "DPkg::Lock::Timeout=300", "install", "--no-install-recommends", "--allow-downgrades"}
	return append(args, i.targets()...)
}

func (i *Install) targets() []string {
	targets := make([]string, 0, len(i.packages))
	for _, pkg := range i.packages {
		target := pkg.GetName()
		if pkg.GetVersion() != "" {
			target += "=" + pkg.GetVersion()
		}
		targets = append(targets, target)
	}
	return targets
}

func (i *Install) isWantedVersion(pkg *pb.AptPackage, version string) bool {
	if pkg.GetVersion() == "" {
		return true
	}
	matched, err := path.Match(pkg.GetVersion(), version)
	return matched && err == nil
}

// Sets the lock timeout itself: the spec of a retired node has packages to remove but no apt options.
func (u *Uninstall) removeArgs() []string {
	args := []string{"-y", "--allow-change-held-packages", "-o", "DPkg::Lock::Timeout=300", "remove"}
	return append(args, u.names...)
}

func (h *Hold) names() []string {
	var names []string
	for _, pkg := range h.packages {
		if pkg.GetHold() {
			names = append(names, pkg.GetName())
		}
	}
	return names
}

func (u *Unhold) names() []string {
	var names []string
	for _, pkg := range u.packages {
		if !pkg.GetHold() {
			names = append(names, pkg.GetName())
		}
	}
	return names
}
