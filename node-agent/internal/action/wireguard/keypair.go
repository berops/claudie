package wireguard

import (
	"context"

	"github.com/berops/claudie/node-agent/internal/action"
	"github.com/berops/claudie/node-agent/internal/file"
	"github.com/berops/claudie/node-agent/internal/host"
)

var (
	_ action.Action = (*GenerateKeyPair)(nil)
	_ action.Action = (*RemoveKeyPair)(nil)
)

const keyBytes = 32

type GenerateKeyPair struct {
	host           host.Host
	privateKeyPath string
	publicKeyPath  string
}

func NewGenerateKeyPair(host host.Host, privateKeyPath, publicKeyPath string) *GenerateKeyPair {
	return &GenerateKeyPair{host: host, privateKeyPath: privateKeyPath, publicKeyPath: publicKeyPath}
}

func (k *GenerateKeyPair) Name() string {
	return "generate wireguard key pair"
}

func (k *GenerateKeyPair) Check(context.Context) (bool, error) {
	return k.host.Exists(k.privateKeyPath) && k.host.Exists(k.publicKeyPath), nil
}

func (k *GenerateKeyPair) Apply(ctx context.Context) error {
	private, err := k.host.Run(ctx, "wg", "genkey")
	if err != nil {
		return err
	}
	if err := k.host.WriteFile(k.privateKeyPath, []byte(private), 0o600); err != nil {
		return err
	}
	public, err := k.host.RunWithInput(ctx, private, "wg", "pubkey")
	if err != nil {
		return err
	}
	return k.host.WriteFile(k.publicKeyPath, []byte(public), 0o600)
}

type RemoveKeyPair struct {
	files          host.Files
	privateKeyPath string
	publicKeyPath  string
}

func NewRemoveKeyPair(files host.Files, privateKeyPath, publicKeyPath string) *RemoveKeyPair {
	return &RemoveKeyPair{files: files, privateKeyPath: privateKeyPath, publicKeyPath: publicKeyPath}
}

func (k *RemoveKeyPair) Name() string {
	return "remove wireguard key pair"
}

func (k *RemoveKeyPair) Check(context.Context) (bool, error) {
	return file.IsAbsent(k.files, k.privateKeyPath, k.publicKeyPath), nil
}

func (k *RemoveKeyPair) Apply(context.Context) error {
	return file.Remove(k.files, k.privateKeyPath, k.publicKeyPath)
}
