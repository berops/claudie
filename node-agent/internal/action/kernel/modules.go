package kernel

import (
	"context"
	_ "embed"
	"strings"

	"github.com/berops/claudie/node-agent/internal/action"
	"github.com/berops/claudie/node-agent/internal/facts"
	"github.com/berops/claudie/node-agent/internal/file"
	"github.com/berops/claudie/node-agent/internal/host"
)

const modulesPath = "/etc/modules-load.d/claudie.conf"

//go:embed templates/modules.conf.tmpl
var modulesTemplateText string

var (
	_ action.Action = (*LoadModules)(nil)
	_ action.Action = (*UnloadModules)(nil)

	modulesTemplate = file.Template("modules.conf", modulesTemplateText)
)

// LoadModules loads the modules now and on every boot, no modules means no file.
type LoadModules struct {
	host  host.Host
	names []string
}

func NewLoadModules(host host.Host, names []string) *LoadModules {
	return &LoadModules{host: host, names: names}
}

func (m *LoadModules) Name() string {
	return "load kernel modules"
}

func (m *LoadModules) Check(context.Context) (bool, error) {
	persisted, err := file.IsRendered(m.host, 0o644, modulesTemplate, m.names, modulesPath)
	return persisted && m.isLoaded(), err
}

// Apply loads before it writes the file: a module that fails to load must not fail every boot.
func (m *LoadModules) Apply(ctx context.Context) error {
	for _, name := range m.names {
		if _, err := m.host.Run(ctx, "modprobe", name); err != nil {
			return err
		}
	}
	return file.WriteRendered(m.host, 0o644, modulesTemplate, m.names, modulesPath)
}

// UnloadModules takes the modules out of the running kernel, the ones built into it stay.
type UnloadModules struct {
	host  host.Host
	names []string
}

func NewUnloadModules(host host.Host, names []string) *UnloadModules {
	return &UnloadModules{host: host, names: names}
}

func (u *UnloadModules) Name() string {
	return strings.TrimSpace("unload kernel modules " + strings.Join(u.names, ","))
}

func (u *UnloadModules) Check(context.Context) (bool, error) {
	return len(u.loaded()) == 0, nil
}

func (u *UnloadModules) Apply(ctx context.Context) error {
	loaded := u.loaded()
	if len(loaded) == 0 {
		return nil
	}
	_, err := u.host.Run(ctx, "modprobe", append([]string{"-r"}, loaded...)...)
	return err
}

func (m *LoadModules) isLoaded() bool {
	for _, name := range m.names {
		if !facts.IsModuleLoaded(m.host, name) {
			return false
		}
	}
	return true
}

func (u *UnloadModules) loaded() []string {
	var loaded []string
	for _, name := range u.names {
		if facts.IsModuleLoaded(u.host, name) {
			loaded = append(loaded, name)
		}
	}
	return loaded
}
