package limits

import (
	"bytes"
	"context"
	"slices"
	"strings"

	"github.com/berops/claudie/node-agent/internal/action"
	"github.com/berops/claudie/node-agent/internal/host"
)

const pamLimits = "session required pam_limits.so"

var (
	_ action.Action = (*EnablePamLimits)(nil)

	pamSessionFiles = []string{"/etc/pam.d/common-session", "/etc/pam.d/common-session-noninteractive"}
)

// EnablePamLimits makes PAM apply the limits of SetSessionNofile to every session, no limit means
// nothing to apply. Nothing takes the line out again: the files belong to the distribution.
type EnablePamLimits struct {
	files  host.Files
	nofile uint64
}

func NewEnablePamLimits(files host.Files, nofile uint64) *EnablePamLimits {
	return &EnablePamLimits{files: files, nofile: nofile}
}

func (e *EnablePamLimits) Name() string { return "enable pam limits" }

func (e *EnablePamLimits) Check(context.Context) (bool, error) {
	if e.nofile == 0 {
		return true, nil
	}
	for _, path := range pamSessionFiles {
		if enabled, err := e.isEnabled(path); err != nil || !enabled {
			return false, err
		}
	}
	return true, nil
}

func (e *EnablePamLimits) Apply(context.Context) error {
	for _, path := range pamSessionFiles {
		enabled, err := e.isEnabled(path)
		if err != nil {
			return err
		}
		if enabled {
			continue
		}
		if err := e.enable(path); err != nil {
			return err
		}
	}
	return nil
}

func (e *EnablePamLimits) isEnabled(path string) (bool, error) {
	content, err := e.files.ReadFile(path)
	if err != nil {
		return false, err
	}
	return slices.Contains(strings.Split(string(content), "\n"), pamLimits), nil
}

func (e *EnablePamLimits) enable(path string) error {
	info, err := e.files.Stat(path)
	if err != nil {
		return err
	}
	content, err := e.files.ReadFile(path)
	if err != nil {
		return err
	}
	if len(content) > 0 && !bytes.HasSuffix(content, []byte("\n")) {
		content = append(content, '\n')
	}
	content = append(content, pamLimits+"\n"...)
	return e.files.WriteFile(path, content, info.Mode().Perm())
}
