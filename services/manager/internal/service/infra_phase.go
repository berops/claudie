package service

import (
	"fmt"

	"github.com/berops/claudie/proto/pb/spec"
)

// nodePoolEvent is something that happened to a nodepool of the warm nodepool buffer, changing its phase.
type nodePoolEvent int

const (
	// nodePoolDrainScheduled: an InFlight task removing the whole nodepool from the cluster was scheduled.
	nodePoolDrainScheduled nodePoolEvent = iota
	// nodePoolDrainCommitted: the InFlight task removing the whole nodepool from the cluster committed.
	nodePoolDrainCommitted
	// nodePoolInfraAdded: the InFlight task creating the common infrastructure of the nodepool committed.
	nodePoolInfraAdded
	// nodePoolJoined: a committed InFlight task made the nodepool part of the current state.
	nodePoolJoined
	// nodePoolAbandoned: the nodepool being added is no longer desired, and no InFlight task carries it.
	nodePoolAbandoned
	// nodePoolDestroyed: the buffer destroyed the nodepool, but the common infrastructure only it used still exists.
	nodePoolDestroyed
)

func (ev nodePoolEvent) String() string {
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
var transitions = map[spec.InfraNodePool_Phase]map[nodePoolEvent]spec.InfraNodePool_Phase{
	phaseJoined: {
		nodePoolDrainScheduled: phaseLeaving,
		nodePoolJoined:         phaseJoined,
	},
	phaseRegistering: {
		// A failed register is rolled back by draining the nodepool.
		nodePoolDrainScheduled: phaseRegistering,
		nodePoolDrainCommitted: phaseRegistering,
		nodePoolInfraAdded:     phaseCovered,
		nodePoolJoined:         phaseJoined,
		nodePoolAbandoned:      phaseDestroying,
	},
	phaseCovered: {
		nodePoolDrainScheduled: phaseCovered,
		nodePoolDrainCommitted: phaseCovered,
		nodePoolInfraAdded:     phaseCovered,
		nodePoolJoined:         phaseJoined,
		nodePoolAbandoned:      phaseDestroying,
	},
	phaseLeaving: {
		nodePoolDrainScheduled: phaseLeaving,
		nodePoolDrainCommitted: phaseDestroying,
		nodePoolJoined:         phaseJoined,
	},
	phaseDestroying: {
		// A rollback joins the drained nodepool back.
		nodePoolJoined:    phaseJoined,
		nodePoolDestroyed: phaseRemoving,
	},
	phaseRemoving: {
		nodePoolDrainScheduled: phaseRemoving,
		nodePoolJoined:         phaseRemoving,
	},
}

// transitionNodePoolPhase moves the nodepool of the entry to the phase the event leads to, or
// returns an error, leaving it where it is, if the lifecycle has no such transition.
func transitionNodePoolPhase(e *spec.InfraNodePool, ev nodePoolEvent) error {
	next, ok := transitions[e.Phase][ev]
	if !ok {
		return fmt.Errorf("warm nodepool buffer: no transition of nodepool %q from %v on %v", e.GetNodepool().GetName(), e.Phase, ev)
	}
	e.Phase = next
	return nil
}
