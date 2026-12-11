package service

import (
	"maps"
	"slices"

	"github.com/berops/claudie/internal/clusters"
	"github.com/berops/claudie/internal/nodepools"
	"github.com/berops/claudie/proto/pb/spec"
	"github.com/rs/zerolog/log"

	"google.golang.org/protobuf/proto"
)

// The warm nodepool buffer records the infrastructure of dynamic nodepools that exists, or may
// exist, outside of the current state: nodepools being added or destroyed as a whole, and nodes
// leaving the cluster. Every reader takes that infrastructure from the buffer, whatever order
// the tasks working on it commit in.

// markNodesLeaving records the passed in nodes of the nodepool as leaving the cluster.
func markNodesLeaving(buffer map[string]*spec.InfraNodePool, clusterID string, np *spec.NodePool, nodes []*spec.Node, wholeNodePool bool) {
	if np.GetDynamicNodePool() == nil {
		return
	}

	var (
		key               = spec.WarmNodePoolBufferKey(clusterID, np.Name)
		e, alreadyTracked = buffer[key]
	)

	// A nodepool already in the cluster gets an entry once its nodes start leaving, to hold them until they are destroyed.
	if !alreadyTracked {
		e = &spec.InfraNodePool{
			ClusterId: clusterID,
			Nodepool:  nodepools.WithoutNodes(np),
			Phase:     phaseJoined,
		}
		buffer[key] = e
	}

	if wholeNodePool {
		if err := transitionNodePoolPhase(e, nodePoolDrainScheduled); err != nil {
			log.Error().Err(err).Msg("Skipping a transition of the warm nodepool buffer")
		}
	}

	leaving := nodepools.NodeNames(nodes)
	isLeaving := func(n *spec.Node) bool { return slices.Contains(leaving, n.Name) }

	e.Building = slices.DeleteFunc(e.Building, isLeaving)
	e.Built = slices.DeleteFunc(e.Built, isLeaving)

	for _, n := range nodes {
		if !slices.ContainsFunc(e.Leaving, func(l *spec.Node) bool { return l.Name == n.Name }) {
			e.Leaving = append(e.Leaving, proto.Clone(n).(*spec.Node))
		}
	}
}

// markInFlightChanges records in the nodepool buffer what the InFlight task, and the tasks it was scheduled
// in front of, work on outside of the current state: the nodepools they add, and the nodes they
// remove, from the moment they are scheduled.
func markInFlightChanges(buffer map[string]*spec.InfraNodePool, inFlight *spec.TaskEvent) {
	for te := inFlight; te != nil; te = te.LowerPriority {
		update := te.GetTask().GetUpdate()
		state := update.GetState()
		k8sID := state.GetK8S().GetClusterInfo().Id()

		switch delta := update.GetDelta().(type) {
		case *spec.Update_TfAddK8SNodes:
			var (
				added      = delta.TfAddK8SNodes.GetNew().GetNodepool()
				key        = spec.WarmNodePoolBufferKey(k8sID, added.GetName())
				_, tracked = buffer[key]
				isDynamic  = added.GetDynamicNodePool() != nil
			)

			// A new dynamic nodepool is tracked as registering until the task commits it.
			if isDynamic && !tracked {
				buffer[key] = &spec.InfraNodePool{
					ClusterId: k8sID,
					Nodepool:  nodepools.WithoutNodes(added),
					Phase:     phaseRegistering,
				}
			}
		case *spec.Update_TfAddLoadBalancerNodes:
			var (
				handle     = delta.TfAddLoadBalancerNodes.Handle
				added      = delta.TfAddLoadBalancerNodes.GetNew().GetNodepool()
				key        = spec.WarmNodePoolBufferKey(handle, added.GetName())
				_, tracked = buffer[key]
				isDynamic  = added.GetDynamicNodePool() != nil
			)

			// A new dynamic nodepool is tracked as registering until the task commits it.
			if isDynamic && !tracked {
				buffer[key] = &spec.InfraNodePool{
					ClusterId: handle,
					Nodepool:  nodepools.WithoutNodes(added),
					Phase:     phaseRegistering,
				}
			}
		case *spec.Update_KDeleteNodes:
			del := delta.KDeleteNodes
			if np := nodepools.FindByName(del.Nodepool, state.GetK8S().GetClusterInfo().GetNodePools()); np != nil {
				if del.WithNodePool {
					markNodesLeaving(buffer, k8sID, np, np.Nodes, true)
				} else {
					markNodesLeaving(buffer, k8sID, np, nodepools.CloneTargetNodes(np, del.Nodes), false)
				}
			}
		case *spec.Update_DeletedK8SNodes_:
			del := delta.DeletedK8SNodes
			if whole := del.GetWhole().GetNodepool(); whole != nil {
				markNodesLeaving(buffer, k8sID, whole, whole.Nodes, true)
			} else if np := nodepools.FindByName(del.GetPartial().GetNodepool(), state.GetK8S().GetClusterInfo().GetNodePools()); np != nil {
				markNodesLeaving(buffer, k8sID, np, del.GetPartial().GetNodes(), false)
			}
		case *spec.Update_DeletedLoadBalancerNodes_:
			del := delta.DeletedLoadBalancerNodes
			if whole := del.GetWhole().GetNodepool(); whole != nil {
				markNodesLeaving(buffer, del.Handle, whole, whole.Nodes, true)
			} else if lbIndex := clusters.IndexLoadbalancerById(del.Handle, state.GetLoadBalancers()); lbIndex >= 0 {
				partial := del.GetPartial()
				lbNodePools := state.LoadBalancers[lbIndex].ClusterInfo.NodePools
				if np := nodepools.FindByName(partial.GetNodepool(), lbNodePools); np != nil {
					markNodesLeaving(buffer, del.Handle, np, partial.GetNodes(), false)
				}
			}
		}
	}
}

// removal is what a task removes: whole clusters, whole nodepools and nodes, keyed by cluster id.
type removal struct {
	// all is set by a Delete task, which removes the cluster and all its load balancers.
	all       bool
	clusters  []string
	nodepools map[string][]string
	nodes     map[string][]string // keyed by buffer key.

	// leavesVMsToBuffer holds the clusters whose removed nodes the task only takes out of use;
	// their VMs are destroyed by the buffer after the task commits.
	leavesVMsToBuffer map[string]bool
}

// removes reports whether the task removes the node of the nodepool of the cluster, on its own or
// with its nodepool or cluster. An empty node asks whether the whole nodepool is removed.
func (r removal) removes(clusterID, nodepool, node string) bool {
	if r.all || slices.Contains(r.clusters, clusterID) || slices.Contains(r.nodepools[clusterID], nodepool) {
		return true
	}
	return slices.Contains(r.nodes[spec.WarmNodePoolBufferKey(clusterID, nodepool)], node)
}

// removeFrom deletes from c the load balancers, nodepools and nodes the task removed.
func (r removal) removeFrom(c *spec.Clusters) {
	if r.all || c.GetK8S() == nil {
		return
	}

	if lbs := c.GetLoadBalancers(); lbs != nil {
		lbs.Clusters = slices.DeleteFunc(
			lbs.Clusters,
			func(lb *spec.LBcluster) bool { return slices.Contains(r.clusters, lb.ClusterInfo.Id()) },
		)
	}

	for _, clusterID := range c.ClusterIDs() {
		nps := c.NodePoolsForCluster(clusterID)
		*nps = slices.DeleteFunc(
			*nps,
			func(np *spec.NodePool) bool { return slices.Contains(r.nodepools[clusterID], np.Name) },
		)
		for _, np := range *nps {
			nodepools.DeleteNodes(np, r.nodes[spec.WarmNodePoolBufferKey(clusterID, np.Name)])
		}
	}
}

// removedBy returns what the task removes from the clusters.
func removedBy(task *spec.Task) removal {
	r := removal{
		nodepools:         make(map[string][]string),
		nodes:             make(map[string][]string),
		leavesVMsToBuffer: make(map[string]bool),
	}

	if task.GetDelete() != nil {
		r.all = true
		return r
	}

	var (
		update      = task.GetUpdate()
		k8sID       = update.GetState().GetK8S().GetClusterInfo().Id()
		removeNodes = func(clusterID, nodepool string, nodes []string, whole bool) {
			if whole {
				r.nodepools[clusterID] = append(r.nodepools[clusterID], nodepool)
				return
			}

			key := spec.WarmNodePoolBufferKey(clusterID, nodepool)
			r.nodes[key] = append(r.nodes[key], nodes...)
		}
	)

	switch delta := update.GetDelta().(type) {
	case *spec.Update_DeleteLoadBalancer_:
		r.clusters = append(r.clusters, delta.DeleteLoadBalancer.Handle)
	case *spec.Update_KDeleteNodes:
		r.leavesVMsToBuffer[k8sID] = true
		removeNodes(k8sID, delta.KDeleteNodes.Nodepool, delta.KDeleteNodes.Nodes, delta.KDeleteNodes.WithNodePool)
	case *spec.Update_DeletedK8SNodes_:
		r.leavesVMsToBuffer[k8sID] = true
		del := delta.DeletedK8SNodes
		if whole := del.GetWhole().GetNodepool(); whole != nil {
			removeNodes(k8sID, whole.Name, nil, true)
		} else {
			removeNodes(k8sID, del.GetPartial().GetNodepool(), nodepools.NodeNames(del.GetPartial().GetNodes()), false)
		}
	case *spec.Update_DeletedLoadBalancerNodes_:
		del := delta.DeletedLoadBalancerNodes
		r.leavesVMsToBuffer[del.Handle] = true
		if whole := del.GetWhole().GetNodepool(); whole != nil {
			removeNodes(del.Handle, whole.Name, nil, true)
		} else {
			removeNodes(del.Handle, del.GetPartial().GetNodepool(), nodepools.NodeNames(del.GetPartial().GetNodes()), false)
		}
	}
	return r
}

// bufferedInfraToKeep returns, keyed by cluster id, the buffer's nodes and nodepools the task doesn't
// remove itself; the task renders them so their infrastructure isn't destroyed.
func bufferedInfraToKeep(buffer map[string]*spec.InfraNodePool, task *spec.Task) map[string]*spec.Update_BufferedNodes {
	var (
		removed = removedBy(task)
		keep    = make(map[string]*spec.Update_BufferedNodes)
	)

	for _, key := range slices.Sorted(maps.Keys(buffer)) {
		var (
			e    = buffer[key]
			name = e.GetNodepool().GetName()
		)

		var nodesToKeep []*spec.Node
		for _, n := range slices.Concat(e.Leaving, e.Destroyable, e.Building, e.Built) {
			if !removed.removes(e.ClusterId, name, n.Name) {
				nodesToKeep = append(nodesToKeep, proto.Clone(n).(*spec.Node))
			}
		}

		// A nodepool that isn't joined keeps its common infrastructure even without nodes, unless the task removes it.
		notJoined := e.Phase != phaseJoined
		commonInfraToKeep := notJoined && !removed.removes(e.ClusterId, name, "")
		if len(nodesToKeep) == 0 && !commonInfraToKeep {
			continue
		}

		np := nodepools.WithoutNodes(e.Nodepool)
		nodepools.AppendDynamicNodes(np, nodesToKeep)
		if keep[e.ClusterId] == nil {
			keep[e.ClusterId] = new(spec.Update_BufferedNodes)
		}
		keep[e.ClusterId].Nodepools = append(keep[e.ClusterId].Nodepools, np)
	}

	if len(keep) == 0 {
		return nil
	}
	return keep
}

// withBufferedNodePools returns a copy of the state with the nodepools the buffer holds outside
// of it merged in, without nodes, so that destroying the clusters also renders their infrastructure.
func withBufferedNodePools(state *spec.Clusters, buffer map[string]*spec.InfraNodePool) *spec.Clusters {
	if state == nil {
		return nil
	}
	out := proto.Clone(state).(*spec.Clusters)
	for _, key := range slices.Sorted(maps.Keys(buffer)) {
		e := buffer[key]
		if e.Phase == phaseJoined {
			continue
		}
		if nps := out.NodePoolsForCluster(e.ClusterId); nps != nil && nodepools.FindByName(e.Nodepool.Name, *nps) == nil {
			*nps = append(*nps, nodepools.WithoutNodes(e.Nodepool))
		}
	}
	return out
}

// withoutCarriedNodePools removes from the state of the committed task the nodepools outside of
// the current state it only carries, as [withBufferedNodePools] merged them in to keep their
// common infrastructure: the dynamic nodepools without nodes the current state lacks and the task
// does not add, whether or not the buffer still holds them.
func withoutCarriedNodePools(state, current *spec.Clusters, update *spec.Update) {
	addedCluster, added := update.AddedNodePool()
	for _, clusterID := range state.ClusterIDs() {
		nps, was := state.NodePoolsForCluster(clusterID), current.NodePoolsForCluster(clusterID)
		if nps == nil || was == nil {
			continue
		}
		*nps = slices.DeleteFunc(*nps, func(np *spec.NodePool) bool {
			carried := np.GetDynamicNodePool() != nil && len(np.Nodes) == 0 && nodepools.FindByName(np.Name, *was) == nil
			return carried && (clusterID != addedCluster || np.Name != added)
		})
	}
}

// rotateCredentials updates the credentials of the passed in nodepools with those of the provider
// of the same name in the desired state, which also covers nodepools no longer part of it.
// Returns whether any credential was updated.
func rotateCredentials(desired *spec.Clusters, nps ...*spec.NodePool) (updated bool) {
	var (
		providers = make(map[string]*spec.Provider)
		collect   = func(nps []*spec.NodePool) {
			for _, np := range nps {
				if p := np.GetDynamicNodePool().GetProvider(); p != nil {
					providers[p.SpecName] = p
				}
			}
		}
	)

	collect(desired.GetK8S().GetClusterInfo().GetNodePools())
	for _, lb := range desired.GetLoadBalancers().GetClusters() {
		collect(lb.GetClusterInfo().GetNodePools())
	}

	for _, np := range nps {
		var (
			current = np.GetDynamicNodePool().GetProvider()
			from    = providers[current.GetSpecName()]
		)
		if !current.CredentialsEqual(from) && current.CopyCredentials(from) {
			updated = true
		}
	}
	return updated
}
