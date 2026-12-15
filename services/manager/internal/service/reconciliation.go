package service

import (
	"fmt"
	"maps"
	"slices"

	"github.com/berops/claudie/internal/clusters"
	"github.com/berops/claudie/internal/loggerutils"
	"github.com/berops/claudie/internal/nodepools"
	"github.com/berops/claudie/proto/pb/spec"
	"github.com/berops/claudie/services/manager/internal/service/managementcluster"
	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"

	"google.golang.org/protobuf/proto"
)

// ScheduleResult describes what has happened during the
// scheduling of the tasks.
type ScheduleResult uint8

const (
	// Reschedule describes the case where the manifest should be rescheduled again
	// after either error-ing or completing.
	Reschedule ScheduleResult = iota

	// NoReschedule describes the case where the manifest should not be rescheduled again
	// after either error-ing or completing.
	NoReschedule

	// Noop describes the case where from the reconciliation of the current and desired
	// state no new tasks were identified, or an error occurred during the process, thus
	// no changes are to be worked on and no need to update the representation in the external
	// storage.
	Noop

	// NotReady describes the case where the manifest is not ready to be scheduled yet,
	// But needs to update its Database representation as changes have been made to it.
	NotReady
)

// Schedules tasks based on the difference between the current and desired state.
// No changes to the passed in values are done. The passed in `desired` and `pending`
// states will not be modified in any way.
func reconciliate(pending *spec.Config, desiredStates map[string]*spec.Clusters) ScheduleResult {
	PopulateEntriesForNewClusters(&pending.Clusters, desiredStates)

	clusterResult := make(map[string]ScheduleResult, len(pending.Clusters))
	var publishesInfra bool

	for cluster, state := range pending.Clusters {
		// The default settings if always to reschedule
		// until decided to do otherwise.
		clusterResult[cluster] = Reschedule

		var (
			logger = loggerutils.WithProjectAndCluster(pending.Name, cluster)

			// It is guaranteed by validation, that within a single InputManifest
			// no two clusters (including LB) can share the same name.
			current      = state.Current
			desiredState = desiredStates[cluster]

			previousInFlight = state.InFlight

			isCurrentNil     = current == nil || (current.K8S == nil && len(current.LoadBalancers.Clusters) == 0)
			isDesiredNil     = desiredState == nil || (desiredState.K8S == nil && len(desiredState.LoadBalancers.Clusters) == 0)
			hasInFlightState = state.InFlight != nil && state.InFlight.Task != nil

			noop      = isCurrentNil && isDesiredNil && !hasInFlightState
			isCreate  = isCurrentNil && !isDesiredNil
			isDestroy = (!isCurrentNil || hasInFlightState) && isDesiredNil
			isUpdate  = !noop && !isCreate && !isDestroy
		)

	event_switch:
		switch {
		case noop:
			// there is no desired state and no current state.
			// the cluster if deleted, stop rescheduling.
			clusterResult[cluster] = NoReschedule
		case isCreate:
			if hasInFlightState {
				cs, err := state.InFlight.Task.MutableClusters()
				if err != nil {
					logger.Err(err).Msg("Failed to schedule a destroy of the cluster, skipping")
					break
				}

				// If there is any InFlight state that was not committed
				// to the current state, delete it, as we still don't
				// have any current state and the InFlight state could
				// have been partially applied.
				//
				// If that fails, that will trigger another reconciliation iteration,
				// while keeping the original [state.Current] unmodified.
				//
				// A previous deletion may already have destroyed all of it, in which
				// case the cluster is created right away.
				if cs.GetK8S() != nil {
					logger.
						Info().
						Msg("Detected cluster to Create, but has previous InFlight state that will be scheduled for deletion")

					state.InFlight = ScheduleDeleteCluster(cs)
					break
				}
			}

			// Choose API endpoint.
			var ep bool
			for _, lb := range desiredState.GetLoadBalancers().GetClusters() {
				if lb.HasApiRole() {
					lb.UsedApiEndpoint = true
					ep = true
					break
				}
			}
			if !ep {
				nps := desiredState.K8S.ClusterInfo.NodePools
				nodepools.FirstControlNode(nps).NodeType = spec.NodeType_apiEndpoint
			}

			state.InFlight = ScheduleCreateCluster(desiredState)
		case isDestroy:
			del := current
			if hasInFlightState {
				cs, err := state.InFlight.Task.MutableClusters()
				if err != nil {
					logger.Err(err).Msg("Failed to schedule a destroy of the cluster, skipping")
					break
				}

				// If there is any InFlight state that was not committed
				// to the current state, create an Intermediate Representation
				// combining the two together to delete all of the infrastructure.
				// As there could be partiall additions, or partial deletions.
				//
				// If that fails, that will trigger another reconciliation iteration,
				// while keeping the original [state.Current] unmodified.
				del = clustersUnion(current, cs)
			}

			// A previous deletion already destroyed all of the infrastructure.
			if del.GetK8S() == nil {
				state.InFlight = nil
				clusterResult[cluster] = NotReady
				break
			}

			// The infrastructure of nodepools outside of the current state is destroyed along with the clusters.
			del = withBufferedNodePools(del, state.WarmNodePoolBuffer)

			if err := managementcluster.DeleteKubeconfig(pending.Name, del); err != nil {
				logger.Err(err).Msg("Failed to delete kubeconfig secret in the management cluster")
			}

			if err := managementcluster.DeleteClusterMetadata(pending.Name, del); err != nil {
				logger.Err(err).Msg("Failed to delete metadata secret in the management cluster")
			}

			state.InFlight = ScheduleDeleteCluster(del)
		default:
			if err := managementcluster.StoreKubeconfig(pending.Name, current); err != nil {
				logger.Err(err).Msg("Failed to store kubeconfig in the management cluster")
			}

			if err := managementcluster.StoreClusterMetadata(pending.Name, current); err != nil {
				logger.
					Err(err).
					Msg("Failed to store cluster metadata secret in the management cluster")
			}

			clusterResult[cluster] = Noop

			// There might be an inFlight task stored that has a copy of the previous
			// state that failed and the diff will reconciliate it so that it is rolledback.
			//
			// The rollback would invalidate the changes made in this block thus only
			// update the TargetSize if there is no failed InFlight task.
			if state.InFlight == nil {
				// Check historical counters for any loopback changes that
				// needs to be done before looking at scheduling tasks,
				for np, counter := range state.Counters.K8SAutoscaledNodePoolScaleUpFailed {
					// If a nodepool fails to scale up, reset the `TargetSize`
					// of the autoscaled nodepool back to the current size.
					if counter > 0 {
						nodepool := nodepools.FindByName(np, current.K8S.ClusterInfo.NodePools)
						if nodepool == nil {
							// Nodepool is missing from current state, remove counter.
							delete(state.Counters.K8SAutoscaledNodePoolScaleUpFailed, np)
							clusterResult[cluster] = NotReady
							continue
						}

						dyn := nodepool.GetDynamicNodePool()
						if dyn == nil {
							// NodePool is no longer dynamic.
							delete(state.Counters.K8SAutoscaledNodePoolScaleUpFailed, np)
							clusterResult[cluster] = NotReady
							continue
						}

						if dyn.GetAutoscalerConfig() == nil {
							// NodePool is no longer autoscaled.
							delete(state.Counters.K8SAutoscaledNodePoolScaleUpFailed, np)
							clusterResult[cluster] = NotReady
							continue
						}

						logger.
							Warn().
							Msgf(
								"Nodepool %q failed to scale up %vx to target size %v, target size will now be set to %v",
								np,
								counter,
								dyn.AutoscalerConfig.TargetSize,
								dyn.Count,
							)

						dyn.AutoscalerConfig.TargetSize = dyn.Count
						delete(state.Counters.K8SAutoscaledNodePoolScaleUpFailed, np)

						clusterResult[cluster] = NotReady
						continue
					}
				}

				if pruneConsecutiveAddNodesFailures(state.GetCounters(), current, state.WarmNodePoolBuffer) {
					clusterResult[cluster] = NotReady
				}

				// If there was atleast one nodepool for which the target size was
				// changed or a counter was pruned, skip the below task scheduling,
				// including the tasks of the buffer, until the next iteration.
				if clusterResult[cluster] == NotReady {
					continue
				}
			}

			// Update credentials for the current state/InFlight task.
			//
			// This is done as the very first step, before any diffs and
			// or healthchecks, as this is a pure loopback task which
			// does not leave the manager service and can be updated
			// in-place.
			var updatedCredentials bool
			if state.InFlight != nil {
				inFlight, err := state.InFlight.Task.MutableClusters()
				if err != nil {
					state.State.Status = spec.Workflow_ERROR
					state.State.Description = fmt.Sprintf(`
Failed to extract state from failed 'InFlight' state: %v
`, err)
					logger.Error().Msg(state.State.Description)
					break event_switch
				}
				updatedCredentials = updateCredentials(inFlight, desiredState)
				for _, nps := range state.InFlight.NodePoolsOfUpdateTasks() {
					updatedCredentials = rotateCredentials(desiredState, nps...) || updatedCredentials
				}
			}
			updatedCredentials = updateCredentials(current, desiredState) || updatedCredentials
			updatedCredentials = rotateCredentials(desiredState, nodepools.FromBuffer(state.WarmNodePoolBuffer)...) || updatedCredentials

			if updatedCredentials {
				clusterResult[cluster] = NotReady

				logger.Info().Msg("Propagating credentials update")

				// When updating the credentials skip all
				// of the other work done in here until the
				// next iteration of the reconciliation.
				//
				// This effectively updates the credentials
				// in-place and any other tasks that would
				// have executed this iteration will be done
				// next iteration of the reconciliation loop.
				continue
			}

			// Could be nil or could be a Task that failed.
			lastTask := state.InFlight

			current := current
			localDesired := desiredState
			if lastTask != nil {
				inFlight, err := lastTask.Task.MutableClusters()
				if err != nil {
					state.State.Status = spec.Workflow_ERROR
					state.State.Description = fmt.Sprintf(`
Failed to extract state from failed 'InFlight' state: %v
`, err)
					logger.Error().Msg(state.State.Description)
					break event_switch
				}

				// explicitly clone to avoid any unwated modifications.
				inFlight = proto.Clone(inFlight).(*spec.Clusters)

				// If there is an InFlight, make it current and the actual
				// current will be the desired state to roll back to.
				current, localDesired = inFlight, current
			}

			// After the [HealthCheckStatus] and the [KubernetesDiff], [LoadBalancersDiff]
			// is made all of the current,desired [spec.Clusters] state is considered
			// immutable and is not modified to not invalidate cached indices for the
			// returned diffs.
			logger.Debug().Msg("Health checking current state")

			hc := healthCheck(logger, current)
			if lastTask != nil || len(state.Counters.NodeSSHUnreachableSince) > 0 {
				markSSHUnreachableNodes(logger, state.Counters, hc)
			}
			diffOf := Diff
			if lastTask != nil {
				diffOf = rollbackDiff
			}
			diff := diffOf(current, localDesired)
			nodesStatus, err := CheckNodesStatus(logger, current, hc)
			if err != nil {
				clusterResult[cluster] = NotReady

				state.State.Status = spec.Workflow_ERROR
				state.State.Description = fmt.Sprintf(
					"Can't schedule task, failed to determine reachability of nodes of the clusters: %v",
					err,
				)

				logger.Error().Msg(state.State.Description)
				break event_switch
			}
			// During a rollback the nodes are checked in the state of the failed task, and only
			// the not joined nodes of the committed state are broken.
			if lastTask != nil {
				ignoreNodesOfFailedTask(nodesStatus, localDesired)
			}

			if shouldRescheduleInFlight(lastTask) {
				clusterResult[cluster] = Reschedule

				logger.
					Info().
					Msg("Verifying reachability of the cluster before scheduling task to work on")

				// Before scheduling any new task, healthcheck the reachability of the
				// built infrastructure to avoid any issues with unreachable nodes during
				// the building of the task, in which case this takes a higher priority
				// then the scheduled task.
				//
				// For handling unreachable nodes use the actual `desiredState` as is in the
				// InputManifest needs to be used as nodes could have been manually deleted by the user.
				// Otherwise these changes will never be tracked and form a endless loop.
				next, err := handleClusterUnknownNodes(logger, current, desiredState, state.WarmNodePoolBuffer, diff, nodesStatus, hc)
				if err != nil {
					logger.
						Debug().
						Msg("Propagating error for nodes with unknown status without working on any task")

					// Higher priority task can't be scheduled due to wait on user
					// input on the unreachable nodes.
					//
					// If the user did not delete the unreachable nodes via kubectl or the user
					// did not remove the whole nodepool with the unreachable nodes from the
					// desired state we cannot proceed further as we need to remove all the
					// nodes with connectivity issues to avoid problems when executing tasks
					// to move the current state towards the desired state, as the workflow will
					// get stuck in ansibler which connects to the nodes via ssh. Thus propagate
					// the error to the user.
					state.State.Status = spec.Workflow_ERROR
					state.State.Description = err.Error()
					logger.Error().Msg(state.State.Description)
					clusterResult[cluster] = NotReady
					break event_switch
				}

				// Check if the same task is being rescheduling due to a failure
				// in the pipeline, if so, skip it. Only schedule tasks that are
				// not equal
				if next != nil && !areScheduledTasksEqual(lastTask, next) {
					logger.
						Info().
						Msg("Scheduled Task with higher priority for nodes with unknown status on the kubernetes level")

					next.LowerPriority = lastTask
					state.InFlight = next
					clusterResult[cluster] = Reschedule
					break event_switch
				}

				newUUID := uuid.New().String()

				logger.
					Info().
					Msgf(
						"Rescheduling last failed task %q, Scheduling under new ID %q",
						state.InFlight.Id,
						newUUID,
					)

				// Scheduling under a new UUID is necessary to avoid
				// catching duplicates under NATS when rescheduling.
				state.InFlight.Id = newUUID

				break
			}

			if state.InFlight = handleUpdate(hc, diff, current, localDesired, state.WarmNodePoolBuffer, lastTask != nil); state.InFlight != nil {
				clusterResult[cluster] = Reschedule

				logger.
					Info().
					Msg("Verifying reachability of the cluster before scheduling task to work on")

				// Before scheduling any new task, healthcheck the reachability of the
				// build infrastructure to avoid any issues with unreachable nodes during
				// the building of the task, in which case this takes a higher priority
				// then the scheduled task.
				//
				// For handling unreachable nodes use the actual `desiredState` as is in the
				// InputManifest needs to be used as nodes could have been manually deleted by the user.
				// Otherwise these changes will never be tracked and form a endless loop.
				next, err := handleClusterUnknownNodes(logger, current, desiredState, state.WarmNodePoolBuffer, diff, nodesStatus, hc)
				if err != nil {
					clusterResult[cluster] = NotReady

					logger.
						Debug().
						Msg("Propagating error for nodes with unknown status without working on any task")

					state.State.Status = spec.Workflow_ERROR
					state.State.Description = err.Error()
					logger.Error().Msg(state.State.Description)
					break event_switch
				}

				// Check if the same task is being rescheduling due to a failure
				// in the pipeline, if so, skip it. Only schedule tasks that are
				// not equal
				if next != nil && !areScheduledTasksEqual(lastTask, next) {
					clusterResult[cluster] = Reschedule

					logger.
						Info().
						Msg("Scheduled Task with higher priority for nodes with unknown status on the kubernetes level")

					next.LowerPriority = lastTask
					state.InFlight = next
					break event_switch
				}
			} else {
				if lastTask != nil {
					// if there is no difference between current and desired state
					// but there was an InFlight task, and the next task is Nil,
					// that means that there is no work to be done, but we also
					// need to clear the InFlight from the DB representation thus
					// signal a NotReady, to propagate the changes but dont' scheduled
					// anything.
					clusterResult[cluster] = NotReady
				} else {
					// There was no InFlight state and also no task to be scheduled
					// decrement ticks and check whether a refresh of the infrastructure
					// should be issued, unless the buffer works on a task.
					clusterResult[cluster] = NotReady

					if !buildsAddedNodes(diff) {
						// Current state matches the desired state, earlier failures to add nodes were reconciled.
						clear(state.GetCounters().GetK8SNodePoolConsecutiveAddNodesFailures())
						clear(state.GetCounters().GetLbNodePoolConsecutiveAddNodesFailures())
					}

					pendingUnhealthy := len(nodesStatus.NotJoinedKubernetesNodes) +
						len(nodesStatus.UnknownKubernetesNodes) +
						len(nodesStatus.UnknownLoadBalancersNodes)

					if pendingUnhealthy > 0 {
						// Check the reachability of the build infrastructure to avoid any
						// ssues with unreachable nodes.
						//
						// For handling unreachable nodes use the actual `desiredState` as is in the
						// InputManifest needs to be used as nodes could have been manually deleted by the user.
						// Otherwise these changes will never be tracked and form a endless loop.
						next, err := handleClusterUnknownNodes(logger, current, desiredState, state.WarmNodePoolBuffer, diff, nodesStatus, hc)
						if err != nil {
							clusterResult[cluster] = NotReady

							logger.
								Debug().
								Msg("Propagating error for nodes with unknown status without working on any task")

							state.State.Status = spec.Workflow_ERROR
							state.State.Description = err.Error()
							logger.Error().Msg(state.State.Description)
							break event_switch
						}

						// Check if the same task is being rescheduling due to a failure
						// in the pipeline, if so, skip it. Only schedule tasks that are
						// not equal
						if next != nil && !areScheduledTasksEqual(lastTask, next) {
							clusterResult[cluster] = Reschedule

							logger.
								Info().
								Msg("Scheduled Task with higher priority for nodes with unknown status on the kubernetes level")

							next.LowerPriority = lastTask
							state.InFlight = next
							break event_switch
						}
					}

					// Not counted down while the buffer works: a refresh held behind a buffer task would run the moment
					// that task fails, recreating the VMs it already destroyed, before the buffer retries it.
					if slices.ContainsFunc(slices.Collect(maps.Values(state.WarmNodePoolBuffer)), (*spec.InfraNodePool).TaskInProgress) {
						break event_switch
					}

					state.State.TicksUntilRefresh = max(state.State.TicksUntilRefresh, 0)
					state.State.TicksUntilRefresh -= 1

					if state.State.TicksUntilRefresh <= 0 {
						clusterResult[cluster] = Reschedule

						logger.
							Info().
							Msg("No task was scheduled for a while, issuing a refresh of the infrastructure")

						state.InFlight = ScheduleRefreshInfrastructure(current)
					}
				}
			}
		}

		if state.WarmNodePoolBuffer == nil {
			state.WarmNodePoolBuffer = make(map[string]*spec.InfraNodePool)
		}

		buffer := state.WarmNodePoolBuffer

		// 1. A newly scheduled task changing nodepools the buffer still works on is held back until the
		//    buffer is done with them; meanwhile the buffer starts nothing new on them.
		newlyScheduled := state.InFlight != previousInFlight
		var heldForBuffer *spec.TaskEvent
		if newlyScheduled && state.InFlight.WaitsForBuffer(buffer) {
			logger.Info().Msgf("Task %q waits for the buffer to finish working on its nodepools", state.InFlight.Description)
			heldForBuffer, state.InFlight = state.InFlight, previousInFlight
			clusterResult[cluster] = NotReady
		}

		// 2. The nodes and nodepools the InFlight task works on outside of the current state are tracked from now on.
		markInFlightChanges(buffer, state.InFlight)

		// 3. The buffer builds and destroys next to the InFlight task, but not next to a failed task kept as it is.
		keptFailedTask := state.InFlight != nil && state.InFlight == previousInFlight && clusterResult[cluster] != Reschedule
		if isUpdate && !keptFailedTask {
			discardUnwanted(buffer, current, desiredState, state.InFlight)
			if ScheduleNodePoolBufferTasks(buffer, current, desiredState, state.InFlight, heldForBuffer) {
				logger.Info().Msg("Scheduled tasks building or destroying the infrastructure of nodepools")
				clusterResult[cluster] = Reschedule
			}
		}

		// 4. Buffer tasks waiting to be picked up get published, even next to a kept failed task.
		publishesInfra = publishesInfra || hasNodePoolBufferTaskIn(buffer, spec.Workflow_WAIT_FOR_PICKUP)

		switch clusterResult[cluster] {
		case Reschedule, NoReschedule:
			// Events are going to be worked on, thus clear the Error state, if any.
			var prev []*spec.FinishedWorkflow
			if state.State != nil {
				prev = slices.Clone(state.State.Previous)
			}
			state.State = &spec.Workflow{
				Status:   spec.Workflow_WAIT_FOR_PICKUP,
				Previous: prev,
				// A scheduled task will reset the number of ticks for the infrastructure reset.
				TicksUntilRefresh: TicksForInfrastructureRefresh,
			}
		case NotReady, Noop:
		}
	}

	var (
		finalResult ScheduleResult

		reschedule   int
		noReschedule int
		noop         int
		notReady     int
	)

	for _, r := range clusterResult {
		switch r {
		case NoReschedule:
			noReschedule += 1
		case Noop:
			noop += 1
		case NotReady:
			notReady += 1
		case Reschedule:
			reschedule += 1
		}
	}

	switch {
	case reschedule > 0 || publishesInfra:
		finalResult = Reschedule
	case notReady > 0:
		finalResult = NotReady
	case noReschedule == len(clusterResult):
		finalResult = NoReschedule
	case noop == len(clusterResult):
		finalResult = Noop
	default:
		finalResult = Reschedule
	}

	return finalResult
}

func PopulateEntriesForNewClusters(
	current *map[string]*spec.ClusterState,
	desired map[string]*spec.Clusters,
) {
	if *current == nil {
		*current = make(map[string]*spec.ClusterState)
	}

	for desired := range desired {
		if current := (*current)[desired]; current != nil {
			continue
		}
		// create an entry in the map but without any state at all.
		(*current)[desired] = &spec.ClusterState{
			Current: &spec.Clusters{
				K8S:           nil,
				LoadBalancers: &spec.LoadBalancers{},
			},
			State:    nil,
			InFlight: nil,
		}
	}
}

// Creates an union that is the combination of the two passed in states.
// The returned union does not point to or share any memory with the two passed in states.
// The only "place" where a union is not made is the DNS of a LoadBalancer if it differs
// in the two passed in states, always the on in the old is used.
func clustersUnion(old, modified *spec.Clusters) *spec.Clusters {
	// should be enough to test the k8s cluster presence, as there are
	// no loadbalancers without a kubernetes cluster.
	switch {
	case old.GetK8S() == nil && modified.GetK8S() != nil:
		return proto.Clone(modified).(*spec.Clusters)
	case old.GetK8S() != nil && modified.GetK8S() == nil:
		return proto.Clone(old).(*spec.Clusters)
	case old.GetK8S() == nil && modified.GetK8S() == nil:
		return &spec.Clusters{
			K8S:           nil,
			LoadBalancers: &spec.LoadBalancers{},
		}
	}

	var (
		ir  = proto.Clone(old).(*spec.Clusters)
		k8s = KubernetesDiff(ir.GetK8S(), modified.GetK8S())
		lbs = LoadBalancersDiff(ir.LoadBalancers, modified.LoadBalancers)
	)

	// 1. Add any nodepools/nodes.
	for np, nodes := range k8s.Dynamic.PartiallyAdded {
		src := nodepools.FindByName(np, modified.K8S.ClusterInfo.NodePools)
		dst := nodepools.FindByName(np, ir.K8S.ClusterInfo.NodePools)
		nodepools.CopyNodes(dst, src, nodes)
	}

	for np := range k8s.Dynamic.Added {
		np := nodepools.FindByName(np, modified.K8S.ClusterInfo.NodePools)
		nnp := proto.Clone(np).(*spec.NodePool)
		ir.K8S.ClusterInfo.NodePools = append(ir.K8S.ClusterInfo.NodePools, nnp)
	}

	for np, nodes := range k8s.Static.PartiallyAdded {
		src := nodepools.FindByName(np, modified.K8S.ClusterInfo.NodePools)
		dst := nodepools.FindByName(np, ir.K8S.ClusterInfo.NodePools)
		nodepools.CopyNodes(dst, src, nodes)
	}

	for np := range k8s.Static.Added {
		np := nodepools.FindByName(np, modified.K8S.ClusterInfo.NodePools)
		nnp := proto.Clone(np).(*spec.NodePool)
		ir.K8S.ClusterInfo.NodePools = append(ir.K8S.ClusterInfo.NodePools, nnp)
	}

	// 2. Same, but for loadbalancers.
	for _, lb := range lbs.Added {
		idx := clusters.IndexLoadbalancerById(lb.Id, modified.LoadBalancers.Clusters)
		lb := proto.Clone(modified.LoadBalancers.Clusters[idx]).(*spec.LBcluster)
		ir.LoadBalancers.Clusters = append(ir.LoadBalancers.Clusters, lb)
	}

	for lb, diff := range lbs.Modified {
		var (
			cidx = clusters.IndexLoadbalancerById(lb, ir.LoadBalancers.Clusters)
			nidx = clusters.IndexLoadbalancerById(lb, modified.LoadBalancers.Clusters)

			clb = ir.LoadBalancers.Clusters[cidx]
			nlb = modified.LoadBalancers.Clusters[nidx]
		)

		// Add deleted nodepools
		for np, nodes := range diff.Dynamic.PartiallyAdded {
			src := nodepools.FindByName(np, nlb.ClusterInfo.NodePools)
			dst := nodepools.FindByName(np, clb.ClusterInfo.NodePools)
			nodepools.CopyNodes(dst, src, nodes)
		}

		for np := range diff.Dynamic.Added {
			np := nodepools.FindByName(np, nlb.ClusterInfo.NodePools)
			nnp := proto.Clone(np).(*spec.NodePool)
			clb.ClusterInfo.NodePools = append(clb.ClusterInfo.NodePools, nnp)
		}

		for np, nodes := range diff.Static.PartiallyAdded {
			src := nodepools.FindByName(np, nlb.ClusterInfo.NodePools)
			dst := nodepools.FindByName(np, clb.ClusterInfo.NodePools)
			nodepools.CopyNodes(dst, src, nodes)
		}

		for np := range diff.Static.Added {
			np := nodepools.FindByName(np, nlb.ClusterInfo.NodePools)
			nnp := proto.Clone(np).(*spec.NodePool)
			clb.ClusterInfo.NodePools = append(clb.ClusterInfo.NodePools, nnp)
		}

		// Merge Missing Roles.
		for _, added := range diff.Roles.Added {
			for _, r := range nlb.Roles {
				if r.Name == added {
					r := proto.Clone(r).(*spec.Role)
					clb.Roles = append(clb.Roles, r)
					break
				}
			}
		}

		// Merge Missing TargetPools.
		for role, pools := range diff.Roles.TargetPoolsAdded {
			for _, r := range clb.Roles {
				if r.Name == role {
					r.TargetPools = append(r.TargetPools, pools...)
					break
				}
			}
		}
	}

	return ir
}

// Handles reconciliation for updating existing clusters.
func handleUpdate(
	hc HealthCheckStatus,
	diff DiffResult,
	current, desired *spec.Clusters,
	buffer map[string]*spec.InfraNodePool,
	rollingBack bool,
) *spec.TaskEvent {
	var (
		lbr = LoadBalancersReconciliate{
			Hc:      &hc,
			Diff:    &diff.LoadBalancers,
			Proxy:   &diff.Kubernetes.Proxy,
			Current: current,
			Desired: desired,
			Buffer:  buffer,
		}
		kr = KubernetesReconciliate{
			Hc:      &hc,
			Diff:    &diff.Kubernetes,
			Current: current,
			Desired: desired,
			Buffer:  buffer,
		}
	)

	// NOTE:
	// The follwing are executed in specific order, changing the order may/will
	// affect the outcome of building/reconciling the cluster including lbs.

	// The common infrastructure of a nodepool the buffer destroyed goes first, as every other
	// task has to carry it until it is removed.
	if removing := current.RemovingNodePool(buffer); !rollingBack && removing != nil {
		return ScheduleRemoveCommonInfra(current, buffer, removing)
	}

	if next := PreKubernetesDiff(lbr); next != nil {
		return next
	}

	if next := KubernetesModifications(kr); next != nil {
		return next
	}

	// What follows waits for the added nodes the buffer still builds.
	if buildsAddedNodes(diff) {
		return nil
	}

	if next := PostKubernetesDiff(lbr); next != nil {
		return next
	}

	// Drift repairs commit the state they are built from, so a rollback undoes the failed change first.
	repairsDrift := !rollingBack

	if repairsDrift && hc.Cluster.ControlNodesHave6443 && clusters.FindLoadBalancerApiServerEndpoint(current.LoadBalancers.Clusters) != nil {
		return ScheduleControlNodesPort6443(current, false)
	}

	if next := KubernetesDeletions(kr); next != nil {
		return next
	}

	if next := LoadBalancersLowPriority(lbr); next != nil {
		return next
	}

	if next := KubernetesLowPriority(kr); next != nil {
		return next
	}

	if repairsDrift && hc.Cluster.VpnDrift {
		return ScheduleRefreshVPN(kr.Diff.Proxy.CurrentUsed, current)
	}

	return nil
}

// buildsAddedNodes returns whether nodes added to the kubernetes cluster or to its loadbalancers
// are still built by the buffer.
func buildsAddedNodes(diff DiffResult) bool {
	if len(diff.Kubernetes.Dynamic.Added) > 0 || len(diff.Kubernetes.Dynamic.PartiallyAdded) > 0 {
		return true
	}
	for _, modified := range diff.LoadBalancers.Modified {
		if len(modified.Dynamic.Added) > 0 || len(modified.Dynamic.PartiallyAdded) > 0 {
			return true
		}
	}
	return false
}

// pruneConsecutiveAddNodesFailures removes the consecutive add nodes failures of nodepools
// that are neither in the current state nor held by the buffer, reporting whether any were
// removed. A nodepool being added lives only in the buffer until it joins.
func pruneConsecutiveAddNodesFailures(counters *spec.Counters, current *spec.Clusters, buffer map[string]*spec.InfraNodePool) bool {
	k8sCounters, lbCounters := counters.GetK8SNodePoolConsecutiveAddNodesFailures(), counters.GetLbNodePoolConsecutiveAddNodesFailures()
	before := len(k8sCounters) + len(lbCounters)

	current = withBufferedNodePools(current, buffer)

	k8s := current.GetK8S().GetClusterInfo().GetNodePools()
	maps.DeleteFunc(k8sCounters, func(np string, _ int64) bool {
		return nodepools.FindByName(np, k8s) == nil
	})

	maps.DeleteFunc(lbCounters, func(key string, _ int64) bool {
		for _, lb := range current.GetLoadBalancers().GetClusters() {
			for _, np := range lb.GetClusterInfo().GetNodePools() {
				if LBNodePoolCounterKey(lb.GetClusterInfo().Id(), np.GetName()) == key {
					return false
				}
			}
		}
		return true
	})

	return len(k8sCounters)+len(lbCounters) != before
}

// Checks whether the inFlight task should be rescheduled again.
func shouldRescheduleInFlight(inFlight *spec.TaskEvent) bool {
	if inFlight == nil {
		return false
	}

	update, ok := inFlight.Task.Do.(*spec.Task_Update)
	if !ok {
		// only updates inFlights can be rescheduled.
		return false
	}

	// Anything related to deletion, api endpoint or version upgrades
	// needs to be rescheduled again as these tasks cannot be rolled back.
	switch typ := update.Update.Delta.(type) {
	case
		*spec.Update_ApiEndpoint_,

		*spec.Update_DeleteLoadBalancerRoles_,

		*spec.Update_DeleteLoadBalancer_,

		*spec.Update_DeletedLoadBalancerNodes_,

		*spec.Update_K8SApiEndpoint,

		*spec.Update_KDeleteNodes,
		*spec.Update_DeletedK8SNodes_,

		*spec.Update_UpgradeVersion_:
		return true
	case
		*spec.Update_ReplacedDns_:
		if int(inFlight.CurrentStage) >= len(inFlight.Pipeline) {
			// Invalidly scheduled task, do not reschedule.
			return false
		}

		// Only retry replace dns tasks after
		// it was successfully replaced in terraformer,
		// but only for Api DNS tasks. Non-Api related
		// tasks should be retryable by reverting back.
		//
		// The task could have failed in terraformer, but even
		// on failure, partial updates could be propagated to the
		// manager and thus the scheduled `TfReplaceDns` msg could
		// be consumed and replaced with a `ReplacedDns` msg. To
		// be certain check that we are no longer in the terraformer stage.
		// See `process_task.go`:[processTaskWithError]
		return typ.ReplacedDns.OldApiEndpoint != nil &&
			inFlight.Pipeline[inFlight.CurrentStage].GetTerraformer() == nil
	default:
		return false
	}
}

func handleClusterUnknownNodes(
	logger zerolog.Logger,
	current *spec.Clusters,
	desired *spec.Clusters,
	buffer map[string]*spec.InfraNodePool,
	diff DiffResult,
	ns UnknownNodeStatus,
	hc HealthCheckStatus,
) (*spec.TaskEvent, error) {
	lbr := LoadBalancerUnreachableNodes{
		NodeStatus: ns,
		Diff:       &diff.Kubernetes,
		Current:    current,
		Desired:    desired,
		Buffer:     buffer,
	}

	// Handle loadbalancers first.
	next, err := HandleLoadBalancerUnknownNodes(lbr)
	if err != nil {
		return nil, err
	}
	if next != nil {
		return next, nil
	}

	kr := KubernetesUnreachableNodes{
		Hc:         hc,
		NodeStatus: ns,
		Diff:       &diff.Kubernetes,
		Current:    current,
		Desired:    desired,
	}

	return HandleKubernetesUnknownNodes(logger, kr)
}

// Compares if two [spec.TaskEvent] tasks are equal, while ignoring
// and recursive tasks within both, i.e. comparing only the top-level
// fields that identify a single task.
func areScheduledTasksEqual(a, b *spec.TaskEvent) bool {
	if a == nil && b == nil {
		return true
	}

	if a == nil && b != nil {
		return false
	}

	if a != nil && b == nil {
		return false
	}

	if a.Event != b.Event {
		return false
	}

	if a.Description != b.Description {
		return false
	}

	if len(a.Pipeline) != len(b.Pipeline) {
		return false
	}

	for i := range a.Pipeline {
		if !proto.Equal(a.Pipeline[i], b.Pipeline[i]) {
			return false
		}
	}

	return proto.Equal(a.Task, b.Task)
}

// Updates the credentials in the `current` state with the credentials from `desired`, but
// only if the credentials are different. If atleast one credential was updated [true] is returned.
func updateCredentials(current, desired *spec.Clusters) (updated bool) {
	for _, cnp := range current.GetK8S().GetClusterInfo().GetNodePools() {
		dnp := nodepools.FindByName(cnp.Name, desired.GetK8S().GetClusterInfo().GetNodePools())
		if dnp == nil {
			continue
		}

		if updateNodePoolCredentials(cnp, dnp) {
			updated = true
		}
	}

	for _, clb := range current.GetLoadBalancers().GetClusters() {
		di := clusters.IndexLoadbalancerById(clb.ClusterInfo.Id(), desired.GetLoadBalancers().GetClusters())
		if di < 0 {
			continue
		}

		dlb := desired.LoadBalancers.Clusters[di]

		for _, cnp := range clb.ClusterInfo.NodePools {
			dnp := nodepools.FindByName(cnp.Name, dlb.ClusterInfo.NodePools)
			if dnp == nil {
				continue
			}

			if updateNodePoolCredentials(cnp, dnp) {
				updated = true
			}
		}

		// DNS can be nil if they fail to be built.
		// A DNS is either created as a whole or not at all
		// thats, why a DNS can be nil on failure.
		if clb.Dns == nil || dlb.Dns == nil {
			continue
		}

		if !clb.Dns.Provider.CredentialsEqual(dlb.Dns.Provider) {
			if clb.Dns.Provider.CopyCredentials(dlb.Dns.Provider) {
				updated = true
			}
		}
	}

	return
}

func updateNodePoolCredentials(current, desired *spec.NodePool) (updated bool) {
	switch cnp := current.Type.(type) {
	case *spec.NodePool_DynamicNodePool:
		dnp, ok := desired.Type.(*spec.NodePool_DynamicNodePool)
		if !ok {
			return
		}

		if !cnp.DynamicNodePool.Provider.CredentialsEqual(dnp.DynamicNodePool.Provider) {
			if cnp.DynamicNodePool.Provider.CopyCredentials(dnp.DynamicNodePool.Provider) {
				updated = true
			}
		}
	case *spec.NodePool_StaticNodePool:
		dnp, ok := desired.Type.(*spec.NodePool_StaticNodePool)
		if !ok {
			return
		}

		for ep, key := range cnp.StaticNodePool.NodeKeys {
			if newKey, ok := dnp.StaticNodePool.NodeKeys[ep]; ok && key != newKey {
				cnp.StaticNodePool.NodeKeys[ep] = newKey
				updated = true
			}
		}

	default:
		log.
			Warn().
			Msg("unknown nodepool, can't propagate updating credentials")
	}

	return
}
