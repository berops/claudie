package apt

import (
	"context"
	_ "embed"

	"github.com/berops/claudie/node-agent/internal/action"
	"github.com/berops/claudie/node-agent/internal/file"
	"github.com/berops/claudie/node-agent/internal/host"
)

const optionsPath = confDir + "/zzz-claudie.conf"

//go:embed templates/options.conf.tmpl
var optionsTemplateText string

var (
	_ action.Action = (*SetOptions)(nil)

	optionsTemplate = file.Template("options.conf", optionsTemplateText)
)

// SetOptions keeps the apt options of the spec in their own file, no options means no file.
type SetOptions struct {
	files   host.Files
	options map[string]string
}

func NewSetOptions(files host.Files, options map[string]string) *SetOptions {
	return &SetOptions{files: files, options: options}
}

func (s *SetOptions) Name() string { return "apt set options" }

func (s *SetOptions) Check(context.Context) (bool, error) {
	return file.IsRendered(s.files, 0o644, optionsTemplate, s.options, optionsPath)
}

func (s *SetOptions) Apply(context.Context) error {
	return file.WriteRendered(s.files, 0o644, optionsTemplate, s.options, optionsPath)
}
