package service

import (
	"fmt"
	"maps"
	"slices"
	"testing"

	"github.com/berops/claudie/internal/nodepools"
	"github.com/berops/claudie/proto/pb/spec"
	"google.golang.org/protobuf/proto"
)

const (
	farNodePool = "far"
	builtPublic = "10.0.0.2"
)

// inNewRegion places the nodepool into a region other than the one of bufferNodePool.
func inNewRegion(np *spec.NodePool) *spec.NodePool {
	np.GetDynamicNodePool().Region = "us-east-1"
	return np
}

func withCount(np *spec.NodePool) *spec.NodePool {
	np.GetDynamicNodePool().Count = int32(len(np.Nodes))
	return np
}

func withPublic(np *spec.NodePool) *spec.NodePool {
	for _, n := range np.Nodes {
		n.Public = builtPublic
	}
	return np
}

func withPublicState(state *spec.Clusters) *spec.Clusters {
	out := proto.Clone(state).(*spec.Clusters)
	for _, np := range out.K8S.ClusterInfo.NodePools {
		withPublic(np)
	}
	return out
}

func outsideEntry(clusterID string, np *spec.NodePool, phase spec.InfraNodePool_Phase) *spec.InfraNodePool {
	return &spec.InfraNodePool{ClusterId: clusterID, Nodepool: nodepools.WithoutNodes(np), Phase: phase}
}

func buildingNodes(buffer map[string]*spec.InfraNodePool, clusterID, nodepool string) []string {
	return nodepools.NodeNames(buffer[spec.WarmNodePoolBufferKey(clusterID, nodepool)].GetBuilding())
}

func builtWorkNodes(buffer map[string]*spec.InfraNodePool, clusterID string) []string {
	return nodepools.NodeNames(buffer[spec.WarmNodePoolBufferKey(clusterID, "work")].GetBuilt())
}

func buildResult(state *spec.Clusters) *spec.TaskResult {
	return &spec.TaskResult{Result: &spec.TaskResult_Update{Update: &spec.TaskResult_UpdateState{
		K8S:           proto.Clone(state.K8S).(*spec.K8Scluster),
		LoadBalancers: &spec.LoadBalancers{},
	}}}
}

func ansiblerPasses(te *spec.TaskEvent) []spec.StageAnsibler_SubPassKind {
	var out []spec.StageAnsibler_SubPassKind
	for _, stage := range te.GetPipeline() {
		for _, pass := range stage.GetAnsibler().GetSubPasses() {
			out = append(out, pass.Kind)
		}
	}
	return out
}

func terraformerPasses(te *spec.TaskEvent) []spec.StageTerraformer_SubPassKind {
	var out []spec.StageTerraformer_SubPassKind
	for _, stage := range te.GetPipeline() {
		for _, pass := range stage.GetTerraformer().GetSubPasses() {
			out = append(out, pass.Kind)
		}
	}
	return out
}

func TestScheduleNodePoolBufferTasksBuildsTheMissingDesiredNodes(t *testing.T) {
	current := bufferState(withCount(bufferNodePool("work", "work-1")))
	desired := bufferState(withCount(bufferNodePool("work", "work-1", "work-2")))
	id := current.K8S.ClusterInfo.Id()
	buffer := make(map[string]*spec.InfraNodePool)

	if !ScheduleNodePoolBufferTasks(buffer, current, desired, nil, nil) {
		t.Fatalf("nodepool buffer task scheduled for missing desired nodes = false, want true")
	}
	if got, want := buildingNodes(buffer, id, "work"), []string{"work-2"}; !slices.Equal(got, want) {
		t.Fatalf("building nodes of nodepool work = %v, want %v", got, want)
	}
	if got := buffer[spec.WarmNodePoolBufferKey(id, "work")].GetTask().GetTask().GetUpdate().GetTfAddK8SNodes().GetExisting().GetNodepool(); got != "work" {
		t.Fatalf("existing nodepool the nodepool buffer task builds into = %q, want %q", got, "work")
	}
	if got := phaseOf(buffer, id, "work"); got != phaseJoined {
		t.Fatalf("phase of nodepool work of the current state = %v, want %v", got, phaseJoined)
	}
}

func TestScheduleNodePoolBufferTasksSkipsNodesTheBufferHasToDestroy(t *testing.T) {
	current := bufferState(withCount(bufferNodePool("work", "work-1")))
	desired := bufferState(withCount(bufferNodePool("work", "work-1", "work-2")))
	id := current.K8S.ClusterInfo.Id()
	buffer := make(map[string]*spec.InfraNodePool)
	markInFlightChanges(buffer, &spec.TaskEvent{Task: kDeleteWorkNodes(desired, "work-2")})

	if ScheduleNodePoolBufferTasks(buffer, current, desired, nil, nil) {
		t.Fatalf("nodepool buffer task scheduled building leaving node work-2 = true, want false")
	}
	if got := buildingNodes(buffer, id, "work"); len(got) != 0 {
		t.Fatalf("building nodes of nodepool work = %v, want none", got)
	}
}

func TestScheduleNodePoolBufferTasksSkipsNodePoolsBeingRemoved(t *testing.T) {
	current := bufferState(withCount(bufferNodePool("work", "work-1")))
	far := inNewRegion(withCount(bufferNodePool(farNodePool, "far-1")))
	desired := bufferState(withCount(bufferNodePool("work", "work-1")), far)
	id := current.K8S.ClusterInfo.Id()
	removing := outsideEntry(id, far, phaseRemoving)
	buffer := map[string]*spec.InfraNodePool{spec.WarmNodePoolBufferKey(id, farNodePool): removing}

	if ScheduleNodePoolBufferTasks(buffer, current, desired, nil, nil) {
		t.Fatalf("nodepool buffer task scheduled building into nodepool far being removed = true, want false")
	}
}

func TestScheduleNodePoolBufferTasksBuildsInANewRegionOnceItsCommonInfraExists(t *testing.T) {
	current := bufferState(withCount(bufferNodePool("work", "work-1")))
	far := inNewRegion(withCount(bufferNodePool(farNodePool, "far-1")))
	desired := bufferState(withCount(bufferNodePool("work", "work-1")), far)
	id := current.K8S.ClusterInfo.Id()
	key := spec.WarmNodePoolBufferKey(id, farNodePool)

	buffer := map[string]*spec.InfraNodePool{key: outsideEntry(id, far, phaseRegistering)}
	if ScheduleNodePoolBufferTasks(buffer, current, desired, nil, nil) {
		t.Fatalf("nodepool buffer task scheduled before the common infra of region us-east-1 exists = true, want false")
	}

	buffer[key].Phase = phaseCovered
	if !ScheduleNodePoolBufferTasks(buffer, current, desired, nil, nil) {
		t.Fatalf("nodepool buffer task scheduled once the common infra of region us-east-1 exists = false, want true")
	}
	if got := buffer[key].GetTask().GetTask().GetUpdate().GetTfAddK8SNodes().GetNew().GetNodepool().GetName(); got != farNodePool {
		t.Fatalf("new nodepool the nodepool buffer task builds = %q, want %q", got, farNodePool)
	}
}

// completeBuild completes the build of the task of the entry with the result, and the preparation after it.
// What the nodes are prepared with is decided as publishing the build decides it.
func completeBuild(t *testing.T, buffer map[string]*spec.InfraNodePool, key string, current *spec.Clusters, result *spec.TaskResult) {
	t.Helper()
	if e := buffer[key]; e.GetTask().GetTask().GetUpdate().GetTfAddK8SNodes() != nil {
		e.Task.Preparation = preparationToJoin(current, e.Nodepool)
	}
	if err := completeNodePoolBufferTask(buffer, key, current, result); err != nil {
		t.Fatalf("completing the build: %v", err)
	}
	if err := completeNodePoolBufferTask(buffer, key, current, &spec.TaskResult{}); err != nil {
		t.Fatalf("completing the preparation: %v", err)
	}
}

func TestCompleteInfraTaskPreparesTheBuiltNodes(t *testing.T) {
	current := bufferState(withCount(bufferNodePool("work", "work-1")))
	desired := bufferState(withCount(bufferNodePool("work", "work-1", "work-2")))
	id := current.K8S.ClusterInfo.Id()
	key := spec.WarmNodePoolBufferKey(id, "work")
	buffer := make(map[string]*spec.InfraNodePool)
	ScheduleNodePoolBufferTasks(buffer, current, desired, nil, nil)

	if err := completeNodePoolBufferTask(buffer, key, current, buildResult(withPublicState(desired))); err != nil {
		t.Fatalf("completing the build: %v", err)
	}
	if got, want := nodePoolBufferTaskStage(buffer[key].GetTask().GetTask()), infraStagePreparation; got != want {
		t.Fatalf("stage of the task after the build = %d, want %d", got, want)
	}
	if got, want := buffer[key].GetTask().GetStatus(), spec.Workflow_WAIT_FOR_PICKUP; got != want {
		t.Fatalf("status of the task after the build = %v, want %v", got, want)
	}
	if got, want := buildingNodes(buffer, id, "work"), []string{"work-2"}; !slices.Equal(got, want) {
		t.Fatalf("building nodes of nodepool work before their preparation = %v, want %v", got, want)
	}
}

func TestCompleteInfraTaskRecordsTheNodesBuiltOncePrepared(t *testing.T) {
	current := bufferState(withCount(bufferNodePool("work", "work-1")))
	desired := bufferState(withCount(bufferNodePool("work", "work-1", "work-2")))
	id := current.K8S.ClusterInfo.Id()
	key := spec.WarmNodePoolBufferKey(id, "work")
	buffer := make(map[string]*spec.InfraNodePool)
	ScheduleNodePoolBufferTasks(buffer, current, desired, nil, nil)

	completeBuild(t, buffer, key, current, buildResult(withPublicState(desired)))
	if got, want := builtWorkNodes(buffer, id), []string{"work-2"}; !slices.Equal(got, want) {
		t.Fatalf("built nodes of nodepool work = %v, want %v", got, want)
	}
	if got := buildingNodes(buffer, id, "work"); len(got) != 0 {
		t.Fatalf("building nodes of nodepool work after the build = %v, want none", got)
	}
	if got := buffer[key].GetBuilt()[0].GetPublic(); got != builtPublic {
		t.Fatalf("public address of built node work-2 = %q, want %q", got, builtPublic)
	}
	if got := buffer[key].GetTask(); got != nil {
		t.Fatalf("task of nodepool work after the preparation = %v, want none", got)
	}
	if preparationOutdated(current, buffer[key], desired.K8S.ClusterInfo.NodePools[0]) {
		t.Fatalf("preparation of nodepool work is outdated right after it, want it joinable")
	}
}

func TestBuildPreparedDifferentlyDestroysTheNodesBuiltBefore(t *testing.T) {
	current := bufferState(withCount(bufferNodePool("work", "work-1")))
	withWork2 := bufferState(withCount(bufferNodePool("work", "work-1", "work-2")))
	withWork3 := bufferState(withCount(bufferNodePool("work", "work-1", "work-2", "work-3")))
	id := current.K8S.ClusterInfo.Id()
	key := spec.WarmNodePoolBufferKey(id, "work")
	buffer := make(map[string]*spec.InfraNodePool)
	ScheduleNodePoolBufferTasks(buffer, current, withWork2, nil, nil)
	completeBuild(t, buffer, key, current, buildResult(withPublicState(withWork2)))

	upgraded := proto.Clone(current).(*spec.Clusters)
	upgraded.K8S.Kubernetes = current.K8S.Kubernetes + "-upgraded"
	ScheduleNodePoolBufferTasks(buffer, upgraded, withWork3, nil, nil)
	completeBuild(t, buffer, key, upgraded, buildResult(withPublicState(withWork3)))

	if got, want := builtWorkNodes(buffer, id), []string{"work-3"}; !slices.Equal(got, want) {
		t.Fatalf("built nodes of nodepool work after a build for the upgraded cluster = %v, want %v", got, want)
	}
	if got, want := destroyableWorkNodes(buffer, id), []string{"work-2"}; !slices.Equal(got, want) {
		t.Fatalf("destroyable nodes of nodepool work built before the upgrade = %v, want %v", got, want)
	}
	if preparationOutdated(upgraded, buffer[key], withWork3.K8S.ClusterInfo.NodePools[0]) {
		t.Fatalf("preparation of node work-3 for the upgraded cluster is outdated, want it joinable")
	}
}

func TestFailedPreparationDestroysItsNodes(t *testing.T) {
	current := withPublicState(bufferState(withCount(bufferNodePool("work", "work-1"))))
	desired := bufferState(withCount(bufferNodePool("work", "work-1", "work-2")))
	id := current.K8S.ClusterInfo.Id()
	key := spec.WarmNodePoolBufferKey(id, "work")
	buffer := make(map[string]*spec.InfraNodePool)
	ScheduleNodePoolBufferTasks(buffer, current, desired, nil, nil)
	if err := completeNodePoolBufferTask(buffer, key, current, buildResult(withPublicState(desired))); err != nil {
		t.Fatalf("completing the build: %v", err)
	}

	buffer[key].Fail("apt failed")
	if got, want := destroyableWorkNodes(buffer, id), []string{"work-2"}; !slices.Equal(got, want) {
		t.Fatalf("destroyable nodes of nodepool work after the failed preparation = %v, want %v", got, want)
	}
	if got := builtWorkNodes(buffer, id); len(got) != 0 {
		t.Fatalf("built nodes of nodepool work after the failed preparation = %v, want none", got)
	}
}

func TestBuiltNodesPreparedForAnotherVersionAreOutdated(t *testing.T) {
	current := withPublicState(bufferState(withCount(bufferNodePool("work", "work-1"))))
	desired := bufferState(withCount(bufferNodePool("work", "work-1", "work-2")))
	id := current.K8S.ClusterInfo.Id()
	key := spec.WarmNodePoolBufferKey(id, "work")
	buffer := make(map[string]*spec.InfraNodePool)
	ScheduleNodePoolBufferTasks(buffer, current, desired, nil, nil)
	completeBuild(t, buffer, key, current, buildResult(withPublicState(desired)))

	upgraded := proto.Clone(current).(*spec.Clusters)
	upgraded.K8S.Kubernetes = "v1.35.0"
	discardUnwanted(buffer, upgraded, desired, nil)
	if got, want := destroyableWorkNodes(buffer, id), []string{"work-2"}; !slices.Equal(got, want) {
		t.Fatalf("destroyable nodes of nodepool work prepared before the upgrade = %v, want %v", got, want)
	}
}

func TestOutdatedBuiltNodesAnInFlightTaskJoinsAreKept(t *testing.T) {
	current := bufferState(withCount(bufferNodePool("work", "work-1")))
	id := current.K8S.ClusterInfo.Id()
	buffer := map[string]*spec.InfraNodePool{spec.WarmNodePoolBufferKey(id, "work"): {
		ClusterId:   id,
		Nodepool:    nodepools.WithoutNodes(current.K8S.ClusterInfo.NodePools[0]),
		Built:       []*spec.Node{{Name: "work-2"}},
		Preparation: &spec.Preparation{KubernetesVersion: "outdated"},
	}}
	joining := bufferState(withCount(bufferNodePool("work", "work-1", "work-2")))
	join := &spec.TaskEvent{Task: stateUpdateTask(joining, func(*spec.Update) {})}

	discardUnwanted(buffer, current, joining, join)
	if got, want := builtWorkNodes(buffer, id), []string{"work-2"}; !slices.Equal(got, want) {
		t.Fatalf("outdated built nodes of nodepool work the InFlight task joins = %v, want %v", got, want)
	}
}

// renderedNodeNames returns the nodes of the nodepool of the cluster the terraformer renders for the
// task: those of its state merged with its buffered ones.
func renderedNodeNames(task *spec.Task, buffer map[string]*spec.InfraNodePool, clusterID, nodepool string) []string {
	buffered := bufferedInfraToKeep(buffer, task)[clusterID].GetNodepools()
	nps := nodepools.WithBuffered(nodepools.Dynamic(task.GetUpdate().GetState().GetK8S().GetClusterInfo().GetNodePools()), buffered)
	return nodepools.NodeNames(nodepools.FindByName(nodepool, nps).GetNodes())
}

func TestDestroyAfterAFailedBuildDoesNotRenderItsNodes(t *testing.T) {
	current := withPublicState(bufferState(withCount(bufferNodePool("work", "work-1"))))
	id := current.K8S.ClusterInfo.Id()
	key := spec.WarmNodePoolBufferKey(id, "work")
	desired := bufferState(withCount(bufferNodePool("work", "work-1", "work-3")))
	buffer := make(map[string]*spec.InfraNodePool)

	ScheduleNodePoolBufferTasks(buffer, current, desired, nil, nil)
	buffer[key].Fail("quota exceeded")
	buffer[key].Destroyable = []*spec.Node{{Name: "work-2", Public: "10.0.0.9"}}
	ScheduleNodePoolBufferTasks(buffer, current, desired, nil, nil)

	if got := renderedNodeNames(buffer[key].GetTask().GetTask(), buffer, id, "work"); slices.Contains(got, "work-3") {
		t.Fatalf("nodes the destroy of work-2 renders after the failed build of work-3 = %v, want no work-3", got)
	}
}

func TestFailedBuildDestroysItsNodesBeforeBuildingThemAgain(t *testing.T) {
	current := withPublicState(bufferState(withCount(bufferNodePool("work", "work-1"))))
	id := current.K8S.ClusterInfo.Id()
	key := spec.WarmNodePoolBufferKey(id, "work")
	desired := bufferState(withCount(bufferNodePool("work", "work-1", "work-2")))
	buffer := make(map[string]*spec.InfraNodePool)

	ScheduleNodePoolBufferTasks(buffer, current, desired, nil, nil)
	buffer[key].Fail("quota exceeded")
	ScheduleNodePoolBufferTasks(buffer, current, desired, nil, nil)

	whole, deleted := buffer[key].GetTask().GetTask().GetUpdate().DeletedNodes()
	if whole || !slices.Equal(deleted, []string{"work-2"}) {
		t.Fatalf("task after the failed build of work-2 destroys whole = %v nodes %v, want nodes [work-2]", whole, deleted)
	}
}

func TestFailedCompletionOfAnInfraTaskKeepsItsTask(t *testing.T) {
	current := bufferState(withCount(bufferNodePool("work", "work-1")))
	id := current.K8S.ClusterInfo.Id()
	key := spec.WarmNodePoolBufferKey(id, farNodePool)
	e := outsideEntry(id, inNewRegion(bufferNodePool(farNodePool)), phaseJoined)
	e.Task = &spec.InfraTask{Task: destroyNodePoolTask(current, e)}
	buffer := map[string]*spec.InfraNodePool{key: e}

	if err := completeNodePoolBufferTask(buffer, key, current, &spec.TaskResult{}); err == nil {
		t.Fatalf("completing the whole destroy of joined nodepool far returned no error, want one")
	}
	buffer[key].Fail("no transition")
	if got, want := buffer[key].GetTask().GetStatus(), spec.Workflow_ERROR; got != want {
		t.Fatalf("status of the task after its failed completion = %v, want %v", got, want)
	}
}

func TestCompleteInfraTaskUncoversTheDestroyedNodePool(t *testing.T) {
	current := bufferState(withCount(bufferNodePool("work", "work-1")))
	id := current.K8S.ClusterInfo.Id()
	key := spec.WarmNodePoolBufferKey(id, farNodePool)
	e := outsideEntry(id, inNewRegion(bufferNodePool(farNodePool)), phaseDestroying)
	e.Destroyable = []*spec.Node{{Name: "far-1"}}
	e.Task = &spec.InfraTask{Task: destroyNodePoolTask(current, e)}
	buffer := map[string]*spec.InfraNodePool{key: e}

	if err := completeNodePoolBufferTask(buffer, key, current, &spec.TaskResult{}); err != nil {
		t.Fatalf("completing the destroy: %v", err)
	}
	if got, want := buffer[key].GetPhase(), phaseRemoving; got != want {
		t.Fatalf("phase of destroyed nodepool far = %v, want %v", got, want)
	}
}

func TestScheduleNodePoolBufferTasksDestroysNodesOnceTheyLeftTheCurrentState(t *testing.T) {
	current := bufferState(withCount(bufferNodePool("work", "work-1", "work-2")))
	drained := bufferState(withCount(bufferNodePool("work", "work-1")))
	id := current.K8S.ClusterInfo.Id()
	key := spec.WarmNodePoolBufferKey(id, "work")
	buffer := map[string]*spec.InfraNodePool{key: {ClusterId: id, Nodepool: nodepools.WithoutNodes(current.K8S.ClusterInfo.NodePools[0]), Destroyable: []*spec.Node{{Name: "work-2"}}}}

	ScheduleNodePoolBufferTasks(buffer, current, drained, nil, nil)
	if got := buffer[key].GetTask(); got != nil {
		t.Fatalf("task destroying work-2 still in the current state = %q, want none", got.Description)
	}
	ScheduleNodePoolBufferTasks(buffer, drained, drained, nil, nil)
	if got := buffer[key].GetTask(); got == nil {
		t.Fatalf("task destroying work-2 that left the current state = none, want one")
	}
}

func TestDiscardUnwantedDestroysBuiltNodesNoLongerDesired(t *testing.T) {
	current := bufferState(withCount(bufferNodePool("work", "work-1")))
	id := current.K8S.ClusterInfo.Id()
	key := spec.WarmNodePoolBufferKey(id, "work")
	buffer := map[string]*spec.InfraNodePool{key: {
		ClusterId: id,
		Nodepool:  nodepools.WithoutNodes(current.K8S.ClusterInfo.NodePools[0]),
		Built:     []*spec.Node{{Name: "work-2"}},
	}}

	discardUnwanted(buffer, current, current, nil)
	if got, want := destroyableWorkNodes(buffer, id), []string{"work-2"}; !slices.Equal(got, want) {
		t.Fatalf("destroyable nodes of nodepool work = %v, want %v", got, want)
	}
	if got := builtWorkNodes(buffer, id); len(got) != 0 {
		t.Fatalf("built nodes of nodepool work no longer desired = %v, want none", got)
	}
}

func TestDiscardUnwantedKeepsBuiltNodesAnInFlightTaskJoins(t *testing.T) {
	current := bufferState(withCount(bufferNodePool("work", "work-1")))
	id := current.K8S.ClusterInfo.Id()
	buffer := map[string]*spec.InfraNodePool{spec.WarmNodePoolBufferKey(id, "work"): {
		ClusterId: id,
		Nodepool:  nodepools.WithoutNodes(current.K8S.ClusterInfo.NodePools[0]),
		Built:     []*spec.Node{{Name: "work-2"}},
	}}
	joining := bufferState(withCount(bufferNodePool("work", "work-1", "work-2")))
	join := &spec.TaskEvent{Task: stateUpdateTask(joining, func(*spec.Update) {})}

	discardUnwanted(buffer, current, current, join)
	if got, want := builtWorkNodes(buffer, id), []string{"work-2"}; !slices.Equal(got, want) {
		t.Fatalf("built nodes of nodepool work the InFlight task joins = %v, want %v", got, want)
	}
}

func TestAbandonedNodePoolInANewRegionIsRemovedOnceDestroyed(t *testing.T) {
	for _, phase := range []spec.InfraNodePool_Phase{phaseRegistering, phaseCovered} {
		t.Run(phase.String(), func(t *testing.T) {
			current := bufferState(withCount(bufferNodePool("work", "work-1")))
			id := current.K8S.ClusterInfo.Id()
			key := spec.WarmNodePoolBufferKey(id, farNodePool)
			buffer := map[string]*spec.InfraNodePool{key: outsideEntry(id, inNewRegion(bufferNodePool(farNodePool)), phase)}

			discardUnwanted(buffer, current, current, nil)
			if got, want := buffer[key].GetPhase(), phaseDestroying; got != want {
				t.Fatalf("phase of abandoned nodepool far = %v, want %v", got, want)
			}
			ScheduleNodePoolBufferTasks(buffer, current, current, nil, nil)
			if !destroysWhole(buffer, id, farNodePool) {
				t.Fatalf("abandoned nodepool far destroyed as a whole = false, want true")
			}
			if err := completeNodePoolBufferTask(buffer, key, current, &spec.TaskResult{}); err != nil {
				t.Fatalf("completing the destroy of nodepool far: %v", err)
			}
			if got, want := buffer[key].GetPhase(), phaseRemoving; got != want {
				t.Fatalf("phase of destroyed nodepool far in a new region = %v, want %v", got, want)
			}
		})
	}
}

func TestScheduleNodePoolBufferTasksDestroysCoveredNodePoolsWhoseInfrastructureChanged(t *testing.T) {
	current := bufferState(withCount(bufferNodePool("work", "work-1")))
	id := current.K8S.ClusterInfo.Id()
	far := inNewRegion(bufferNodePool(farNodePool))
	moved := proto.Clone(far).(*spec.NodePool)
	moved.GetDynamicNodePool().Region = "us-west-2"
	reimaged := proto.Clone(far).(*spec.NodePool)
	reimaged.GetDynamicNodePool().Image = "ami-other"
	tests := []struct {
		name    string
		desired *spec.NodePool
		want    bool
	}{
		{"same nodepool", far, false},
		{"other region", moved, true},
		{"other image", reimaged, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			buffer := map[string]*spec.InfraNodePool{spec.WarmNodePoolBufferKey(id, farNodePool): outsideEntry(id, far, phaseCovered)}
			desired := proto.Clone(current).(*spec.Clusters)
			desired.K8S.ClusterInfo.NodePools = append(desired.K8S.ClusterInfo.NodePools, proto.Clone(tt.desired).(*spec.NodePool))

			discardUnwanted(buffer, current, desired, nil)
			ScheduleNodePoolBufferTasks(buffer, current, desired, nil, nil)
			if got := destroysWhole(buffer, id, farNodePool); got != tt.want {
				t.Fatalf("covered nodepool far destroyed as a whole = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestHasCommonInfraOnlyOfRegisteredNodePoolsOrNodePoolsWithBuiltNodes(t *testing.T) {
	current := bufferState(withCount(bufferNodePool("work", "work-1")))
	id := current.K8S.ClusterInfo.Id()
	other := inNewRegion(bufferNodePool("other"))
	tests := []struct {
		name  string
		entry *spec.InfraNodePool
		want  bool
	}{
		{"registering", outsideEntry(id, other, phaseRegistering), false},
		{"registered", outsideEntry(id, other, phaseCovered), true},
		{"building", &spec.InfraNodePool{ClusterId: id, Nodepool: nodepools.WithoutNodes(other), Phase: phaseRegistering, Building: []*spec.Node{{Name: "other-1"}}}, false},
		{"built", &spec.InfraNodePool{ClusterId: id, Nodepool: nodepools.WithoutNodes(other), Phase: phaseRegistering, Built: []*spec.Node{{Name: "other-1"}}}, true},
		{"failed build", &spec.InfraNodePool{ClusterId: id, Nodepool: nodepools.WithoutNodes(other), Phase: phaseRegistering, Destroyable: []*spec.Node{{Name: "other-1"}}}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			buffer := map[string]*spec.InfraNodePool{spec.WarmNodePoolBufferKey(id, "other"): tt.entry}
			if got := hasCommonInfra(buffer, current, id, inNewRegion(bufferNodePool(farNodePool))); got != tt.want {
				t.Fatalf("common infrastructure of nodepool far exists = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestCommitIntoBufferCoversTheRegisteredNodePool(t *testing.T) {
	current := bufferState(withCount(bufferNodePool("work", "work-1")))
	id := current.K8S.ClusterInfo.Id()
	far := inNewRegion(withCount(bufferNodePool(farNodePool, "far-1")))
	register := ScheduleRegisterNodePool(current, far)
	buffer := make(map[string]*spec.InfraNodePool)
	markInFlightChanges(buffer, register)

	commitIntoBuffer(buffer, register.Task, current, true)
	if got, want := buffer[spec.WarmNodePoolBufferKey(id, farNodePool)].GetPhase(), phaseCovered; got != want {
		t.Fatalf("phase of registered nodepool far = %v, want %v", got, want)
	}
}

func TestPopulateDynamicNodesReusesTheBuiltNodes(t *testing.T) {
	desired := bufferNodePool("work")
	desired.GetDynamicNodePool().Count = 2
	built := &spec.Node{Name: "built-1", Public: builtPublic}

	PopulateDynamicNodes("sim", desired, []*spec.Node{built})
	if _, got := nodepools.FindNode([]*spec.NodePool{desired}, "built-1"); got.GetPublic() != builtPublic {
		t.Fatalf("public address of reused node built-1 = %q, want %q", got.GetPublic(), builtPublic)
	}
	if got := len(desired.Nodes); got != 2 {
		t.Fatalf("nodes of nodepool work = %d, want 2", got)
	}
}

func TestScheduleJoinsInNodePoolsJoinsOnlyBuiltNodes(t *testing.T) {
	current := bufferState(withCount(bufferNodePool("work", "work-1")))
	desired := bufferState(withCount(bufferNodePool("work", "work-1", "work-2", "work-3")))
	desired.K8S.ClusterInfo.NodePools[0].Nodes[1].Public = builtPublic
	diff := NodePoolsDiffResult{PartiallyAdded: NodePoolsViewType{"work": {"work-2", "work-3"}}}

	join := ScheduleJoinsInNodePools(current, desired, &diff, nil, K8sNodeAdditionOptions{Built: true})
	if got := join.GetTask().GetUpdate().GetAddedK8SNodes().GetNodes(); !slices.Equal(got, []string{"work-2"}) {
		t.Fatalf("nodes joined = %v, want [work-2]", got)
	}
	if got := terraformerPasses(join); len(got) != 0 {
		t.Fatalf("terraformer passes of the join = %v, want none", got)
	}
}

func TestScheduleJoinsInNodePoolsSkipsOutdatedPreparations(t *testing.T) {
	current := bufferState(withCount(bufferNodePool("work", "work-1")))
	desired := bufferState(withCount(bufferNodePool("work", "work-1", "work-2")))
	desired.K8S.ClusterInfo.NodePools[0].Nodes[1].Public = builtPublic
	id := current.K8S.ClusterInfo.Id()
	buffer := map[string]*spec.InfraNodePool{spec.WarmNodePoolBufferKey(id, "work"): {
		ClusterId:   id,
		Nodepool:    nodepools.WithoutNodes(current.K8S.ClusterInfo.NodePools[0]),
		Built:       []*spec.Node{{Name: "work-2", Public: builtPublic}},
		Preparation: &spec.Preparation{KubernetesVersion: "outdated"},
	}}
	diff := NodePoolsDiffResult{PartiallyAdded: NodePoolsViewType{"work": {"work-2"}}}

	if join := ScheduleJoinsInNodePools(current, desired, &diff, buffer, K8sNodeAdditionOptions{Built: true}); join != nil {
		t.Fatalf("join of outdated built nodes = %q, want none", join.Description)
	}
}

func TestJoinOfBuiltNodesInstallsNoNodeRequirements(t *testing.T) {
	current := bufferState(withCount(bufferNodePool("work", "work-1")))
	desired := bufferState(withCount(bufferNodePool("work", "work-1", "work-2")))
	desired.K8S.ClusterInfo.NodePools[0].Nodes[1].Public = builtPublic
	diff := NodePoolsDiffResult{PartiallyAdded: NodePoolsViewType{"work": {"work-2"}}}

	join := ScheduleJoinsInNodePools(current, desired, &diff, nil, K8sNodeAdditionOptions{Built: true})
	if got := ansiblerPasses(join); slices.Contains(got, spec.StageAnsibler_INSTALL_NODE_REQUIREMENTS) {
		t.Fatalf("ansibler passes of the join of built nodes = %v, want no %v", got, spec.StageAnsibler_INSTALL_NODE_REQUIREMENTS)
	}
}

func TestScheduleJoinsInNodePoolsRegistersANewRegion(t *testing.T) {
	current := bufferState(withCount(bufferNodePool("work", "work-1")))
	far := inNewRegion(withCount(bufferNodePool(farNodePool, "far-1")))
	desired := bufferState(withCount(bufferNodePool("work", "work-1")), far)
	diff := NodePoolsDiffResult{Added: NodePoolsViewType{farNodePool: {"far-1"}}}

	register := ScheduleJoinsInNodePools(current, desired, &diff, nil, K8sNodeAdditionOptions{Built: true})
	if got := register.GetTask().GetUpdate().GetTfAddK8SNodes().GetNew().GetNodepool().GetName(); got != farNodePool {
		t.Fatalf("nodepool registered = %q, want %q", got, farNodePool)
	}
	if got, want := terraformerPasses(register), []spec.StageTerraformer_SubPassKind{spec.StageTerraformer_UPDATE_COMMON_INFRA}; !slices.Equal(got, want) {
		t.Fatalf("terraformer passes of the registration = %v, want %v", got, want)
	}
}

func TestScheduleNodePoolBufferTasksBuildsLoadBalancerNodes(t *testing.T) {
	current, cid := loadBalancerState(withCount(bufferNodePool("lbp", "lbp-1")))
	desired, _ := loadBalancerState(withCount(bufferNodePool("lbp", "lbp-1", "lbp-2")))
	buffer := make(map[string]*spec.InfraNodePool)

	if !ScheduleNodePoolBufferTasks(buffer, current, desired, nil, nil) {
		t.Fatalf("nodepool buffer task scheduled for missing loadbalancer nodes = false, want true")
	}
	add := buffer[spec.WarmNodePoolBufferKey(cid.Id, "lbp")].GetTask().GetTask().GetUpdate().GetTfAddLoadBalancerNodes()
	if add.GetHandle() != cid.Id || add.GetExisting().GetNodepool() != "lbp" {
		t.Fatalf("nodepool buffer task builds into nodepool %q of %q, want lbp of %q", add.GetExisting().GetNodepool(), add.GetHandle(), cid.Id)
	}
}

func TestScheduleNodePoolBufferTasksDestroysDrainedLoadBalancerNodes(t *testing.T) {
	current, cid := loadBalancerState(withCount(bufferNodePool("lbp", "lbp-1", "lbp-2")))
	diff := NodePoolsDiffResult{PartiallyDeleted: NodePoolsViewType{"lbp": {"lbp-2"}}}
	drain := ScheduleDeletionLoadBalancerNodePools(current, cid, &diff, LoadBalancerNodePoolsOptions{})
	drained, _ := drain.Task.MutableClusters()
	buffer := make(map[string]*spec.InfraNodePool)
	markInFlightChanges(buffer, drain)
	commitIntoBuffer(buffer, drain.Task, drained, true)

	if !ScheduleNodePoolBufferTasks(buffer, drained, drained, nil, nil) {
		t.Fatalf("nodepool buffer task scheduled for drained loadbalancer nodes = false, want true")
	}
	del := buffer[spec.WarmNodePoolBufferKey(cid.Id, "lbp")].GetTask().GetTask().GetUpdate().GetDeletedLoadBalancerNodes()
	if del.GetHandle() != cid.Id || !slices.Equal(nodepools.NodeNames(del.GetPartial().GetNodes()), []string{"lbp-2"}) {
		t.Fatalf("nodepool buffer task destroys %v of %q, want [lbp-2] of %q", nodepools.NodeNames(del.GetPartial().GetNodes()), del.GetHandle(), cid.Id)
	}
}

func TestChangedNodePoolsOfADeletedLoadBalancer(t *testing.T) {
	current, cid := loadBalancerState(withCount(bufferNodePool("lbp", "lbp-1")))
	deletion := ScheduleDeleteLoadBalancer(false, current, cid)

	changed := deletion.ChangedNodePools()
	if !changed.Of(cid.Id, "lbp") || changed.Of(current.K8S.ClusterInfo.Id(), "work") {
		t.Fatalf("changes of nodepools lbp, work = %v, %v, want true, false", changed.Of(cid.Id, "lbp"), changed.Of(current.K8S.ClusterInfo.Id(), "work"))
	}
}

func TestScheduleRemoveCommonInfraOfALoadBalancerNodePool(t *testing.T) {
	current, cid := loadBalancerState(withCount(bufferNodePool("lbp", "lbp-1")))
	far := inNewRegion(bufferNodePool(farNodePool))
	removing := outsideEntry(cid.Id, far, phaseRemoving)

	cleanup := ScheduleRemoveCommonInfra(current, map[string]*spec.InfraNodePool{spec.WarmNodePoolBufferKey(cid.Id, farNodePool): removing}, removing)
	del := cleanup.GetTask().GetUpdate().GetDeletedLoadBalancerNodes()
	if del.GetHandle() != cid.Id || del.GetWhole().GetNodepool().GetName() != farNodePool {
		t.Fatalf("cleanup removes nodepool %q of %q, want far of %q", del.GetWhole().GetNodepool().GetName(), del.GetHandle(), cid.Id)
	}
}

func TestScheduleRemoveCommonInfraKeepsOtherNodePoolsBeingRemoved(t *testing.T) {
	current := bufferState(bufferNodePool("work", "work-1"))
	id := current.K8S.ClusterInfo.Id()
	east, west := outsideEntry(id, inNewRegion(bufferNodePool("east")), phaseRemoving), outsideEntry(id, bufferNodePool("west"), phaseRemoving)
	buffer := map[string]*spec.InfraNodePool{spec.WarmNodePoolBufferKey(id, "east"): east, spec.WarmNodePoolBufferKey(id, "west"): west}

	cleanup := ScheduleRemoveCommonInfra(current, buffer, east)
	if got, want := helperNodepoolNames(cleanup.GetTask().GetUpdate().GetState().GetK8S().GetClusterInfo()), []string{"work", "west"}; !slices.Equal(got, want) {
		t.Fatalf("nodepools rendered removing the common infrastructure of east = %v, want %v", got, want)
	}
}

func TestChangedNodePoolsOfALoadBalancerNodePoolBuiltInFlight(t *testing.T) {
	current, cid := loadBalancerState(withCount(bufferNodePool("lbp", "lbp-1")), withCount(bufferNodePool("lbq", "lbq-1")))
	desired, did := loadBalancerState(withCount(bufferNodePool("lbp", "lbp-1")), withCount(bufferNodePool("lbq", "lbq-1")), withCount(bufferNodePool("lbr", "lbr-1")))
	diff := NodePoolsDiffResult{Added: NodePoolsViewType{"lbr": {"lbr-1"}}}
	rollingUpdate := ScheduleAdditionLoadBalancerNodePools(current, desired, cid, did, &diff, LoadBalancerNodePoolsOptions{})

	changed := rollingUpdate.ChangedNodePools()
	if !changed.Of(cid.Id, "lbr") || changed.Of(cid.Id, "lbq") {
		t.Fatalf("changes of nodepools lbr, lbq = %v, %v, want true, false", changed.Of(cid.Id, "lbr"), changed.Of(cid.Id, "lbq"))
	}
}

func TestChangedNodePoolsOfTheApiPort(t *testing.T) {
	current := bufferState(withCount(bufferNodePool("work", "work-1")))

	changed := ScheduleControlNodesPort6443(current, true).ChangedNodePools()
	if !changed.Of(current.K8S.ClusterInfo.Id(), "work") {
		t.Fatalf("changes of nodepool work by opening the api port = false, want true")
	}
}

func TestChangedNodePoolsOfLoadBalancerRoles(t *testing.T) {
	current, cid := loadBalancerState(withCount(bufferNodePool("lbp", "lbp-1")))

	changed := ScheduleDeleteRoles(current, cid, []string{"http"}).ChangedNodePools()
	if !changed.Of(cid.Id, "lbp") || changed.Of(current.K8S.ClusterInfo.Id(), "work") {
		t.Fatalf("changes of nodepools lbp, work by deleting roles = %v, %v, want true, false", changed.Of(cid.Id, "lbp"), changed.Of(current.K8S.ClusterInfo.Id(), "work"))
	}
}

func TestChangedNodePoolsOfRegisteringANodePool(t *testing.T) {
	current := bufferState(withCount(bufferNodePool("work", "work-1")))

	changed := ScheduleRegisterNodePool(current, inNewRegion(bufferNodePool(farNodePool))).ChangedNodePools()
	if changed.Of(current.K8S.ClusterInfo.Id(), "work") {
		t.Fatalf("changes of nodepool work by registering a nodepool in a new region = true, want false")
	}
}

func TestWaitsForBufferOnlyForItsNodePools(t *testing.T) {
	current, cid := loadBalancerState(withCount(bufferNodePool("lbp", "lbp-1")))
	desired, _ := loadBalancerState(withCount(bufferNodePool("lbp", "lbp-1")))
	desired.K8S.ClusterInfo.NodePools = []*spec.NodePool{withCount(bufferNodePool("work", "work-1", "work-2"))}
	buffer := make(map[string]*spec.InfraNodePool)
	ScheduleNodePoolBufferTasks(buffer, current, desired, nil, nil)

	if !ScheduleControlNodesPort6443(current, true).WaitsForBuffer(buffer) {
		t.Fatalf("opening the api port waiting for the build of nodepool work = false, want true")
	}
	if ScheduleDeleteRoles(current, cid, []string{"http"}).WaitsForBuffer(buffer) {
		t.Fatalf("deleting roles of the loadbalancer waiting for the build of nodepool work = true, want false")
	}
}

func TestScheduleNodePoolBufferTasksSkipsNodePoolsOfTheWaitingTask(t *testing.T) {
	current := bufferState(withCount(bufferNodePool("work", "work-1")))
	desired := bufferState(withCount(bufferNodePool("work", "work-1", "work-2")))
	buffer := make(map[string]*spec.InfraNodePool)

	if ScheduleNodePoolBufferTasks(buffer, current, desired, nil, ScheduleControlNodesPort6443(current, true)) {
		t.Fatalf("nodepool buffer task scheduled for nodepool work while opening the api port waits = true, want false")
	}
}

func TestChangedNodePoolsOfARefresh(t *testing.T) {
	current := bufferState(withCount(bufferNodePool("work", "work-1")))
	current.K8S.InstallationProxy = &spec.InstallationProxy{Mode: ProxyOffMode}

	if changed := ScheduleRefreshInfrastructure(current).ChangedNodePools(); !changed.Of(current.K8S.ClusterInfo.Id(), "work") {
		t.Fatalf("changes of nodepool work by refreshing the infrastructure = false, want true")
	}
}

func withTemplates(np *spec.NodePool, commit string) *spec.NodePool {
	np.GetDynamicNodePool().Provider.Templates = &spec.TemplateRepository{
		CommitHash: commit,
		Endpoint:   &spec.TemplateRepository_Endpoint{Url: "https://github.com/berops/claudie-config"},
		Paths:      &spec.TemplateRepository_TemplatePaths{},
	}
	return np
}

func TestNodesBuiltIntoANodePoolAwaitingARollingUpdateAreBuiltWithItsCurrentTemplates(t *testing.T) {
	current := withPublicState(bufferState(withCount(withTemplates(bufferNodePool("work", "work-1"), "aaaa"))))
	id := current.K8S.ClusterInfo.Id()
	key := spec.WarmNodePoolBufferKey(id, "work")
	desired := bufferState(
		withCount(withTemplates(bufferNodePool("work", "work-1", "work-2"), "bbbb")),
		withCount(withTemplates(bufferNodePool(farNodePool, "far-1"), "bbbb")),
	)
	buffer := make(map[string]*spec.InfraNodePool)

	ScheduleNodePoolBufferTasks(buffer, current, desired, nil, nil)
	e := buffer[key]
	e.Built, e.Building, e.Task, e.Preparation = e.Building, nil, nil, preparationToJoin(current, desired.K8S.ClusterInfo.NodePools[0])
	discardUnwanted(buffer, current, desired, nil)
	ScheduleNodePoolBufferTasks(buffer, current, desired, nil, nil)

	if got, want := builtWorkNodes(buffer, id), []string{"work-2"}; !slices.Equal(got, want) {
		t.Fatalf("built nodes of nodepool work awaiting a rolling update = %v, want %v", got, want)
	}
	if got := buildingNodes(buffer, id, farNodePool); len(got) != 0 {
		t.Fatalf("nodes of new nodepool far built without the common infrastructure of its templates = %v, want none", got)
	}
}

func TestTaskPublishedAfterAJoinCommittedRendersTheJoinedNodes(t *testing.T) {
	current := bufferState(withCount(bufferNodePool("work", "work-1")))
	id := current.K8S.ClusterInfo.Id()
	desired := bufferState(withCount(bufferNodePool("work", "work-1", "work-2", "work-3")))
	buffer := map[string]*spec.InfraNodePool{
		spec.WarmNodePoolBufferKey(id, farNodePool): outsideEntry(id, inNewRegion(bufferNodePool(farNodePool)), phaseCovered),
	}
	buffer[spec.WarmNodePoolBufferKey(id, farNodePool)].Destroyable = []*spec.Node{{Name: "far-1"}}
	ScheduleNodePoolBufferTasks(buffer, current, desired, nil, nil)
	joined := bufferState(withCount(bufferNodePool("work", "work-1", "work-2")))

	for key, e := range buffer {
		if err := e.Task.Task.RebaseOn(joined); err != nil {
			t.Fatalf("rebase task of %s: %v", key, err)
		}
		state, err := e.Task.Task.MutableClusters()
		if err != nil {
			t.Fatalf("state of task of %s: %v", key, err)
		}
		want := map[string][]string{"work": {"work-1", "work-2"}, farNodePool: nil}
		if key == spec.WarmNodePoolBufferKey(id, "work") {
			delete(want, farNodePool)
		}
		if got := nodesByNodePool(state); !maps.EqualFunc(got, want, slices.Equal) {
			t.Fatalf("state of the task of %s published after the join of work-2 = %v, want %v", key, got, want)
		}
	}
}

func TestBuildOfANewNodePoolPublishedAfterItJoinedBuildsIntoIt(t *testing.T) {
	current := bufferState(withCount(bufferNodePool("work", "work-1")))
	task := buildNodePoolTask(current, current.K8S.ClusterInfo.Id(), withCount(bufferNodePool("fresh", "fresh-1", "fresh-2")), []*spec.Node{{Name: "fresh-2"}})
	joined := bufferState(withCount(bufferNodePool("work", "work-1")), withCount(bufferNodePool("fresh", "fresh-1")))

	if err := task.RebaseOn(joined); err != nil {
		t.Fatalf("rebase the build of fresh-2: %v", err)
	}

	if got, want := builtInto(task), "existing fresh [fresh-2]"; got != want {
		t.Fatalf("build of fresh-2 of new nodepool fresh, published after fresh joined, builds %q, want %q", got, want)
	}
	if got := nodePoolsNamed(t, task, "fresh"); got != 1 {
		t.Fatalf("nodepools named fresh in the state of the build published after fresh joined = %d, want 1", got)
	}
}

func TestBuildOfANewNodePoolPublishedBeforeItJoinedStaysNew(t *testing.T) {
	current := bufferState(withCount(bufferNodePool("work", "work-1")))
	task := buildNodePoolTask(current, current.K8S.ClusterInfo.Id(), withCount(bufferNodePool("fresh", "fresh-1", "fresh-2")), []*spec.Node{{Name: "fresh-2"}})

	if err := task.RebaseOn(current); err != nil {
		t.Fatalf("rebase the build of fresh-2: %v", err)
	}

	if got, want := builtInto(task), "new fresh [fresh-2]"; got != want {
		t.Fatalf("build of fresh-2 of new nodepool fresh, published before fresh joined, builds %q, want %q", got, want)
	}
}

func TestBuildOfANewLoadBalancerNodePoolPublishedAfterItJoinedBuildsIntoIt(t *testing.T) {
	current, cid := loadBalancerState(withCount(bufferNodePool("lbp", "lbp-1")))
	task := buildNodePoolTask(current, cid.Id, withCount(bufferNodePool("fresh", "fresh-1", "fresh-2")), []*spec.Node{{Name: "fresh-2"}})
	joined, _ := loadBalancerState(withCount(bufferNodePool("lbp", "lbp-1")), withCount(bufferNodePool("fresh", "fresh-1")))

	if err := task.RebaseOn(joined); err != nil {
		t.Fatalf("rebase the build of fresh-2: %v", err)
	}

	if got, want := builtInto(task), "existing fresh [fresh-2]"; got != want {
		t.Fatalf("build of fresh-2 of new loadbalancer nodepool fresh, published after fresh joined, builds %q, want %q", got, want)
	}
	if got := nodePoolsNamed(t, task, "fresh"); got != 1 {
		t.Fatalf("nodepools named fresh in the state of the build published after fresh joined = %d, want 1", got)
	}
}

// builtInto describes what the build task builds: whether into a new or an existing nodepool,
// its name and the nodes.
func builtInto(task *spec.Task) string {
	k8s, lb := task.GetUpdate().GetTfAddK8SNodes(), task.GetUpdate().GetTfAddLoadBalancerNodes()
	switch {
	case k8s.GetNew() != nil:
		return fmt.Sprintf("new %s %v", k8s.GetNew().GetNodepool().GetName(), nodepools.NodeNames(k8s.GetNew().GetNodepool().GetNodes()))
	case k8s.GetExisting() != nil:
		return fmt.Sprintf("existing %s %v", k8s.GetExisting().GetNodepool(), nodepools.NodeNames(k8s.GetExisting().GetNodes()))
	case lb.GetNew() != nil:
		return fmt.Sprintf("new %s %v", lb.GetNew().GetNodepool().GetName(), nodepools.NodeNames(lb.GetNew().GetNodepool().GetNodes()))
	case lb.GetExisting() != nil:
		return fmt.Sprintf("existing %s %v", lb.GetExisting().GetNodepool(), nodepools.NodeNames(lb.GetExisting().GetNodes()))
	}
	return "nothing"
}

// nodePoolsNamed returns how many nodepools of the state of the task, across its clusters, have the name.
func nodePoolsNamed(t *testing.T, task *spec.Task, name string) int {
	t.Helper()
	state, err := task.MutableClusters()
	if err != nil {
		t.Fatalf("state of the task: %v", err)
	}
	var n int
	for _, id := range state.ClusterIDs() {
		for _, np := range *state.NodePoolsForCluster(id) {
			if np.Name == name {
				n++
			}
		}
	}
	return n
}
