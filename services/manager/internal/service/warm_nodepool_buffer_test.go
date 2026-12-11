package service

import (
	"fmt"
	"slices"
	"testing"

	"github.com/berops/claudie/internal/nodepools"
	"github.com/berops/claudie/proto/pb/spec"
)

func bufferNodePool(name string, nodes ...string) *spec.NodePool {
	np := dynamicNodePool(awsProvider("access", "secret"))
	np.Name = name
	for _, n := range nodes {
		np.Nodes = append(np.Nodes, &spec.Node{Name: n})
	}
	return np
}

func bufferState(nps ...*spec.NodePool) *spec.Clusters {
	return &spec.Clusters{
		K8S:           &spec.K8Scluster{ClusterInfo: &spec.ClusterInfo{Name: "sim", Hash: "abcdefg", NodePools: nps}},
		LoadBalancers: &spec.LoadBalancers{},
	}
}

func stateUpdateTask(state *spec.Clusters, delta func(*spec.Update)) *spec.Task {
	update := &spec.Update{State: &spec.Update_State{K8S: state.K8S}}
	delta(update)
	return &spec.Task{Do: &spec.Task_Update{Update: update}}
}

// kDeleteWorkNodes schedules removing the nodes of the nodepool named work.
func kDeleteWorkNodes(state *spec.Clusters, nodes ...string) *spec.Task {
	return stateUpdateTask(state, func(u *spec.Update) {
		u.Delta = &spec.Update_KDeleteNodes{KDeleteNodes: &spec.Update_KuberDeleteK8SNodes{Nodepool: "work", Nodes: nodes}}
	})
}

func kDeleteWholeNodePool(state *spec.Clusters, nodepool string) *spec.Task {
	return stateUpdateTask(state, func(u *spec.Update) {
		u.Delta = &spec.Update_KDeleteNodes{KDeleteNodes: &spec.Update_KuberDeleteK8SNodes{Nodepool: nodepool, WithNodePool: true}}
	})
}

// deletedWorkNodes destroys the removed nodes of the nodepool named work.
func deletedWorkNodes(state *spec.Clusters, nodes ...string) *spec.Task {
	return stateUpdateTask(state, func(u *spec.Update) {
		partial := &spec.Update_DeletedK8SNodes_Partial{Nodepool: "work"}
		for _, n := range nodes {
			partial.Nodes = append(partial.Nodes, &spec.Node{Name: n})
		}
		u.Delta = &spec.Update_DeletedK8SNodes_{DeletedK8SNodes: &spec.Update_DeletedK8SNodes{
			Kind: &spec.Update_DeletedK8SNodes_Partial_{Partial: partial},
		}}
	})
}

func addNodePool(state *spec.Clusters, np *spec.NodePool) *spec.Task {
	return stateUpdateTask(state, func(u *spec.Update) {
		u.Delta = &spec.Update_TfAddK8SNodes{TfAddK8SNodes: &spec.Update_TerraformerAddK8SNodes{
			Kind: &spec.Update_TerraformerAddK8SNodes_New_{New: &spec.Update_TerraformerAddK8SNodes_New{Nodepool: np}},
		}}
	})
}

// drainedWorkNodes returns a buffer holding the passed in drained nodes of the nodepool named work.
func drainedWorkNodes(current *spec.Clusters, nodes ...string) map[string]*spec.InfraNodePool {
	draining := bufferState(bufferNodePool("work", nodes...))
	buffer := make(map[string]*spec.InfraNodePool)
	markInFlightChanges(buffer, &spec.TaskEvent{Task: kDeleteWorkNodes(draining, nodes...)})
	commitIntoBuffer(buffer, deletedWorkNodes(current, nodes...), current, true)
	return buffer
}

// drainedWholeNodePool returns a buffer holding the whole nodepool drained from the draining state.
func drainedWholeNodePool(draining, drained *spec.Clusters, nodepool string) map[string]*spec.InfraNodePool {
	buffer := make(map[string]*spec.InfraNodePool)
	markInFlightChanges(buffer, &spec.TaskEvent{Task: kDeleteWholeNodePool(draining, nodepool)})
	commitIntoBuffer(buffer, kDeleteWholeNodePool(draining, nodepool), drained, true)
	return buffer
}

func addWorkNodes(u *spec.Update) {
	u.Delta = &spec.Update_TfAddK8SNodes{TfAddK8SNodes: &spec.Update_TerraformerAddK8SNodes{
		Kind: &spec.Update_TerraformerAddK8SNodes_Existing_{Existing: &spec.Update_TerraformerAddK8SNodes_Existing{Nodepool: "work"}},
	}}
}

func terraformerStage(kind spec.StageTerraformer_SubPassKind) *spec.Stage {
	return &spec.Stage{StageKind: &spec.Stage_Terraformer{Terraformer: &spec.StageTerraformer{
		SubPasses: []*spec.StageTerraformer_SubPass{{Kind: kind}},
	}}}
}

func destroyableWorkNodes(buffer map[string]*spec.InfraNodePool, clusterID string) []string {
	return nodepools.NodeNames(buffer[spec.WarmNodePoolBufferKey(clusterID, "work")].GetDestroyable())
}

func leavingNodes(buffer map[string]*spec.InfraNodePool, clusterID, nodepool string) []string {
	return nodepools.NodeNames(buffer[spec.WarmNodePoolBufferKey(clusterID, nodepool)].GetLeaving())
}

func phaseOf(buffer map[string]*spec.InfraNodePool, clusterID, nodepool string) spec.InfraNodePool_Phase {
	return buffer[spec.WarmNodePoolBufferKey(clusterID, nodepool)].GetPhase()
}

func bufferedNodeNames(buffered map[string]*spec.Update_BufferedNodes, clusterID, nodepool string) []string {
	return nodepools.NodeNames(nodepools.FindByName(nodepool, buffered[clusterID].GetNodepools()).GetNodes())
}

func TestMarkInFlightChangesMarksTheWholeChain(t *testing.T) {
	current := bufferState(bufferNodePool("work", "work-1", "work-2"))
	id := current.K8S.ClusterInfo.Id()
	inFlight := &spec.TaskEvent{
		Task:          kDeleteWorkNodes(current, "work-2"),
		LowerPriority: &spec.TaskEvent{Task: addNodePool(current, bufferNodePool("far", "far-1"))},
	}

	buffer := make(map[string]*spec.InfraNodePool)
	markInFlightChanges(buffer, inFlight)
	if got, want := leavingNodes(buffer, id, "work"), []string{"work-2"}; !slices.Equal(got, want) {
		t.Fatalf("leaving nodes of nodepool work = %v, want %v", got, want)
	}
	if got := phaseOf(buffer, id, "far"); got != phaseRegistering {
		t.Fatalf("phase of the added nodepool far = %v, want %v", got, phaseRegistering)
	}
}

func TestCommitIntoBufferHandsDrainedNodesToTheBuffer(t *testing.T) {
	current := bufferState(bufferNodePool("work", "work-1", "work-2"))
	id := current.K8S.ClusterInfo.Id()
	buffer := make(map[string]*spec.InfraNodePool)
	markInFlightChanges(buffer, &spec.TaskEvent{Task: kDeleteWorkNodes(current, "work-2")})

	commitIntoBuffer(buffer, addNodePool(current, bufferNodePool("far")), current, true)
	if got, want := leavingNodes(buffer, id, "work"), []string{"work-2"}; !slices.Equal(got, want) {
		t.Fatalf("leaving nodes after an unrelated commit = %v, want %v", got, want)
	}

	drained := bufferState(bufferNodePool("work", "work-1"))
	commitIntoBuffer(buffer, deletedWorkNodes(drained, "work-2"), drained, true)
	if got := leavingNodes(buffer, id, "work"); len(got) != 0 {
		t.Fatalf("leaving nodes after the drain committed = %v, want none", got)
	}
	if got, want := destroyableWorkNodes(buffer, id), []string{"work-2"}; !slices.Equal(got, want) {
		t.Fatalf("destroyable nodes after the drain committed = %v, want %v", got, want)
	}
}

func TestCompleteInfraTaskDropsTheDestroyedNodes(t *testing.T) {
	current := bufferState(bufferNodePool("work", "work-1"))
	buffer := drainedWorkNodes(current, "work-2")
	key := spec.WarmNodePoolBufferKey(current.K8S.ClusterInfo.Id(), "work")

	if !ScheduleNodePoolBufferTasks(buffer, current, current, nil, nil) {
		t.Fatalf("nodepool buffer task scheduled for drained nodes = false, want true")
	}
	if got := buffer[key].GetTask().GetTask().GetUpdate().GetDeletedK8SNodes().GetPartial().GetNodes(); len(got) != 1 {
		t.Fatalf("nodes the nodepool buffer task destroys = %d, want 1", len(got))
	}

	buffer[key].Task.Status = spec.Workflow_IN_PROGRESS
	_ = completeNodePoolBufferTask(buffer, key, current, new(spec.TaskResult))
	if got := len(buffer); got != 0 {
		t.Fatalf("buffer entries after the nodepool buffer task finished = %d, want 0", got)
	}
}

func TestCompleteInfraTaskKeepsTheNodePoolWhileOnlyItUsesItsCommonInfra(t *testing.T) {
	for _, tt := range []struct {
		name         string
		current      *spec.Clusters
		wantRemoving bool
	}{
		{"last nodepool of its region", bufferState(), true},
		{"region still used", bufferState(bufferNodePool("work", "work-1")), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			draining := bufferState(append(slices.Clone(tt.current.K8S.ClusterInfo.NodePools), bufferNodePool("far", "far-1"))...)
			buffer := drainedWholeNodePool(draining, tt.current, "far")
			key := spec.WarmNodePoolBufferKey(tt.current.K8S.ClusterInfo.Id(), "far")

			ScheduleNodePoolBufferTasks(buffer, tt.current, tt.current, nil, nil)
			if !destroysWhole(buffer, tt.current.K8S.ClusterInfo.Id(), "far") {
				t.Fatalf("nodepool far destroyed as a whole = false, want true")
			}
			_ = completeNodePoolBufferTask(buffer, key, tt.current, new(spec.TaskResult))
			if got := buffer[key].GetPhase() == phaseRemoving; got != tt.wantRemoving {
				t.Fatalf("nodepool far removing after its destroy = %v, want %v", got, tt.wantRemoving)
			}
		})
	}
}

func TestScheduleNodePoolBufferTasksSkipsNodePoolsTheInFlightTaskChanges(t *testing.T) {
	current := bufferState(bufferNodePool("work", "work-1"))
	buffer := drainedWorkNodes(current, "work-2")
	growing := &spec.TaskEvent{
		Task:     stateUpdateTask(current, addWorkNodes),
		Pipeline: []*spec.Stage{terraformerStage(spec.StageTerraformer_UPDATE_NODEPOOLS)},
	}

	if ScheduleNodePoolBufferTasks(buffer, current, current, growing, nil) {
		t.Fatalf("nodepool buffer task scheduled for a nodepool the InFlight task adds nodes to = true, want false")
	}
}

func TestScheduleNodePoolBufferTasksPausesBehindLowerPriority(t *testing.T) {
	current := bufferState(bufferNodePool("work", "work-1"))
	buffer := drainedWorkNodes(current, "work-2")
	inFront := &spec.TaskEvent{Task: kDeleteWorkNodes(current, "work-1"), LowerPriority: &spec.TaskEvent{}}

	if ScheduleNodePoolBufferTasks(buffer, current, current, inFront, nil) {
		t.Fatalf("nodepool buffer task scheduled while a task runs in front of another = true, want false")
	}
}

func TestFailedInfraTaskIsScheduledAgain(t *testing.T) {
	current := bufferState(bufferNodePool("work", "work-1"))
	buffer := drainedWorkNodes(current, "work-2")
	key := spec.WarmNodePoolBufferKey(current.K8S.ClusterInfo.Id(), "work")
	ScheduleNodePoolBufferTasks(buffer, current, current, nil, nil)
	failed := buffer[key].Task.Id

	buffer[key].Fail("simulated")
	if !hasNodePoolBufferTaskIn(buffer, spec.Workflow_ERROR) {
		t.Fatalf("failed infra task: hasNodePoolBufferTaskIn(ERROR) = false, want true")
	}
	destroy := &spec.TaskEvent{Pipeline: []*spec.Stage{terraformerStage(spec.StageTerraformer_DESTROY_INFRASTRUCTURE)}}
	if destroy.WaitsForBuffer(buffer) {
		t.Fatalf("destroy waiting for the failed nodepool buffer task = true, want false")
	}
	if !ScheduleNodePoolBufferTasks(buffer, current, current, nil, nil) || buffer[key].Task.Id == failed {
		t.Fatalf("failed nodepool buffer task scheduled again under a new id = false, want true")
	}
}

func TestPopulateDynamicNodesSkipsNamesOfNodesToDestroy(t *testing.T) {
	current := bufferState(bufferNodePool("work"))
	id := current.K8S.ClusterInfo.Id()
	toDestroy := id + "-work-01"
	buffer := drainedWorkNodes(current, toDestroy)
	desired := bufferState(bufferNodePool("work"))
	desired.K8S.ClusterInfo.NodePools[0].GetDynamicNodePool().Count = 1

	PopulateDynamicNodesForClusters(desired, buffer)
	if got := desired.K8S.ClusterInfo.NodePools[0].Nodes[0].Name; got == toDestroy {
		t.Fatalf("name of the new node = %q, want a name other than %q of the node the buffer has to destroy", got, toDestroy)
	}
}

func TestCommitIntoBufferClearsOutsideOnceInTheCurrentState(t *testing.T) {
	far := bufferNodePool("far", "far-1")
	before := bufferState(bufferNodePool("work", "work-1"))
	after := bufferState(bufferNodePool("work", "work-1"), far)
	add := addNodePool(before, far)
	buffer := make(map[string]*spec.InfraNodePool)
	markInFlightChanges(buffer, &spec.TaskEvent{Task: add})

	commitIntoBuffer(buffer, add, after, false)
	if got := phaseOf(buffer, before.K8S.ClusterInfo.Id(), "far"); got != phaseCovered {
		t.Fatalf("phase of nodepool far after a commit into a lower priority task = %v, want %v", got, phaseCovered)
	}

	commitIntoBuffer(buffer, add, after, true)
	if got := len(buffer); got != 0 {
		t.Fatalf("buffer entries after the addition replaced the current state = %d, want 0", got)
	}
}

func TestCommitIntoBufferDropsEntriesOfRemovedClusters(t *testing.T) {
	current := bufferState(bufferNodePool("work", "work-1", "work-2"))
	buffer := make(map[string]*spec.InfraNodePool)
	markInFlightChanges(buffer, &spec.TaskEvent{Task: kDeleteWorkNodes(current, "work-2")})

	commitIntoBuffer(buffer, addNodePool(current, bufferNodePool("far")), &spec.Clusters{}, true)
	if got := len(buffer); got != 0 {
		t.Fatalf("buffer entries after the cluster was removed = %d, want 0", got)
	}
}

func TestBufferedInfraToKeepExcludesNodesTheTaskRemoves(t *testing.T) {
	current := bufferState(bufferNodePool("work", "work-1", "work-2", "work-3"))
	id := current.K8S.ClusterInfo.Id()
	buffer := make(map[string]*spec.InfraNodePool)
	markInFlightChanges(buffer, &spec.TaskEvent{Task: kDeleteWorkNodes(current, "work-2", "work-3")})

	buffered := bufferedInfraToKeep(buffer, deletedWorkNodes(current, "work-3"))
	if got, want := bufferedNodeNames(buffered, id, "work"), []string{"work-2"}; !slices.Equal(got, want) {
		t.Fatalf("buffered nodes of nodepool work = %v, want %v", got, want)
	}
}

func TestBufferedInfraToKeepIncludesNodePoolsBuiltWithoutNodes(t *testing.T) {
	current := bufferState(bufferNodePool("work", "work-1", "work-2"))
	id := current.K8S.ClusterInfo.Id()
	buffer := make(map[string]*spec.InfraNodePool)
	markInFlightChanges(buffer, &spec.TaskEvent{Task: addNodePool(current, bufferNodePool("far"))})

	buffered := bufferedInfraToKeep(buffer, deletedWorkNodes(current, "work-2"))
	if got := nodepools.FindByName("far", buffered[id].GetNodepools()); got == nil {
		t.Fatalf("buffered nodepool far, built by another task without nodes = none, want it rendered")
	}
}

func TestWithBufferedNodePoolsMergesOnlyMissingNodePools(t *testing.T) {
	current := bufferState(bufferNodePool("work", "work-1"))
	buffer := make(map[string]*spec.InfraNodePool)
	markInFlightChanges(buffer, &spec.TaskEvent{Task: addNodePool(current, bufferNodePool("far", "far-1"))})
	markInFlightChanges(buffer, &spec.TaskEvent{Task: addNodePool(current, bufferNodePool("work", "work-1"))})

	merged := withBufferedNodePools(current, buffer)
	if got, want := helperNodepoolNames(merged.K8S.ClusterInfo), []string{"work", "far"}; !slices.Equal(got, want) {
		t.Fatalf("nodepools with the outside ones merged = %v, want %v", got, want)
	}
	if got := len(nodepools.FindByName("far", merged.K8S.ClusterInfo.NodePools).GetNodes()); got != 0 {
		t.Fatalf("nodes of the merged outside nodepool far = %d, want 0", got)
	}
	if got, want := helperNodepoolNames(current.K8S.ClusterInfo), []string{"work"}; !slices.Equal(got, want) {
		t.Fatalf("nodepools of the passed in state = %v, want %v unchanged", got, want)
	}
}

func TestRotateCredentialsUpdatesNodePoolsOutsideTheDesiredState(t *testing.T) {
	outside := bufferNodePool("far")
	desired := bufferState(dynamicNodePool(awsProvider("access", "rotated")))

	if !rotateCredentials(desired, outside) {
		t.Fatalf("credentials of nodepool far updated = false, want true")
	}
	if got, want := outside.GetDynamicNodePool().GetProvider().GetAws().GetSecretKey(), "rotated"; got != want {
		t.Fatalf("secret key of nodepool far = %q, want %q", got, want)
	}
}

func TestScheduleNodePoolBufferTasksDestroysAbandonedNodePoolsNoTaskCarries(t *testing.T) {
	current := bufferState(bufferNodePool("work", "work-1"))
	id := current.K8S.ClusterInfo.Id()
	add := &spec.TaskEvent{Task: addNodePool(current, bufferNodePool("far", "far-1"))}
	tests := []struct {
		name     string
		desired  *spec.Clusters
		inFlight *spec.TaskEvent
		want     bool
	}{
		{"addition in flight", current, add, false},
		{"still desired", bufferState(bufferNodePool("work", "work-1"), bufferNodePool("far", "far-1")), nil, false},
		{"no longer desired", current, nil, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			buffer := make(map[string]*spec.InfraNodePool)
			markInFlightChanges(buffer, add)
			discardUnwanted(buffer, current, tt.desired, tt.inFlight)
			ScheduleNodePoolBufferTasks(buffer, current, tt.desired, tt.inFlight, nil)
			if got := destroysWhole(buffer, id, "far"); got != tt.want {
				t.Fatalf("nodepool far destroyed as a whole = %v, want %v", got, tt.want)
			}
		})
	}
}

// destroysWhole returns whether the task of the buffer destroys the nodepool of the cluster as a whole.
func destroysWhole(buffer map[string]*spec.InfraNodePool, clusterID, nodepool string) bool {
	whole, _ := buffer[spec.WarmNodePoolBufferKey(clusterID, nodepool)].GetTask().GetTask().GetUpdate().DeletedNodes()
	return whole
}

func TestWithoutCarriedNodePoolsDropsOnlyEmptyNodePoolsTheTaskCarries(t *testing.T) {
	current := bufferState(bufferNodePool("work", "work-1"), bufferNodePool("autoscaled"))
	committing := bufferState(bufferNodePool("work", "work-1"), bufferNodePool("autoscaled"), bufferNodePool("carried"), bufferNodePool("added"), bufferNodePool("built", "built-1"))

	withoutCarriedNodePools(committing, current, addNodePool(current, bufferNodePool("added")).GetUpdate())

	if got, want := helperNodepoolNames(committing.K8S.ClusterInfo), []string{"work", "autoscaled", "added", "built"}; !slices.Equal(got, want) {
		t.Fatalf("nodepools committed = %v, want %v", got, want)
	}
}

func TestAddedNodePoolOfAJoinOfANewNodePool(t *testing.T) {
	current := bufferState(bufferNodePool("work", "work-1"))
	join := &spec.Update{
		State: &spec.Update_State{K8S: current.K8S},
		Delta: &spec.Update_AddedK8SNodes_{AddedK8SNodes: &spec.Update_AddedK8SNodes{NewNodePool: true, Nodepool: "empty"}},
	}
	if id, name := join.AddedNodePool(); id != current.K8S.ClusterInfo.Id() || name != "empty" {
		t.Fatalf("nodepool the join adds = %q of %q, want empty of %q", name, id, current.K8S.ClusterInfo.Id())
	}
}

func TestPopulateDynamicNodesWaitsForNamesOfNodesToDestroy(t *testing.T) {
	current := bufferState(bufferNodePool("work"))
	id := current.K8S.ClusterInfo.Id()
	var toDestroy []string
	for i := 1; i <= 200; i++ {
		toDestroy = append(toDestroy, fmt.Sprintf("%s-work-%02x", id, i))
	}
	desired := bufferState(bufferNodePool("work"))
	desired.K8S.ClusterInfo.NodePools[0].GetDynamicNodePool().Count = 100

	PopulateDynamicNodesForClusters(desired, drainedWorkNodes(current, toDestroy...))
	if got, want := len(desired.K8S.ClusterInfo.NodePools[0].Nodes), 55; got != want {
		t.Fatalf("new nodes of nodepool work while the buffer has 200 nodes to destroy = %v, want %v", got, want)
	}
}
