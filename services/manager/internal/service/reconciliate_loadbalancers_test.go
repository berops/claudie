package service

import (
	"slices"
	"testing"

	"github.com/berops/claudie/internal/nodepools"
	"github.com/berops/claudie/proto/pb/spec"
)

func bufferLoadBalancer(nps ...*spec.NodePool) *spec.LBcluster {
	return &spec.LBcluster{ClusterInfo: &spec.ClusterInfo{Name: "lb", Hash: "hijklmn", NodePools: nps}, TargetedK8S: "sim"}
}

// loadBalancerState returns a kubernetes cluster with a single worker nodepool and a loadbalancer
// with the passed in nodepools.
func loadBalancerState(nps ...*spec.NodePool) (*spec.Clusters, LoadBalancerIdentifier) {
	state := bufferState(withCount(bufferNodePool("work", "work-1")))
	lb := bufferLoadBalancer(nps...)
	state.LoadBalancers.Clusters = []*spec.LBcluster{lb}
	return state, LoadBalancerIdentifier{Id: lb.ClusterInfo.Id(), Index: 0}
}

func loadBalancerNodeNames(state *spec.Clusters, nodepool string) []string {
	return nodepools.NodeNames(nodepools.FindByName(nodepool, state.LoadBalancers.Clusters[0].ClusterInfo.NodePools).GetNodes())
}

func stageIndex(te *spec.TaskEvent, is func(*spec.Stage) bool) int {
	return slices.IndexFunc(te.GetPipeline(), is)
}

func isEnvoyStage(s *spec.Stage) bool {
	return slices.ContainsFunc(s.GetAnsibler().GetSubPasses(), func(p *spec.StageAnsibler_SubPass) bool {
		return p.Kind == spec.StageAnsibler_RECONCILE_LOADBALANCERS
	})
}

func isDnsStage(s *spec.Stage) bool {
	return slices.ContainsFunc(s.GetTerraformer().GetSubPasses(), func(p *spec.StageTerraformer_SubPass) bool {
		return p.Kind == spec.StageTerraformer_UPDATE_DNS
	})
}

func TestScheduleDeletionLoadBalancerNodePoolsOnlyDrainsDynamicNodes(t *testing.T) {
	current, cid := loadBalancerState(withCount(bufferNodePool("lbp", "lbp-1", "lbp-2")))
	diff := NodePoolsDiffResult{PartiallyDeleted: NodePoolsViewType{"lbp": {"lbp-2"}}}

	drain := ScheduleDeletionLoadBalancerNodePools(current, cid, &diff, LoadBalancerNodePoolsOptions{})
	if got := nodepools.NodeNames(drain.GetTask().GetUpdate().GetDeletedLoadBalancerNodes().GetPartial().GetNodes()); !slices.Equal(got, []string{"lbp-2"}) {
		t.Fatalf("nodes the drain removes = %v, want [lbp-2]", got)
	}
	state, _ := drain.Task.MutableClusters()
	if got := loadBalancerNodeNames(state, "lbp"); !slices.Equal(got, []string{"lbp-1"}) {
		t.Fatalf("nodes of nodepool lbp in the drain state = %v, want [lbp-1]", got)
	}
	if got, want := terraformerPasses(drain), []spec.StageTerraformer_SubPassKind{spec.StageTerraformer_UPDATE_DNS}; !slices.Equal(got, want) {
		t.Fatalf("terraformer passes of the drain = %v, want %v", got, want)
	}
}

func TestScheduleDeletionLoadBalancerNodePoolsDrainsWholeNodePools(t *testing.T) {
	current, cid := loadBalancerState(withCount(bufferNodePool("lbp", "lbp-1")), withCount(bufferNodePool("lbq", "lbq-1")))
	diff := NodePoolsDiffResult{Deleted: NodePoolsViewType{"lbq": {"lbq-1"}}}

	drain := ScheduleDeletionLoadBalancerNodePools(current, cid, &diff, LoadBalancerNodePoolsOptions{})
	if got := drain.GetTask().GetUpdate().GetDeletedLoadBalancerNodes().GetWhole().GetNodepool(); got.GetName() != "lbq" || len(got.GetNodes()) != 1 {
		t.Fatalf("nodepool the drain removes = %q with %d nodes, want lbq with 1 node", got.GetName(), len(got.GetNodes()))
	}
	state, _ := drain.Task.MutableClusters()
	if got := nodePoolNamesOf(state.LoadBalancers.Clusters[0].ClusterInfo.NodePools); !slices.Equal(got, []string{"lbp"}) {
		t.Fatalf("nodepools of the loadbalancer in the drain state = %v, want [lbp]", got)
	}
}

func nodePoolNamesOf(nps []*spec.NodePool) []string {
	var out []string
	for _, np := range nps {
		out = append(out, np.Name)
	}
	return out
}

func TestScheduleAdditionLoadBalancerNodePoolsPointsTheDnsToBuiltNodesAfterEnvoy(t *testing.T) {
	current, cid := loadBalancerState(withCount(bufferNodePool("lbp", "lbp-1")))
	desired, did := loadBalancerState(withPublic(withCount(bufferNodePool("lbp", "lbp-1", "lbp-2")), builtPublic))
	diff := NodePoolsDiffResult{PartiallyAdded: NodePoolsViewType{"lbp": {"lbp-2"}}}

	join := ScheduleAdditionLoadBalancerNodePools(current, desired, cid, did, &diff, LoadBalancerNodePoolsOptions{Built: true})
	if got := join.GetTask().GetUpdate().GetAddedLoadBalancerNodes().GetNodes(); !slices.Equal(got, []string{"lbp-2"}) {
		t.Fatalf("nodes joined = %v, want [lbp-2]", got)
	}
	state, _ := join.Task.MutableClusters()
	if got := loadBalancerNodeNames(state, "lbp"); !slices.Equal(got, []string{"lbp-1", "lbp-2"}) {
		t.Fatalf("nodes of nodepool lbp in the join state = %v, want [lbp-1 lbp-2]", got)
	}
	if got, want := terraformerPasses(join), []spec.StageTerraformer_SubPassKind{spec.StageTerraformer_UPDATE_DNS}; !slices.Equal(got, want) {
		t.Fatalf("terraformer passes of the join = %v, want %v", got, want)
	}
	if envoy, dns := stageIndex(join, isEnvoyStage), stageIndex(join, isDnsStage); envoy < 0 || dns < envoy {
		t.Fatalf("stage pointing the DNS = %d, envoy stage = %d, want the DNS after envoy", dns, envoy)
	}
}

func TestScheduleJoinsInLoadBalancerNodePoolsJoinsOnlyBuiltNodes(t *testing.T) {
	current, cid := loadBalancerState(withCount(bufferNodePool("lbp", "lbp-1")))
	desired, did := loadBalancerState(withCount(bufferNodePool("lbp", "lbp-1", "lbp-2", "lbp-3")))
	desired.LoadBalancers.Clusters[0].ClusterInfo.NodePools[0].Nodes[1].Public = builtPublic
	diff := NodePoolsDiffResult{PartiallyAdded: NodePoolsViewType{"lbp": {"lbp-2", "lbp-3"}}}

	join := ScheduleJoinsInLoadBalancerNodePools(current, desired, cid, did, &diff, nil, LoadBalancerNodePoolsOptions{Built: true})
	if got := join.GetTask().GetUpdate().GetAddedLoadBalancerNodes().GetNodes(); !slices.Equal(got, []string{"lbp-2"}) {
		t.Fatalf("nodes joined = %v, want [lbp-2]", got)
	}
}

func TestScheduleJoinsInLoadBalancerNodePoolsRegistersANewRegion(t *testing.T) {
	current, cid := loadBalancerState(withCount(bufferNodePool("lbp", "lbp-1")))
	desired, did := loadBalancerState(withCount(bufferNodePool("lbp", "lbp-1")), inNewRegion(withCount(bufferNodePool(farNodePool, "far-1"))))
	diff := NodePoolsDiffResult{Added: NodePoolsViewType{farNodePool: {"far-1"}}}

	register := ScheduleJoinsInLoadBalancerNodePools(current, desired, cid, did, &diff, nil, LoadBalancerNodePoolsOptions{Built: true})
	add := register.GetTask().GetUpdate().GetTfAddLoadBalancerNodes()
	if add.GetHandle() != cid.Id || add.GetNew().GetNodepool().GetName() != farNodePool {
		t.Fatalf("nodepool registered = %q of loadbalancer %q, want far of %q", add.GetNew().GetNodepool().GetName(), add.GetHandle(), cid.Id)
	}
	if got, want := terraformerPasses(register), []spec.StageTerraformer_SubPassKind{spec.StageTerraformer_UPDATE_COMMON_INFRA}; !slices.Equal(got, want) {
		t.Fatalf("terraformer passes of the registration = %v, want %v", got, want)
	}
}
