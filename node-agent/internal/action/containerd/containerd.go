package containerd

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"time"

	"github.com/berops/claudie/node-agent/internal/action"
	"github.com/berops/claudie/node-agent/internal/file"
	"github.com/berops/claudie/node-agent/internal/host"
)

const (
	configPath = "/etc/containerd/config.toml"
	dropInPath = "/etc/containerd/conf.d/claudie.toml"

	healthChecks   = 3
	healthInterval = 3 * time.Second
)

var (
	_ action.Action = (*WriteDefaultConfig)(nil)
	_ action.Action = (*SetDropIn)(nil)
	_ action.Action = (*RemoveDropIn)(nil)
	_ action.Action = (*Restart)(nil)

	failedPlugin = regexp.MustCompile(`(?m)\serror\s*$`)
)

// WriteDefaultConfig writes the default configuration of the installed containerd. The config.toml
// shipped by the containerd.io package disables the CRI plugin, so it has to be replaced.
type WriteDefaultConfig struct {
	host          host.Host
	systemdCgroup bool
}

func NewWriteDefaultConfig(host host.Host, systemdCgroup bool) *WriteDefaultConfig {
	return &WriteDefaultConfig{host: host, systemdCgroup: systemdCgroup}
}

func (w *WriteDefaultConfig) Name() string {
	return "write containerd default config"
}

func (w *WriteDefaultConfig) Check(ctx context.Context) (bool, error) {
	config, err := w.render(ctx)
	if err != nil {
		return false, err
	}
	return file.HasContent(w.host, 0o644, config, configPath)
}

func (w *WriteDefaultConfig) Apply(ctx context.Context) error {
	config, err := w.render(ctx)
	if err != nil {
		return err
	}
	return file.Write(w.host, 0o644, config, configPath)
}

// SetDropIn keeps the containerd config of the spec in a drop-in, no config means no drop-in.
type SetDropIn struct {
	files   host.Files
	content string
}

func NewSetDropIn(files host.Files, content string) *SetDropIn {
	return &SetDropIn{files: files, content: content}
}

func (s *SetDropIn) Name() string {
	return "set containerd drop-in"
}

func (s *SetDropIn) Check(context.Context) (bool, error) {
	return file.HasContent(s.files, 0o644, []byte(s.content), dropInPath)
}

func (s *SetDropIn) Apply(context.Context) error {
	return file.Write(s.files, 0o644, []byte(s.content), dropInPath)
}

// RemoveDropIn takes the drop-in off a node that runs no containerd.
type RemoveDropIn struct {
	files host.Files
}

func NewRemoveDropIn(files host.Files) *RemoveDropIn {
	return &RemoveDropIn{files: files}
}

func (r *RemoveDropIn) Name() string {
	return "remove containerd drop-in"
}

func (r *RemoveDropIn) Check(context.Context) (bool, error) {
	return file.IsAbsent(r.files, dropInPath), nil
}

func (r *RemoveDropIn) Apply(context.Context) error {
	return file.Remove(r.files, dropInPath)
}

// Restart restarts containerd once for every change of its config files.
type Restart struct {
	commands host.Commands
	trigger  action.Trigger
}

func NewRestart(host host.Host) *Restart {
	return &Restart{commands: host, trigger: action.NewTrigger(host, "containerd", configPath, dropInPath)}
}

func (r *Restart) Name() string {
	return "restart containerd"
}

func (r *Restart) Check(context.Context) (bool, error) {
	return r.trigger.IsDone()
}

func (r *Restart) Apply(ctx context.Context) error {
	return r.trigger.Do(ctx, r.restart)
}

func (w *WriteDefaultConfig) render(ctx context.Context) ([]byte, error) {
	config, err := w.host.Run(ctx, "containerd", "config", "default")
	if err != nil {
		return nil, err
	}
	if w.systemdCgroup {
		config = strings.ReplaceAll(config, "SystemdCgroup = false", "SystemdCgroup = true")
	}
	return []byte(config), nil
}

// restart fails when a plugin didn't load: containerd stays up with a broken configuration.
func (r *Restart) restart(ctx context.Context) error {
	// A drop-in of the unit may be what changed.
	if _, err := r.commands.Run(ctx, "systemctl", "daemon-reload"); err != nil {
		return err
	}
	if _, err := r.commands.Run(ctx, "systemctl", "enable", "containerd"); err != nil {
		return err
	}
	if _, err := r.commands.Run(ctx, "systemctl", "restart", "containerd"); err != nil {
		return err
	}
	return r.waitForPlugins(ctx)
}

func (r *Restart) waitForPlugins(ctx context.Context) error {
	var err error
	for range healthChecks {
		var plugins string
		plugins, err = r.commands.Run(ctx, "ctr", "plugins", "ls")
		if err == nil && failedPlugin.MatchString(plugins) {
			err = errors.New("a containerd plugin failed to load, see `ctr plugins ls`")
		}
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return errors.Join(err, ctx.Err())
		case <-time.After(healthInterval):
		}
	}
	return err
}
