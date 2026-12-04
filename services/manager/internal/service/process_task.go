package service

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/berops/claudie/api/manifest"
	"github.com/berops/claudie/internal/loggerutils"
	"github.com/berops/claudie/internal/nodepools"
	"github.com/berops/claudie/proto/pb/spec"
	"github.com/berops/claudie/services/manager/internal/service/metrics"
	"github.com/berops/claudie/services/manager/internal/store"
	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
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
		// wake asks the Pending watcher to run soon; nil does nothing.
		wake func()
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
		acknowledge = processInfraTask(ctx, logger, im, cluster, stores, work)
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

	if err := work.Result.Error; err != nil {
		acknowledge = processTaskWithError(ctx, logger, im, stores, work)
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

	if err := propagateResult(logger, cluster, work.Result); err != nil {
		// Propagating the result failed for unknown reasons, could be due
		// to malformed message or simply invalid message changes that the
		// manager refuses to merge. How to proceed here is to acknowledge
		// the 'bad' message, but without any advancing to the next stage
		// or persisting the changes, and let manager reconciliation take
		// over the changes again by rescheduling the same 'task' but under
		// new ID.
		//
		// Once rescheduled under a new ID, possible re-delivery of the old
		// message will be discarded as guarded by the above [work.TaskID]
		// check, and won't be considered for the newly rescheduled task
		// under the new ID.
		//
		// Also re-scheduling under a new UUID is necessary to avoid
		// catching duplicate messages within NATS itself.

		newUUID := uuid.New().String()

		logger.
			Warn().
			Msgf(
				"Rescheduling task %q, scheduling under new ID %q, due to failed result propagation of received message: %v",
				cluster.InFlight.Id,
				newUUID,
				err,
			)

		cluster.InFlight.Id = newUUID
		cluster.State = store.Workflow{
			Status:   spec.Workflow_WAIT_FOR_PICKUP.String(),
			Previous: slices.Clone(cluster.State.Previous),
			// A scheduled task will reset the number of ticks for the infrastructure reset.
			TicksUntilRefresh: TicksForInfrastructureRefresh,
		}

		if err := stores.store.UpdateConfig(ctx, im); err != nil {
			// In both cases, retry processing the message.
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
			Msgf("Successfully rescheduled task under new ID %q", newUUID)

		// If the Ack messge fails here the task was rescheduling under a new ID thus processing
		// the result again, will be discarded before reaching any processing of the message.
		acknowledge = true
		metrics.NatsMsgsAcknowledged.Inc()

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

// processInfraTask records the result of a task of the buffer of the cluster, ignoring results
// of tasks no longer worked on.
func processInfraTask(
	ctx context.Context,
	logger zerolog.Logger,
	im *store.Config,
	cluster *store.ClusterState,
	stores Stores,
	work Work,
) (acknowledge bool) {
	buffer, err := store.ConvertToGRPCInfraCommandBuffer(cluster.InfraCommandBuffer)
	if err != nil {
		logger.Err(err).Msg("Failed to unmarshal the infra command buffer")
		return false
	}

	// The result may arrive before the task was moved to in progress.
	key, ok := infraTaskOf(buffer, work.TaskID)
	if !ok || work.TaskStage != 0 || work.Stage != store.Terraformer || buffer[key].Task.Status == spec.Workflow_ERROR {
		logger.Warn().Msg("Received task for cluster does not match, ignoring.")
		return true
	}

	if err := work.Result.Error; err != nil {
		logger.Warn().Msgf("Infra task %q failed: %s", work.TaskID, err.Description)
		PopulateTaskErrorCounters(buffer[key].Task.Task, &cluster.Counters)
		failInfraTask(buffer, key, err.Description)
	} else {
		current, err := store.ConvertToGRPCClusters(cluster.Current)
		if err != nil {
			logger.Err(err).Msg("Failed to unmarshal the current state")
			return false
		}
		logger.Info().Msgf("Infra task %q finished", work.TaskID)
		if err := completeInfraTask(buffer, key, current, work.Result); err != nil {
			logger.Err(err).Msgf("Failed to consume the result of infra task %q", work.TaskID)
			failInfraTask(buffer, key, err.Error())
		}
	}

	if cluster.InfraCommandBuffer, err = store.ConvertFromGRPCInfraCommandBuffer(buffer); err != nil {
		logger.Err(err).Msg("Failed to marshal the infra command buffer")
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
		stores.wakePending()
	}
	return true
}

func (s Stores) wakePending() {
	if s.wake != nil {
		s.wake()
	}
}

func processTaskWithError(
	ctx context.Context,
	logger zerolog.Logger,
	im *store.Config,
	stores Stores,
	work Work,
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
			// Propagating the result failed for unknown reasons, could be due
			// to malformed message or simply invalid message changes that the
			// manager refuses to merge. How to proceed here is to acknowledge
			// the 'bad' message, but without any advancing to the next stage
			// or persisting the changes, and let manager reconciliation take
			// over the changes again by rescheduling the same 'task' but under
			// new ID.
			//
			// Once rescheduled under a new ID, possible re-delivery of the old
			// message will be discarded as guarded by the above [work.TaskID]
			// check in the [ProcessTask] function, and won't be considered for
			// the newly rescheduled task under the new ID.
			//
			// Also re-scheduling under a new UUID is necessary to avoid
			// catching duplicate messages within NATS itself.

			newUUID := uuid.New().String()

			logger.
				Warn().
				Msgf(
					"Rescheduling task %q, scheduling under new ID %q, due to failed result propagation of received message: %v",
					cluster.InFlight.Id,
					newUUID,
					err,
				)

			cluster.InFlight.Id = newUUID
			cluster.State = store.Workflow{
				Status:   spec.Workflow_WAIT_FOR_PICKUP.String(),
				Previous: slices.Clone(cluster.State.Previous),
				// A scheduled task will reset the number of ticks for the infrastructure reset.
				TicksUntilRefresh: TicksForInfrastructureRefresh,
			}

			if err := stores.store.UpdateConfig(ctx, im); err != nil {
				// In both cases, retry processing the message.
				if errors.Is(err, store.ErrNotFoundOrDirty) {
					logger.Warn().Msg("Failed to update InputManifest, dirty write")
				} else {
					logger.Err(err).Msg("Failed to update InputManifest")
				}
				acknowledge = false
				return
			}

			logger.
				Info().
				Msgf("Successfully rescheduled task under new ID %q", newUUID)

			// If the Ack messge fails here the task was rescheduling under a new ID thus processing
			// the result again, will be discarded before reaching any processing of the message.
			acknowledge = true
			return
		}
	}

	if isStageWarn {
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

func propagateInFlightState(state *store.ClusterState) error {
	t, err := store.ConvertToGRPCTask(state.InFlight.Task)
	if err != nil {
		return err
	}

	s, err := t.MutableClusters()
	if err != nil {
		return err
	}

	PopulateTaskSuccessCounters(t, &state.Counters)

	buffer, err := store.ConvertToGRPCInfraCommandBuffer(state.InfraCommandBuffer)
	if err != nil {
		return err
	}
	committed, err := store.ConvertToGRPCClusters(state.Current)
	if err != nil {
		return err
	}

	inFront := state.InFlight.LowerPriority != nil
	if !inFront {
		withoutCarriedNodePools(s, committed, t.GetUpdate())
	}
	releaseCommitted(buffer, t, s, !inFront)
	if state.InfraCommandBuffer, err = store.ConvertFromGRPCInfraCommandBuffer(buffer); err != nil {
		return err
	}

	// A task scheduled in front of others commits only what it removed, into the current
	// state and into the state of each task behind it, which keeps its own changes.
	if inFront {
		removed := removedBy(t)
		for te := state.InFlight.LowerPriority; te != nil; te = te.LowerPriority {
			if err := rebaseOnRemoval(te, removed); err != nil {
				return err
			}
		}
		removed.removeFrom(committed)
		if state.Current, err = store.ConvertFromGRPCClusters(committed); err != nil {
			return err
		}
		return nil
	}

	cs, err := store.ConvertFromGRPCClusters(s)
	if err != nil {
		return err
	}

	state.Current = cs
	return nil
}

// rebaseOnRemoval removes from the state of the task what a task scheduled in front of it removed.
func rebaseOnRemoval(te *store.TaskEvent, removed removal) error {
	task, err := store.ConvertToGRPCTask(te.Task)
	if err != nil {
		return err
	}
	clusters, err := task.MutableClusters()
	if err != nil {
		return err
	}
	removed.removeFrom(clusters)
	task.ReplaceClusters(clusters)
	if te.Task, err = store.ConvertFromGRPCTask(task); err != nil {
		return err
	}
	return nil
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
