package service

import (
	"slices"
	"testing"

	"github.com/berops/claudie/proto/pb/spec"
)

// Removing the common infrastructure of a nodepool runs next to the buffer's builds, as
// UPDATE_COMMON_INFRA marks no nodepool changed. These tests pin down the invariant that keeps
// the removal from deleting a region a build uses: the buffer builds a new nodepool only on
// common infrastructure that a nodepool rendered by the removal also uses.

func TestBufferBuildsNoNewNodePoolOnCommonInfraBeingRemoved(t *testing.T) {
	current := bufferState(withCount(bufferNodePool("work", "work-1")))
	far := inNewRegion(bufferNodePool(farNodePool))
	east := inNewRegion(withCount(bufferNodePool("east", "east-1")))
	desired := bufferState(withCount(bufferNodePool("work", "work-1")), east)
	id := current.K8S.ClusterInfo.Id()
	buffer := map[string]*spec.InfraNodePool{spec.WarmNodePoolBufferKey(id, farNodePool): outsideEntry(id, far, phaseRemoving)}

	if ScheduleNodePoolBufferTasks(buffer, current, desired, nil, nil) {
		t.Fatalf("buffer build of nodepool east scheduled while the common infrastructure of region us-east-1 is being removed = true, want false")
	}
}

func TestRemovingCommonInfraRendersEveryNodePoolABufferBuildReliesOn(t *testing.T) {
	current := bufferState(withCount(bufferNodePool("work", "work-1")))
	id := current.K8S.ClusterInfo.Id()
	next := inNewRegion(bufferNodePool("next"))
	tests := []struct {
		name  string
		other *spec.InfraNodePool
	}{
		{"registered", outsideEntry(id, inNewRegion(bufferNodePool("other")), phaseCovered)},
		{"with built nodes", commonInfraUserWith(id, phaseRegistering, func(e *spec.InfraNodePool) { e.Built = []*spec.Node{{Name: "other-1"}} })},
		{"with leaving nodes", commonInfraUserWith(id, phaseLeaving, func(e *spec.InfraNodePool) { e.Leaving = []*spec.Node{{Name: "other-1"}} })},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			removing := outsideEntry(id, inNewRegion(bufferNodePool(farNodePool)), phaseRemoving)
			buffer := map[string]*spec.InfraNodePool{
				spec.WarmNodePoolBufferKey(id, farNodePool): removing,
				spec.WarmNodePoolBufferKey(id, "other"):     tt.other,
			}
			if !hasCommonInfra(buffer, current, id, next) {
				t.Fatalf("common infrastructure of nodepool next exists through nodepool other = false, want true")
			}

			cleanup := ScheduleRemoveCommonInfra(current, buffer, removing)
			if got := helperNodepoolNames(cleanup.GetTask().GetUpdate().GetState().GetK8S().GetClusterInfo()); !slices.Contains(got, "other") {
				t.Fatalf("nodepools rendered removing the common infrastructure of far = %v, want them to include other", got)
			}
		})
	}
}

// commonInfraUserWith returns an entry of nodepool other in region us-east-1, in the phase and changed by with.
func commonInfraUserWith(clusterID string, phase spec.InfraNodePool_Phase, with func(*spec.InfraNodePool)) *spec.InfraNodePool {
	e := outsideEntry(clusterID, inNewRegion(bufferNodePool("other")), phase)
	with(e)
	return e
}
