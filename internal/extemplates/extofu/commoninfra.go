package extofu

import (
	"cmp"
	"iter"
	"maps"
	"slices"

	"github.com/berops/claudie/proto/pb/spec"
)

// NetworkingGroup is a single rendering unit of the networking templates of a cluster,
// a provider spec rendered with a single version of its terraformer templates. Within
// a group the templates iterate over the [RegionNetwork]s of its nodepools, thus adding
// or deleting a nodepool changes the common infrastructure of the cluster only when it
// changes the set of (NetworkingGroup, RegionNetwork) pairs of the cluster.
type NetworkingGroup struct {
	// SpecName is the name of the provider spec as specified in the InputManifest.
	SpecName string

	// TemplatesPath is the path of the terraformer templates of the provider, see [TemplatesPath].
	TemplatesPath string

	// Fingerprint is the unique fingerprint of the group, see [Fingerprint].
	Fingerprint string
}

// networkingGroupOf returns the [NetworkingGroup] of the passed in nodepool. For static
// nodepools, which have no common infrastructure, false is returned.
func networkingGroupOf(np *spec.NodePool) (NetworkingGroup, bool) {
	d := np.GetDynamicNodePool()
	if d == nil {
		return NetworkingGroup{}, false
	}
	return NetworkingGroup{
		SpecName:      d.GetProvider().GetSpecName(),
		TemplatesPath: TemplatesPath(d.GetProvider()),
		Fingerprint:   Fingerprint(d.GetProvider()),
	}, true
}

// regionNetworkOf returns the [RegionNetwork] of the passed in nodepool. For static
// nodepools false is returned.
func regionNetworkOf(np *spec.NodePool) (RegionNetwork, bool) {
	d := np.GetDynamicNodePool()
	if d == nil {
		return RegionNetwork{}, false
	}
	return RegionNetwork{Region: d.Region, ExternalNetwork: d.ExternalNetworkName}, true
}

// NetworkingGroups groups the dynamic nodepools by their [NetworkingGroup]. Static
// nodepools are skipped. The groups are yielded in a deterministic order.
func NetworkingGroups(nps []*spec.NodePool) iter.Seq2[NetworkingGroup, []*spec.NodePool] {
	groups := make(map[NetworkingGroup][]*spec.NodePool)
	for _, np := range nps {
		g, ok := networkingGroupOf(np)
		if !ok {
			continue
		}
		groups[g] = append(groups[g], np)
	}

	keys := slices.SortedFunc(maps.Keys(groups), func(a, b NetworkingGroup) int {
		return cmp.Or(
			cmp.Compare(a.SpecName, b.SpecName),
			cmp.Compare(a.TemplatesPath, b.TemplatesPath),
		)
	})

	return func(yield func(NetworkingGroup, []*spec.NodePool) bool) {
		for _, g := range keys {
			if !yield(g, groups[g]) {
				return
			}
		}
	}
}

// RegionNetworks returns the sorted, unique [RegionNetwork]s used by the dynamic
// nodepools in the passed in slice. Static nodepools are skipped.
func RegionNetworks(nps []*spec.NodePool) []RegionNetwork {
	var out []RegionNetwork
	for _, np := range nps {
		r, ok := regionNetworkOf(np)
		if !ok {
			continue
		}
		out = append(out, r)
	}
	slices.SortFunc(out, func(a, b RegionNetwork) int {
		return cmp.Or(
			cmp.Compare(a.Region, b.Region),
			cmp.Compare(a.ExternalNetwork, b.ExternalNetwork),
		)
	})
	return slices.Compact(out)
}

// NeedsCommonInfra reports whether adding or removing the nodepool np changes
// the set of (NetworkingGroup, RegionNetwork) pairs of a cluster with the passed
// in nodepools, in which case the common infrastructure of the cluster must be
// reconciled.
//
// This is the case when no other dynamic nodepool in nps, i.e. any nodepool
// with a different name than np, shares the [NetworkingGroup] and [RegionNetwork]
// of np. The answer is the same for additions and deletions, and it does not
// matter whether nps already contains np or not.
//
// For static nodepools false is always returned.
func NeedsCommonInfra(nps []*spec.NodePool, np *spec.NodePool) bool {
	if _, ok := networkingGroupOf(np); !ok {
		return false
	}
	return !slices.ContainsFunc(nps, func(other *spec.NodePool) bool {
		return other.Name != np.Name && SameCommonInfra(other, np)
	})
}

// SameCommonInfra reports whether both dynamic nodepools share their [NetworkingGroup]
// and [RegionNetwork], and thus the common infrastructure. For static nodepools
// false is returned.
func SameCommonInfra(a, b *spec.NodePool) bool {
	ga, ok := networkingGroupOf(a)
	if !ok {
		return false
	}
	gb, ok := networkingGroupOf(b)
	if !ok || ga != gb {
		return false
	}
	ra, _ := regionNetworkOf(a)
	rb, _ := regionNetworkOf(b)
	return ra == rb
}
