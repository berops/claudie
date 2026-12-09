package service

import (
	"fmt"

	"github.com/berops/claudie/proto/pb/spec"
)

// event is something that happened to a nodepool of the warm nodepool buffer, changing its phase.
type event int

const (
	// wholeDrainScheduled: an InFlight task removing the whole nodepool from the cluster was scheduled.
	wholeDrainScheduled event = iota
	// drainCommitted: the InFlight task removing the whole nodepool from the cluster committed.
	drainCommitted
	// added: the InFlight task creating the common infrastructure of the nodepool committed.
	added
	// joined: a committed InFlight task made the nodepool part of the current state.
	joined
	// abandoned: the nodepool being added is no longer desired, and no InFlight task carries it.
	abandoned
	// destroyed: the buffer destroyed the nodepool, but the common infrastructure only it used still exists.
	destroyed
)

func (ev event) String() string {
	return [...]string{"whole drain scheduled", "drain committed", "added", "joined", "abandoned", "destroyed"}[ev]
}

const (
	phaseJoined      = spec.InfraNodePool_JOINED
	phaseRegistering = spec.InfraNodePool_REGISTERING
	phaseCovered     = spec.InfraNodePool_COVERED
	phaseLeaving     = spec.InfraNodePool_LEAVING
	phaseDestroying  = spec.InfraNodePool_DESTROYING
	phaseRemoving    = spec.InfraNodePool_REMOVING
)

// transitions is the lifecycle of a nodepool of the warm nodepool buffer. A nodepool destroyed as
// a whole whose common infrastructure other nodepools use, and a removing nodepool whose common
// infrastructure was removed, are dropped from the buffer instead.
var transitions = map[spec.InfraNodePool_Phase]map[event]spec.InfraNodePool_Phase{
	phaseJoined: {
		wholeDrainScheduled: phaseLeaving,
		joined:              phaseJoined,
	},
	phaseRegistering: {
		// A failed register is rolled back by draining the nodepool.
		wholeDrainScheduled: phaseRegistering,
		drainCommitted:      phaseRegistering,
		added:               phaseCovered,
		joined:              phaseJoined,
		abandoned:           phaseDestroying,
	},
	phaseCovered: {
		wholeDrainScheduled: phaseCovered,
		drainCommitted:      phaseCovered,
		added:               phaseCovered,
		joined:              phaseJoined,
		abandoned:           phaseDestroying,
	},
	phaseLeaving: {
		wholeDrainScheduled: phaseLeaving,
		drainCommitted:      phaseDestroying,
		joined:              phaseJoined,
	},
	phaseDestroying: {
		// A rollback joins the drained nodepool back.
		joined:    phaseJoined,
		destroyed: phaseRemoving,
	},
	phaseRemoving: {
		wholeDrainScheduled: phaseRemoving,
		joined:              phaseRemoving,
	},
}

// transitionNodePoolPhase moves the nodepool of the entry to the phase the event leads to, or
// returns an error, leaving it where it is, if the lifecycle has no such transition.
func transitionNodePoolPhase(e *spec.InfraNodePool, ev event) error {
	next, ok := transitions[e.Phase][ev]
	if !ok {
		return fmt.Errorf("warm nodepool buffer: no transition of nodepool %q from %v on %v", e.GetNodepool().GetName(), e.Phase, ev)
	}
	e.Phase = next
	return nil
}
