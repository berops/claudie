package nat

import (
	"context"
	_ "embed"
	"fmt"
	"net/netip"
	"slices"
	"strings"

	"github.com/berops/claudie/node-agent/internal/action"
	"github.com/berops/claudie/node-agent/internal/file"
	"github.com/berops/claudie/node-agent/internal/host"
	pb "github.com/berops/claudie/proto/pb/spec/nodeagent"
)

const (
	claudieHairpinTable = "claudie_hairpin"
	// conntrack fails with it when it had nothing to delete.
	noFlowDeleted = "0 flow entries have been deleted"
)

//go:embed templates/hairpin.nft.tmpl
var rulesetTemplateText string

var (
	_ action.Action = (*AddHairpin)(nil)
	_ action.Action = (*RemoveHairpin)(nil)

	rulesetTemplate = file.Template("hairpin.nft", rulesetTemplateText)
)

// AddHairpin sends local traffic for the public address of a peer to its LAN address. The rules
// live in a table of their own, which an apply replaces whole in one transaction.
type AddHairpin struct {
	commands host.Commands
	peers    []*pb.PeerSpec
}

func NewAddHairpin(commands host.Commands, peers []*pb.PeerSpec) *AddHairpin {
	return &AddHairpin{commands: commands, peers: peers}
}

func (a *AddHairpin) Name() string {
	return "add nat hairpin"
}

func (a *AddHairpin) Check(ctx context.Context) (bool, error) {
	ruleset, err := a.ruleset()
	if err != nil {
		return false, err
	}
	listing, err := a.commands.Run(ctx, "nft", "list", "table", "ip", claudieHairpinTable)
	return err == nil && slices.Equal(a.rules(listing), a.rules(string(ruleset))), nil
}

func (a *AddHairpin) Apply(ctx context.Context) error {
	ruleset, err := a.ruleset()
	if err != nil {
		return err
	}
	if _, err := a.commands.RunWithInput(ctx, string(ruleset), "nft", "-f", "-"); err != nil {
		return err
	}
	if err := a.forgetDirectFlows(ctx); err != nil {
		// Without the table the next check fails, so the flows are tried again.
		_, _ = a.commands.Run(ctx, "nft", "delete", "table", "ip", claudieHairpinTable)
		return err
	}
	return nil
}

// RemoveHairpin deletes the table. A node without nft counts as having no table.
type RemoveHairpin struct {
	commands host.Commands
}

func NewRemoveHairpin(commands host.Commands) *RemoveHairpin {
	return &RemoveHairpin{commands: commands}
}

func (r *RemoveHairpin) Name() string {
	return "remove nat hairpin"
}

func (r *RemoveHairpin) Check(ctx context.Context) (bool, error) {
	_, err := r.commands.Run(ctx, "nft", "list", "table", "ip", claudieHairpinTable)
	return err != nil, nil
}

func (r *RemoveHairpin) Apply(ctx context.Context) error {
	_, err := r.commands.Run(ctx, "nft", "delete", "table", "ip", claudieHairpinTable)
	return err
}

// ruleset takes only IPv4 addresses, so a value of another node can't add lines to it.
func (a *AddHairpin) ruleset() ([]byte, error) {
	for _, peer := range a.peers {
		for _, address := range []string{peer.GetPublicIps().GetV4(), peer.GetLanIps().GetV4()} {
			if parsed, err := netip.ParseAddr(address); err != nil || !parsed.Is4() {
				return nil, fmt.Errorf("nat hairpin: %q is not an IPv4 address", address)
			}
		}
	}
	return file.Render(rulesetTemplate, struct {
		Table string
		Peers []*pb.PeerSpec
	}{claudieHairpinTable, a.peers})
}

// rules picks the rules out of a ruleset or out of the listing of the table, nft prints them alike.
func (a *AddHairpin) rules(text string) []string {
	var rules []string
	for line := range strings.Lines(text) {
		if line = strings.TrimSpace(line); strings.HasPrefix(line, "ip daddr ") {
			rules = append(rules, line)
		}
	}
	slices.Sort(rules)
	return rules
}

// NAT is decided by the first packet of a flow: one that started before its rule, e.g. after a
// reboot, keeps the public address until connection tracking forgets it.
func (a *AddHairpin) forgetDirectFlows(ctx context.Context) error {
	for _, peer := range a.peers {
		public := peer.GetPublicIps().GetV4()
		_, err := a.commands.Run(ctx, "conntrack", "-D", "-f", "ipv4", "--orig-dst", public, "--reply-src", public)
		if err != nil && !strings.Contains(err.Error(), noFlowDeleted) {
			return err
		}
	}
	return nil
}
