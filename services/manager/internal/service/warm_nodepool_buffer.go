package service

import (
	"iter"
	"maps"
	"slices"

	"github.com/berops/claudie/internal/clusters"
	"github.com/berops/claudie/internal/extemplates/extofu"
	"github.com/berops/claudie/internal/nodepools"
	"github.com/berops/claudie/proto/pb/spec"
	"github.com/rs/zerolog/log"

	"google.golang.org/protobuf/proto"
)

// The warm nodepool buffer records the infrastructure of dynamic nodepools that exists, or may
// exist, outside of the current state: nodepools being added or destroyed as a whole, and nodes
// leaving the cluster. Every reader takes that infrastructure from the buffer, whatever order
// the tasks working on it commit in.

// bufferEntry returns the entry of the nodepool of the cluster, created in the passed in phase if
// the buffer has none.
func bufferEntry(buffer map[string]*spec.InfraNodePool, clusterID string, np *spec.NodePool, phase spec.InfraNodePool_Phase) *spec.InfraNodePool {
	key := spec.WarmNodePoolBufferKey(clusterID, np.Name)
	e, ok := buffer[key]
	if !ok {
		e = &spec.InfraNodePool{ClusterId: clusterID, Nodepool: nodepools.WithoutNodes(np), Phase: phase}
		buffer[key] = e
	}
	return e
}

// leave records the passed in nodes of the nodepool as leaving the cluster.
func leave(buffer map[string]*spec.InfraNodePool, clusterID string, np *spec.NodePool, nodes []*spec.Node, whole bool) {
	if np.GetDynamicNodePool() == nil {
		return
	}
	e := bufferEntry(buffer, clusterID, np, phaseJoined)
	if whole {
		if err := transitionNodePoolPhase(e, wholeDrainScheduled); err != nil {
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

func loadBalancerNodePools(state *spec.Update_State, handle string) []*spec.NodePool {
	if i := clusters.IndexLoadbalancerById(handle, state.GetLoadBalancers()); i >= 0 {
		return state.LoadBalancers[i].ClusterInfo.NodePools
	}
	return nil
}

// recordInFlight records in the buffer what the InFlight task, and the tasks it was scheduled
// in front of, work on outside of the current state: the nodepools they add, and the nodes they
// remove, from the moment they are scheduled.
func recordInFlight(buffer map[string]*spec.InfraNodePool, inFlight *spec.TaskEvent) {
	for te := inFlight; te != nil; te = te.LowerPriority {
		update := te.GetTask().GetUpdate()
		state := update.GetState()
		k8sID := state.GetK8S().GetClusterInfo().Id()

		switch delta := update.GetDelta().(type) {
		case *spec.Update_TfAddK8SNodes:
			if np := delta.TfAddK8SNodes.GetNew().GetNodepool(); np.GetDynamicNodePool() != nil {
				bufferEntry(buffer, k8sID, np, phaseRegistering)
			}
		case *spec.Update_TfAddLoadBalancerNodes:
			if np := delta.TfAddLoadBalancerNodes.GetNew().GetNodepool(); np.GetDynamicNodePool() != nil {
				bufferEntry(buffer, delta.TfAddLoadBalancerNodes.Handle, np, phaseRegistering)
			}
		case *spec.Update_KDeleteNodes:
			del := delta.KDeleteNodes
			if np := nodepools.FindByName(del.Nodepool, state.GetK8S().GetClusterInfo().GetNodePools()); np != nil {
				if del.WithNodePool {
					leave(buffer, k8sID, np, np.Nodes, true)
				} else {
					leave(buffer, k8sID, np, nodepools.CloneTargetNodes(np, del.Nodes), false)
				}
			}
		case *spec.Update_DeletedK8SNodes_:
			del := delta.DeletedK8SNodes
			if whole := del.GetWhole().GetNodepool(); whole != nil {
				leave(buffer, k8sID, whole, whole.Nodes, true)
			} else if np := nodepools.FindByName(del.GetPartial().GetNodepool(), state.GetK8S().GetClusterInfo().GetNodePools()); np != nil {
				leave(buffer, k8sID, np, del.GetPartial().GetNodes(), false)
			}
		case *spec.Update_DeletedLoadBalancerNodes_:
			del := delta.DeletedLoadBalancerNodes
			if whole := del.GetWhole().GetNodepool(); whole != nil {
				leave(buffer, del.Handle, whole, whole.Nodes, true)
			} else if np := nodepools.FindByName(del.GetPartial().GetNodepool(), loadBalancerNodePools(state, del.Handle)); np != nil {
				leave(buffer, del.Handle, np, del.GetPartial().GetNodes(), false)
			}
		}
	}
}

// removal is what a task removes: whole clusters, whole nodepools and nodes, keyed by cluster id.
type removal struct {
	all       bool
	clusters  []string
	nodepools map[string][]string
	nodes     map[string][]string // keyed by buffer key.

	// drains holds the clusters whose removed nodes the task only drains, leaving the
	// destruction of their infrastructure to the buffer.
	drains map[string]bool
}

func (r removal) removes(clusterID, nodepool, node string) bool {
	if r.all || slices.Contains(r.clusters, clusterID) || slices.Contains(r.nodepools[clusterID], nodepool) {
		return true
	}
	return slices.Contains(r.nodes[spec.WarmNodePoolBufferKey(clusterID, nodepool)], node)
}

// removeFrom removes from the clusters the loadbalancers, nodepools and nodes the task removes.
func (r removal) removeFrom(c *spec.Clusters) {
	if r.all || c.GetK8S() == nil {
		return
	}
	if lbs := c.GetLoadBalancers(); lbs != nil {
		lbs.Clusters = slices.DeleteFunc(lbs.Clusters, func(lb *spec.LBcluster) bool { return slices.Contains(r.clusters, lb.ClusterInfo.Id()) })
	}
	for _, clusterID := range clusterIDs(c) {
		nps := clusterNodePools(c, clusterID)
		*nps = slices.DeleteFunc(*nps, func(np *spec.NodePool) bool { return slices.Contains(r.nodepools[clusterID], np.Name) })
		for _, np := range *nps {
			nodepools.DeleteNodes(np, r.nodes[spec.WarmNodePoolBufferKey(clusterID, np.Name)])
		}
	}
}

// removedBy returns what the task removes from the clusters.
func removedBy(task *spec.Task) removal {
	r := removal{nodepools: make(map[string][]string), nodes: make(map[string][]string), drains: make(map[string]bool)}
	if task.GetDelete() != nil {
		r.all = true
		return r
	}

	update := task.GetUpdate()
	k8sID := update.GetState().GetK8S().GetClusterInfo().Id()
	removeNodes := func(clusterID, nodepool string, nodes []string, whole bool) {
		if whole {
			r.nodepools[clusterID] = append(r.nodepools[clusterID], nodepool)
			return
		}
		key := spec.WarmNodePoolBufferKey(clusterID, nodepool)
		r.nodes[key] = append(r.nodes[key], nodes...)
	}

	switch delta := update.GetDelta().(type) {
	case *spec.Update_DeleteLoadBalancer_:
		r.clusters = append(r.clusters, delta.DeleteLoadBalancer.Handle)
	case *spec.Update_KDeleteNodes:
		r.drains[k8sID] = true
		removeNodes(k8sID, delta.KDeleteNodes.Nodepool, delta.KDeleteNodes.Nodes, delta.KDeleteNodes.WithNodePool)
	case *spec.Update_DeletedK8SNodes_:
		r.drains[k8sID] = true
		del := delta.DeletedK8SNodes
		if whole := del.GetWhole().GetNodepool(); whole != nil {
			removeNodes(k8sID, whole.Name, nil, true)
		} else {
			removeNodes(k8sID, del.GetPartial().GetNodepool(), nodepools.NodeNames(del.GetPartial().GetNodes()), false)
		}
	case *spec.Update_DeletedLoadBalancerNodes_:
		del := delta.DeletedLoadBalancerNodes
		r.drains[del.Handle] = true
		if whole := del.GetWhole().GetNodepool(); whole != nil {
			removeNodes(del.Handle, whole.Name, nil, true)
		} else {
			removeNodes(del.Handle, del.GetPartial().GetNodepool(), nodepools.NodeNames(del.GetPartial().GetNodes()), false)
		}
	}
	return r
}

// releaseCommitted hands over to the buffer the nodes the committed task drained, and drops
// the infrastructure it destroyed. When the task replaced the current state, the nodepools
// that are part of it are no longer outside.
func releaseCommitted(buffer map[string]*spec.InfraNodePool, task *spec.Task, current *spec.Clusters, replacedCurrent bool) {
	removed := removedBy(task)
	registeredCluster, registeredNodePool := addedNodePool(task.GetUpdate())
	for key, e := range buffer {
		name := e.GetNodepool().GetName()
		whole := removed.removes(e.ClusterId, name, "")
		switch {
		case whole && (e.Phase == phaseRemoving || !removed.drains[e.ClusterId]):
			delete(buffer, key)
			continue
		case removed.drains[e.ClusterId]:
			e.Leaving = destroyIf(e, e.Leaving, func(n *spec.Node) bool { return whole || removed.removes(e.ClusterId, name, n.Name) })
			if whole {
				if err := transitionNodePoolPhase(e, drainCommitted); err != nil {
					log.Error().Err(err).Msg("Skipping a transition of the warm nodepool buffer")
				}
			}
		default:
			e.Leaving = slices.DeleteFunc(e.Leaving, func(n *spec.Node) bool { return removed.removes(e.ClusterId, name, n.Name) })
		}

		if replacedCurrent {
			nps := clusterNodePools(current, e.ClusterId)
			if nps == nil {
				// The cluster no longer exists, along with its infrastructure.
				delete(buffer, key)
				continue
			}
			if np := nodepools.FindByName(name, *nps); np != nil {
				if err := transitionNodePoolPhase(e, joined); err != nil {
					log.Error().Err(err).Msg("Skipping a transition of the warm nodepool buffer")
				}
				joinedNodes := nodepools.NodeNames(np.Nodes)
				isJoined := func(n *spec.Node) bool { return slices.Contains(joinedNodes, n.Name) }
				e.Built = slices.DeleteFunc(e.Built, isJoined)
				// A drained node the committed state holds again, as a rollback joined it back, is kept.
				e.Destroyable = slices.DeleteFunc(e.Destroyable, isJoined)
			}
		}
		if e.Phase != phaseJoined && e.ClusterId == registeredCluster && name == registeredNodePool {
			if err := transitionNodePoolPhase(e, added); err != nil {
				log.Error().Err(err).Msg("Skipping a transition of the warm nodepool buffer")
			}
		}

		if done(e) {
			delete(buffer, key)
		}
	}
}

// addedNodePool returns the cluster and the name of the nodepool the update adds, if any.
func addedNodePool(update *spec.Update) (clusterID, nodepool string) {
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

// done returns whether the buffer no longer tracks any infrastructure of the entry.
func done(e *spec.InfraNodePool) bool {
	return e.Phase == phaseJoined && e.Task == nil && len(slices.Concat(e.Leaving, e.Destroyable, e.Building, e.Built)) == 0
}

// findNodePool returns the nodepool of the cluster with the passed in id, or nil if there is no
// such cluster or nodepool.
func findNodePool(c *spec.Clusters, clusterID, name string) *spec.NodePool {
	if nps := clusterNodePools(c, clusterID); nps != nil {
		return nodepools.FindByName(name, *nps)
	}
	return nil
}

// clusterNodePools returns a pointer to the nodepools of the kubernetes cluster or of the
// loadbalancer with the passed in id, or nil if there is no such cluster.
func clusterNodePools(c *spec.Clusters, clusterID string) *[]*spec.NodePool {
	if c.GetK8S() == nil {
		return nil
	}
	if c.K8S.ClusterInfo.Id() == clusterID {
		return &c.K8S.ClusterInfo.NodePools
	}
	if i := clusters.IndexLoadbalancerById(clusterID, c.GetLoadBalancers().GetClusters()); i >= 0 {
		return &c.LoadBalancers.Clusters[i].ClusterInfo.NodePools
	}
	return nil
}

// heldNodeNames returns the names of the nodes of the nodepool whose infrastructure the buffer
// still holds.
func heldNodeNames(buffer map[string]*spec.InfraNodePool, clusterID, nodepool string) []string {
	e := buffer[spec.WarmNodePoolBufferKey(clusterID, nodepool)]
	return nodepools.NodeNames(slices.Concat(e.GetLeaving(), e.GetDestroyable()))
}

// holdsNodePool returns whether the nodepool the buffer holds is the desired nodepool. A nodepool
// of the current state is, as its nodes are built as part of it until a rolling update replaces it.
// One outside of it is as long as it has the same common infrastructure and machines.
func holdsNodePool(e *spec.InfraNodePool, np *spec.NodePool) bool {
	if e.Phase == phaseJoined {
		return true
	}
	held, desired := e.Nodepool.GetDynamicNodePool(), np.GetDynamicNodePool()
	sameMachines := held.GetServerType() == desired.GetServerType() &&
		held.GetImage() == desired.GetImage() &&
		held.GetStorageDiskSize() == desired.GetStorageDiskSize() &&
		held.GetZone() == desired.GetZone() &&
		held.GetSpot() == desired.GetSpot() &&
		proto.Equal(held.GetMachineSpec(), desired.GetMachineSpec())
	return sameMachines && extofu.SameCommonInfra(e.Nodepool, np)
}

// reusableNodes returns the nodes of the desired nodepool the buffer builds or built, for the
// desired state to keep, as long as the buffer does not tear the nodepool down and holds it.
// Nodes still being built are returned without any of their infrastructure.
func reusableNodes(buffer map[string]*spec.InfraNodePool, clusterID string, np *spec.NodePool) []*spec.Node {
	if heldForTeardown(buffer, clusterID, np) {
		return nil
	}
	e := buffer[spec.WarmNodePoolBufferKey(clusterID, np.Name)]
	out := nodepools.CloneNodes(e.GetBuilt())
	for _, n := range e.GetBuilding() {
		out = append(out, &spec.Node{Name: n.Name, NodeType: n.NodeType, Status: n.Status})
	}
	return out
}

// bufferedNodes returns, keyed by cluster id, the nodes outside of the current state, leaving
// or being built, that the task does not remove itself, in copies of their nodepools holding
// only them, and the nodepools outside of the current state the task does not remove, even
// without nodes, as their common infrastructure exists until it is removed.
func bufferedNodes(buffer map[string]*spec.InfraNodePool, task *spec.Task) map[string]*spec.Update_BufferedNodes {
	removed := removedBy(task)
	out := make(map[string]*spec.Update_BufferedNodes)
	for _, key := range slices.Sorted(maps.Keys(buffer)) {
		e := buffer[key]
		name := e.GetNodepool().GetName()
		var nodes []*spec.Node
		for _, n := range slices.Concat(e.Leaving, e.Destroyable, e.Building, e.Built) {
			if !removed.removes(e.ClusterId, name, n.Name) {
				nodes = append(nodes, proto.Clone(n).(*spec.Node))
			}
		}
		carried := e.Phase != phaseJoined && !removed.removes(e.ClusterId, name, "")
		if len(nodes) == 0 && !carried {
			continue
		}
		np := nodepools.WithoutNodes(e.Nodepool)
		np.Nodes = nodes
		if out[e.ClusterId] == nil {
			out[e.ClusterId] = new(spec.Update_BufferedNodes)
		}
		out[e.ClusterId].Nodepools = append(out[e.ClusterId].Nodepools, np)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// withOutsideNodePools returns a copy of the state with the nodepools outside of it merged in,
// without nodes, so that destroying the clusters also renders their infrastructure.
func withOutsideNodePools(state *spec.Clusters, buffer map[string]*spec.InfraNodePool) *spec.Clusters {
	if state == nil {
		return nil
	}
	out := proto.Clone(state).(*spec.Clusters)
	for _, key := range slices.Sorted(maps.Keys(buffer)) {
		e := buffer[key]
		if e.Phase == phaseJoined {
			continue
		}
		if nps := clusterNodePools(out, e.ClusterId); nps != nil && nodepools.FindByName(e.Nodepool.Name, *nps) == nil {
			*nps = append(*nps, nodepools.WithoutNodes(e.Nodepool))
		}
	}
	return out
}

// withoutCarriedNodePools removes from the state of the committed task the nodepools outside of
// the current state it only carries, as [withOutsideNodePools] merged them in to keep their
// common infrastructure: the dynamic nodepools without nodes the current state lacks and the task
// does not add, whether or not the buffer still holds them.
func withoutCarriedNodePools(state, current *spec.Clusters, update *spec.Update) {
	addedCluster, added := addedNodePool(update)
	for _, clusterID := range clusterIDs(state) {
		nps, was := clusterNodePools(state, clusterID), clusterNodePools(current, clusterID)
		if nps == nil || was == nil {
			continue
		}
		*nps = slices.DeleteFunc(*nps, func(np *spec.NodePool) bool {
			carried := np.GetDynamicNodePool() != nil && len(np.Nodes) == 0 && nodepools.FindByName(np.Name, *was) == nil
			return carried && (clusterID != addedCluster || np.Name != added)
		})
	}
}

// taskNodePools returns the nodepools the InFlight task, and the tasks it was scheduled in front
// of, render: those of their state, including the nodepools outside of the current state they
// carry, and those their delta holds. Their buffered nodepools are taken from the buffer when
// each stage is published.
func taskNodePools(inFlight *spec.TaskEvent) []*spec.NodePool {
	var out []*spec.NodePool
	for _, np := range taskNodePoolsByCluster(inFlight) {
		out = append(out, np)
	}
	return out
}

// taskNodePoolsByCluster yields the nodepools the InFlight task, and the tasks it was scheduled
// in front of, hold in their state or carry in their delta, with the id of their cluster.
func taskNodePoolsByCluster(inFlight *spec.TaskEvent) iter.Seq2[string, *spec.NodePool] {
	return func(yield func(string, *spec.NodePool) bool) {
		visit := func(clusterID string, np *spec.NodePool) bool { return np == nil || yield(clusterID, np) }
		for te := inFlight; te != nil; te = te.LowerPriority {
			update := te.GetTask().GetUpdate()
			k8sID := update.GetState().GetK8S().GetClusterInfo().Id()
			for _, np := range update.GetState().GetK8S().GetClusterInfo().GetNodePools() {
				if !visit(k8sID, np) {
					return
				}
			}
			for _, lb := range update.GetState().GetLoadBalancers() {
				for _, np := range lb.GetClusterInfo().GetNodePools() {
					if !visit(lb.GetClusterInfo().Id(), np) {
						return
					}
				}
			}
			if !visit(k8sID, update.GetTfAddK8SNodes().GetNew().GetNodepool()) ||
				!visit(k8sID, update.GetDeletedK8SNodes().GetWhole().GetNodepool()) ||
				!visit(update.GetTfAddLoadBalancerNodes().GetHandle(), update.GetTfAddLoadBalancerNodes().GetNew().GetNodepool()) ||
				!visit(update.GetDeletedLoadBalancerNodes().GetHandle(), update.GetDeletedLoadBalancerNodes().GetWhole().GetNodepool()) {
				return
			}
		}
	}
}

// bufferNodePools returns the nodepools of the entries of the buffer.
func bufferNodePools(buffer map[string]*spec.InfraNodePool) []*spec.NodePool {
	out := make([]*spec.NodePool, 0, len(buffer))
	for _, e := range buffer {
		out = append(out, e.Nodepool)
	}
	return out
}

// rotateCredentials updates the credentials of the passed in nodepools with those of the provider
// of the same name in the desired state, which also covers nodepools no longer part of it.
// Returns whether any credential was updated.
func rotateCredentials(desired *spec.Clusters, nps ...*spec.NodePool) (updated bool) {
	providers := make(map[string]*spec.Provider)
	collect := func(nps []*spec.NodePool) {
		for _, np := range nps {
			if p := np.GetDynamicNodePool().GetProvider(); p != nil {
				providers[p.SpecName] = p
			}
		}
	}
	collect(desired.GetK8S().GetClusterInfo().GetNodePools())
	for _, lb := range desired.GetLoadBalancers().GetClusters() {
		collect(lb.GetClusterInfo().GetNodePools())
	}

	for _, np := range nps {
		current := np.GetDynamicNodePool().GetProvider()
		from := providers[current.GetSpecName()]
		if !current.CredentialsEqual(from) && current.CopyCredentials(from) {
			updated = true
		}
	}
	return updated
}
