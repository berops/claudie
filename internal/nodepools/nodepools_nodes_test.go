package nodepools

import (
	"maps"
	"slices"
	"testing"

	"github.com/berops/claudie/proto/pb/spec"
)

func staticNodePool(nodes ...string) *spec.NodePool {
	np := &spec.NodePool{Name: "static", Type: &spec.NodePool_StaticNodePool{StaticNodePool: &spec.StaticNodePool{NodeKeys: map[string]string{}}}}
	for _, n := range nodes {
		np.Nodes = append(np.Nodes, &spec.Node{Name: n, Public: n + "-ip"})
		np.GetStaticNodePool().NodeKeys[n+"-ip"] = n + "-key"
	}
	return np
}

func TestKeepNodesDropsTheKeysOfStaticNodes(t *testing.T) {
	np := staticNodePool("a", "b", "c")
	KeepNodes(np, []string{"b"})

	if got, want := NodeNames(np.Nodes), []string{"b"}; !slices.Equal(got, want) {
		t.Fatalf("kept nodes: got %v, want %v", got, want)
	}
	if got, want := slices.Sorted(maps.Keys(np.GetStaticNodePool().NodeKeys)), []string{"b-ip"}; !slices.Equal(got, want) {
		t.Fatalf("node keys: got %v, want %v", got, want)
	}
}

func TestKeepNodesSetsTheCountOfDynamicNodePools(t *testing.T) {
	np := namedNodePool("dynamic", "a", "b", "c")
	np.GetDynamicNodePool().Count = 3
	KeepNodes(np, []string{"a", "c"})

	if got, want := NodeNames(np.Nodes), []string{"a", "c"}; !slices.Equal(got, want) {
		t.Fatalf("kept nodes: got %v, want %v", got, want)
	}
	if got := np.GetDynamicNodePool().Count; got != 2 {
		t.Fatalf("count: got %d, want 2", got)
	}
}

func TestWithoutNodesDropsTheKeysOfStaticNodes(t *testing.T) {
	np := staticNodePool("a", "b")
	out := WithoutNodes(np)

	if got := len(out.Nodes) + len(out.GetStaticNodePool().NodeKeys); got != 0 {
		t.Fatalf("nodes and node keys of the copy: got %d, want 0", got)
	}
	if got := len(np.GetStaticNodePool().NodeKeys); got != 2 {
		t.Fatalf("node keys of the original: got %d, want 2", got)
	}
}

func TestCopyNodesIntoAStaticNodePoolWithoutKeys(t *testing.T) {
	dst := &spec.NodePool{Name: "static", Type: &spec.NodePool_StaticNodePool{StaticNodePool: &spec.StaticNodePool{}}}
	CopyNodes(dst, staticNodePool("a", "b"), []string{"b"})

	if got, want := NodeNames(dst.Nodes), []string{"b"}; !slices.Equal(got, want) {
		t.Fatalf("copied nodes: got %v, want %v", got, want)
	}
	if got, want := dst.GetStaticNodePool().NodeKeys["b-ip"], "b-key"; got != want {
		t.Fatalf("key of the copied node: got %q, want %q", got, want)
	}
}
