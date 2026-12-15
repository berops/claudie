package service

import (
	"maps"
	"testing"

	"github.com/berops/claudie/proto/pb/spec"
	"github.com/berops/claudie/services/manager/internal/store"
)

func updateTask(nps []*spec.NodePool, delta any) *spec.Task {
	u := &spec.Update{
		State: &spec.Update_State{
			K8S: &spec.K8Scluster{ClusterInfo: &spec.ClusterInfo{NodePools: nps}},
		},
	}
	switch d := delta.(type) {
	case *spec.Update_TfAddK8SNodes:
		u.Delta = d
	case *spec.Update_AddedK8SNodes_:
		u.Delta = d
	case *spec.Update_TfAddLoadBalancerNodes:
		u.Delta = d
	case *spec.Update_AddedLoadBalancerNodes_:
		u.Delta = d
	case *spec.Update_DeletedK8SNodes_:
		u.Delta = d
	case *spec.Update_DeletedLoadBalancerNodes_:
		u.Delta = d
	}
	return &spec.Task{Do: &spec.Task_Update{Update: u}}
}

func namedNodePool(name string, autoscaled bool) *spec.NodePool {
	dyn := &spec.DynamicNodePool{}
	if autoscaled {
		dyn.AutoscalerConfig = &spec.AutoscalerConf{Min: 1, Max: 3}
	}
	return &spec.NodePool{Name: name, Type: &spec.NodePool_DynamicNodePool{DynamicNodePool: dyn}}
}

func tfAddExistingK8sNodes(nodepool string) *spec.Update_TfAddK8SNodes {
	return &spec.Update_TfAddK8SNodes{TfAddK8SNodes: &spec.Update_TerraformerAddK8SNodes{
		Kind: &spec.Update_TerraformerAddK8SNodes_Existing_{Existing: &spec.Update_TerraformerAddK8SNodes_Existing{
			Nodepool: nodepool,
			Nodes:    []*spec.Node{{Name: "node-1"}},
		}},
	}}
}

func addedK8sNodes(nodepool string) *spec.Update_AddedK8SNodes_ {
	return &spec.Update_AddedK8SNodes_{AddedK8SNodes: &spec.Update_AddedK8SNodes{
		Nodepool: nodepool,
		Nodes:    []string{"node-1"},
	}}
}

func addedLoadBalancerNodes(handle, nodepool string) *spec.Update_AddedLoadBalancerNodes_ {
	return &spec.Update_AddedLoadBalancerNodes_{AddedLoadBalancerNodes: &spec.Update_AddedLoadBalancerNodes{
		Handle:   handle,
		NodePool: nodepool,
		Nodes:    []string{"node-1"},
	}}
}

func TestPopulateTaskErrorCounters(t *testing.T) {
	tests := []struct {
		name                  string
		task                  *spec.Task
		wantAutoscaledScaleUp map[string]int64
		wantK8s               map[string]int64
		wantLb                map[string]int64
	}{
		{
			name:                  "fixed size nodepool fails in terraformer",
			task:                  updateTask([]*spec.NodePool{namedNodePool("np", false)}, tfAddExistingK8sNodes("np")),
			wantAutoscaledScaleUp: map[string]int64{},
			wantK8s:               map[string]int64{"np": 1},
			wantLb:                map[string]int64{},
		},
		{
			name:                  "autoscaled nodepool fails in terraformer",
			task:                  updateTask([]*spec.NodePool{namedNodePool("np", true)}, tfAddExistingK8sNodes("np")),
			wantAutoscaledScaleUp: map[string]int64{"np": 1},
			wantK8s:               map[string]int64{"np": 1},
			wantLb:                map[string]int64{},
		},
		{
			name: "new nodepool fails in terraformer",
			task: updateTask(nil, &spec.Update_TfAddK8SNodes{TfAddK8SNodes: &spec.Update_TerraformerAddK8SNodes{
				Kind: &spec.Update_TerraformerAddK8SNodes_New_{New: &spec.Update_TerraformerAddK8SNodes_New{
					Nodepool: namedNodePool("new-np", false),
				}},
			}}),
			wantAutoscaledScaleUp: map[string]int64{},
			wantK8s:               map[string]int64{"new-np": 1},
			wantLb:                map[string]int64{},
		},
		{
			name:                  "fixed size nodepool fails after terraformer",
			task:                  updateTask([]*spec.NodePool{namedNodePool("np", false)}, addedK8sNodes("np")),
			wantAutoscaledScaleUp: map[string]int64{},
			wantK8s:               map[string]int64{"np": 1},
			wantLb:                map[string]int64{},
		},
		{
			name: "loadbalancer nodepool fails in terraformer",
			task: updateTask(nil, &spec.Update_TfAddLoadBalancerNodes{TfAddLoadBalancerNodes: &spec.Update_TerraformerAddLoadBalancerNodes{
				Handle: "lb",
				Kind: &spec.Update_TerraformerAddLoadBalancerNodes_Existing_{Existing: &spec.Update_TerraformerAddLoadBalancerNodes_Existing{
					Nodepool: "np",
					Nodes:    []*spec.Node{{Name: "node-1"}},
				}},
			}}),
			wantAutoscaledScaleUp: map[string]int64{},
			wantK8s:               map[string]int64{},
			wantLb:                map[string]int64{"lb/np": 1},
		},
		{
			name:                  "loadbalancer nodepool fails after terraformer",
			task:                  updateTask(nil, addedLoadBalancerNodes("lb", "np")),
			wantAutoscaledScaleUp: map[string]int64{},
			wantK8s:               map[string]int64{},
			wantLb:                map[string]int64{"lb/np": 1},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var counters store.Counters
			PopulateTaskErrorCounters(tt.task, &counters)

			if got := counters.K8sAutoscaledNodePoolScaleUpFailed; !maps.Equal(got, tt.wantAutoscaledScaleUp) {
				t.Errorf("K8sAutoscaledNodePoolScaleUpFailed = %v, want %v", got, tt.wantAutoscaledScaleUp)
			}
			if got := counters.K8sNodePoolConsecutiveAddNodesFailures; !maps.Equal(got, tt.wantK8s) {
				t.Errorf("K8sNodePoolConsecutiveAddNodesFailures = %v, want %v", got, tt.wantK8s)
			}
			if got := counters.LbNodePoolConsecutiveAddNodesFailures; !maps.Equal(got, tt.wantLb) {
				t.Errorf("LbNodePoolConsecutiveAddNodesFailures = %v, want %v", got, tt.wantLb)
			}
		})
	}
}

func TestPopulateTaskSuccessCountersClearsConsecutiveAddNodesFailures(t *testing.T) {
	nps := []*spec.NodePool{namedNodePool("np", false), namedNodePool("other", false)}
	var counters store.Counters

	PopulateTaskErrorCounters(updateTask(nps, tfAddExistingK8sNodes("np")), &counters)
	PopulateTaskErrorCounters(updateTask(nps, tfAddExistingK8sNodes("np")), &counters)
	PopulateTaskErrorCounters(updateTask(nps, tfAddExistingK8sNodes("other")), &counters)
	PopulateTaskErrorCounters(updateTask(nil, addedLoadBalancerNodes("lb", "np")), &counters)

	if got, want := counters.K8sNodePoolConsecutiveAddNodesFailures["np"], int64(2); got != want {
		t.Fatalf("K8sNodePoolConsecutiveAddNodesFailures[np] after two failures = %v, want %v", got, want)
	}

	PopulateTaskSuccessCounters(updateTask(nps, addedK8sNodes("np")), &counters)
	PopulateTaskSuccessCounters(updateTask(nil, addedLoadBalancerNodes("lb", "np")), &counters)

	if got, want := counters.K8sNodePoolConsecutiveAddNodesFailures, map[string]int64{"other": 1}; !maps.Equal(got, want) {
		t.Errorf("K8sNodePoolConsecutiveAddNodesFailures after success = %v, want %v", got, want)
	}
	if got := counters.LbNodePoolConsecutiveAddNodesFailures; len(got) != 0 {
		t.Errorf("LbNodePoolConsecutiveAddNodesFailures after success = %v, want empty", got)
	}
}

func TestPopulateTaskSuccessCountersClearsDeletedNodePools(t *testing.T) {
	counters := store.Counters{
		K8sNodePoolConsecutiveAddNodesFailures: map[string]int64{"np": 3},
		LbNodePoolConsecutiveAddNodesFailures:  map[string]int64{"lb/np": 2},
	}

	PopulateTaskSuccessCounters(updateTask(nil, &spec.Update_DeletedK8SNodes_{DeletedK8SNodes: &spec.Update_DeletedK8SNodes{
		Kind: &spec.Update_DeletedK8SNodes_Whole{Whole: &spec.Update_DeletedK8SNodes_WholeNodePool{
			Nodepool: namedNodePool("np", false),
		}},
	}}), &counters)
	PopulateTaskSuccessCounters(updateTask(nil, &spec.Update_DeletedLoadBalancerNodes_{DeletedLoadBalancerNodes: &spec.Update_DeletedLoadBalancerNodes{
		Handle: "lb",
		Kind: &spec.Update_DeletedLoadBalancerNodes_Whole{Whole: &spec.Update_DeletedLoadBalancerNodes_WholeNodePool{
			Nodepool: namedNodePool("np", false),
		}},
	}}), &counters)

	if got := counters.K8sNodePoolConsecutiveAddNodesFailures; len(got) != 0 {
		t.Errorf("K8sNodePoolConsecutiveAddNodesFailures after nodepool deletion = %v, want empty", got)
	}
	if got := counters.LbNodePoolConsecutiveAddNodesFailures; len(got) != 0 {
		t.Errorf("LbNodePoolConsecutiveAddNodesFailures after nodepool deletion = %v, want empty", got)
	}
}

func prunedCountersState() *spec.Clusters {
	lbInfo := &spec.ClusterInfo{Name: "lb", Hash: "abc", NodePools: []*spec.NodePool{namedNodePool("lb-np", false)}}
	return &spec.Clusters{
		K8S:           &spec.K8Scluster{ClusterInfo: &spec.ClusterInfo{NodePools: []*spec.NodePool{namedNodePool("np", false)}}},
		LoadBalancers: &spec.LoadBalancers{Clusters: []*spec.LBcluster{{ClusterInfo: lbInfo}}},
	}
}

func TestPruneConsecutiveAddNodesFailuresRemovesNodePoolsMissingFromCurrentState(t *testing.T) {
	counters := &spec.Counters{
		K8SNodePoolConsecutiveAddNodesFailures: map[string]int64{"np": 2, "removed-np": 1},
		LbNodePoolConsecutiveAddNodesFailures: map[string]int64{
			LBNodePoolCounterKey("lb-abc", "lb-np"):      3,
			LBNodePoolCounterKey("lb-abc", "removed-np"): 1,
			LBNodePoolCounterKey("removed-lb", "lb-np"):  1,
		},
	}

	if pruned := pruneConsecutiveAddNodesFailures(counters, prunedCountersState(), nil); !pruned {
		t.Errorf("pruneConsecutiveAddNodesFailures() = %v, want true when entries are removed", pruned)
	}
	if got, want := counters.K8SNodePoolConsecutiveAddNodesFailures, map[string]int64{"np": 2}; !maps.Equal(got, want) {
		t.Errorf("K8SNodePoolConsecutiveAddNodesFailures after prune = %v, want %v", got, want)
	}
	if got, want := counters.LbNodePoolConsecutiveAddNodesFailures, map[string]int64{"lb-abc/lb-np": 3}; !maps.Equal(got, want) {
		t.Errorf("LbNodePoolConsecutiveAddNodesFailures after prune = %v, want %v", got, want)
	}
}

func TestPruneConsecutiveAddNodesFailuresReportsNoChangeWhenAllPresent(t *testing.T) {
	counters := &spec.Counters{
		K8SNodePoolConsecutiveAddNodesFailures: map[string]int64{"np": 2},
		LbNodePoolConsecutiveAddNodesFailures:  map[string]int64{LBNodePoolCounterKey("lb-abc", "lb-np"): 3},
	}

	if pruned := pruneConsecutiveAddNodesFailures(counters, prunedCountersState(), nil); pruned {
		t.Errorf("pruneConsecutiveAddNodesFailures() = %v, want false when every nodepool is present", pruned)
	}
}

func TestPruneConsecutiveAddNodesFailuresKeepsNodePoolsBeingAdded(t *testing.T) {
	state := prunedCountersState()
	buffer := map[string]*spec.InfraNodePool{
		"new-np":    {ClusterId: state.K8S.ClusterInfo.Id(), Nodepool: namedNodePool("new-np", true), Phase: phaseCovered},
		"new-lb-np": {ClusterId: "lb-abc", Nodepool: namedNodePool("new-lb-np", false), Phase: phaseRegistering},
	}
	counters := &spec.Counters{
		K8SNodePoolConsecutiveAddNodesFailures: map[string]int64{"new-np": 1, "removed-np": 1},
		LbNodePoolConsecutiveAddNodesFailures: map[string]int64{
			LBNodePoolCounterKey("lb-abc", "new-lb-np"):  1,
			LBNodePoolCounterKey("lb-abc", "removed-np"): 1,
		},
	}

	pruneConsecutiveAddNodesFailures(counters, state, buffer)

	if got, want := counters.K8SNodePoolConsecutiveAddNodesFailures, map[string]int64{"new-np": 1}; !maps.Equal(got, want) {
		t.Errorf("K8SNodePoolConsecutiveAddNodesFailures after prune = %v, want %v", got, want)
	}
	if got, want := counters.LbNodePoolConsecutiveAddNodesFailures, map[string]int64{"lb-abc/new-lb-np": 1}; !maps.Equal(got, want) {
		t.Errorf("LbNodePoolConsecutiveAddNodesFailures after prune = %v, want %v", got, want)
	}
}

func TestPruneConsecutiveAddNodesFailuresHandlesNilCounters(t *testing.T) {
	if pruned := pruneConsecutiveAddNodesFailures(nil, nil, nil); pruned {
		t.Errorf("pruneConsecutiveAddNodesFailures(nil, nil, nil) = %v, want false", pruned)
	}
}
