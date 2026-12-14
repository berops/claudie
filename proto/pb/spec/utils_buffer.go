package spec

import (
	"maps"
	"slices"
)

// WarmNodePoolBufferKey returns the key of the warm nodepool buffer entry
// for the nodepool of the kubernetes or loadbalancer cluster with the passed in id.
func WarmNodePoolBufferKey(clusterID, nodepool string) string {
	return clusterID + "/" + nodepool
}

// CommonInfraExists returns whether the common infrastructure of the nodepool of the entry
// exists: it is registered, or has nodes that were built. Destroyable nodes prove nothing, as the
// build that failed them may have failed creating the common infrastructure.
func (e *InfraNodePool) CommonInfraExists() bool {
	switch e.Phase {
	case InfraNodePool_COVERED:
		return true
	case InfraNodePool_REMOVING:
		return false
	default:
		return len(e.Leaving) > 0 || len(e.Built) > 0
	}
}

// Fail marks the task of the entry as failed, so that it is scheduled again.
func (e *InfraNodePool) Fail(description string) {
	e.Task.Status = Workflow_ERROR
	e.Task.Description = description

	switch e.Task.GetTask().GetUpdate().GetDelta().(type) {
	// A failed build or preparation may have left VMs of its nodes behind, which are destroyed
	// before they are built again, so that no other task renders them meanwhile.
	case *Update_TfAddK8SNodes, *Update_TfAddLoadBalancerNodes, *Update_AddedK8SNodes_, *Update_AddedLoadBalancerNodes_:
		e.Destroyable = append(e.Destroyable, e.Building...)
		e.Building = nil
	}
	// A failed destroy is retried as it is.
}

// TaskInProgress returns whether the buffer works on a task of the entry. A failed task is done with.
func (e *InfraNodePool) TaskInProgress() bool {
	return e.GetTask() != nil && e.Task.Status != Workflow_ERROR
}

// NothingLeftToTrack returns whether the entry can be removed from the buffer: its nodepool is
// joined, no task works on it, and it holds no nodes.
func (e *InfraNodePool) NothingLeftToTrack() bool {
	noNodes := len(e.GetLeaving())+len(e.GetDestroyable())+len(e.GetBuilding())+len(e.GetBuilt()) == 0
	return e.GetPhase() == InfraNodePool_JOINED && e.GetTask() == nil && noNodes
}

// NodePoolsOfUpdateTasks returns, keyed by buffer key, the nodepools the update task and the tasks
// behind it work on: those of their state, and the ones they add or delete as a whole.
// Create and delete tasks work on no nodepools of the buffer.
func (inFlight *TaskEvent) NodePoolsOfUpdateTasks() map[string][]*NodePool {
	out := make(map[string][]*NodePool)
	add := func(clusterID string, np *NodePool) {
		if np != nil {
			key := WarmNodePoolBufferKey(clusterID, np.Name)
			out[key] = append(out[key], np)
		}
	}
	for te := inFlight; te != nil; te = te.LowerPriority {
		update := te.GetTask().GetUpdate()

		k8s := update.GetState().GetK8S().GetClusterInfo()
		for _, np := range k8s.GetNodePools() {
			add(k8s.Id(), np)
		}
		for _, lb := range update.GetState().GetLoadBalancers() {
			for _, np := range lb.GetClusterInfo().GetNodePools() {
				add(lb.GetClusterInfo().Id(), np)
			}
		}

		// Nodepools the task adds or deletes as a whole, which its state may not hold.
		add(k8s.Id(), update.GetTfAddK8SNodes().GetNew().GetNodepool())
		add(k8s.Id(), update.GetDeletedK8SNodes().GetWhole().GetNodepool())
		addLB, deleteLB := update.GetTfAddLoadBalancerNodes(), update.GetDeletedLoadBalancerNodes()
		add(addLB.GetHandle(), addLB.GetNew().GetNodepool())
		add(deleteLB.GetHandle(), deleteLB.GetWhole().GetNodepool())
	}
	return out
}

// NodesOfUpdateTasks returns, keyed by buffer key, the names of the nodes of the nodepools the update
// task and the tasks behind it work on. A nodepool without nodes has an empty list.
func (inFlight *TaskEvent) NodesOfUpdateTasks() map[string][]string {
	out := make(map[string][]string)
	for key, nps := range inFlight.NodePoolsOfUpdateTasks() {
		out[key] = []string{}
		for _, np := range nps {
			for _, n := range np.GetNodes() {
				out[key] = append(out[key], n.GetName())
			}
		}
	}
	return out
}

// NodePoolChanges are the nodepools whose infrastructure a task changes.
type NodePoolChanges struct {
	all       bool
	clusters  map[string]bool // every nodepool of these clusters.
	nodepools map[string]bool // keyed by buffer key.
}

// All returns whether the changes change every nodepool, re-applying the whole infrastructure.
func (c NodePoolChanges) All() bool { return c.all }

// Of returns whether the changes change the nodepool of the cluster.
func (c NodePoolChanges) Of(clusterID, nodepool string) bool {
	return c.all || c.clusters[clusterID] || c.nodepools[WarmNodePoolBufferKey(clusterID, nodepool)]
}

// With returns the nodepools either of the changes change.
func (c NodePoolChanges) With(other NodePoolChanges) NodePoolChanges {
	out := NodePoolChanges{all: c.all || other.all, clusters: make(map[string]bool), nodepools: make(map[string]bool)}
	for _, changes := range []NodePoolChanges{c, other} {
		maps.Copy(out.clusters, changes.clusters)
		maps.Copy(out.nodepools, changes.nodepools)
	}
	return out
}

// RemovingNodePool returns the entry of the buffer holding a destroyed nodepool of the clusters
// whose common infrastructure is still to be removed, if any.
func (c *Clusters) RemovingNodePool(buffer map[string]*InfraNodePool) *InfraNodePool {
	for _, key := range slices.Sorted(maps.Keys(buffer)) {
		if e := buffer[key]; e.Phase == InfraNodePool_REMOVING && c.NodePoolsForCluster(e.ClusterId) != nil {
			return e
		}
	}
	return nil
}

// WaitsForBuffer returns whether the task changes the infrastructure of a nodepool the buffer
// still works on, which the task waits for. A failed task of the buffer is done with.
func (task *TaskEvent) WaitsForBuffer(buffer map[string]*InfraNodePool) bool {
	changed := task.ChangedNodePools()
	for _, e := range buffer {
		if e.TaskInProgress() && changed.Of(e.ClusterId, e.Nodepool.GetName()) {
			return true
		}
	}
	return false
}

// ChangedNodePools returns the nodepools whose infrastructure the task changes.
func (task *TaskEvent) ChangedNodePools() NodePoolChanges {
	c := NodePoolChanges{clusters: make(map[string]bool), nodepools: make(map[string]bool)}
	update := task.GetTask().GetUpdate()
	k8sID := update.GetState().GetK8S().GetClusterInfo().Id()
	mark := func(clusterID, nodepool string) {
		if nodepool != "" {
			c.nodepools[WarmNodePoolBufferKey(clusterID, nodepool)] = true
		}
	}
	for _, stage := range task.GetPipeline() {
		for _, pass := range stage.GetTerraformer().GetSubPasses() {
			switch pass.Kind {
			case StageTerraformer_BUILD_INFRASTRUCTURE, StageTerraformer_DESTROY_INFRASTRUCTURE:
				return NodePoolChanges{all: true}
			case StageTerraformer_UPDATE_INFRASTRUCTURE:
				if _, refresh := update.GetDelta().(*Update_None_); refresh {
					return NodePoolChanges{all: true}
				}
				if del := update.GetDeleteLoadBalancer(); del != nil {
					c.clusters[del.Handle] = true
				}
				// The moves only change the autoscaler config. Applying the VMs of the nodepool would recreate
				// those a failed buffer destroy removed, as they are still rendered from its Destroyable nodes.
				mark(k8sID, update.GetTfMoveNodePoolToAutoscaled().GetNodepool())
				mark(k8sID, update.GetTfMoveNodePoolFromAutoscaled().GetNodepool())
			case StageTerraformer_API_PORT_ON_KUBERNETES:
				c.clusters[k8sID] = true
			case StageTerraformer_UPDATE_COMMON_INFRA:
				// Applying the roles applies the whole common infrastructure, which may replace
				// the resources its nodepools use.
				if handle := update.ChangedRolesOf(); handle != "" {
					c.clusters[handle] = true
				}
			case StageTerraformer_UPDATE_NODEPOOLS:
				k8s, lb := update.GetTfAddK8SNodes(), update.GetTfAddLoadBalancerNodes()
				mark(k8sID, k8s.GetExisting().GetNodepool())
				mark(k8sID, k8s.GetNew().GetNodepool().GetName())
				mark(lb.GetHandle(), lb.GetExisting().GetNodepool())
				mark(lb.GetHandle(), lb.GetNew().GetNodepool().GetName())
			}
		}
	}
	return c
}

// DeletedNodes returns whether the update destroys a whole nodepool, or else the nodes it destroys.
func (update *Update) DeletedNodes() (whole bool, nodes []string) {
	var partial []*Node
	if del := update.GetDeletedK8SNodes(); del != nil {
		whole, partial = del.GetWhole() != nil, del.GetPartial().GetNodes()
	} else {
		del := update.GetDeletedLoadBalancerNodes()
		whole, partial = del.GetWhole() != nil, del.GetPartial().GetNodes()
	}
	for _, n := range partial {
		nodes = append(nodes, n.Name)
	}
	return whole, nodes
}

// ChangedRolesOf returns the loadbalancer whose roles the update changes, if any.
func (update *Update) ChangedRolesOf() string {
	switch delta := update.GetDelta().(type) {
	case *Update_TfAddLoadBalancerRoles:
		return delta.TfAddLoadBalancerRoles.Handle
	case *Update_DeleteLoadBalancerRoles_:
		return delta.DeleteLoadBalancerRoles.Handle
	case *Update_TfReplaceRoleExternalSettings:
		return delta.TfReplaceRoleExternalSettings.Handle
	default:
		return ""
	}
}

// AddedNodePool returns the cluster and the name of the nodepool the update adds, if any.
func (update *Update) AddedNodePool() (clusterID, nodepool string) {
	if np := update.GetTfAddK8SNodes().GetNew().GetNodepool(); np != nil {
		return update.GetState().GetK8S().GetClusterInfo().Id(), np.Name
	}
	if add := update.GetTfAddLoadBalancerNodes(); add.GetNew() != nil {
		return add.Handle, add.GetNew().GetNodepool().GetName()
	}
	if join := update.GetAddedK8SNodes(); join.GetNewNodePool() {
		return update.GetState().GetK8S().GetClusterInfo().Id(), join.GetNodepool()
	}
	if join := update.GetAddedLoadBalancerNodes(); join.GetNewNodePool() {
		return join.GetHandle(), join.GetNodePool()
	}
	return "", ""
}
