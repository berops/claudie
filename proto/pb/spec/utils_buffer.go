package spec

// WarmNodePoolBufferKey returns the key of the warm nodepool buffer entry
// for the nodepool of the kubernetes or loadbalancer cluster with the passed in id.
func WarmNodePoolBufferKey(clusterID, nodepool string) string {
	return clusterID + "/" + nodepool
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
