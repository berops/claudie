package service

import (
	"maps"
	"slices"
	"testing"
)

func TestForgetNotJoinedUncommittedNodesKeepsCommittedNodes(t *testing.T) {
	ctrl := bufferNodePool("ctrl", "sim-abcdefg-ctrl-1")
	ctrl.IsControl = true
	committed := bufferState(ctrl, bufferNodePool("metal", "metal-1"))
	status := UnknownNodeStatus{NotJoinedKubernetesNodes: map[string][]NodeDescription{
		"ctrl":  {{K8sName: "ctrl-1"}, {K8sName: "ctrl-2"}, {K8sName: "ctrl-3"}},
		"metal": {{K8sName: "metal-2", IsStatic: true}},
	}}

	forgetNotJoinedUncommittedNodes(status, committed)

	want := map[string][]string{"ctrl": {"ctrl-1"}}
	if got := notJoinedNames(status); !maps.EqualFunc(got, want, slices.Equal) {
		t.Fatalf("nodes not joined after forgetting the ones being added = %v, want %v", got, want)
	}
}

func notJoinedNames(status UnknownNodeStatus) map[string][]string {
	out := make(map[string][]string)
	for np, nodes := range status.NotJoinedKubernetesNodes {
		for _, n := range nodes {
			out[np] = append(out[np], n.K8sName)
		}
	}
	return out
}
