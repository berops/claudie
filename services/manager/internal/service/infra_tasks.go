package service

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/berops/claudie/internal/clusters"
	"github.com/berops/claudie/internal/extemplates/extofu"
	"github.com/berops/claudie/internal/nodepools"
	"github.com/berops/claudie/proto/pb/spec"
	"github.com/google/uuid"
	"github.com/rs/zerolog/log"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Stages of the pipeline of a task of the buffer.
const (
	infraStageVMs         uint32 = iota // terraformer spawning or destroying the VMs
	infraStagePreparation               // ansibler preparing the built VMs, only for builds
)

// infraTaskStage returns the stage the task of the buffer is at. A build whose update carries the
// added nodes, rather than the nodes to spawn, already spawned them and prepares them.
func infraTaskStage(task *spec.Task) uint32 {
	if task.GetUpdate().PreparesSpawnedVMs() {
		return infraStagePreparation
	}
	return infraStageVMs
}

// infraTaskPipeline returns the stages of the task of the buffer: nodes it builds are prepared
// for joining right after.
func infraTaskPipeline(t *spec.InfraTask) []*spec.Stage {
	update := t.GetTask().GetUpdate()
	destroysVMs := update.GetDeletedK8SNodes() != nil || update.GetDeletedLoadBalancerNodes() != nil

	about := "Spawning VMs for new nodes"
	if destroysVMs {
		about = "Destroying VMs of removed nodes"
	}

	pipeline := []*spec.Stage{
		{
			StageKind: &spec.Stage_Terraformer{
				Terraformer: &spec.StageTerraformer{
					Description: &spec.StageDescription{
						About:      "Reconciling infrastructure of nodepool",
						ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
					},
					SubPasses: []*spec.StageTerraformer_SubPass{
						{
							Kind: spec.StageTerraformer_UPDATE_NODEPOOLS,
							Description: &spec.StageDescription{
								About:      about,
								ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
							},
						},
					},
				},
			},
		},
	}

	if destroysVMs {
		return pipeline
	}

	var passes []*spec.StageAnsibler_SubPass

	if t.GetPreparation().GetProxy() {
		passes = append(passes, &spec.StageAnsibler_SubPass{
			Kind: spec.StageAnsibler_UPDATE_PROXY_ENVS_ON_NEW_NODES,
			Description: &spec.StageDescription{
				About:      "Setting the proxy environment of the new nodes",
				ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
			},
		})
	}

	passes = append(passes, &spec.StageAnsibler_SubPass{
		Kind: spec.StageAnsibler_PREPARE_NODES,
		Description: &spec.StageDescription{
			About:      "Installing the requirements of the new nodes",
			ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
		},
	})

	return append(pipeline, &spec.Stage{
		StageKind: &spec.Stage_Ansibler{
			Ansibler: &spec.StageAnsibler{
				Description: &spec.StageDescription{
					About:      "Preparing new nodes for joining",
					ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
				},
				SubPasses: passes,
			},
		},
	})
}

// preparationToJoin returns what nodes of the nodepool must be prepared with to join the current
// kubernetes cluster: its version, whether it uses the installation proxy, and the containerd config.
func preparationToJoin(current *spec.Clusters, nodepool *spec.NodePool) *spec.Preparation {
	k8s := current.GetK8S()
	containerdConfig := nodepool.GetContainerdConfig()
	// A nodepool already in the cluster joins nodes with the containerd config it has there.
	if joined := nodepools.FindByName(nodepool.GetName(), k8s.GetClusterInfo().GetNodePools()); joined != nil {
		containerdConfig = joined.GetContainerdConfig()
	}
	return &spec.Preparation{
		KubernetesVersion: k8s.GetKubernetes(),
		Proxy:             UsesProxy(k8s),
		ContainerdConfig:  containerdConfig,
	}
}

// preparationOutdated returns whether the built nodes of the entry were prepared for another kubernetes
// version, proxy use or containerd config than joining them into the current cluster now needs.
func preparationOutdated(current *spec.Clusters, e *spec.InfraNodePool, desired *spec.NodePool) bool {
	// Only built nodes of a kubernetes nodepool record what they were prepared with.
	if e.GetPreparation() == nil || desired == nil || len(e.GetBuilt()) == 0 {
		return false
	}
	return !proto.Equal(e.Preparation, preparationToJoin(current, desired))
}

// discardUnwanted gives up on nodepools being added that are no longer desired, and hands over to be
// destroyed the nodes the buffer builds or built that are neither desired nor carried by a task.
func discardUnwanted(buffer map[string]*spec.InfraNodePool, current, desired *spec.Clusters, inFlight *spec.TaskEvent) {
	taskNodes := inFlight.NodesOfUpdateTasks()
	for key, e := range buffer {
		if current.NodePoolsForCluster(e.ClusterId) == nil || e.TaskInProgress() {
			// Skip entries whose cluster is not created yet, as no task could destroy their nodes,
			// and entries whose nodes a running task is still changing.
			continue
		}
		nodesInTask, nodePoolInTask := taskNodes[key]
		desiredNodePool := clusters.FindNodePool(desired, e.ClusterId, e.Nodepool.Name)

		switch e.Phase {
		case phaseJoined:
			// Nodes of a joined nodepool are not discarded when its machines or infrastructure change.
		case phaseLeaving, phaseDestroying, phaseRemoving:
			// A nodepool being torn down is not desired.
			desiredNodePool = nil
		case phaseRegistering, phaseCovered:
			// A nodepool being added is not desired with other machines or common infrastructure,
			// and is given up on once no task works on it.
			if !e.Nodepool.EqualInfra(desiredNodePool) || !extofu.SameCommonInfra(e.Nodepool, desiredNodePool) {
				desiredNodePool = nil
			}
			if desiredNodePool == nil && !nodePoolInTask {
				if err := transitionNodePoolPhase(e, nodePoolAbandoned); err != nil {
					log.Error().Err(err).Msg("Skipping a transition of the warm nodepool buffer")
				}
			}
		}

		// Nodes a scheduled task is about to use are always kept, and so are the desired ones.
		keepBuilding := slices.Concat(nodesInTask, nodepools.NodeNames(desiredNodePool.GetNodes()))
		keepBuilt := keepBuilding
		if preparationOutdated(current, e, desiredNodePool) {
			keepBuilt = nodesInTask
		}
		e.Built = slices.DeleteFunc(e.Built, func(n *spec.Node) bool {
			if slices.Contains(keepBuilt, n.Name) {
				return false
			}
			e.Destroyable = append(e.Destroyable, n)
			return true
		})
		e.Building = slices.DeleteFunc(e.Building, func(n *spec.Node) bool {
			if slices.Contains(keepBuilding, n.Name) {
				return false
			}
			e.Destroyable = append(e.Destroyable, n)
			return true
		})

		if e.NothingLeftToTrack() {
			delete(buffer, key)
		}
	}
}

// ScheduleBufferTasks schedules for the nodepools of the clusters buffer tasks, run next to the
// InFlight task, destroying what the buffer discarded and building missing desired nodes. Returns
// whether any task was scheduled.
func ScheduleBufferTasks(buffer map[string]*spec.InfraNodePool, current, desired *spec.Clusters, inFlight, waiting *spec.TaskEvent) bool {
	// Nothing is scheduled while the InFlight task was scheduled in front of another one,
	// nor without the kubernetes cluster the buffer builds nodes for.
	if inFlight.GetLowerPriority() != nil || current.GetK8S() == nil {
		return false
	}
	// Nor while the InFlight task, or the task waiting for the buffer, changes every nodepool.
	changed := inFlight.ChangedNodePools().With(waiting.ChangedNodePools())
	if changed.All() {
		return false
	}
	scheduledDestroys := ScheduleBufferDestroys(buffer, current, inFlight, changed)
	scheduledBuilds := ScheduleBufferBuilds(buffer, current, desired, changed)
	return scheduledDestroys || scheduledBuilds
}

// ScheduleBufferDestroys schedules for each entry of the buffer a task destroying the whole nodepool the
// buffer gave up on, or else its discarded nodes. Returns whether any task was scheduled.
func ScheduleBufferDestroys(buffer map[string]*spec.InfraNodePool, current *spec.Clusters, inFlight *spec.TaskEvent, changed spec.NodePoolChanges) bool {
	var scheduled bool
	taskNodes := inFlight.NodesOfUpdateTasks()
	for _, key := range slices.Sorted(maps.Keys(buffer)) {
		e := buffer[key]
		clusterExists := current.NodePoolsForCluster(e.ClusterId) != nil
		if !clusterExists || e.TaskInProgress() || changed.Of(e.ClusterId, e.Nodepool.Name) {
			continue
		}

		var (
			joined        = clusters.FindNodePool(current, e.ClusterId, e.Nodepool.Name)
			joinedNodes   = nodepools.NodeNames(joined.GetNodes())
			_, usedByTask = taskNodes[key]
			// The buffer gave up on the nodepool: it was drained from the cluster, or abandoned before joining.
			givenUp = e.Phase == phaseDestroying
			// Neither the buffer nor a scheduled task uses any of its nodes.
			unused = len(e.Built)+len(e.Building)+len(e.Leaving) == 0 && !usedByTask
			// It has discarded nodes, and the cluster runs none of them any more.
			discardedLeftCluster = len(e.Destroyable) > 0 && !slices.ContainsFunc(e.Destroyable, func(n *spec.Node) bool { return slices.Contains(joinedNodes, n.Name) })
		)

		var task *spec.Task
		var description string
		switch {
		// A nodepool given up on has already left the cluster, which is checked again so that the VMs
		// of a nodepool the cluster still runs on are never destroyed.
		case givenUp && unused && joined == nil:
			task = destroyNodePoolTask(current, e)
			description = fmt.Sprintf("Destroying nodepool %q", e.Nodepool.Name)
		// Otherwise only its discarded nodes go, which were drained from the cluster before.
		case discardedLeftCluster:
			task = destroyNodesTask(current, e)
			description = fmt.Sprintf("Destroying %v removed nodes of nodepool %q", len(e.Destroyable), e.Nodepool.Name)
		default:
			continue
		}
		e.Task = &spec.InfraTask{
			Id:          uuid.New().String(),
			Task:        task,
			Status:      spec.Workflow_WAIT_FOR_PICKUP,
			Description: description,
		}
		scheduled = true
	}
	return scheduled
}

// ScheduleBufferBuilds schedules for each desired dynamic nodepool of the clusters a task building its
// missing nodes. Returns whether any task was scheduled.
func ScheduleBufferBuilds(buffer map[string]*spec.InfraNodePool, current, desired *spec.Clusters, changed spec.NodePoolChanges) bool {
	var scheduled bool
	for _, clusterID := range current.ClusterIDs() {
		wanted := desired.NodePoolsForCluster(clusterID)
		if wanted == nil {
			continue
		}
		for _, np := range nodepools.Dynamic(*wanted) {
			e := buffer[spec.WarmNodePoolBufferKey(clusterID, np.Name)]
			joined := clusters.FindNodePool(current, clusterID, np.Name)

			switch {
			// A task already works on the nodepool, or changes its infrastructure.
			case e.TaskInProgress(), changed.Of(clusterID, np.Name):
				continue
			// Its old version, or some of its nodes, are still to be destroyed first.
			case waitsForTeardown(e, np), len(e.GetDestroyable()) > 0:
				continue
			// A new nodepool waits for its common infrastructure.
			case joined == nil && !hasCommonInfra(buffer, current, clusterID, np):
				continue
			}

			// Missing are the desired nodes whose name no VM has yet: not in the cluster, not built,
			// and not still to be destroyed.
			taken := nodepools.NodeNames(slices.Concat(joined.GetNodes(), e.GetBuilt(), e.GetLeaving(), e.GetDestroyable()))
			var missing []*spec.Node
			for _, n := range np.Nodes {
				if !slices.Contains(taken, n.Name) {
					missing = append(missing, &spec.Node{Name: n.Name, NodeType: n.NodeType, Status: n.Status})
				}
			}
			if len(missing) == 0 {
				continue
			}

			var task *spec.Task
			if joined != nil {
				e = bufferEntry(buffer, clusterID, joined, phaseJoined)
				task = buildNodesTask(current, clusterID, np.Name, missing)
			} else {
				e = bufferEntry(buffer, clusterID, np, phaseCovered)
				task = buildNodePoolTask(current, clusterID, np, missing)
			}
			e.Building = missing
			e.Task = &spec.InfraTask{
				Id:          uuid.New().String(),
				Task:        task,
				Status:      spec.Workflow_WAIT_FOR_PICKUP,
				Description: fmt.Sprintf("Building %v nodes of nodepool %q", len(missing), np.Name),
			}
			scheduled = true
		}
	}
	return scheduled
}

// destroyNodePoolTask returns the task destroying the nodepool of the entry, which left the current
// state, as a whole along with its discarded nodes.
func destroyNodePoolTask(current *spec.Clusters, e *spec.InfraNodePool) *spec.Task {
	destroyed := nodepools.WithoutNodes(e.Nodepool)
	nodepools.AppendDynamicNodes(destroyed, nodepools.CloneNodes(e.Destroyable))

	state := proto.Clone(current).(*spec.Clusters)
	update := &spec.Update{
		State: &spec.Update_State{
			K8S:           state.K8S,
			LoadBalancers: state.GetLoadBalancers().GetClusters()},
	}

	if e.ClusterId == state.GetK8S().GetClusterInfo().Id() {
		update.Delta = &spec.Update_DeletedK8SNodes_{
			DeletedK8SNodes: &spec.Update_DeletedK8SNodes{
				Kind: &spec.Update_DeletedK8SNodes_Whole{
					Whole: &spec.Update_DeletedK8SNodes_WholeNodePool{
						Nodepool: destroyed,
					},
				},
			},
		}
	} else {
		update.Delta = &spec.Update_DeletedLoadBalancerNodes_{
			DeletedLoadBalancerNodes: &spec.Update_DeletedLoadBalancerNodes{
				Handle: e.ClusterId,
				Kind: &spec.Update_DeletedLoadBalancerNodes_Whole{
					Whole: &spec.Update_DeletedLoadBalancerNodes_WholeNodePool{
						Nodepool: destroyed,
					},
				},
			},
		}
	}

	return &spec.Task{
		Do: &spec.Task_Update{
			Update: update,
		},
	}
}

// destroyNodesTask returns the task destroying the discarded nodes of the entry. Terraform keeps the
// VMs of the nodepool in the state, so one the current state lacks is added with the nodes the buffer keeps.
func destroyNodesTask(current *spec.Clusters, e *spec.InfraNodePool) *spec.Task {
	state := proto.Clone(current).(*spec.Clusters)
	nps := state.NodePoolsForCluster(e.ClusterId)

	if nodepools.FindByName(e.Nodepool.Name, *nps) == nil {
		kept := nodepools.WithoutNodes(e.Nodepool)
		nodepools.AppendDynamicNodes(kept, nodepools.CloneNodes(slices.Concat(e.Built, e.Building, e.Leaving)))
		*nps = append(*nps, kept) // adds it to the state of the task
	}

	update := &spec.Update{
		State: &spec.Update_State{
			K8S:           state.K8S,
			LoadBalancers: state.GetLoadBalancers().GetClusters()},
	}

	destroyed := nodepools.CloneNodes(e.Destroyable)
	if e.ClusterId == state.GetK8S().GetClusterInfo().Id() {
		update.Delta = &spec.Update_DeletedK8SNodes_{
			DeletedK8SNodes: &spec.Update_DeletedK8SNodes{
				Kind: &spec.Update_DeletedK8SNodes_Partial_{
					Partial: &spec.Update_DeletedK8SNodes_Partial{
						Nodepool: e.Nodepool.Name,
						Nodes:    destroyed,
					},
				},
			}}
	} else {
		update.Delta = &spec.Update_DeletedLoadBalancerNodes_{
			DeletedLoadBalancerNodes: &spec.Update_DeletedLoadBalancerNodes{
				Handle: e.ClusterId,
				Kind: &spec.Update_DeletedLoadBalancerNodes_Partial_{
					Partial: &spec.Update_DeletedLoadBalancerNodes_Partial{
						Nodepool: e.Nodepool.Name,
						Nodes:    destroyed,
					},
				},
			},
		}
	}

	return &spec.Task{
		Do: &spec.Task_Update{
			Update: update,
		},
	}
}

// buildNodePoolTask returns the task building the nodepool, which is not in the current state, with the passed in nodes.
func buildNodePoolTask(current *spec.Clusters, clusterID string, desired *spec.NodePool, nodes []*spec.Node) *spec.Task {
	state := proto.Clone(current).(*spec.Clusters)
	created := nodepools.WithoutNodes(desired)
	nodepools.AppendDynamicNodes(created, nodes)

	update := &spec.Update{
		State: &spec.Update_State{
			K8S:           state.K8S,
			LoadBalancers: state.GetLoadBalancers().GetClusters(),
		},
	}

	if clusterID == state.GetK8S().GetClusterInfo().Id() {
		update.Delta = &spec.Update_TfAddK8SNodes{
			TfAddK8SNodes: &spec.Update_TerraformerAddK8SNodes{
				Kind: &spec.Update_TerraformerAddK8SNodes_New_{
					New: &spec.Update_TerraformerAddK8SNodes_New{
						Nodepool: created,
					},
				},
			},
		}
	} else {
		update.Delta = &spec.Update_TfAddLoadBalancerNodes{
			TfAddLoadBalancerNodes: &spec.Update_TerraformerAddLoadBalancerNodes{
				Handle: clusterID,
				Kind: &spec.Update_TerraformerAddLoadBalancerNodes_New_{
					New: &spec.Update_TerraformerAddLoadBalancerNodes_New{
						Nodepool: created,
					},
				},
			},
		}
	}

	return &spec.Task{
		Do: &spec.Task_Update{
			Update: update,
		},
	}
}

// buildNodesTask returns the task building the passed in nodes into the nodepool of the current state.
func buildNodesTask(current *spec.Clusters, clusterID, nodepool string, nodes []*spec.Node) *spec.Task {
	state := proto.Clone(current).(*spec.Clusters)

	update := &spec.Update{
		State: &spec.Update_State{
			K8S:           state.K8S,
			LoadBalancers: state.GetLoadBalancers().GetClusters(),
		},
	}

	if clusterID == state.GetK8S().GetClusterInfo().Id() {
		update.Delta = &spec.Update_TfAddK8SNodes{
			TfAddK8SNodes: &spec.Update_TerraformerAddK8SNodes{
				Kind: &spec.Update_TerraformerAddK8SNodes_Existing_{
					Existing: &spec.Update_TerraformerAddK8SNodes_Existing{
						Nodepool: nodepool,
						Nodes:    nodes,
					},
				},
			},
		}
	} else {
		update.Delta = &spec.Update_TfAddLoadBalancerNodes{
			TfAddLoadBalancerNodes: &spec.Update_TerraformerAddLoadBalancerNodes{
				Handle: clusterID,
				Kind: &spec.Update_TerraformerAddLoadBalancerNodes_Existing_{
					Existing: &spec.Update_TerraformerAddLoadBalancerNodes_Existing{
						Nodepool: nodepool,
						Nodes:    nodes,
					},
				},
			},
		}
	}

	return &spec.Task{
		Do: &spec.Task_Update{
			Update: update,
		},
	}
}

// completeInfraTask records what the task of the entry built, prepared or destroyed, from its
// result. Nodes it built are prepared next, and become built once prepared. A nodepool destroyed
// as a whole is removing while the common infrastructure only it used still exists, or else dropped.
func completeInfraTask(buffer map[string]*spec.InfraNodePool, key string, current *spec.Clusters, result *spec.TaskResult) error {
	e := buffer[key]
	// Worked on a copy, so a result that fails to be consumed leaves the task of the entry as it was.
	task := proto.Clone(e.Task.GetTask()).(*spec.Task)
	update := task.GetUpdate()

	switch update.GetDelta().(type) {
	// The VMs are built: the same task goes on to prepare them.
	case *spec.Update_TfAddK8SNodes, *spec.Update_TfAddLoadBalancerNodes:
		if built, ok := result.GetResult().(*spec.TaskResult_Update); ok {
			if err := task.ConsumeUpdateResult(built); err != nil {
				return err
			}
		}
		if !task.GetUpdate().PreparesSpawnedVMs() {
			return errors.New("the result of the build carries no built nodes")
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
			if !proto.Equal(e.Preparation, e.Task.GetPreparation()) {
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
		whole, deleted := update.DeletedNodes()
		if !whole {
			e.Destroyable = slices.DeleteFunc(e.Destroyable, func(n *spec.Node) bool { return slices.Contains(deleted, n.Name) })
			break
		}

		// The common infrastructure stays while another nodepool of the cluster uses it, including
		// those whose common infrastructure is still being created.
		var covering []*spec.NodePool
		if own := current.NodePoolsForCluster(e.ClusterId); own != nil {
			covering = nodepools.Dynamic(*own)
		}
		for other, o := range buffer {
			if other != key && o.ClusterId == e.ClusterId && o.Phase != phaseJoined && o.Phase != phaseRemoving {
				covering = append(covering, o.Nodepool)
			}
		}
		if !extofu.NeedsCommonInfra(covering, e.Nodepool) {
			delete(buffer, key)
			return nil
		}
		if err := transitionNodePoolPhase(e, nodePoolDestroyed); err != nil {
			return err
		}
		e.Destroyable = nil
	}

	// The task is done.
	e.Task = nil
	if e.NothingLeftToTrack() {
		delete(buffer, key)
	}
	return nil
}

// hasCommonInfra returns whether the common infrastructure the dynamic nodepool of the cluster
// needs exists: a nodepool of the current state, a registered nodepool or a nodepool whose
// nodes exist shares it.
func hasCommonInfra(buffer map[string]*spec.InfraNodePool, current *spec.Clusters, clusterID string, np *spec.NodePool) bool {
	if own := current.NodePoolsForCluster(clusterID); own != nil && !extofu.NeedsCommonInfra(*own, np) {
		return true
	}
	for _, e := range buffer {
		if e.ClusterId == clusterID && e.CommonInfraExists() && extofu.SameCommonInfra(e.Nodepool, np) {
			return true
		}
	}
	return false
}

// waitsForTeardown returns whether the desired nodepool waits for the buffer to tear down its entry,
// as it is being torn down, or is being added with other machines or common infrastructure.
func waitsForTeardown(e *spec.InfraNodePool, np *spec.NodePool) bool {
	if e == nil {
		return false
	}

	beingTornDown := e.Phase == phaseLeaving ||
		e.Phase == phaseDestroying ||
		e.Phase == phaseRemoving

	outdated := (e.Phase == phaseRegistering || e.Phase == phaseCovered) &&
		(!e.Nodepool.EqualInfra(np) || !extofu.SameCommonInfra(e.Nodepool, np))

	return beingTornDown || outdated
}

// ScheduleRemoveCommonInfra schedules the removal of the common infrastructure only the
// destroyed nodepool of the entry used, keeping what the other nodepools outside of the
// current state use, including those whose common infrastructure is removed after it.
func ScheduleRemoveCommonInfra(current *spec.Clusters, buffer map[string]*spec.InfraNodePool, removing *spec.InfraNodePool) *spec.TaskEvent {
	others := maps.Clone(buffer)
	delete(others, spec.WarmNodePoolBufferKey(removing.ClusterId, removing.Nodepool.Name))

	state := withBufferedNodePools(current, others)
	update := &spec.Update{
		State: &spec.Update_State{
			K8S:           state.K8S,
			LoadBalancers: state.GetLoadBalancers().GetClusters(),
		},
	}

	destroyed := proto.Clone(removing.Nodepool).(*spec.NodePool)

	if removing.ClusterId == state.GetK8S().GetClusterInfo().Id() {
		update.Delta = &spec.Update_DeletedK8SNodes_{
			DeletedK8SNodes: &spec.Update_DeletedK8SNodes{
				Kind: &spec.Update_DeletedK8SNodes_Whole{
					Whole: &spec.Update_DeletedK8SNodes_WholeNodePool{
						Nodepool: destroyed,
					},
				},
			},
		}
	} else {
		update.Delta = &spec.Update_DeletedLoadBalancerNodes_{
			DeletedLoadBalancerNodes: &spec.Update_DeletedLoadBalancerNodes{
				Handle: removing.ClusterId,
				Kind: &spec.Update_DeletedLoadBalancerNodes_Whole{
					Whole: &spec.Update_DeletedLoadBalancerNodes_WholeNodePool{
						Nodepool: destroyed,
					},
				},
			},
		}
	}

	return &spec.TaskEvent{
		Id:        uuid.New().String(),
		Timestamp: timestamppb.New(time.Now().UTC()),
		Event:     spec.Event_UPDATE,
		Task: &spec.Task{
			Do: &spec.Task_Update{
				Update: update,
			},
		},
		Description: fmt.Sprintf("Removing common infrastructure of destroyed nodepool %q", removing.Nodepool.Name),
		Pipeline: []*spec.Stage{
			{
				StageKind: &spec.Stage_Terraformer{
					Terraformer: &spec.StageTerraformer{
						Description: &spec.StageDescription{
							About:      "Reconciling common infrastructure",
							ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
						},
						SubPasses: []*spec.StageTerraformer_SubPass{
							{
								Kind: spec.StageTerraformer_UPDATE_COMMON_INFRA,
								Description: &spec.StageDescription{
									About:      "Removing common infrastructure no longer used",
									ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
								},
							},
						},
					},
				},
			},
		},
	}
}
