package wireguard

import (
	"cmp"
	"context"
	_ "embed"
	"fmt"
	"slices"
	"strings"

	"github.com/berops/claudie/node-agent/internal/action"
	"github.com/berops/claudie/node-agent/internal/file"
	"github.com/berops/claudie/node-agent/internal/host"
	pb "github.com/berops/claudie/proto/pb/spec/nodeagent"
)

const (
	iface = "wg0"
	// The systemd unit wg-quick brings the interface up with.
	unit       = "wg-quick@" + iface
	configPath = "/etc/wireguard/" + iface + ".conf"
)

//go:embed templates/wg0.conf.tmpl
var configTemplateText string

var (
	_ action.Action = (*WriteConfig)(nil)
	_ action.Action = (*RemoveConfig)(nil)

	configTemplate = file.Template("wg0.conf", configTemplateText)
)

type WriteConfig struct {
	files          host.Files
	privateKeyPath string
	spec           *pb.NetworkingSpec
}

func NewWriteConfig(files host.Files, privateKeyPath string, spec *pb.NetworkingSpec) *WriteConfig {
	return &WriteConfig{files: files, privateKeyPath: privateKeyPath, spec: spec}
}

func (w *WriteConfig) Name() string {
	return "write wireguard config"
}

func (w *WriteConfig) Check(context.Context) (bool, error) {
	config, err := w.render()
	if err != nil {
		return false, err
	}
	return file.HasContent(w.files, 0o600, config, configPath)
}

func (w *WriteConfig) Apply(context.Context) error {
	config, err := w.render()
	if err != nil {
		return err
	}
	return file.Write(w.files, 0o600, config, configPath)
}

type RemoveConfig struct {
	files host.Files
}

func NewRemoveConfig(files host.Files) *RemoveConfig {
	return &RemoveConfig{files: files}
}

func (r *RemoveConfig) Name() string {
	return "remove wireguard config"
}

func (r *RemoveConfig) Check(context.Context) (bool, error) {
	return file.IsAbsent(r.files, configPath), nil
}

func (r *RemoveConfig) Apply(context.Context) error {
	return file.Remove(r.files, configPath)
}

func (w *WriteConfig) render() ([]byte, error) {
	privateKey, err := w.privateKey()
	if err != nil {
		return nil, err
	}
	return file.Render(configTemplate, struct {
		Address    string
		Interface  *pb.WireGuardSpec
		PrivateKey string
		Peers      []*pb.PeerSpec
	}{w.spec.GetPrivateIps().GetV4(), w.spec.GetWireguard(), privateKey, w.sortedPeers()})
}

func (w *WriteConfig) privateKey() (string, error) {
	key, err := w.files.ReadFile(w.privateKeyPath)
	if err != nil {
		return "", err
	}
	if len(key) == 0 {
		return "", fmt.Errorf("%s is missing", w.privateKeyPath)
	}
	return strings.TrimSpace(string(key)), nil
}

// The dispatcher may list the peers in any order, a stable one keeps the file from changing.
func (w *WriteConfig) sortedPeers() []*pb.PeerSpec {
	return slices.SortedFunc(slices.Values(w.spec.GetPeers()), func(a, b *pb.PeerSpec) int {
		return cmp.Compare(a.GetWireguardPublicKey(), b.GetWireguardPublicKey())
	})
}
