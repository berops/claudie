package service

import (
	"testing"

	"github.com/berops/claudie/proto/pb/spec"
)

func TestMoveFollowsTheLifecycle(t *testing.T) {
	tests := []struct {
		from    spec.InfraNodePool_Phase
		ev      event
		want    spec.InfraNodePool_Phase
		wantErr bool
	}{
		{phaseJoined, wholeDrainScheduled, phaseLeaving, false},
		{phaseLeaving, drainCommitted, phaseDestroying, false},
		{phaseRegistering, added, phaseCovered, false},
		{phaseCovered, abandoned, phaseDestroying, false},
		{phaseDestroying, destroyed, phaseRemoving, false},
		{phaseRemoving, added, phaseRemoving, true},
		{phaseJoined, abandoned, phaseJoined, true},
	}
	for _, tt := range tests {
		t.Run(tt.from.String()+" on "+tt.ev.String(), func(t *testing.T) {
			e := &spec.InfraNodePool{Nodepool: bufferNodePool("work"), Phase: tt.from}
			err := move(e, tt.ev)
			if got := err != nil; got != tt.wantErr {
				t.Fatalf("move returned an error = %v, want %v: %v", got, tt.wantErr, err)
			}
			if e.Phase != tt.want {
				t.Fatalf("phase after the move = %v, want %v", e.Phase, tt.want)
			}
		})
	}
}

func TestDrainedNodePoolWithoutNodesIsDestroyedAsAWhole(t *testing.T) {
	draining := bufferState(bufferNodePool("work", "work-1"), bufferNodePool("auto"))
	drained := bufferState(bufferNodePool("work", "work-1"))
	id := drained.K8S.ClusterInfo.Id()
	buffer := make(map[string]*spec.InfraNodePool)
	recordInFlight(buffer, &spec.TaskEvent{Task: kDeleteWholeNodePool(draining, "auto")})
	releaseCommitted(buffer, kDeleteWholeNodePool(draining, "auto"), drained, true)

	scheduleInfraTasks(buffer, drained, drained, nil, nil)
	if !destroysWhole(buffer, id, "auto") {
		t.Fatalf("drained nodepool auto without nodes destroyed as a whole = false, want true")
	}
}
