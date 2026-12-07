package service

import (
	"fmt"

	"github.com/berops/claudie/proto/pb/spec"
	"github.com/rs/zerolog/log"
)

// event is what happens to a nodepool of the warm nodepool buffer, moving it to another phase.
type event int

const (
	// wholeDrainScheduled is a task draining the nodepool as a whole being scheduled.
	wholeDrainScheduled event = iota
	// drainCommitted is the drain of the nodepool as a whole committing.
	drainCommitted
	// added is a task adding the nodepool committing, which created its common infrastructure.
	added
	// joined is a task committing that replaces the current state with the nodepool part of it.
	joined
	// abandoned is the nodepool being added no longer being desired, nor part of an InFlight task.
	abandoned
	// destroyed is the nodepool being destroyed as a whole, while the common infrastructure only
	// it used still exists.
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

// move moves the nodepool of the entry to the phase the event leads to, or returns an error,
// leaving it where it is, if the lifecycle has no such transition.
func move(e *spec.InfraNodePool, ev event) error {
	next, ok := transitions[e.Phase][ev]
	if !ok {
		return fmt.Errorf("warm nodepool buffer: no transition of nodepool %q from %v on %v", e.GetNodepool().GetName(), e.Phase, ev)
	}
	e.Phase = next
	return nil
}

// moveOrLog moves the nodepool of the entry as [move] does, logging a missing transition.
func moveOrLog(e *spec.InfraNodePool, ev event) {
	if err := move(e, ev); err != nil {
		log.Error().Err(err).Msg("Skipping a transition of the warm nodepool buffer")
	}
}

// outside returns whether the infrastructure of the nodepool, or the common infrastructure it
// uses, may exist while the nodepool is not part of the current state.
func outside(e *spec.InfraNodePool) bool { return e.GetPhase() != phaseJoined }

// adding returns whether the nodepool is being added.
func adding(e *spec.InfraNodePool) bool {
	return e.GetPhase() == phaseRegistering || e.GetPhase() == phaseCovered
}

// tearingDown returns whether the buffer tears the nodepool, or its common infrastructure, down.
func tearingDown(e *spec.InfraNodePool) bool {
	return e.GetPhase() == phaseLeaving || e.GetPhase() == phaseDestroying || e.GetPhase() == phaseRemoving
}

// usesCommonInfra returns whether the nodepool, outside of the current state, still uses its
// common infrastructure, or is creating it.
func usesCommonInfra(e *spec.InfraNodePool) bool {
	return outside(e) && e.GetPhase() != phaseRemoving
}

// provesCommonInfra returns whether the common infrastructure of the nodepool is known to exist:
// it was registered, or nodes of the nodepool were built. Destroyable nodes prove nothing, as the
// build that failed them may have failed creating the common infrastructure.
func provesCommonInfra(e *spec.InfraNodePool) bool {
	switch e.GetPhase() {
	case phaseCovered:
		return true
	case phaseRemoving:
		return false
	default:
		return len(e.Leaving) > 0 || len(e.Built) > 0
	}
}
