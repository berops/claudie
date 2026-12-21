package plan

import (
	"github.com/berops/claudie/node-agent/internal/action"
	"github.com/berops/claudie/node-agent/internal/action/apt"
	pb "github.com/berops/claudie/proto/pb/spec/nodeagent"
)

func (p *Planner) apt(previous []*pb.NodeSpec, desired *pb.NodeSpec) Plan {
	spec := desired.GetApt()

	return Plan{
		p.configureApt(spec.GetOptions()),
		p.rescheduleUnattendedUpgrades(spec.GetUnattendedUpgrades()),
		p.setRepositories(previous, desired),
		p.installPackages(spec.GetPackages()),
	}
}

func (p *Planner) aptUninstall(previous []*pb.NodeSpec, desired *pb.NodeSpec) Plan {
	names := removed(previous, desired, packageNames)
	return Plan{{Name: "uninstall packages", Actions: []action.Action{apt.NewUninstall(p.host, names)}}}
}

func (p *Planner) configureApt(options map[string]string) Task {
	return Task{
		Name: "configure apt",
		Actions: []action.Action{
			apt.NewSetOptions(p.host, options),
			apt.NewDisableHooks(p.host),
			apt.NewDisableManDBAutoUpdate(p.host),
		},
		BestEffort: true,
	}
}

// A failure to reschedule unattended upgrades must not keep the node from being configured.
func (p *Planner) rescheduleUnattendedUpgrades(schedule *pb.AptUnattendedUpgrades) Task {
	return Task{
		Name: "reschedule unattended upgrades",
		Actions: []action.Action{
			apt.NewSetUnattendedUpgradeSchedule(p.host, schedule),
			apt.NewRestartUnattendedUpgradeTimers(p.host),
			apt.NewStopUnattendedUpgrades(p.host),
		},
		BestEffort: true,
	}
}

// The repositories an earlier spec added and this one dropped go first.
func (p *Planner) setRepositories(previous []*pb.NodeSpec, desired *pb.NodeSpec) Task {
	var actions []action.Action
	for _, name := range removed(previous, desired, repositoryNames) {
		actions = append(actions, apt.NewRemoveRepository(p.host, name))
	}
	for _, repository := range desired.GetApt().GetRepositories() {
		actions = append(actions, apt.NewAddRepository(p.host, repository, p.fetch))
	}
	return Task{Name: "set apt repositories", Actions: actions}
}

func (p *Planner) installPackages(packages []*pb.AptPackage) Task {
	return Task{
		Name: "install packages",
		Actions: []action.Action{
			apt.NewInstall(p.host, packages),
			apt.NewHold(p.host, packages),
			apt.NewUnhold(p.host, packages),
		},
	}
}

func repositoryNames(spec *pb.NodeSpec) []string {
	repositories := spec.GetApt().GetRepositories()
	names := make([]string, 0, len(repositories))
	for _, repository := range repositories {
		names = append(names, repository.GetName())
	}
	return names
}

func packageNames(spec *pb.NodeSpec) []string {
	packages := spec.GetApt().GetPackages()
	names := make([]string, 0, len(packages))
	for _, pkg := range packages {
		names = append(names, pkg.GetName())
	}
	return names
}
