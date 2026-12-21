package apt

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/berops/claudie/node-agent/internal/action"
	"github.com/berops/claudie/node-agent/internal/file"
	"github.com/berops/claudie/node-agent/internal/host"
	pb "github.com/berops/claudie/proto/pb/spec/nodeagent"
)

const (
	osRelease   = "/etc/os-release"
	sourcesDir  = "/etc/apt/sources.list.d"
	keyringsDir = "/etc/apt/keyrings"
)

//go:embed templates/repository.sources.tmpl
var sourcesTemplateText string

var (
	_ action.Action = (*AddRepository)(nil)
	_ action.Action = (*RemoveRepository)(nil)

	sourcesTemplate = file.Template("repository.sources", sourcesTemplateText)
)

// AddRepository keeps a repository in the sources of apt together with the key it is signed by.
type AddRepository struct {
	files      host.Files
	repository *pb.AptRepository
	fetch      func(ctx context.Context, url string) ([]byte, error)
}

func NewAddRepository(files host.Files, repository *pb.AptRepository, fetch func(ctx context.Context, url string) ([]byte, error)) *AddRepository {
	return &AddRepository{files: files, repository: repository, fetch: fetch}
}

func (a *AddRepository) Name() string { return "apt add repository " + a.repository.GetName() }

func (a *AddRepository) Check(context.Context) (bool, error) {
	want, err := a.sources()
	if err != nil {
		return false, err
	}
	got, err := a.files.ReadFile(a.sourcesPath())
	if err != nil {
		return false, err
	}
	return bytes.Equal(got, want) && a.files.Exists(a.keyPath()), nil
}

// Apply downloads the key again, a changed repository may be signed by another one.
func (a *AddRepository) Apply(ctx context.Context) error {
	sources, err := a.sources()
	if err != nil {
		return err
	}
	key, err := a.fetch(ctx, a.repository.GetSigningKeyUrl())
	if err != nil {
		return fmt.Errorf("downloading signing key: %w", err)
	}
	if err := a.files.WriteFile(a.keyPath(), key, 0o644); err != nil {
		return err
	}
	return a.files.WriteFile(a.sourcesPath(), sources, 0o644)
}

// RemoveRepository takes a repository out of the sources of apt together with its key.
type RemoveRepository struct {
	files host.Files
	name  string
}

func NewRemoveRepository(files host.Files, name string) *RemoveRepository {
	return &RemoveRepository{files: files, name: name}
}

func (r *RemoveRepository) Name() string { return "apt remove repository " + r.name }

func (r *RemoveRepository) Check(context.Context) (bool, error) {
	return file.IsAbsent(r.files, r.sourcesPath(), r.keyPath()), nil
}

func (r *RemoveRepository) Apply(context.Context) error {
	return file.Remove(r.files, r.sourcesPath(), r.keyPath())
}

func (a *AddRepository) sources() ([]byte, error) {
	suite := a.repository.GetSuite()
	if suite == "" {
		codename, err := a.distributionCodename()
		if err != nil {
			return nil, err
		}
		suite = codename
	}
	return file.Render(sourcesTemplate, struct {
		URI, Suite, Key string
		Components      []string
	}{a.repository.GetUri(), suite, a.keyPath(), a.repository.GetComponents()})
}

func (a *AddRepository) distributionCodename() (string, error) {
	content, err := a.files.ReadFile(osRelease)
	if err != nil {
		return "", err
	}
	for line := range strings.SplitSeq(string(content), "\n") {
		if codename, ok := strings.CutPrefix(line, "VERSION_CODENAME="); ok {
			return strings.Trim(codename, `"`), nil
		}
	}
	return "", errors.New("VERSION_CODENAME not found in " + osRelease)
}

func (a *AddRepository) sourcesPath() string {
	return filepath.Join(sourcesDir, filepath.Base(a.repository.GetName())+".sources")
}

func (a *AddRepository) keyPath() string {
	return filepath.Join(keyringsDir, filepath.Base(a.repository.GetName())+".asc")
}

func (r *RemoveRepository) sourcesPath() string {
	return filepath.Join(sourcesDir, filepath.Base(r.name)+".sources")
}

func (r *RemoveRepository) keyPath() string {
	return filepath.Join(keyringsDir, filepath.Base(r.name)+".asc")
}
