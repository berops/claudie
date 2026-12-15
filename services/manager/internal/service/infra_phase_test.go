package service

import (
	"testing"

	"github.com/berops/claudie/proto/pb/spec"
)

func TestTransitionNodePoolPhaseFollowsTheLifecycle(t *testing.T) {
	tests := []struct {
		from    spec.InfraNodePool_Phase
		ev      nodePoolEvent
		want    spec.InfraNodePool_Phase
		wantErr bool
	}{
		{phaseJoined, nodePoolDrainScheduled, phaseLeaving, false},
		{phaseLeaving, nodePoolDrainCommitted, phaseDestroying, false},
		{phaseRegistering, nodePoolInfraAdded, phaseCovered, false},
		{phaseCovered, nodePoolAbandoned, phaseDestroying, false},
		{phaseDestroying, nodePoolDestroyed, phaseRemoving, false},
		{phaseRemoving, nodePoolInfraAdded, phaseRemoving, true},
		{phaseJoined, nodePoolAbandoned, phaseJoined, true},
	}
	for _, tt := range tests {
		t.Run(tt.from.String()+" on "+tt.ev.String(), func(t *testing.T) {
			e := &spec.InfraNodePool{Nodepool: bufferNodePool("work"), Phase: tt.from}
			err := transitionNodePoolPhase(e, tt.ev)
			if got := err != nil; got != tt.wantErr {
				t.Fatalf("transitionNodePoolPhase returned an error = %v, want %v: %v", got, tt.wantErr, err)
			}
			if e.Phase != tt.want {
				t.Fatalf("phase after the transition = %v, want %v", e.Phase, tt.want)
			}
		})
	}
}

func TestDrainedNodePoolWithoutNodesIsDestroyedAsAWhole(t *testing.T) {
	draining := bufferState(bufferNodePool("work", "work-1"), bufferNodePool("auto"))
	drained := bufferState(bufferNodePool("work", "work-1"))
	id := drained.K8S.ClusterInfo.Id()
	buffer := drainedWholeNodePool(draining, drained, "auto")

	ScheduleNodePoolBufferTasks(buffer, drained, drained, nil, nil)
	if !destroysWhole(buffer, id, "auto") {
		t.Fatalf("drained nodepool auto without nodes destroyed as a whole = false, want true")
	}
}
