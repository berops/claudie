package nodepools

import (
	"slices"
	"testing"

	"github.com/berops/claudie/proto/pb/spec"
)

func namedNodePool(name string, nodes ...string) *spec.NodePool {
	np := &spec.NodePool{Name: name, Type: &spec.NodePool_DynamicNodePool{DynamicNodePool: &spec.DynamicNodePool{}}}
	for _, n := range nodes {
		np.Nodes = append(np.Nodes, &spec.Node{Name: n})
	}
	return np
}

func nodeNamesOf(np *spec.NodePool) []string {
	var out []string
	for _, n := range np.GetNodes() {
		out = append(out, n.Name)
	}
	return out
}

func TestWithRetainedRendersRetainedNodesAndNodePools(t *testing.T) {
	work := namedNodePool("work", "work-1")
	other := namedNodePool("other", "other-1")
	retained := []*spec.NodePool{namedNodePool("work", "work-1", "work-2"), namedNodePool("gone", "gone-1")}

	rendered := WithRetained([]*spec.NodePool{work, other}, retained)
	if got, want := nodeNamesOf(FindByName("work", rendered)), []string{"work-1", "work-2"}; !slices.Equal(got, want) {
		t.Fatalf("rendered nodes of nodepool work = %v, want %v", got, want)
	}
	if got, want := nodeNamesOf(work), []string{"work-1"}; !slices.Equal(got, want) {
		t.Fatalf("nodes of the passed in nodepool work = %v, want %v unchanged", got, want)
	}
	if got := FindByName("work", rendered).Nodes[0]; got != work.Nodes[0] {
		t.Fatalf("rendered node work-1 = %p, want the passed in node %p", got, work.Nodes[0])
	}
	if got := FindByName("other", rendered); got != other {
		t.Fatalf("rendered nodepool other = %p, want the passed in nodepool %p", got, other)
	}
	if got, want := nodeNamesOf(FindByName("gone", rendered)), []string{"gone-1"}; !slices.Equal(got, want) {
		t.Fatalf("rendered nodes of nodepool gone, outside of the passed in nodepools = %v, want %v", got, want)
	}
}
