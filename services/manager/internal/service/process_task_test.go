package service

import (
	"maps"
	"slices"
	"testing"

	"github.com/berops/claudie/internal/nodepools"
	"github.com/berops/claudie/proto/pb/spec"
	"github.com/berops/claudie/services/manager/internal/store"
)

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
	if got, want := storedNodes(t, state.Current), map[string][]string{"work": {"work-1", "work-3"}}; !maps.EqualFunc(got, want, slices.Equal) {
		t.Fatalf("current state after the deletion of work-2 in front of the failed join of far = %v, want %v", got, want)
	}
	want := map[string][]string{"work": {"work-1"}, "far": {"far-1"}}
	if got := lowerPriorityNodes(t, state.InFlight.LowerPriority); !maps.EqualFunc(got, want, slices.Equal) {
		t.Fatalf("state of the failed deletion of work-3 after the deletion of work-2 in front of it = %v, want %v", got, want)
	}
	want = map[string][]string{"work": {"work-1", "work-3"}, "far": {"far-1"}}
	if got := lowerPriorityNodes(t, state.InFlight.LowerPriority.LowerPriority); !maps.EqualFunc(got, want, slices.Equal) {
		t.Fatalf("state of the failed join of far after the deletion of work-2 in front of it = %v, want %v", got, want)
	}
}
