package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/berops/claudie/api/manifest"
	"github.com/berops/claudie/internal/loggerutils"
	"github.com/berops/claudie/internal/natsutils"
	"github.com/berops/claudie/internal/nodepools"
	"github.com/berops/claudie/proto/pb/spec"
	"github.com/berops/claudie/services/manager/internal/service/metrics"
	"github.com/berops/claudie/services/manager/internal/store"
	"github.com/nats-io/nats.go"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	// PendingTick represents the interval at which each manifest state is checked
	// while in the [manifest.Pending] state.
	PendingTick = 20 * time.Second

	// Tick represents the interval at which each manifest state is checked while
	// in the [manifest.Pending] state.
	Tick = 1 * time.Second

	// PendingMinInterval is the least time between two runs of the Pending watcher,
	// however often it is woken.
	PendingMinInterval = 2 * time.Second
)

func (s *Service) WatchForScheduledDocuments(ctx context.Context) error {
	cfgs, err := s.store.ListConfigs(ctx, &store.ListFilter{ManifestState: []string{manifest.Scheduled.String()}})
	if err != nil {
		return err
	}

	for _, scheduled := range cfgs {
		logger := loggerutils.WithProjectName(scheduled.Name)

		var clustersDone int
		var anyError bool

	clusters:
		for cluster, state := range scheduled.Clusters {
			buffer, err := store.ConvertToGRPCWarmNodePoolBuffer(state.WarmNodePoolBuffer)
			if err != nil {
				logger.Err(err).Msgf("Failed to unmarshal the warm nodepool buffer of cluster %q", cluster)
				continue clusters
			}

			current, err := store.ConvertToGRPCClusters(state.Current)
			if err != nil {
				logger.Err(err).Msgf("Failed to unmarshal the current state of cluster %q", cluster)
				continue clusters
			}

			saveBuffer := func() error {
				if state.WarmNodePoolBuffer, err = store.ConvertFromGRPCWarmNodePoolBuffer(buffer); err != nil {
					return err
				}
				return s.store.UpdateConfig(ctx, scheduled)
			}
			if s.publishNodePoolBufferTasks(ctx, scheduled.Name, cluster, current, buffer, saveBuffer) {
				if err := saveBuffer(); err != nil {
					logger.Err(err).Msgf("Failed to move published nodepool buffer tasks of cluster %q to InProgress", cluster)
				}
				break clusters
			}

			// The buffer works on its tasks across the rounds, which end with the InFlight tasks.
			anyError = anyError || hasNodePoolBufferTaskIn(buffer, spec.Workflow_ERROR)

			// A cluster in error counts as done, as no further work is done with it. Tasks of the buffer
			// whose publishing failed keep it from being done, so that publishing them is retried.
			if status := state.State.Status; status == spec.Workflow_DONE.String() || status == spec.Workflow_ERROR.String() {
				if !hasNodePoolBufferTaskIn(buffer, spec.Workflow_WAIT_FOR_PICKUP) {
					clustersDone++
				}
				anyError = anyError || status == spec.Workflow_ERROR.String()
				continue clusters
			}

			event := state.InFlight

			noWork := event == nil
			noWork = noWork || len(event.Pipeline) < 1
			noWork = noWork || (int(event.CurrentStage) > len(event.Pipeline))
			if noWork {
				logger.Info().Msgf("Nothing to be worked on for cluster %q, considering as done", cluster)

				state.InFlight = nil
				state.State.Status = spec.Workflow_DONE.String()
				state.State.Description = ""

				if err := s.store.UpdateConfig(ctx, scheduled); err != nil {
					if errors.Is(err, store.ErrNotFoundOrDirty) {
						logger.Debug().Msgf("Failed to move cluster %q with missing state to Done, dirty write", cluster)
						break clusters
					}
					logger.Err(err).Msgf("Failed to move cluster %q with missing state to Done", cluster)
					continue clusters
				}

				// We break here as the config version was updated thus subsequent changes
				// will error out anyways. Try again on next run.
				break clusters
			}

			pipeline, err := store.ConvertToGRPCStages(event.Pipeline)
			if err != nil {
				logger.Err(err).Msgf("Failed to unmarshal the pipeline for task %q from cluster %q", event.Id, cluster)
				continue clusters
			}

			switch state.State.Status {
			case spec.Workflow_WAIT_FOR_PICKUP.String():
				msg, msgDescription, err := messageForStage(
					scheduled.Name,
					cluster,
					event.Id,
					event.Task,
					event.CurrentStage,
					pipeline,
					buffer,
				)
				if err != nil {
					// unexpected but we don't crash the service just ignore and continue.
					logger.Err(err).Msgf("ignoring event %q for cluster %q", event.Id, cluster)
					continue clusters
				}

				logger.Debug().Msgf("Publishing msg %q to subject %q", event.Id, msg.Subject)

				ack, err := s.publisher.PublishMsg(ctx, &msg)
				if err != nil {
					logger.Err(err).Msgf("failed to publish task for cluster %q", cluster)
					// failed to publish the message to the queue, unsure what
					// exactly happened, but we can try with the next cluster.
					//
					// As the message may have been persisted just the response didn't arrive,
					// on the next iteration of the Scheduled Documents we will republish the
					// message and since we have a pretty generous timeout for catching duplicates
					// we should catch that the message was already persisted. If the duplicates
					// timeout expires in the meantime we will reschedule the same task twice
					// which shouldn't pose an issue as they're idemponent.
					continue clusters
				}

				if ack.Duplicate {
					metrics.NatsDuplicateMessagesCounter.Inc()

					// Each message for a specific stage has its own ID for catching duplicates
					// The pattern is [TaskID]-[StageName], thus it's not possible to catch duplicate
					// messages from another stage here and there had to be some network issues.
					logger.
						Warn().
						Msgf("event %q: %q, for cluster %q was submitted more than once but the duplication was caught, will move the task to IN_PROGRESS, assuming the last try failed", event.Id, event.Description, cluster)
				}

				state.State.Status = spec.Workflow_IN_PROGRESS.String()
				state.State.Description = fmt.Sprintf("%s\n- %s", event.Description, msgDescription)

				logger.Debug().Msgf("Moving event %q cluster %q state to InProgress", event.Id, cluster)
				if err := s.store.UpdateConfig(ctx, scheduled); err != nil {
					if errors.Is(err, store.ErrNotFoundOrDirty) {
						logger.Debug().Msgf("Failed to move event %q cluster %q state to InProgress, dirty write", event.Id, cluster)
						break
					}
					logger.Err(err).Msgf("Failed to move event %q cluster %q state to InProgress", event.Id, cluster)
				}

				logger.Info().Msgf("Moved event %q for cluster %q into the work queue %q", event.Id, cluster, msg.Subject)

				metrics.TasksScheduled.Inc()

				// We break here as the config version was updated thus subsequent changes
				// will error out anyways. On the run next changes will be worked on.
				break clusters
			case spec.Workflow_IN_PROGRESS.String():
				// Do nothing as the task is already in the queue.
			default:
				// This should only trigger if either, the databse entry got changed to
				// an unsupported value, or a new state was introduced.
				logger.Error().Msgf("cluster task %q for cluster %q is in unknown state can't proceed", event.Id, cluster)
				continue clusters
			}
		}

		if clustersDone == len(scheduled.Clusters) {
			var newManifestState manifest.State

			if anyError {
				newManifestState = manifest.Error
				logger.Info().Msgf("One of the clusters failed to build successfully, moving manifest to %q state", manifest.Error.String())
			} else {
				newManifestState = manifest.Done
				logger.Info().Msgf("All of the clusters build successfully, moving manifest to %q state", manifest.Done.String())
			}

			ok, err := manifest.ValidStateTransitionString(scheduled.Manifest.State, newManifestState)
			if err != nil || !ok {
				logger.Err(err).Msgf("Cannot transtition from manifest state %q to %q, skipping", scheduled.Manifest.State, newManifestState)
				continue
			}

			scheduled.Manifest.StateTimestamp = time.Now().UTC().Format(time.RFC3339)
			scheduled.Manifest.State = newManifestState.String()
			if err := s.store.UpdateConfig(ctx, scheduled); err != nil {
				if errors.Is(err, store.ErrNotFoundOrDirty) {
					logger.Warn().Msgf("Scheduled Config couldn't be updated due to a Dirty Write")
					continue
				}
				logger.Err(err).Msgf("Failed to update scheduled config, skipping.")
				continue
			}
		}
	}

	return nil
}

// WatchForPendingDocuments reconciles the Pending manifests, only the named ones if any are named.
func (s *Service) WatchForPendingDocuments(ctx context.Context, only ...string) error {
	cfgs, err := s.store.ListConfigs(ctx, &store.ListFilter{ManifestState: []string{manifest.Pending.String()}})
	if err != nil {
		return err
	}
	if len(only) > 0 {
		cfgs = slices.DeleteFunc(cfgs, func(cfg *store.Config) bool { return !slices.Contains(only, cfg.Name) })
	}

	for _, cfg := range cfgs {
		name := cfg.Name
		logger := loggerutils.WithProjectName(name)

		pending, err := store.ConvertToGRPC(cfg)
		if err != nil {
			logger.Err(err).Msgf("Failed to convert from DB representation to Grpc: %q", name)
			continue
		}

		var desiredState map[string]*spec.Clusters
		if err := createDesiredState(pending, &desiredState); err != nil {
			logger.Err(err).Msgf("Failed to create desired state, skipping.")
			continue
		}

		ok, err := manifest.ValidStateTransitionString(pending.Manifest.State.String(), manifest.Scheduled)
		if err != nil || !ok {
			logger.Err(err).Msgf("Cannot transtition from manifest state %q to %q, skipping", pending.Manifest.State, manifest.Scheduled)
			continue
		}

		result := reconciliate(pending, desiredState)

		switch result {
		case Noop:
			logger.Debug().Msg("No task to be worked on, skip updating DB representation")
			continue
		case NotReady:
			logger.Debug().Msgf("manifest is not ready to be scheduled, retrying again later")
		case Reschedule:
			pending.Manifest.State = spec.Manifest_Scheduled
			pending.Manifest.StateTimestamp = timestamppb.New(time.Now().UTC())
			logger.Debug().Msgf("Scheduling for intermediate tasks after which the config will be rescheduled again")
		case NoReschedule:
			logger.Debug().Msgf("Scheduling for tasks after which the config will not be rescheduled again")
			pending.Manifest.State = spec.Manifest_Scheduled
			pending.Manifest.StateTimestamp = timestamppb.New(time.Now().UTC())
			pending.Manifest.LastAppliedChecksum = pending.Manifest.Checksum
		}

		modified, err := store.ConvertFromGRPC(pending)
		if err != nil {
			logger.Err(err).Msgf("failed to convert from Grpc to DB representation: %q", pending.Name)
			continue
		}

		if err := s.store.UpdateConfig(ctx, modified); err != nil {
			if errors.Is(err, store.ErrNotFoundOrDirty) {
				logger.Warn().Msgf("Pending Config couldn't be updated due to a Dirty Write, another retry will start shortly.")
				continue
			}
			logger.Err(err).Msgf("Failed to update pending config, skipping.")
			continue
		}

		switch result {
		case NotReady:
			// do nothing.
		case Reschedule, NoReschedule:
			logger.Info().Msgf("Config has been successfully processed and moved to the %q state", manifest.Scheduled.String())
		}
	}

	return nil
}

func (s *Service) WatchForDoneOrErrorDocuments(ctx context.Context) error {
	cfgs, err := s.store.ListConfigs(ctx, &store.ListFilter{
		ManifestState: []string{
			manifest.Done.String(),
			manifest.Error.String(),
		},
	})
	if err != nil {
		return err
	}

	for _, idle := range cfgs {
		logger := loggerutils.WithProjectName(idle.Name)

		// While reconciliation should be done.
		if !bytes.Equal(idle.Manifest.LastAppliedChecksum, idle.Manifest.Checksum) {
			logger.
				Info().
				Msgf("Moving to %q as changes have been made to the manifest since the last build", manifest.Pending.String())

			ok, err := manifest.ValidStateTransitionString(idle.Manifest.State, manifest.Pending)
			if err != nil || !ok {
				logger.
					Err(err).
					Msgf("Cannot transtition from manifest state %q to %q, skipping", idle.Manifest.State, manifest.Pending)
				continue
			}

			idle.Manifest.State = manifest.Pending.String()
			idle.Manifest.StateTimestamp = time.Now().UTC().Format(time.RFC3339)

			for cluster, state := range idle.Clusters {
				currentEmpty := len(state.Current.K8s) == 0 && len(state.Current.LoadBalancers) == 0
				inFlightEmpty := state.InFlight == nil

				if currentEmpty && inFlightEmpty {
					logger.Debug().Msgf("Deleting cluster %q from database as infrastructure was destroyed", cluster)
					delete(idle.Clusters, cluster)
				}
			}

			if err := s.store.UpdateConfig(ctx, idle); err != nil {
				if errors.Is(err, store.ErrNotFoundOrDirty) {
					logger.Warn().Msgf("Idle Config couldn't be updated due to a Dirty Write, another retry will start shortly.")
					continue
				}
				logger.Err(err).Msgf("Failed to update idle config, skipping.")
				continue
			}

			logger.Info().Msgf("Config has been successfully processed and moved to the %q state", manifest.Pending.String())
			s.wake.add(idle.Name)
			continue
		}

		// When reconciliation ends and the manifest should no longer be reconciliated.
		if idle.Manifest.State == manifest.Done.String() {
			if idle.Manifest.Checksum == nil && idle.Manifest.LastAppliedChecksum == nil {
				if err := s.store.DeleteConfig(ctx, idle.Name, idle.Version); err != nil {
					if errors.Is(err, store.ErrNotFoundOrDirty) {
						logger.Warn().Msgf("Idle Config couldn't be deleted due to a Dirty Write, another retry will start shortly.")
						continue
					}
					logger.Err(err).Msgf("Failed to delete idle config, skipping.")
				}
				continue
			}
		}
	}

	return nil
}

// hasNodePoolBufferTaskIn returns whether any task of the buffer has the passed in status.
func hasNodePoolBufferTaskIn(buffer map[string]*spec.InfraNodePool, status spec.Workflow_Status) bool {
	for _, e := range buffer {
		if e.GetTask().GetStatus() == status {
			return true
		}
	}
	return false
}

// publishNodePoolBufferTasks publishes the tasks of the buffer waiting to be picked up, on the current
// state, and moves them to in progress. Returns whether any task was moved.
func (s *Service) publishNodePoolBufferTasks(ctx context.Context, inputManifestName, cluster string, current *spec.Clusters, buffer map[string]*spec.InfraNodePool, saveBuffer func() error) bool {
	logger := loggerutils.WithProjectAndCluster(inputManifestName, cluster)

	var waiting []string
	for _, key := range slices.Sorted(maps.Keys(buffer)) {
		if buffer[key].GetTask().GetStatus() == spec.Workflow_WAIT_FOR_PICKUP {
			waiting = append(waiting, key)
		}
	}

	// Builds are rebased and their preparation decided, then saved before they are published, so a
	// result consumed before the publish is saved matches what its worker received.
	notRebased := make(map[string]bool)
	var rebased bool
	for _, key := range waiting {
		t := buffer[key].GetTask()
		if nodePoolBufferTaskStage(t.Task) != infraStageVMs {
			continue
		}
		before := proto.Clone(t)
		// Preparing the built nodes keeps the state holding them.
		if err := t.Task.RebaseOn(current); err != nil {
			logger.Err(err).Msgf("Failed to rebase nodepool buffer task %q on the current state", t.Id)
			notRebased[key] = true
			continue
		}
		// Decided now, as what the cluster joins nodes with may change before they are prepared.
		if update := t.Task.GetUpdate(); update.GetTfAddK8SNodes() != nil {
			built := nodepools.FindByName(buffer[key].GetNodepool().GetName(), update.GetState().GetK8S().GetClusterInfo().GetNodePools())
			if built == nil {
				// A nodepool not yet in the cluster is only in the delta of its build.
				built = update.GetTfAddK8SNodes().GetNew().GetNodepool()
			}
			t.Preparation = preparationToJoin(current, built)
		}
		rebased = rebased || !proto.Equal(before, t)
	}
	if rebased {
		if err := saveBuffer(); err != nil {
			logger.Err(err).Msg("Failed to save the rebased nodepool buffer tasks, publishing them next round")
			return false
		}
	}

	var moved bool
	for _, key := range waiting {
		if notRebased[key] {
			continue
		}
		t := buffer[key].GetTask()
		stage := nodePoolBufferTaskStage(t.Task)
		task, err := proto.Marshal(t.Task)
		if err != nil {
			logger.Err(err).Msgf("Failed to marshal nodepool buffer task %q", t.Id)
			continue
		}
		msg, _, err := messageForStage(inputManifestName, cluster, t.Id, task, stage, nodePoolBufferTaskPipeline(t), buffer)
		if err != nil {
			logger.Err(err).Msgf("Ignoring nodepool buffer task %q", t.Id)
			continue
		}
		if _, err := s.publisher.PublishMsg(ctx, &msg); err != nil {
			logger.Err(err).Msgf("Failed to publish nodepool buffer task %q", t.Id)
			continue
		}

		logger.Info().Msgf("Moved nodepool buffer task %q into the work queue %q: %s", t.Id, msg.Subject, t.Description)
		t.Status = spec.Workflow_IN_PROGRESS
		moved = true
	}
	return moved
}

func messageForStage(
	inputManifestName, clusterName, eventID string,
	marshalledTask []byte,
	stage uint32,
	pipeline []*spec.Stage,
	buffer map[string]*spec.InfraNodePool,
) (nats.Msg, string, error) {
	var (
		task         spec.Task
		work         spec.Work
		subject      string
		replySubject string
		description  string
	)

	if err := proto.Unmarshal(marshalledTask, &task); err != nil {
		return nats.Msg{}, "", err
	}

	if update := task.GetUpdate(); update != nil {
		update.BufferedNodes = bufferedInfraToKeep(buffer, &task)
	}

	work.Task = &task

	switch stage := pipeline[stage].GetStageKind().(type) {
	case *spec.Stage_Ansibler:
		b := new(strings.Builder)
		b.WriteString(stage.Ansibler.Description.About)

		for _, pass := range stage.Ansibler.GetSubPasses() {
			r, err := anypb.New(pass)
			if err != nil {
				return nats.Msg{}, "", err
			}
			work.Passes = append(work.Passes, r)
			b.WriteByte('\n')
			fmt.Fprintf(b, "  - %s", pass.Description.About)
		}

		description = b.String()
		subject = natsutils.AnsiblerRequests
		replySubject = natsutils.AnsiblerResponse
	case *spec.Stage_Kuber:
		b := new(strings.Builder)
		b.WriteString(stage.Kuber.Description.About)

		for _, pass := range stage.Kuber.GetSubPasses() {
			r, err := anypb.New(pass)
			if err != nil {
				return nats.Msg{}, "", err
			}
			work.Passes = append(work.Passes, r)
			b.WriteByte('\n')
			fmt.Fprintf(b, "  - %s", pass.Description.About)
		}

		description = b.String()
		subject = natsutils.KuberRequests
		replySubject = natsutils.KuberResponse
	case *spec.Stage_Terraformer:
		b := new(strings.Builder)
		b.WriteString(stage.Terraformer.Description.About)

		for _, pass := range stage.Terraformer.GetSubPasses() {
			r, err := anypb.New(pass)
			if err != nil {
				return nats.Msg{}, "", err
			}
			work.Passes = append(work.Passes, r)
			b.WriteByte('\n')
			fmt.Fprintf(b, "  - %s", pass.Description.About)
		}

		description = b.String()
		subject = natsutils.TerraformerRequests
		replySubject = natsutils.TerraformerResponse
	default:
		return nats.Msg{}, "", fmt.Errorf("no mapping exists for stage %T", stage)
	}

	opts := proto.MarshalOptions{
		Deterministic: true,
	}

	data, err := opts.Marshal(&work)
	if err != nil {
		return nats.Msg{}, "", err
	}

	// Duplicate messages are tracked jetstream-wide
	// thus each stage needs its own ID for it to not
	// be considered as a duplicate if send to another
	// stage.
	stageID := fmt.Sprintf("%v-%v-%v", eventID, subject, stage)

	headers := nats.Header{}
	headers.Set(nats.MsgIdHdr, stageID)
	headers.Set(natsutils.ReplyToHeader, replySubject)
	headers.Set(natsutils.InputManifestName, inputManifestName)
	headers.Set(natsutils.ClusterName, clusterName)

	msg := nats.Msg{
		Subject: subject,
		Header:  headers,
		Data:    data,
	}

	return msg, description, nil
}
