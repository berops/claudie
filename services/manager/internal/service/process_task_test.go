package service

import (
	"context"
	"maps"
	"slices"
	"testing"

	"github.com/berops/claudie/internal/nodepools"
	"github.com/berops/claudie/proto/pb/spec"
	"github.com/berops/claudie/services/manager/internal/store"
)

// storeWithCluster returns a store holding the manifest named "manifest" with the cluster sim.
func storeWithCluster(t *testing.T, cluster *store.ClusterState) *store.InMemoryStore {
	t.Helper()
	st := store.NewInMemoryStore()
	if err := st.CreateConfig(context.Background(), &store.Config{Name: "manifest", Clusters: map[string]*store.ClusterState{"sim": cluster}}); err != nil {
		t.Fatalf("create config: %v", err)
	}
	return st
}

// storedState returns the stored state with the chain of tasks, each scheduled in front of the next.
func storedState(t *testing.T, current *spec.Clusters, chain ...*spec.Task) *store.ClusterState {
	t.Helper()
	c, err := store.ConvertFromGRPCClusters(current)
	if err != nil {
		t.Fatalf("convert current state: %v", err)
	}
	var inFlight *store.TaskEvent
	for _, task := range slices.Backward(chain) {
		b, err := store.ConvertFromGRPCTask(task)
		if err != nil {
			t.Fatalf("convert task: %v", err)
		}
		inFlight = &store.TaskEvent{Task: b, LowerPriority: inFlight}
	}
	return &store.ClusterState{Current: c, InFlight: inFlight}
}

func storedNodes(t *testing.T, c store.Clusters) map[string][]string {
	t.Helper()
	clusters, err := store.ConvertToGRPCClusters(c)
	if err != nil {
		t.Fatalf("convert current state: %v", err)
	}
	return nodesByNodePool(clusters)
}

func lowerPriorityNodes(t *testing.T, te *store.TaskEvent) map[string][]string {
	t.Helper()
	task, err := store.ConvertToGRPCTask(te.Task)
	if err != nil {
		t.Fatalf("convert lower priority task: %v", err)
	}
	clusters, err := task.MutableClusters()
	if err != nil {
		t.Fatalf("state of lower priority task: %v", err)
	}
	return nodesByNodePool(clusters)
}

func nodesByNodePool(c *spec.Clusters) map[string][]string {
	out := make(map[string][]string)
	for _, np := range c.GetK8S().GetClusterInfo().GetNodePools() {
		out[np.Name] = nodepools.NodeNames(np.Nodes)
	}
	return out
}

func TestTaskInFrontCommitsOnlyWhatItRemoved(t *testing.T) {
	current := bufferState(bufferNodePool("work", "work-1", "work-2", "work-3"))
	failedJoin := addNodePool(bufferState(bufferNodePool("work", "work-1", "work-2", "work-3"), bufferNodePool("far", "far-1")), bufferNodePool("far", "far-1"))
	failedDeletion := deletedWorkNodes(bufferState(bufferNodePool("work", "work-1", "work-2"), bufferNodePool("far", "far-1")), "work-3")
	carrying := bufferState(bufferNodePool("work", "work-1"), bufferNodePool("far", "far-1"), bufferNodePool("carried"))
	state := storedState(t, current, deletedWorkNodes(carrying, "work-2"), failedDeletion, failedJoin)

	if err := propagateInFlightState(state); err != nil {
		t.Fatalf("propagateInFlightState: %v", err)
	}
	want := map[string][]string{"work": {"work-1", "work-3"}}
	if got := storedNodes(t, state.Current); !maps.EqualFunc(got, want, slices.Equal) {
		t.Fatalf("current state after the deletion of work-2 in front of the failed join of far = %v, want %v", got, want)
	}
	want = map[string][]string{"work": {"work-1"}, "far": {"far-1"}}
	if got := lowerPriorityNodes(t, state.InFlight.LowerPriority); !maps.EqualFunc(got, want, slices.Equal) {
		t.Fatalf("state of the failed deletion of work-3 after the deletion of work-2 in front of it = %v, want %v", got, want)
	}
	want = map[string][]string{"work": {"work-1", "work-3"}, "far": {"far-1"}}
	if got := lowerPriorityNodes(t, state.InFlight.LowerPriority.LowerPriority); !maps.EqualFunc(got, want, slices.Equal) {
		t.Fatalf("state of the failed join of far after the deletion of work-2 in front of it = %v, want %v", got, want)
	}
}

const refusedTaskID = "join"

var mergeableResultErrors = []*spec.TaskResult_Error{nil, {Kind: spec.TaskResult_Error_PARTIAL, Description: "partial failure"}}

func TestRefusedResultFailsTheStage(t *testing.T) {
	for _, resultErr := range mergeableResultErrors {
		state := processRefusedResult(t, store.Ansibler, spec.ErrorLevel_ERROR_FATAL, resultErr)
		if got := state.State.Status; got != spec.Workflow_ERROR.String() {
			t.Fatalf("workflow status after refusing to merge a result with error %v = %s, want %s", resultErr, got, spec.Workflow_ERROR)
		}
		if got := state.InFlight.Id; got != refusedTaskID {
			t.Fatalf("id of the task after refusing to merge a result with error %v = %q, want %q, as a failed task is not scheduled again", resultErr, got, refusedTaskID)
		}
	}
}

func TestRefusedTerraformerResultRetriesTheStage(t *testing.T) {
	for _, resultErr := range mergeableResultErrors {
		state := processRefusedResult(t, store.Terraformer, spec.ErrorLevel_ERROR_FATAL, resultErr)
		if got := state.State.Status; got != spec.Workflow_WAIT_FOR_PICKUP.String() {
			t.Fatalf("workflow status after refusing to merge a terraformer result with error %v = %s, want %s", resultErr, got, spec.Workflow_WAIT_FOR_PICKUP)
		}
		if got := state.InFlight.Id; got == refusedTaskID {
			t.Fatalf("id of the task after refusing to merge a terraformer result with error %v = %q, want a new one", resultErr, got)
		}
	}
}

func TestRefusedResultDoesNotAdvanceAWarnStage(t *testing.T) {
	for _, resultErr := range mergeableResultErrors {
		state := processRefusedResult(t, store.Ansibler, spec.ErrorLevel_ERROR_WARN, resultErr)
		if got := state.State.Status; got != spec.Workflow_ERROR.String() {
			t.Fatalf("workflow status after refusing to merge a result of a WARN stage with error %v = %s, want %s", resultErr, got, spec.Workflow_ERROR)
		}
		if got := state.InFlight.CurrentStage; got != 0 {
			t.Fatalf("current stage after refusing to merge a result of a WARN stage with error %v = %d, want 0", resultErr, got)
		}
	}
}

// processRefusedResult processes a result of the first stage, of the kind and error level, carrying
// another kubernetes cluster the manager refuses to merge, and returns the stored state of the cluster.
func processRefusedResult(t *testing.T, kind store.StageKind, level spec.ErrorLevel, resultErr *spec.TaskResult_Error) *store.ClusterState {
	t.Helper()
	ctx := context.Background()
	current := bufferState(bufferNodePool("work", "work-1"))
	join := stateUpdateTask(current, func(u *spec.Update) {
		u.Delta = &spec.Update_AddedK8SNodes_{AddedK8SNodes: &spec.Update_AddedK8SNodes{Nodepool: "work", Nodes: []string{"work-1"}}}
	})
	cluster := storedState(t, current, join)
	cluster.InFlight.Id = refusedTaskID
	cluster.InFlight.Pipeline = []store.Stage{
		{Kind: kind, Description: store.StageDescription{ErrorLevel: level.String()}},
		{Kind: store.Kuber, Description: store.StageDescription{ErrorLevel: spec.ErrorLevel_ERROR_FATAL.String()}},
	}
	cluster.State = store.Workflow{Status: spec.Workflow_IN_PROGRESS.String()}

	st := storeWithCluster(t, cluster)

	refused := buildResult(current)
	refused.GetUpdate().K8S.ClusterInfo.Hash = "refused"
	refused.Error = resultErr
	work := Work{InputManifest: "manifest", Cluster: "sim", TaskID: refusedTaskID, Stage: kind, Result: refused}
	if !ProcessTask(ctx, Stores{store: st}, work) {
		t.Fatal("refused result was not acknowledged")
	}

	im, err := st.GetConfig(ctx, "manifest")
	if err != nil {
		t.Fatalf("get config: %v", err)
	}
	return im.Clusters["sim"]
}
