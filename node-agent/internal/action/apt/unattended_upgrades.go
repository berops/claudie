package apt

import (
	"context"
	_ "embed"
	"errors"
	"slices"
	"strings"

	"github.com/berops/claudie/node-agent/internal/action"
	"github.com/berops/claudie/node-agent/internal/file"
	"github.com/berops/claudie/node-agent/internal/host"
	pb "github.com/berops/claudie/proto/pb/spec/nodeagent"
)

const (
	unattendedUpgradeTimerUnit = "/lib/systemd/system/apt-daily-upgrade.timer"
	unattendedUpgradeShutdown  = "/usr/share/unattended-upgrades/unattended-upgrade-shutdown"
)

//go:embed templates/schedule.conf.tmpl
var scheduleTemplateText string

var (
	_ action.Action = (*SetUnattendedUpgradeSchedule)(nil)
	_ action.Action = (*RestartUnattendedUpgradeTimers)(nil)
	_ action.Action = (*StopUnattendedUpgrades)(nil)

	scheduleTemplate = file.Template("schedule.conf", scheduleTemplateText)

	unattendedUpgradeTimers   = []string{"apt-daily.timer", "apt-daily-upgrade.timer"}
	unattendedUpgradeServices = []string{"apt-daily.service", "apt-daily-upgrade.service"}
	unattendedUpgradePrograms = []string{"/usr/lib/apt/apt.systemd.daily", "/usr/bin/unattended-upgrade"}
	timerDropIns              = []string{
		"/etc/systemd/system/apt-daily.timer.d/zzz-claudie.conf",
		"/etc/systemd/system/apt-daily-upgrade.timer.d/zzz-claudie.conf",
	}
	// States of a timer that systemd starts on boot.
	startableStates = []string{"enabled", "enabled-runtime", "alias", "static", "indirect", "generated", "transient"}
)

// SetUnattendedUpgradeSchedule keeps the schedule in a drop-in of every apt timer, no schedule
// means no drop-ins. The timers pick it up with RestartUnattendedUpgradeTimers.
type SetUnattendedUpgradeSchedule struct {
	files    host.Files
	schedule *pb.AptUnattendedUpgrades
}

func NewSetUnattendedUpgradeSchedule(files host.Files, schedule *pb.AptUnattendedUpgrades) *SetUnattendedUpgradeSchedule {
	return &SetUnattendedUpgradeSchedule{files: files, schedule: schedule}
}

func (s *SetUnattendedUpgradeSchedule) Name() string { return "apt set unattended upgrade schedule" }

func (s *SetUnattendedUpgradeSchedule) Check(context.Context) (bool, error) {
	return file.IsRendered(s.files, 0o644, scheduleTemplate, s.schedule, timerDropIns...)
}

func (s *SetUnattendedUpgradeSchedule) Apply(context.Context) error {
	return file.WriteRendered(s.files, 0o644, scheduleTemplate, s.schedule, timerDropIns...)
}

// RestartUnattendedUpgradeTimers makes the timers follow their drop-ins, once for every change
// of them.
type RestartUnattendedUpgradeTimers struct {
	host    host.Host
	trigger action.Trigger
}

func NewRestartUnattendedUpgradeTimers(host host.Host) *RestartUnattendedUpgradeTimers {
	return &RestartUnattendedUpgradeTimers{host: host, trigger: action.NewTrigger(host, "apt-unattended-upgrade-timers", timerDropIns...)}
}

func (r *RestartUnattendedUpgradeTimers) Name() string {
	return "apt restart unattended upgrade timers"
}

func (r *RestartUnattendedUpgradeTimers) Check(context.Context) (bool, error) {
	return r.trigger.IsDone()
}

func (r *RestartUnattendedUpgradeTimers) Apply(ctx context.Context) error {
	return r.trigger.Do(ctx, r.restartTimers)
}

// StopUnattendedUpgrades stops running unattended upgrades once for every change of the timer
// drop-ins, so they don't hold the dpkg lock while the agent configures the node. Checking for
// running upgrades instead would stop every unattended upgrade at the next drift check.
type StopUnattendedUpgrades struct {
	host    host.Host
	trigger action.Trigger
}

func NewStopUnattendedUpgrades(host host.Host) *StopUnattendedUpgrades {
	return &StopUnattendedUpgrades{host: host, trigger: action.NewTrigger(host, "apt-unattended-upgrades-stop", timerDropIns...)}
}

func (s *StopUnattendedUpgrades) Name() string { return "apt stop unattended upgrades" }

func (s *StopUnattendedUpgrades) Check(context.Context) (bool, error) {
	return s.trigger.IsDone()
}

func (s *StopUnattendedUpgrades) Apply(ctx context.Context) error {
	return s.trigger.Do(ctx, s.stop)
}

// restartTimers makes systemd pick up changed timer drop-ins.
func (r *RestartUnattendedUpgradeTimers) restartTimers(ctx context.Context) error {
	if !r.host.Exists(unattendedUpgradeTimerUnit) {
		return nil
	}
	if _, err := r.host.Run(ctx, "systemctl", slices.Concat([]string{"stop"}, unattendedUpgradeTimers)...); err != nil {
		return err
	}
	if _, err := r.host.Run(ctx, "systemctl", "daemon-reload"); err != nil {
		return err
	}
	return r.startTimers(ctx)
}

func (r *RestartUnattendedUpgradeTimers) startTimers(ctx context.Context) error {
	for _, timer := range unattendedUpgradeTimers {
		state, _ := r.host.Run(ctx, "systemctl", "is-enabled", timer)
		if !slices.Contains(startableStates, strings.TrimSpace(state)) {
			continue
		}
		if _, err := r.host.Run(ctx, "systemctl", "start", timer); err != nil {
			return err
		}
	}
	return nil
}

// unattended-upgrade never interrupts a running dpkg: the helper asks it to stop after the current
// package and gives up after --delay minutes. A leftover apt.systemd.daily finishes on its own.
func (s *StopUnattendedUpgrades) stop(ctx context.Context) error {
	if !s.host.Exists(unattendedUpgradeTimerUnit) {
		return nil
	}
	if _, err := s.host.Run(ctx, "systemctl", slices.Concat([]string{"stop"}, unattendedUpgradeServices)...); err != nil {
		return err
	}
	var helperErr error
	if s.host.Exists(unattendedUpgradeShutdown) {
		_, helperErr = s.host.Run(ctx, unattendedUpgradeShutdown, "--stop-only", "--delay", "10")
	}
	if s.isRunning(ctx) {
		return errors.Join(errors.New("unattended upgrades are still running"), helperErr)
	}
	return nil
}

func (s *StopUnattendedUpgrades) isRunning(ctx context.Context) bool {
	for _, program := range unattendedUpgradePrograms {
		if _, err := s.host.Run(ctx, "pidof", "-x", program); err == nil {
			return true
		}
	}
	return false
}
