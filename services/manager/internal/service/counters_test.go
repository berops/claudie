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
		name        string
		task        *spec.Task
		wantScaleUp map[string]int64
		wantK8s     map[string]int64
		wantLb      map[string]int64
	}{
		{
			name:        "fixed size nodepool fails in terraformer",
			task:        updateTask([]*spec.NodePool{namedNodePool("np", false)}, tfAddExistingK8sNodes("np")),
			wantScaleUp: map[string]int64{},
			wantK8s:     map[string]int64{"np": 1},
			wantLb:      map[string]int64{},
		},
		{
			name:        "autoscaled nodepool fails in terraformer",
			task:        updateTask([]*spec.NodePool{namedNodePool("np", true)}, tfAddExistingK8sNodes("np")),
			wantScaleUp: map[string]int64{"np": 1},
			wantK8s:     map[string]int64{"np": 1},
			wantLb:      map[string]int64{},
		},
		{
			name: "new nodepool fails in terraformer",
			task: updateTask(nil, &spec.Update_TfAddK8SNodes{TfAddK8SNodes: &spec.Update_TerraformerAddK8SNodes{
				Kind: &spec.Update_TerraformerAddK8SNodes_New_{New: &spec.Update_TerraformerAddK8SNodes_New{
					Nodepool: namedNodePool("new-np", false),
				}},
			}}),
			wantScaleUp: map[string]int64{},
			wantK8s:     map[string]int64{"new-np": 1},
			wantLb:      map[string]int64{},
		},
		{
			name:        "fixed size nodepool fails after terraformer",
			task:        updateTask([]*spec.NodePool{namedNodePool("np", false)}, addedK8sNodes("np")),
			wantScaleUp: map[string]int64{},
			wantK8s:     map[string]int64{"np": 1},
			wantLb:      map[string]int64{},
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
			wantScaleUp: map[string]int64{},
			wantK8s:     map[string]int64{},
			wantLb:      map[string]int64{"lb/np": 1},
		},
		{
			name:        "loadbalancer nodepool fails after terraformer",
			task:        updateTask(nil, addedLoadBalancerNodes("lb", "np")),
			wantScaleUp: map[string]int64{},
			wantK8s:     map[string]int64{},
			wantLb:      map[string]int64{"lb/np": 1},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var counters store.Counters
			PopulateTaskErrorCounters(tt.task, &counters)

			if got := counters.K8sNodePoolScaleUpFailed; !maps.Equal(got, tt.wantScaleUp) {
				t.Errorf("K8sNodePoolScaleUpFailed = %v, want %v", got, tt.wantScaleUp)
			}
			if got := counters.K8sNodePoolAddNodesFailed; !maps.Equal(got, tt.wantK8s) {
				t.Errorf("K8sNodePoolAddNodesFailed = %v, want %v", got, tt.wantK8s)
			}
			if got := counters.LbNodePoolAddNodesFailed; !maps.Equal(got, tt.wantLb) {
				t.Errorf("LbNodePoolAddNodesFailed = %v, want %v", got, tt.wantLb)
			}
		})
	}
}

func TestPopulateTaskSuccessCountersClearsAddNodesFailed(t *testing.T) {
	nps := []*spec.NodePool{namedNodePool("np", false), namedNodePool("other", false)}
	var counters store.Counters

	PopulateTaskErrorCounters(updateTask(nps, tfAddExistingK8sNodes("np")), &counters)
	PopulateTaskErrorCounters(updateTask(nps, tfAddExistingK8sNodes("np")), &counters)
	PopulateTaskErrorCounters(updateTask(nps, tfAddExistingK8sNodes("other")), &counters)
	PopulateTaskErrorCounters(updateTask(nil, addedLoadBalancerNodes("lb", "np")), &counters)

	if got, want := counters.K8sNodePoolAddNodesFailed["np"], int64(2); got != want {
		t.Fatalf("K8sNodePoolAddNodesFailed[np] after two failures = %v, want %v", got, want)
	}

	PopulateTaskSuccessCounters(updateTask(nps, addedK8sNodes("np")), &counters)
	PopulateTaskSuccessCounters(updateTask(nil, addedLoadBalancerNodes("lb", "np")), &counters)

	if got, want := counters.K8sNodePoolAddNodesFailed, map[string]int64{"other": 1}; !maps.Equal(got, want) {
		t.Errorf("K8sNodePoolAddNodesFailed after success = %v, want %v", got, want)
	}
	if got := counters.LbNodePoolAddNodesFailed; len(got) != 0 {
		t.Errorf("LbNodePoolAddNodesFailed after success = %v, want empty", got)
	}
}

func TestPopulateTaskSuccessCountersClearsDeletedNodePools(t *testing.T) {
	counters := store.Counters{
		K8sNodePoolAddNodesFailed: map[string]int64{"np": 3},
		LbNodePoolAddNodesFailed:  map[string]int64{"lb/np": 2},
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

	if got := counters.K8sNodePoolAddNodesFailed; len(got) != 0 {
		t.Errorf("K8sNodePoolAddNodesFailed after nodepool deletion = %v, want empty", got)
	}
	if got := counters.LbNodePoolAddNodesFailed; len(got) != 0 {
		t.Errorf("LbNodePoolAddNodesFailed after nodepool deletion = %v, want empty", got)
	}
}

func prunedCountersState() *spec.Clusters {
	lbInfo := &spec.ClusterInfo{Name: "lb", Hash: "abc", NodePools: []*spec.NodePool{namedNodePool("lb-np", false)}}
	return &spec.Clusters{
		K8S:           &spec.K8Scluster{ClusterInfo: &spec.ClusterInfo{NodePools: []*spec.NodePool{namedNodePool("np", false)}}},
		LoadBalancers: &spec.LoadBalancers{Clusters: []*spec.LBcluster{{ClusterInfo: lbInfo}}},
	}
}

func TestPruneAddNodesFailedCountersRemovesNodePoolsMissingFromCurrentState(t *testing.T) {
	counters := &spec.Counters{
		K8SNodePoolAddNodesFailed: map[string]int64{"np": 2, "removed-np": 1},
		LbNodePoolAddNodesFailed: map[string]int64{
			LBNodePoolCounterKey("lb-abc", "lb-np"):      3,
			LBNodePoolCounterKey("lb-abc", "removed-np"): 1,
			LBNodePoolCounterKey("removed-lb", "lb-np"):  1,
		},
	}

	if pruned := pruneAddNodesFailedCounters(counters, prunedCountersState()); !pruned {
		t.Errorf("pruneAddNodesFailedCounters() = %v, want true when entries are removed", pruned)
	}
	if got, want := counters.K8SNodePoolAddNodesFailed, map[string]int64{"np": 2}; !maps.Equal(got, want) {
		t.Errorf("K8SNodePoolAddNodesFailed after prune = %v, want %v", got, want)
	}
	if got, want := counters.LbNodePoolAddNodesFailed, map[string]int64{"lb-abc/lb-np": 3}; !maps.Equal(got, want) {
		t.Errorf("LbNodePoolAddNodesFailed after prune = %v, want %v", got, want)
	}
}

func TestPruneAddNodesFailedCountersReportsNoChangeWhenAllPresent(t *testing.T) {
	counters := &spec.Counters{
		K8SNodePoolAddNodesFailed: map[string]int64{"np": 2},
		LbNodePoolAddNodesFailed:  map[string]int64{LBNodePoolCounterKey("lb-abc", "lb-np"): 3},
	}

	if pruned := pruneAddNodesFailedCounters(counters, prunedCountersState()); pruned {
		t.Errorf("pruneAddNodesFailedCounters() = %v, want false when every nodepool is present", pruned)
	}
}

func TestPruneAddNodesFailedCountersHandlesNilCounters(t *testing.T) {
	if pruned := pruneAddNodesFailedCounters(nil, nil); pruned {
		t.Errorf("pruneAddNodesFailedCounters(nil, nil) = %v, want false", pruned)
	}
}
