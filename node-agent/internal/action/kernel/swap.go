package kernel

import (
	"context"
	"regexp"

	"github.com/berops/claudie/node-agent/internal/action"
	"github.com/berops/claudie/node-agent/internal/facts"
	"github.com/berops/claudie/node-agent/internal/file"
	"github.com/berops/claudie/node-agent/internal/host"
)

const (
	fstab            = "/etc/fstab"
	disabledSwapMark = "# disabled by claudie-node-agent: "
)

var (
	_ action.Action = (*DisableSwap)(nil)
	_ action.Action = (*EnableSwap)(nil)

	fstabSwapEntry    = regexp.MustCompile(`(?m)^([ \t]*[^#\s]\S*[ \t]+\S+[ \t]+swap(?:[ \t].*)?)$`)
	disabledSwapEntry = regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(disabledSwapMark))
)

// DisableSwap turns swap off now and on every boot when the spec asks for it, and leaves swap
// alone otherwise. It comments the fstab entries out, so EnableSwap can bring them back.
type DisableSwap struct {
	host   host.Host
	wanted bool
}

func NewDisableSwap(host host.Host, wanted bool) *DisableSwap {
	return &DisableSwap{host: host, wanted: wanted}
}

func (s *DisableSwap) Name() string {
	return "disable swap"
}

func (s *DisableSwap) Check(context.Context) (bool, error) {
	if !s.wanted {
		return true, nil
	}
	active, err := facts.IsSwapActive(s.host)
	if err != nil {
		return false, err
	}
	entries, err := s.host.ReadFile(fstab)
	if err != nil {
		return false, err
	}
	return !active && !fstabSwapEntry.Match(entries), nil
}

func (s *DisableSwap) Apply(ctx context.Context) error {
	if _, err := s.host.Run(ctx, "swapoff", "-a"); err != nil {
		return err
	}
	entries, err := s.host.ReadFile(fstab)
	if err != nil || !fstabSwapEntry.Match(entries) {
		return err
	}
	return file.Rewrite(s.host, fstab, fstabSwapEntry.ReplaceAll(entries, []byte(disabledSwapMark+"${1}")))
}

// EnableSwap brings back the swap DisableSwap turned off, now and on every boot.
type EnableSwap struct {
	host host.Host
}

func NewEnableSwap(host host.Host) *EnableSwap {
	return &EnableSwap{host: host}
}

func (s *EnableSwap) Name() string {
	return "enable swap"
}

func (s *EnableSwap) Check(context.Context) (bool, error) {
	entries, err := s.host.ReadFile(fstab)
	if err != nil || disabledSwapEntry.Match(entries) {
		return false, err
	}
	active, err := facts.IsSwapActive(s.host)
	return active || !fstabSwapEntry.Match(entries), err
}

func (s *EnableSwap) Apply(ctx context.Context) error {
	entries, err := s.host.ReadFile(fstab)
	if err != nil {
		return err
	}
	if disabledSwapEntry.Match(entries) {
		if err := file.Rewrite(s.host, fstab, disabledSwapEntry.ReplaceAll(entries, nil)); err != nil {
			return err
		}
	}
	_, err = s.host.Run(ctx, "swapon", "-a")
	return err
}
