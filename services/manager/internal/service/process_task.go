package service

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/berops/claudie/api/manifest"
	"github.com/berops/claudie/internal/extemplates/extofu"
	"github.com/berops/claudie/internal/loggerutils"
	"github.com/berops/claudie/internal/nodepools"
	"github.com/berops/claudie/proto/pb/spec"
	"github.com/berops/claudie/services/manager/internal/service/metrics"
	"github.com/berops/claudie/services/manager/internal/store"
	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/proto"
)

const PreviouslyCachedWorkflowResults = 3

type (
	Work struct {
		InputManifest string
		Cluster       string
		TaskID        string
		TaskStage     uint32
		Stage         store.StageKind
		Result        *spec.TaskResult
	}

	Stores struct {
		store store.Store
		wake  func(name string)
	}
)

// Process the Message from the NATS message queue.
//
// Note that NATS follows the at least once delivery, thus messages may be re-delivered
// could be due to ack failing or various reasons. The 'acknowledge' return parameter
// tells whether the message should be ack or not. If not the message will be 100%
// re-delivered again, otherwise the message will be ack from the message queue.
func ProcessTask(ctx context.Context, stores Stores, work Work) (acknowledge bool) {
	logger, ok := loggerutils.Value(ctx)
	if !ok {
		logger = log.With().Logger()
		logger.Warn().Msg("No logger attached, using default")
	}

	im, err := stores.store.GetConfig(ctx, work.InputManifest)
	if err != nil {
		if !errors.Is(err, store.ErrNotFoundOrDirty) {
			// don't acknowledge the message, do a retry as it could
			// be a simple network problem or context cancelation.
			logger.Err(err).Msg("Failed to get input manifest")
			acknowledge = false
			metrics.NatsMsgsUnAcknowledged.Inc()
			return
		}
		acknowledge = true
		metrics.NatsMsgsAcknowledged.Inc()
		return
	}

	cluster, ok := im.Clusters[work.Cluster]
	if !ok {
		logger.Warn().Msg("Cluster within InputManifest not found, ignoring.")
		acknowledge = true
		metrics.NatsMsgsAcknowledged.Inc()
		return
	}

	if cluster.InFlight == nil || (cluster.InFlight.Id != work.TaskID) {
		acknowledge = processNodePoolBufferTask(ctx, logger, im, cluster, stores, work)
		if acknowledge {
			metrics.NatsMsgsAcknowledged.Inc()
		} else {
			metrics.NatsMsgsUnAcknowledged.Inc()
		}
		return
	}

	if cluster.InFlight.CurrentStage != work.TaskStage {
		logger.Warn().Msg("Received stage for task does not match, ignoring.")
		acknowledge = true
		metrics.NatsMsgsAcknowledged.Inc()
		return
	}

	stage := cluster.InFlight.Pipeline[cluster.InFlight.CurrentStage]
	if stage.Kind != work.Stage {
		logger.
			Warn().
			Msgf(
				"Received task for cluster from stage %s, expected %s, ignoring",
				work.Stage,
				stage,
			)
		acknowledge = true
		metrics.NatsMsgsAcknowledged.Inc()
		return
	}

	refused := false
	if work.Result.Error == nil {
		if err := propagateResult(logger, cluster, work.Result); err != nil {
			if work.Stage == store.Terraformer {
				acknowledge = retryRefusedStage(ctx, logger, im, cluster, stores, err)
				if acknowledge {
					metrics.NatsMsgsAcknowledged.Inc()
				} else {
					metrics.NatsMsgsUnAcknowledged.Inc()
				}
				return
			}
			// Running a non-terraformer stage again would most likely return the same result.
			refused = true
			work.Result.Error = &spec.TaskResult_Error{
				Kind:        spec.TaskResult_Error_FATAL,
				Description: fmt.Sprintf("refused to merge the result of the stage: %v", err),
			}
		}
	}

	if err := work.Result.Error; err != nil {
		acknowledge = processTaskWithError(ctx, logger, im, stores, work, refused)
		if acknowledge {
			metrics.NatsMsgsAcknowledged.Inc()
			metrics.TasksFinishedErr.Inc()

			switch cluster.InFlight.Type {
			case spec.Event_UNKNOWN.String():
				metrics.TasksProcessedTypeUnknownCounter.Inc()
			case spec.Event_CREATE.String():
				metrics.TasksProcessedTypeCreateCounter.Inc()
			case spec.Event_UPDATE.String():
				metrics.TasksProcessedTypeUpdateCounter.Inc()
			case spec.Event_DELETE.String():
				metrics.TasksProcessedTypeDeleteCounter.Inc()
			default:
				metrics.TasksProcessedTypeUnknownCounter.Inc()
			}
		} else {
			metrics.NatsMsgsUnAcknowledged.Inc()
		}
		return
	}

	// About to advance a successful task.
	// Store the result in the previously finished workflows.
	previous := store.FinishedWorkflow{
		Status:          spec.Workflow_DONE.String(),
		TaskDescription: cluster.State.Description,
		Timestamp:       time.Now().UTC().Format(time.RFC3339),
		Stage:           cluster.InFlight.Pipeline[cluster.InFlight.CurrentStage].Kind,
	}
	if len(cluster.State.Previous) >= PreviouslyCachedWorkflowResults {
		cluster.State.Previous = cluster.State.Previous[1:]
	}
	cluster.State.Previous = append(cluster.State.Previous, previous)

	if err := advanceToNextStage(logger, cluster); err != nil {
		// Parsing of the database representation shouldn't fail, there has to
		// be some kind of malformed or corrupted data, thus don't acknowledge the
		// received message, halting the workflow.
		acknowledge = false
		metrics.NatsMsgsUnAcknowledged.Inc()
		return
	}

	if err := stores.store.UpdateConfig(ctx, im); err != nil {
		if errors.Is(err, store.ErrNotFoundOrDirty) {
			logger.Warn().Msg("Failed to update InputManifest, dirty write")
		} else {
			logger.Err(err).Msg("Failed to update InputManifest")
		}
		acknowledge = false
		metrics.NatsMsgsUnAcknowledged.Inc()
		return
	}

	logger.
		Info().
		Msg("Successfully updated current state of the cluster. Moved the Task to the next stage")

	acknowledge = true
	metrics.NatsMsgsAcknowledged.Inc()
	metrics.TasksFinishedOk.Inc()
	return
}

// processNodePoolBufferTask records the result of a task of the buffer of the cluster, ignoring results
// of tasks no longer worked on.
func processNodePoolBufferTask(
	ctx context.Context,
	logger zerolog.Logger,
	im *store.Config,
	cluster *store.ClusterState,
	stores Stores,
	work Work,
) (acknowledge bool) {
	buffer, err := store.ConvertToGRPCWarmNodePoolBuffer(cluster.WarmNodePoolBuffer)
	if err != nil {
		logger.Err(err).Msg("Failed to unmarshal the warm nodepool buffer")
		return false
	}

	// The result may arrive before the task was moved to in progress.
	var key string
	for k, e := range buffer {
		if e.GetTask().GetId() == work.TaskID {
			key = k
			break
		}
	}
	e := buffer[key]

	// Terraformer works on the VMs stage of the task, and ansibler on the preparation stage.
	stage := nodePoolBufferTaskStage(e.GetTask().GetTask())
	worker := store.Terraformer
	if stage == infraStagePreparation {
		worker = store.Ansibler
	}

	var (
		// No entry runs the task: a late result of a task the buffer is done with.
		unknownTask = e == nil
		// The task failed before, so its late results are ignored.
		alreadyFailed = e.GetTask().GetStatus() == spec.Workflow_ERROR
		// The result is of another stage than the one the task is at.
		otherStage = work.TaskStage != stage || work.Stage != worker
	)
	if unknownTask || alreadyFailed || otherStage {
		logger.Warn().Msg("Received task for cluster does not match, ignoring.")
		return true
	}

	taskDescription := e.Task.Description
	if err := work.Result.Error; err != nil {
		logger.Warn().Msgf("Nodepool buffer task %q failed: %s", work.TaskID, err.Description)
		PopulateTaskErrorCounters(e.Task.Task, &cluster.Counters)
		e.Fail(err.Description)
	} else {
		current, err := store.ConvertToGRPCClusters(cluster.Current)
		if err != nil {
			logger.Err(err).Msg("Failed to unmarshal the current state")
			return false
		}
		logger.Info().Msgf("Nodepool buffer task %q finished", work.TaskID)
		if err := completeNodePoolBufferTask(buffer, key, current, work.Result); err != nil {
			logger.Err(err).Msgf("Failed to consume the result of nodepool buffer task %q", work.TaskID)
			e.Fail(err.Error())
		}
	}

	// With no task of its own in flight, the cluster shows the failure, as it does for a failed task.
	if e.GetTask().GetStatus() == spec.Workflow_ERROR && cluster.InFlight == nil {
		if len(cluster.State.Previous) >= PreviouslyCachedWorkflowResults {
			cluster.State.Previous = cluster.State.Previous[1:]
		}
		cluster.State.Previous = append(cluster.State.Previous, store.FinishedWorkflow{
			Status:          spec.Workflow_ERROR.String(),
			Stage:           worker,
			TaskDescription: taskDescription,
			Timestamp:       time.Now().UTC().Format(time.RFC3339),
		})
		cluster.State.Status = spec.Workflow_ERROR.String()
		cluster.State.Description = e.Task.Description
	}

	if cluster.WarmNodePoolBuffer, err = store.ConvertFromGRPCWarmNodePoolBuffer(buffer); err != nil {
		logger.Err(err).Msg("Failed to marshal the warm nodepool buffer")
		return false
	}
	if err := stores.store.UpdateConfig(ctx, im); err != nil {
		if errors.Is(err, store.ErrNotFoundOrDirty) {
			logger.Warn().Msg("Failed to update InputManifest, dirty write")
		} else {
			logger.Err(err).Msg("Failed to update InputManifest")
		}
		return false
	}
	// A task waiting for the buffer keeps its manifest in Pending.
	if im.Manifest.State == manifest.Pending.String() {
		stores.wakePending(im.Name)
	}
	return true
}

// completeNodePoolBufferTask updates the entry with the successful result of its task: built VMs go on to be
// prepared, prepared nodes become built, and destroyed nodes are dropped from the entry.
func completeNodePoolBufferTask(buffer map[string]*spec.InfraNodePool, key string, current *spec.Clusters, result *spec.TaskResult) error {
	e := buffer[key]
	// Worked on a copy, so a result that fails to be consumed leaves the task of the entry as it was.
	task := proto.Clone(e.Task.GetTask()).(*spec.Task)
	update := task.GetUpdate()

	switch update.GetDelta().(type) {
	// The VMs are built: the same task goes on to prepare them.
	case *spec.Update_TfAddK8SNodes, *spec.Update_TfAddLoadBalancerNodes:
		built, ok := result.GetResult().(*spec.TaskResult_Update)
		if !ok {
			return errors.New("the result of the build carries no built nodes")
		}
		if err := task.ConsumeUpdateResult(built); err != nil {
			return err
		}
		e.Task.Task = task
		e.Task.Status = spec.Workflow_WAIT_FOR_PICKUP
		return nil

	// The nodes are prepared: they move from Building to Built.
	case *spec.Update_AddedK8SNodes_, *spec.Update_AddedLoadBalancerNodes_:
		state, err := task.MutableClusters()
		if err != nil {
			return err
		}
		nps := state.NodePoolsForCluster(e.ClusterId)
		if nps == nil {
			return fmt.Errorf("the cluster %q of the prepared nodes is not part of the state of the task", e.ClusterId)
		}

		// Nodes built before with another preparation than the one these were prepared with are destroyed.
		if update.GetAddedK8SNodes() != nil {
			preparationChanged := !proto.Equal(e.Preparation, e.Task.GetPreparation())
			if preparationChanged {
				e.Destroyable = append(e.Destroyable, e.Built...)
				e.Built = nil
			}
			e.Preparation = e.Task.GetPreparation()
		}

		prepared := nodepools.FindByName(e.Nodepool.Name, *nps)
		for _, n := range prepared.GetNodes() {
			if i := slices.IndexFunc(e.Building, func(b *spec.Node) bool { return b.Name == n.Name }); i >= 0 {
				e.Building = slices.Delete(e.Building, i, i+1)
				e.Built = append(e.Built, proto.Clone(n).(*spec.Node))
			}
		}

	// The nodes, or the whole nodepool, are destroyed.
	case *spec.Update_DeletedK8SNodes_, *spec.Update_DeletedLoadBalancerNodes_:
		destroysWholeNodePool, destroyedNodes := update.DeletedNodes()
		if !destroysWholeNodePool {
			e.Destroyable = slices.DeleteFunc(e.Destroyable, func(n *spec.Node) bool { return slices.Contains(destroyedNodes, n.Name) })
			break
		}

		// The common infrastructure stays while another nodepool of the cluster uses it, including
		// those whose common infrastructure is still being created.
		var covering []*spec.NodePool
		if own := current.NodePoolsForCluster(e.ClusterId); own != nil {
			covering = nodepools.Dynamic(*own)
		}
		for other, o := range buffer {
			if other == key || o.ClusterId != e.ClusterId {
				continue
			}
			switch o.Phase {
			// A joined nodepool is counted from the current state already, and a removing one has no VMs left.
			case phaseJoined, phaseRemoving:
				continue
			}
			covering = append(covering, o.Nodepool)
		}

		// The VMs are gone. Whether no other nodepool uses its common infrastructure any more.
		lastUserOfCommonInfra := extofu.NeedsCommonInfra(covering, e.Nodepool)
		if lastUserOfCommonInfra {
			// Its common infrastructure is left, which an InFlight task removes next.
			if err := transitionNodePoolPhase(e, nodePoolDestroyed); err != nil {
				return err
			}
			e.Destroyable = nil
		} else {
			// Other nodepools still use it, or it has none: nothing is left to track.
			delete(buffer, key)
			return nil
		}
	}

	// The task is done.
	e.Task = nil
	if e.NothingLeftToTrack() {
		delete(buffer, key)
	}
	return nil
}

func (s Stores) wakePending(name string) {
	if s.wake != nil {
		s.wake(name)
	}
}

func processTaskWithError(
	ctx context.Context,
	logger zerolog.Logger,
	im *store.Config,
	stores Stores,
	work Work,
	refused bool,
) (acknowledge bool) {
	logger.
		Error().
		Msgf("Task resulted in an error during the current stage: %s", work.Result.Error.Description)

	var (
		cluster = im.Clusters[work.Cluster]
		stage   = cluster.InFlight.Pipeline[cluster.InFlight.CurrentStage]

		isErrorPartial = work.Result.Error.Kind == spec.TaskResult_Error_PARTIAL
		isStageWarn    = stage.Description.ErrorLevel == spec.ErrorLevel_ERROR_WARN.String()
	)

	{
		isInError := cluster.State.Status == spec.Workflow_ERROR.String()
		if !isInError {
			// Populate counters only on tasks that are about to be set to Errored.
			inFlight, err := store.ConvertToGRPCTaskEvent(cluster.InFlight)
			if err == nil {
				PopulateTaskErrorCounters(inFlight.Task, &cluster.Counters)
			}

			// nolint
			inFlight = nil
		}
	}

	// About to advance a failed task.
	// Store the result in the previously finished workflows.
	previous := store.FinishedWorkflow{
		Status:          spec.Workflow_ERROR.String(),
		TaskDescription: cluster.State.Description,
		Timestamp:       time.Now().UTC().Format(time.RFC3339),
		Stage:           cluster.InFlight.Pipeline[cluster.InFlight.CurrentStage].Kind,
	}
	if len(cluster.State.Previous) >= PreviouslyCachedWorkflowResults {
		cluster.State.Previous = cluster.State.Previous[1:]
	}
	cluster.State.Previous = append(cluster.State.Previous, previous)

	cluster.State.Status = spec.Workflow_ERROR.String()
	cluster.State.Description = work.Result.Error.Description

	if isErrorPartial {
		if err := propagateResult(logger, cluster, work.Result); err != nil {
			if work.Stage == store.Terraformer {
				return retryRefusedStage(ctx, logger, im, cluster, stores, err)
			}
			refused = true
			cluster.State.Description += "\n" + fmt.Sprintf("refused to merge the result of the stage: %v", err)
		}
	}

	// A refused result stops the task even on a WARN stage, as advancing would commit a state without its changes.
	if isStageWarn && !refused {
		if err := advanceToNextStage(logger, cluster); err != nil {
			// Parsing of the database representation shouldn't fail, there has to
			// be some kind of malformed or corrupted data, thus don't acknowledge the
			// received message, halting the workflow.
			acknowledge = false
			return
		}
	}

	if err := stores.store.UpdateConfig(ctx, im); err != nil {
		if errors.Is(err, store.ErrNotFoundOrDirty) {
			logger.Warn().Msg("Failed to update InputManifest, dirty write")
		} else {
			logger.Err(err).Msg("Failed to update InputManifest")
		}
		acknowledge = false
		return
	}

	logger.Info().Msg("Successfully processed task that ended up in error.")
	acknowledge = true
	return
}

// retryRefusedStage reschedules the refused terraformer stage under a new id, as the manager knows
// the infrastructure it changed only from a merged result. Returns whether to acknowledge.
func retryRefusedStage(ctx context.Context, logger zerolog.Logger, im *store.Config, cluster *store.ClusterState, stores Stores, refusal error) bool {
	id := uuid.New().String()
	logger.Warn().Msgf("Retrying task %q under new ID %q, its result was refused: %v", cluster.InFlight.Id, id, refusal)

	cluster.InFlight.Id = id
	cluster.State = store.Workflow{
		Status:            spec.Workflow_WAIT_FOR_PICKUP.String(),
		Previous:          slices.Clone(cluster.State.Previous),
		TicksUntilRefresh: TicksForInfrastructureRefresh,
	}
	if err := stores.store.UpdateConfig(ctx, im); err != nil {
		if errors.Is(err, store.ErrNotFoundOrDirty) {
			logger.Warn().Msg("Failed to update InputManifest, dirty write")
		} else {
			logger.Err(err).Msg("Failed to update InputManifest")
		}
		return false
	}
	return true
}

func advanceToNextStage(logger zerolog.Logger, state *store.ClusterState) error {
	state.InFlight.CurrentStage += 1

	if int(state.InFlight.CurrentStage) < len(state.InFlight.Pipeline) {
		logger.
			Info().
			Msgf("Advancing task to the next stage %s", state.InFlight.Pipeline[state.InFlight.CurrentStage].Kind)

		state.State.Status = spec.Workflow_WAIT_FOR_PICKUP.String()
		state.State.Description = state.InFlight.Pipeline[state.InFlight.CurrentStage].Description.About
		return nil
	}

	if err := propagateInFlightState(state); err != nil {
		return err
	}

	state.InFlight = state.InFlight.LowerPriority
	state.State.Status = spec.Workflow_DONE.String()
	state.State.Description = ""

	logger.Info().Msg("Task successfully finished moving to DONE")
	return nil
}

func propagateResult(logger zerolog.Logger, cluster *store.ClusterState, result *spec.TaskResult) error {
	inFlight, err := store.ConvertToGRPCTaskEvent(cluster.InFlight)
	if err != nil {
		logger.Err(err).Msg("Failed to unmarshal database representation")
		return err
	}

	switch result := result.Result.(type) {
	case *spec.TaskResult_Update:
		metrics.TaskUpdateResultCounter.Inc()
		logger.Debug().Msg("Received [Update] as a result for the task")
		if err := inFlight.Task.ConsumeUpdateResult(result); err != nil {
			logger.
				Warn().
				Msgf("Failed to consume update result: %v", err)
			return err
		}
	case *spec.TaskResult_Clear:
		metrics.TaskClearResultCounter.Inc()
		logger.Debug().Msg("Received [Clear] as a result for the task")
		if err := inFlight.Task.ConsumeClearResult(result); err != nil {
			logger.
				Warn().
				Msgf("Failed to consume clear result: %v", err)
			return err
		}
	case *spec.TaskResult_None_:
		metrics.TaskNoneResultCounter.Inc()
		logger.Debug().Msg("Received [None] as a result for the task, no work to be done.")
	default:
		metrics.TaskUnknownResultCounter.Inc()
		logger.Warn().Msgf("Received message with unknown result type %T, ignoring", result)
	}

	cluster.InFlight, err = store.ConvertFromGRPCTaskEvent(inFlight)
	if err != nil {
		logger.Err(err).Msg("Failed to marshal grpc representation to database")
		return err
	}

	return nil
}

// propagateInFlightState commits the finished InFlight task into the current state and the buffer.
func propagateInFlightState(state *store.ClusterState) error {
	task, err := store.ConvertToGRPCTask(state.InFlight.Task)
	if err != nil {
		return err
	}
	// The state the task ends with.
	taskState, err := task.MutableClusters()
	if err != nil {
		return err
	}
	current, err := store.ConvertToGRPCClusters(state.Current)
	if err != nil {
		return err
	}
	buffer, err := store.ConvertToGRPCWarmNodePoolBuffer(state.WarmNodePoolBuffer)
	if err != nil {
		return err
	}

	PopulateTaskSuccessCounters(task, &state.Counters)

	if scheduledInFront := state.InFlight.LowerPriority != nil; scheduledInFront {
		// It commits only what it removed: into the current state, and into the state of each
		// task behind it, which keeps its own changes.
		commitIntoBuffer(buffer, task, taskState, false)
		removed := removedBy(task)
		for behind := state.InFlight.LowerPriority; behind != nil; behind = behind.LowerPriority {
			behindTask, err := store.ConvertToGRPCTask(behind.Task)
			if err != nil {
				return err
			}
			behindState, err := behindTask.MutableClusters()
			if err != nil {
				return err
			}

			removed.removeFrom(behindState)
			behindTask.ReplaceClusters(behindState)

			if behind.Task, err = store.ConvertFromGRPCTask(behindTask); err != nil {
				return err
			}
		}
		removed.removeFrom(current)
	} else {
		// Its state replaces the current state, without the buffer's nodepools it only carried.
		withoutCarriedNodePools(taskState, current, task.GetUpdate())
		commitIntoBuffer(buffer, task, taskState, true)
		current = taskState
	}

	if state.WarmNodePoolBuffer, err = store.ConvertFromGRPCWarmNodePoolBuffer(buffer); err != nil {
		return err
	}
	state.Current, err = store.ConvertFromGRPCClusters(current)
	return err
}

// commitIntoBuffer updates the buffer for the committed task: the VMs it left to the buffer become
// destroyable, and the nodepools it removed, joined or registered move on to their next phase.
func commitIntoBuffer(buffer map[string]*spec.InfraNodePool, task *spec.Task, current *spec.Clusters, replacedCurrent bool) {
	removed := removedBy(task)
	addedCluster, addedNodePool := task.GetUpdate().AddedNodePool()

	for key, e := range buffer {
		var (
			name                 = e.GetNodepool().GetName()
			wholeNodePoolRemoved = removed.removes(e.ClusterId, name, "")
			vmsLeftToBuffer      = removed.leavesVMsToBuffer[e.ClusterId]
			isRemoved            = func(n *spec.Node) bool { return removed.removes(e.ClusterId, name, n.Name) }
		)

		switch {
		// Nothing of the nodepool is left: the task destroyed it, or it only waited for its common infrastructure to go.
		case wholeNodePoolRemoved && (e.Phase == phaseRemoving || !vmsLeftToBuffer):
			delete(buffer, key)
			continue
		// The task only took the nodes out of use: the buffer destroys their VMs next.
		case vmsLeftToBuffer:
			var stillLeaving []*spec.Node
			for _, n := range e.Leaving {
				if isRemoved(n) {
					e.Destroyable = append(e.Destroyable, n)
				} else {
					stillLeaving = append(stillLeaving, n)
				}
			}
			e.Leaving = stillLeaving
			if wholeNodePoolRemoved {
				if err := transitionNodePoolPhase(e, nodePoolDrainCommitted); err != nil {
					log.Error().Err(err).Msg("Skipping a transition of the warm nodepool buffer")
				}
			}
		// The task destroyed the nodes itself.
		default:
			e.Leaving = slices.DeleteFunc(e.Leaving, isRemoved)
		}

		// When the task's state replaced the current state, the entry follows what is in it now.
		if replacedCurrent {
			committedNodePools := current.NodePoolsForCluster(e.ClusterId)
			if committedNodePools == nil {
				// The task removed the cluster, along with its infrastructure.
				delete(buffer, key)
				continue
			}
			if committed := nodepools.FindByName(name, *committedNodePools); committed != nil {
				if err := transitionNodePoolPhase(e, nodePoolJoined); err != nil {
					log.Error().Err(err).Msg("Skipping a transition of the warm nodepool buffer")
				}

				// Nodes now in the cluster are no longer the buffer's to join or to destroy; a rollback
				// can join back a node already handed over for destruction.
				inCluster := nodepools.NodeNames(committed.Nodes)
				isInCluster := func(n *spec.Node) bool { return slices.Contains(inCluster, n.Name) }

				e.Built = slices.DeleteFunc(e.Built, isInCluster)
				e.Destroyable = slices.DeleteFunc(e.Destroyable, isInCluster)
			}
		}

		// A nodepool the task added that isn't in the cluster yet now has its common infrastructure.
		addedByTask := e.ClusterId == addedCluster && name == addedNodePool
		alreadyJoined := e.Phase == phaseJoined
		if addedByTask && !alreadyJoined {
			if err := transitionNodePoolPhase(e, nodePoolInfraAdded); err != nil {
				log.Error().Err(err).Msg("Skipping a transition of the warm nodepool buffer")
			}
		}

		if e.NothingLeftToTrack() {
			delete(buffer, key)
		}
	}
}

// LBNodePoolCounterKey is the key of a loadbalancer nodepool in [store.Counters],
// as nodepool names are only unique within a single loadbalancer.
func LBNodePoolCounterKey(handle, nodepool string) string { return handle + "/" + nodepool }

func initCounters(counters *store.Counters) {
	if counters.K8sAutoscaledNodePoolScaleUpFailed == nil {
		counters.K8sAutoscaledNodePoolScaleUpFailed = make(map[string]int64)
	}
	if counters.K8sNodePoolConsecutiveAddNodesFailures == nil {
		counters.K8sNodePoolConsecutiveAddNodesFailures = make(map[string]int64)
	}
	if counters.LbNodePoolConsecutiveAddNodesFailures == nil {
		counters.LbNodePoolConsecutiveAddNodesFailures = make(map[string]int64)
	}
}

// Populates counters after encountering any error during the execution of the task.
func PopulateTaskErrorCounters(task *spec.Task, counters *store.Counters) {
	update := task.GetUpdate()
	if update == nil {
		return
	}

	initCounters(counters)

	// Failed in terraformer.
	if addk8s := update.GetTfAddK8SNodes(); addk8s != nil {
		switch kind := addk8s.Kind.(type) {
		case *spec.Update_TerraformerAddK8SNodes_Existing_:
			np := nodepools.FindByName(kind.Existing.Nodepool, update.State.K8S.ClusterInfo.NodePools)
			if nodepools.IsAutoscaled(np) && len(kind.Existing.Nodes) > 0 {
				counters.K8sAutoscaledNodePoolScaleUpFailed[kind.Existing.Nodepool] += 1
			}
			if len(kind.Existing.Nodes) > 0 {
				counters.K8sNodePoolConsecutiveAddNodesFailures[kind.Existing.Nodepool] += 1
			}
		case *spec.Update_TerraformerAddK8SNodes_New_:
			counters.K8sNodePoolConsecutiveAddNodesFailures[kind.New.GetNodepool().GetName()] += 1
		}
	}

	// Failed somewhere after terraformer.
	if addk8s := update.GetAddedK8SNodes(); addk8s != nil {
		np := nodepools.FindByName(addk8s.Nodepool, update.State.K8S.ClusterInfo.NodePools)
		if nodepools.IsAutoscaled(np) && len(addk8s.Nodes) > 0 {
			counters.K8sAutoscaledNodePoolScaleUpFailed[addk8s.Nodepool] += 1
		}
		if len(addk8s.Nodes) > 0 {
			counters.K8sNodePoolConsecutiveAddNodesFailures[addk8s.Nodepool] += 1
		}
	}

	// Loadbalancer nodes failed in terraformer.
	if addlb := update.GetTfAddLoadBalancerNodes(); addlb != nil {
		switch kind := addlb.Kind.(type) {
		case *spec.Update_TerraformerAddLoadBalancerNodes_Existing_:
			if len(kind.Existing.Nodes) > 0 {
				counters.LbNodePoolConsecutiveAddNodesFailures[LBNodePoolCounterKey(addlb.Handle, kind.Existing.Nodepool)] += 1
			}
		case *spec.Update_TerraformerAddLoadBalancerNodes_New_:
			counters.LbNodePoolConsecutiveAddNodesFailures[LBNodePoolCounterKey(addlb.Handle, kind.New.GetNodepool().GetName())] += 1
		}
	}

	// Loadbalancer nodes failed somewhere after terraformer.
	if addlb := update.GetAddedLoadBalancerNodes(); addlb != nil && len(addlb.Nodes) > 0 {
		counters.LbNodePoolConsecutiveAddNodesFailures[LBNodePoolCounterKey(addlb.Handle, addlb.NodePool)] += 1
	}
}

// Populates counters after no error has been encountered during the execution of the
// task and the task has completed its pipeline.
func PopulateTaskSuccessCounters(task *spec.Task, counters *store.Counters) {
	update := task.GetUpdate()
	if update == nil {
		return
	}

	if addk8s := update.GetAddedK8SNodes(); addk8s != nil {
		delete(counters.K8sAutoscaledNodePoolScaleUpFailed, addk8s.Nodepool)
		delete(counters.K8sNodePoolConsecutiveAddNodesFailures, addk8s.Nodepool)
	}

	if addlb := update.GetAddedLoadBalancerNodes(); addlb != nil {
		delete(counters.LbNodePoolConsecutiveAddNodesFailures, LBNodePoolCounterKey(addlb.Handle, addlb.NodePool))
	}

	if del := update.GetDeletedK8SNodes(); del != nil {
		switch kind := del.Kind.(type) {
		case *spec.Update_DeletedK8SNodes_Whole:
			delete(counters.K8sAutoscaledNodePoolScaleUpFailed, kind.Whole.Nodepool.Name)
			delete(counters.K8sNodePoolConsecutiveAddNodesFailures, kind.Whole.Nodepool.Name)
		}
	}

	if del := update.GetDeletedLoadBalancerNodes(); del != nil {
		if whole := del.GetWhole(); whole != nil {
			delete(counters.LbNodePoolConsecutiveAddNodesFailures, LBNodePoolCounterKey(del.Handle, whole.GetNodepool().GetName()))
		}
	}

	if changed := update.GetTfMoveNodePoolFromAutoscaled(); changed != nil {
		delete(counters.K8sAutoscaledNodePoolScaleUpFailed, changed.Nodepool)
	}
	if changed := update.GetMovedNodePoolFromAutoscaled(); changed != nil {
		delete(counters.K8sAutoscaledNodePoolScaleUpFailed, changed.Nodepool)
	}
}
