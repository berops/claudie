package service

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/berops/claudie/internal/extemplates/extofu"
	"github.com/berops/claudie/internal/nodepools"
	"github.com/berops/claudie/proto/pb/spec"
	"github.com/google/uuid"
	"github.com/rs/zerolog/log"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// infraTaskPipeline returns the stages of the task of the buffer: nodes it builds are prepared
// for joining right after.
func infraTaskPipeline(task *spec.Task) []*spec.Stage {
	update := task.GetUpdate()
	if !builds(update) && !prepares(update) {
		return []*spec.Stage{{
			StageKind: &spec.Stage_Terraformer{
				Terraformer: &spec.StageTerraformer{
					Description: &spec.StageDescription{
						About:      "Reconciling infrastructure of nodepool",
						ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
					},
					SubPasses: []*spec.StageTerraformer_SubPass{{
						Kind:        spec.StageTerraformer_UPDATE_NODEPOOLS,
						Description: &spec.StageDescription{About: "Destroying VMs of removed nodes", ErrorLevel: spec.ErrorLevel_ERROR_FATAL},
					}},
				},
			},
		}}
	}
	return []*spec.Stage{{
		StageKind: &spec.Stage_Terraformer{
			Terraformer: &spec.StageTerraformer{
				Description: &spec.StageDescription{
					About:      "Reconciling infrastructure of nodepool",
					ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
				},
				SubPasses: []*spec.StageTerraformer_SubPass{{
					Kind:        spec.StageTerraformer_UPDATE_NODEPOOLS,
					Description: &spec.StageDescription{About: "Spawning VMs for new nodes", ErrorLevel: spec.ErrorLevel_ERROR_FATAL},
				}},
			},
		},
	}, preparationStage(update)}
}

// infraTaskStage returns the index of the stage of its pipeline the task of the buffer is at.
func infraTaskStage(task *spec.Task) uint32 {
	if prepares(task.GetUpdate()) {
		return 1
	}
	return 0
}

// preparationStage returns the stage preparing the nodes the update builds for joining.
func preparationStage(update *spec.Update) *spec.Stage {
	var passes []*spec.StageAnsibler_SubPass
	k8s := update.GetTfAddK8SNodes() != nil || update.GetAddedK8SNodes() != nil
	if k8s && preparesWithProxy(update) {
		passes = append(passes, &spec.StageAnsibler_SubPass{
			Kind:        spec.StageAnsibler_UPDATE_PROXY_ENVS_ON_NEW_NODES,
			Description: &spec.StageDescription{About: "Setting the proxy environment of the new nodes", ErrorLevel: spec.ErrorLevel_ERROR_FATAL},
		})
	}
	passes = append(passes, &spec.StageAnsibler_SubPass{
		Kind:        spec.StageAnsibler_PREPARE_NODES,
		Description: &spec.StageDescription{About: "Installing the requirements of the new nodes", ErrorLevel: spec.ErrorLevel_ERROR_FATAL},
	})
	return &spec.Stage{
		StageKind: &spec.Stage_Ansibler{
			Ansibler: &spec.StageAnsibler{
				Description: &spec.StageDescription{
					About:      "Preparing new nodes for joining",
					ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
				},
				SubPasses: passes,
			},
		},
	}
}

// preparesWithProxy returns whether the nodes the update adds to the kubernetes cluster are
// prepared using the installation proxy, which they use if the nodes already joined use it.
func preparesWithProxy(update *spec.Update) bool {
	k8s := update.GetState().GetK8S()
	if added := update.GetAddedK8SNodes(); added.GetNewNodePool() {
		k8s = proto.Clone(k8s).(*spec.K8Scluster)
		k8s.ClusterInfo.NodePools = nodepools.DeleteByName(k8s.ClusterInfo.NodePools, added.Nodepool)
	}
	return UsesProxy(k8s)
}

// preparationFingerprint returns the fingerprint of what nodes of the nodepool are prepared with
// for joining a kubernetes cluster of the version, using the installation proxy or not.
func preparationFingerprint(version string, proxy bool, np *spec.NodePool) string {
	sum := sha256.Sum256(fmt.Appendf(nil, "%s\n%t\n%s", version, proxy, np.GetContainerdConfig()))
	return hex.EncodeToString(sum[:])
}

// preparationFingerprintOf returns the fingerprint of what the update prepares the nodes it adds
// to the kubernetes cluster with.
func preparationFingerprintOf(update *spec.Update) string {
	k8s := update.GetState().GetK8S()
	np := nodepools.FindByName(update.GetAddedK8SNodes().GetNodepool(), k8s.GetClusterInfo().GetNodePools())
	return preparationFingerprint(k8s.GetKubernetes(), preparesWithProxy(update), np)
}

// joinPreparationFingerprint returns the fingerprint of what the nodes of the desired nodepool are
// to be prepared with for an InFlight task to join them into the current kubernetes cluster.
func joinPreparationFingerprint(current *spec.Clusters, desired *spec.NodePool) string {
	k8s := current.GetK8S()
	np := desired
	if existing := nodepools.FindByName(desired.GetName(), k8s.GetClusterInfo().GetNodePools()); existing != nil {
		np = existing
	}
	return preparationFingerprint(k8s.GetKubernetes(), UsesProxy(k8s), np)
}

// staleBuild returns whether the built nodes of the entry were prepared with other than what
// joining them into the current kubernetes cluster as nodes of the desired nodepool needs.
func staleBuild(current *spec.Clusters, e *spec.InfraNodePool, desired *spec.NodePool) bool {
	k8s := e.GetClusterId() == current.GetK8S().GetClusterInfo().Id()
	return k8s && desired != nil && len(e.GetBuilt()) > 0 && e.GetPreparationFingerprint() != joinPreparationFingerprint(current, desired)
}

// settleBuffer abandons the nodepools being added that are neither desired nor part of the
// InFlight task, or of the tasks it was scheduled in front of, and hands the nodes the buffer
// builds or built that are neither desired nor part of those tasks over to be destroyed. Nodes of
// a nodepool the buffer tears down are not desired, nor are built nodes of a stale build.
func settleBuffer(buffer map[string]*spec.InfraNodePool, current, desired *spec.Clusters, inFlight *spec.TaskEvent) {
	inTaskNodes := inFlightNodes(inFlight)
	for key, e := range buffer {
		if current.NodePoolsForCluster(e.ClusterId) == nil || !idle(e) {
			continue
		}
		want := desiredNodePool(desired, e)
		if _, inTask := inTaskNodes[key]; (e.Phase == phaseRegistering || e.Phase == phaseCovered) && want == nil && !inTask {
			if err := transitionNodePoolPhase(e, abandoned); err != nil {
				log.Error().Err(err).Msg("Skipping a transition of the warm nodepool buffer")
			}
		}
		kept := inTaskNodes[key]
		if e.Phase == phaseJoined || e.Phase == phaseRegistering || e.Phase == phaseCovered {
			kept = slices.Concat(kept, nodepools.NodeNames(want.GetNodes()))
		}
		keptBuilt := kept
		if staleBuild(current, e, want) {
			keptBuilt = inTaskNodes[key]
		}
		e.Built = destroyUnlessKept(e, e.Built, keptBuilt)
		e.Building = destroyUnlessKept(e, e.Building, kept)

		if done(e) {
			delete(buffer, key)
		}
	}
}

// destroyUnlessKept hands the nodes of the entry that are not kept over to be destroyed, and
// returns the kept ones.
func destroyUnlessKept(e *spec.InfraNodePool, nodes []*spec.Node, kept []string) []*spec.Node {
	return destroyIf(e, nodes, func(n *spec.Node) bool { return !slices.Contains(kept, n.Name) })
}

// destroyIf hands the nodes of the entry matching destroy over to be destroyed, and returns the rest.
func destroyIf(e *spec.InfraNodePool, nodes []*spec.Node, destroy func(*spec.Node) bool) []*spec.Node {
	return slices.DeleteFunc(nodes, func(n *spec.Node) bool {
		if !destroy(n) {
			return false
		}
		e.Destroyable = append(e.Destroyable, n)
		return true
	})
}

// desiredNodePool returns the desired nodepool of the entry, if the nodes of the entry run on its
// machines and common infrastructure. A joined nodepool always does, as a rolling update replaces it.
func desiredNodePool(desired *spec.Clusters, e *spec.InfraNodePool) *spec.NodePool {
	np := findNodePool(desired, e.ClusterId, e.Nodepool.Name)
	if np == nil {
		return nil
	}
	sameMachinesAndCommonInfra := e.Nodepool.EqualInfra(np) && extofu.SameCommonInfra(e.Nodepool, np)
	if e.Phase == phaseJoined || sameMachinesAndCommonInfra {
		return np
	}
	return nil
}

// inFlightNodes returns, keyed by buffer key, the names of the nodes of the nodepools the InFlight
// task, and the tasks it was scheduled in front of, hold in their state or carry in their delta.
// A nodepool without nodes is returned with an empty list.
func inFlightNodes(inFlight *spec.TaskEvent) map[string][]string {
	out := make(map[string][]string)
	for clusterID, np := range taskNodePoolsByCluster(inFlight) {
		key := spec.WarmNodePoolBufferKey(clusterID, np.Name)
		out[key] = append(out[key], nodepools.NodeNames(np.Nodes)...)
	}
	return out
}

// scheduleInfraTasks schedules for every nodepool of the clusters a task destroying it as a whole
// once it is being destroyed, left the current state, the buffer keeps none of its nodes and no task
// holds it, or else destroying its destroyable nodes once they left the current state. Once those
// are gone, it schedules building its desired nodes that are missing and whose names the buffer
// does not still have to destroy, as long as no task of the nodepool is worked on, it does not
// wait for the teardown of its old version, and its common infrastructure exists. Nodepools whose
// infrastructure the InFlight task, or the task waiting for the buffer, changes are skipped, and
// nothing is scheduled while the InFlight task was scheduled in front of another one. Returns
// whether any task was scheduled.
func scheduleInfraTasks(buffer map[string]*spec.InfraNodePool, current, desired *spec.Clusters, inFlight, waiting *spec.TaskEvent) bool {
	if inFlight.GetLowerPriority() != nil || current.GetK8S() == nil {
		return false
	}
	changed := changedNodePools(inFlight).with(changedNodePools(waiting))
	if changed.all {
		return false
	}

	var scheduled bool
	schedule := func(e *spec.InfraNodePool, task *spec.Task, description string) {
		e.Task = &spec.InfraTask{Id: uuid.New().String(), Task: task, Status: spec.Workflow_WAIT_FOR_PICKUP, Description: description}
		scheduled = true
	}

	inTaskNodes := inFlightNodes(inFlight)
	for _, key := range slices.Sorted(maps.Keys(buffer)) {
		e := buffer[key]
		if current.NodePoolsForCluster(e.ClusterId) == nil || !idle(e) || changed.of(e.ClusterId, e.Nodepool.Name) {
			continue
		}
		switch _, inTask := inTaskNodes[key]; {
		case e.Phase == phaseDestroying && len(keptNodes(e)) == 0 && !inCurrent(current, e) && !inTask:
			schedule(e, destroyTask(current, e, true), fmt.Sprintf("Destroying nodepool %q", e.Nodepool.Name))
		case len(e.Destroyable) > 0 && !stillCurrent(current, e):
			schedule(e, destroyTask(current, e, false), fmt.Sprintf("Destroying %v removed nodes of nodepool %q", len(e.Destroyable), e.Nodepool.Name))
		}
	}

	for _, clusterID := range clusterIDs(current) {
		wanted := desired.NodePoolsForCluster(clusterID)
		if wanted == nil {
			continue
		}
		for _, np := range nodepools.Dynamic(*wanted) {
			e := buffer[spec.WarmNodePoolBufferKey(clusterID, np.Name)]
			if !idle(e) || waitsForTeardown(e, np) || len(e.GetDestroyable()) > 0 || changed.of(clusterID, np.Name) {
				continue
			}
			existing := findNodePool(current, clusterID, np.Name)
			if existing == nil && !hasCommonInfra(buffer, current, clusterID, np) {
				continue
			}

			have := nodepools.NodeNames(slices.Concat(existing.GetNodes(), e.GetBuilt()))
			toDestroy := nodepools.NodeNames(slices.Concat(e.GetLeaving(), e.GetDestroyable()))
			var missing []*spec.Node
			for _, n := range np.Nodes {
				if !slices.Contains(have, n.Name) && !slices.Contains(toDestroy, n.Name) {
					missing = append(missing, &spec.Node{Name: n.Name, NodeType: n.NodeType, Status: n.Status})
				}
			}
			if len(missing) == 0 {
				continue
			}

			if existing != nil {
				e = bufferEntry(buffer, clusterID, existing, phaseJoined)
			} else {
				e = bufferEntry(buffer, clusterID, np, phaseCovered)
			}
			e.Building = missing
			schedule(e, buildTask(current, clusterID, np, existing != nil, missing), fmt.Sprintf("Building %v nodes of nodepool %q", len(missing), np.Name))
		}
	}
	return scheduled
}

// clusterIDs returns the ids of the kubernetes cluster and of its loadbalancers.
func clusterIDs(c *spec.Clusters) []string {
	ids := []string{c.GetK8S().GetClusterInfo().Id()}
	for _, lb := range c.GetLoadBalancers().GetClusters() {
		ids = append(ids, lb.ClusterInfo.Id())
	}
	return ids
}

// nodePoolChanges are the nodepools whose infrastructure a task changes.
type nodePoolChanges struct {
	all       bool
	clusters  map[string]bool // every nodepool of these clusters.
	nodepools map[string]bool // keyed by buffer key.
}

func (c nodePoolChanges) of(clusterID, nodepool string) bool {
	return c.all || c.clusters[clusterID] || c.nodepools[spec.WarmNodePoolBufferKey(clusterID, nodepool)]
}

// with returns the nodepools either of the changes change.
func (c nodePoolChanges) with(other nodePoolChanges) nodePoolChanges {
	out := nodePoolChanges{all: c.all || other.all, clusters: make(map[string]bool), nodepools: make(map[string]bool)}
	for _, changes := range []nodePoolChanges{c, other} {
		maps.Copy(out.clusters, changes.clusters)
		maps.Copy(out.nodepools, changes.nodepools)
	}
	return out
}

// waitsForBuffer returns whether the task changes the infrastructure of a nodepool the buffer
// still works on, which the task waits for. A failed task of the buffer is done with.
func waitsForBuffer(buffer map[string]*spec.InfraNodePool, task *spec.TaskEvent) bool {
	changed := changedNodePools(task)
	for _, e := range buffer {
		if !idle(e) && changed.of(e.ClusterId, e.Nodepool.GetName()) {
			return true
		}
	}
	return false
}

// changedNodePools returns the nodepools whose infrastructure the task changes.
func changedNodePools(task *spec.TaskEvent) nodePoolChanges {
	c := nodePoolChanges{clusters: make(map[string]bool), nodepools: make(map[string]bool)}
	update := task.GetTask().GetUpdate()
	k8sID := update.GetState().GetK8S().GetClusterInfo().Id()
	mark := func(clusterID, nodepool string) {
		if nodepool != "" {
			c.nodepools[spec.WarmNodePoolBufferKey(clusterID, nodepool)] = true
		}
	}
	for _, stage := range task.GetPipeline() {
		for _, pass := range stage.GetTerraformer().GetSubPasses() {
			switch pass.Kind {
			case spec.StageTerraformer_BUILD_INFRASTRUCTURE, spec.StageTerraformer_DESTROY_INFRASTRUCTURE:
				return nodePoolChanges{all: true}
			case spec.StageTerraformer_UPDATE_INFRASTRUCTURE:
				if _, refresh := update.GetDelta().(*spec.Update_None_); refresh {
					return nodePoolChanges{all: true}
				}
				if del := update.GetDeleteLoadBalancer(); del != nil {
					c.clusters[del.Handle] = true
				}
				mark(k8sID, update.GetTfMoveNodePoolToAutoscaled().GetNodepool())
				mark(k8sID, update.GetTfMoveNodePoolFromAutoscaled().GetNodepool())
			case spec.StageTerraformer_API_PORT_ON_KUBERNETES:
				c.clusters[k8sID] = true
			case spec.StageTerraformer_UPDATE_COMMON_INFRA:
				// Applying the roles applies the whole common infrastructure, which may replace
				// the resources its nodepools use.
				if handle := changedRolesOf(update); handle != "" {
					c.clusters[handle] = true
				}
			case spec.StageTerraformer_UPDATE_NODEPOOLS:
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

// changedRolesOf returns the loadbalancer whose roles the update changes, if any.
func changedRolesOf(update *spec.Update) string {
	switch delta := update.GetDelta().(type) {
	case *spec.Update_TfAddLoadBalancerRoles:
		return delta.TfAddLoadBalancerRoles.Handle
	case *spec.Update_DeleteLoadBalancerRoles_:
		return delta.DeleteLoadBalancerRoles.Handle
	case *spec.Update_TfReplaceRoleExternalSettings:
		return delta.TfReplaceRoleExternalSettings.Handle
	default:
		return ""
	}
}

// inCurrent returns whether the current state holds the nodepool of the entry.
func inCurrent(current *spec.Clusters, e *spec.InfraNodePool) bool {
	return findNodePool(current, e.ClusterId, e.Nodepool.Name) != nil
}

// stillCurrent returns whether the current state still holds destroyable nodes of the entry,
// whose VMs must not be destroyed while it does.
func stillCurrent(current *spec.Clusters, e *spec.InfraNodePool) bool {
	nodes := nodepools.NodeNames(findNodePool(current, e.ClusterId, e.Nodepool.Name).GetNodes())
	return slices.ContainsFunc(e.Destroyable, func(n *spec.Node) bool { return slices.Contains(nodes, n.Name) })
}

// keptNodes returns the nodes of the entry the buffer keeps: those being built, built or leaving.
func keptNodes(e *spec.InfraNodePool) []*spec.Node {
	return slices.Concat(e.Built, e.Building, e.Leaving)
}

// destroyTask returns the task destroying the nodepool of the entry as a whole, or else its
// destroyable nodes. A nodepool that is not part of the current state is rendered with the nodes
// the buffer keeps, even without any.
func destroyTask(current *spec.Clusters, e *spec.InfraNodePool, whole bool) *spec.Task {
	state := proto.Clone(current).(*spec.Clusters)
	nps := state.NodePoolsForCluster(e.ClusterId)

	var destroyed *spec.NodePool
	switch {
	case whole:
		destroyed = nodepools.WithoutNodes(e.Nodepool)
		destroyed.Nodes = nodepools.CloneNodes(e.Destroyable)
	case nodepools.FindByName(e.Nodepool.Name, *nps) == nil:
		np := nodepools.WithoutNodes(e.Nodepool)
		np.Nodes = nodepools.CloneNodes(keptNodes(e))
		*nps = append(*nps, np)
	}

	update := &spec.Update{State: &spec.Update_State{K8S: state.K8S, LoadBalancers: state.GetLoadBalancers().GetClusters()}}
	setDeletedNodes(update, e.ClusterId, e.Nodepool.Name, nodepools.CloneNodes(e.Destroyable), destroyed)
	return &spec.Task{Do: &spec.Task_Update{Update: update}}
}

// rebaseOnCurrent replaces the state of the task with the current state, keeping the nodepools
// outside of it the task renders, as an InFlight task may have committed since it was scheduled.
// A build of a new nodepool that joined since builds into the joined nodepool.
func rebaseOnCurrent(task *spec.Task, current *spec.Clusters) error {
	scheduled, err := task.MutableClusters()
	if err != nil {
		return err
	}
	state := proto.Clone(current).(*spec.Clusters)
	for _, clusterID := range clusterIDs(scheduled) {
		nps := state.NodePoolsForCluster(clusterID)
		if nps == nil {
			continue
		}
		for _, np := range *scheduled.NodePoolsForCluster(clusterID) {
			if nodepools.FindByName(np.Name, *nps) == nil {
				*nps = append(*nps, np)
			}
		}
	}
	task.ReplaceClusters(state)
	buildIntoJoinedNodePool(task.GetUpdate(), current)
	return nil
}

// buildIntoJoinedNodePool turns the build of a new nodepool of the update into a build of the
// same nodes into the nodepool of that name the current state holds, if it does.
func buildIntoJoinedNodePool(update *spec.Update, current *spec.Clusters) {
	k8sID := current.GetK8S().GetClusterInfo().Id()
	if created := update.GetTfAddK8SNodes().GetNew().GetNodepool(); created != nil && findNodePool(current, k8sID, created.Name) != nil {
		setAddedNodes(update, k8sID, created.Name, created.Nodes, nil)
	}
	handle := update.GetTfAddLoadBalancerNodes().GetHandle()
	if created := update.GetTfAddLoadBalancerNodes().GetNew().GetNodepool(); created != nil && findNodePool(current, handle, created.Name) != nil {
		setAddedNodes(update, handle, created.Name, created.Nodes, nil)
	}
}

// buildTask returns the task building the passed in nodes of the desired nodepool of the cluster.
func buildTask(current *spec.Clusters, clusterID string, desired *spec.NodePool, existing bool, nodes []*spec.Node) *spec.Task {
	state := proto.Clone(current).(*spec.Clusters)
	var created *spec.NodePool
	if !existing {
		created = nodepools.WithoutNodes(desired)
		created.GetDynamicNodePool().Count = desired.GetDynamicNodePool().GetCount()
		created.Nodes = nodes
	}

	update := &spec.Update{State: &spec.Update_State{K8S: state.K8S, LoadBalancers: state.GetLoadBalancers().GetClusters()}}
	setAddedNodes(update, clusterID, desired.Name, nodes, created)
	return &spec.Task{Do: &spec.Task_Update{Update: update}}
}

// setDeletedNodes sets the delta of the update to the destroyed nodes of the nodepool of the
// cluster, or to the whole destroyed nodepool if passed in.
func setDeletedNodes(update *spec.Update, clusterID, nodepool string, nodes []*spec.Node, whole *spec.NodePool) {
	if clusterID == update.GetState().GetK8S().GetClusterInfo().Id() {
		del := new(spec.Update_DeletedK8SNodes)
		if whole != nil {
			del.Kind = &spec.Update_DeletedK8SNodes_Whole{Whole: &spec.Update_DeletedK8SNodes_WholeNodePool{Nodepool: whole}}
		} else {
			del.Kind = &spec.Update_DeletedK8SNodes_Partial_{Partial: &spec.Update_DeletedK8SNodes_Partial{Nodepool: nodepool, Nodes: nodes}}
		}
		update.Delta = &spec.Update_DeletedK8SNodes_{DeletedK8SNodes: del}
		return
	}
	del := &spec.Update_DeletedLoadBalancerNodes{Handle: clusterID}
	if whole != nil {
		del.Kind = &spec.Update_DeletedLoadBalancerNodes_Whole{Whole: &spec.Update_DeletedLoadBalancerNodes_WholeNodePool{Nodepool: whole}}
	} else {
		del.Kind = &spec.Update_DeletedLoadBalancerNodes_Partial_{Partial: &spec.Update_DeletedLoadBalancerNodes_Partial{Nodepool: nodepool, Nodes: nodes}}
	}
	update.Delta = &spec.Update_DeletedLoadBalancerNodes_{DeletedLoadBalancerNodes: del}
}

// setAddedNodes sets the delta of the update to building the nodes of the existing nodepool of
// the cluster, or to building the created nodepool if passed in.
func setAddedNodes(update *spec.Update, clusterID, nodepool string, nodes []*spec.Node, created *spec.NodePool) {
	if clusterID == update.GetState().GetK8S().GetClusterInfo().Id() {
		add := new(spec.Update_TerraformerAddK8SNodes)
		if created != nil {
			add.Kind = &spec.Update_TerraformerAddK8SNodes_New_{New: &spec.Update_TerraformerAddK8SNodes_New{Nodepool: created}}
		} else {
			add.Kind = &spec.Update_TerraformerAddK8SNodes_Existing_{Existing: &spec.Update_TerraformerAddK8SNodes_Existing{Nodepool: nodepool, Nodes: nodes}}
		}
		update.Delta = &spec.Update_TfAddK8SNodes{TfAddK8SNodes: add}
		return
	}
	add := &spec.Update_TerraformerAddLoadBalancerNodes{Handle: clusterID}
	if created != nil {
		add.Kind = &spec.Update_TerraformerAddLoadBalancerNodes_New_{New: &spec.Update_TerraformerAddLoadBalancerNodes_New{Nodepool: created}}
	} else {
		add.Kind = &spec.Update_TerraformerAddLoadBalancerNodes_Existing_{Existing: &spec.Update_TerraformerAddLoadBalancerNodes_Existing{Nodepool: nodepool, Nodes: nodes}}
	}
	update.Delta = &spec.Update_TfAddLoadBalancerNodes{TfAddLoadBalancerNodes: add}
}

// builds returns whether the update builds nodes of a nodepool.
func builds(update *spec.Update) bool {
	return update.GetTfAddK8SNodes() != nil || update.GetTfAddLoadBalancerNodes() != nil
}

// prepares returns whether the update prepares the nodes it built for joining.
func prepares(update *spec.Update) bool {
	return update.GetAddedK8SNodes() != nil || update.GetAddedLoadBalancerNodes() != nil
}

// deletedNodes returns whether the update destroys a whole nodepool, or else the nodes it destroys.
func deletedNodes(update *spec.Update) (whole bool, nodes []string) {
	if del := update.GetDeletedK8SNodes(); del != nil {
		return del.GetWhole() != nil, nodepools.NodeNames(del.GetPartial().GetNodes())
	}
	del := update.GetDeletedLoadBalancerNodes()
	return del.GetWhole() != nil, nodepools.NodeNames(del.GetPartial().GetNodes())
}

// infraTaskOf returns the key of the entry whose task has the passed in id.
func infraTaskOf(buffer map[string]*spec.InfraNodePool, id string) (string, bool) {
	for key, e := range buffer {
		if e.GetTask().GetId() == id {
			return key, true
		}
	}
	return "", false
}

// completeInfraTask records what the task of the entry built, prepared or destroyed, from its
// result. Nodes it built are prepared next, and become built once prepared. A nodepool destroyed
// as a whole is removing while the common infrastructure only it used still exists, or else dropped.
func completeInfraTask(buffer map[string]*spec.InfraNodePool, key string, current *spec.Clusters, result *spec.TaskResult) error {
	e := buffer[key]
	task := proto.Clone(e.Task.GetTask()).(*spec.Task)
	whole, deleted := deletedNodes(task.GetUpdate())

	switch update := task.GetUpdate(); {
	case builds(update):
		if built, ok := result.GetResult().(*spec.TaskResult_Update); ok {
			if err := task.ConsumeUpdateResult(built); err != nil {
				return err
			}
		}
		if !prepares(task.GetUpdate()) {
			return errors.New("the result of the build carries no built nodes")
		}
		e.Task.Task = task
		e.Task.Status = spec.Workflow_WAIT_FOR_PICKUP
		return nil
	case prepares(update):
		if err := recordBuilt(e, task); err != nil {
			return err
		}
	case whole:
		if !extofu.NeedsCommonInfra(coveringNodePools(buffer, current, e.ClusterId, key), e.Nodepool) {
			delete(buffer, key)
			return nil
		}
		if err := transitionNodePoolPhase(e, destroyed); err != nil {
			return err
		}
		e.Destroyable = nil
	default:
		e.Destroyable = slices.DeleteFunc(e.Destroyable, func(n *spec.Node) bool { return slices.Contains(deleted, n.Name) })
	}

	e.Task = nil
	if done(e) {
		delete(buffer, key)
	}
	return nil
}

// recordBuilt moves the nodes of the entry the update prepared from being built to built, along
// with what they were prepared with. Built nodes prepared with different inputs record none.
func recordBuilt(e *spec.InfraNodePool, task *spec.Task) error {
	state, err := task.MutableClusters()
	if err != nil {
		return err
	}
	nps := state.NodePoolsForCluster(e.ClusterId)
	if nps == nil {
		return fmt.Errorf("the cluster %q of the prepared nodes is not part of the state of the task", e.ClusterId)
	}

	if update := task.GetUpdate(); update.GetAddedK8SNodes() != nil {
		switch fingerprint := preparationFingerprintOf(update); {
		case len(e.Built) == 0:
			e.PreparationFingerprint = fingerprint
		case e.PreparationFingerprint != fingerprint:
			e.PreparationFingerprint = ""
		}
	}

	for _, n := range nodepools.FindByName(e.Nodepool.Name, *nps).GetNodes() {
		if i := slices.IndexFunc(e.Building, func(b *spec.Node) bool { return b.Name == n.Name }); i >= 0 {
			e.Building = slices.Delete(e.Building, i, i+1)
			e.Built = append(e.Built, proto.Clone(n).(*spec.Node))
		}
	}
	return nil
}

// coveringNodePools returns the nodepools of the cluster that keep its common infrastructure,
// including those whose common infrastructure is still being created, apart from the nodepool
// of the entry with the passed in key.
func coveringNodePools(buffer map[string]*spec.InfraNodePool, current *spec.Clusters, clusterID, key string) []*spec.NodePool {
	var nps []*spec.NodePool
	if own := current.NodePoolsForCluster(clusterID); own != nil {
		nps = nodepools.Dynamic(*own)
	}
	for other, e := range buffer {
		if other != key && e.ClusterId == clusterID && e.Phase != phaseJoined && e.Phase != phaseRemoving {
			nps = append(nps, e.Nodepool)
		}
	}
	return nps
}

// hasCommonInfra returns whether the common infrastructure the dynamic nodepool of the cluster
// needs exists: a nodepool of the current state, a registered nodepool or a nodepool whose
// nodes exist shares it.
func hasCommonInfra(buffer map[string]*spec.InfraNodePool, current *spec.Clusters, clusterID string, np *spec.NodePool) bool {
	if own := current.NodePoolsForCluster(clusterID); own != nil && !extofu.NeedsCommonInfra(*own, np) {
		return true
	}
	for _, e := range buffer {
		// Destroyable nodes prove nothing, as the build that failed them may have failed
		// creating the common infrastructure.
		var provesCommonInfra bool
		switch e.Phase {
		case phaseCovered:
			provesCommonInfra = true
		case phaseRemoving:
			provesCommonInfra = false
		default:
			provesCommonInfra = len(e.Leaving) > 0 || len(e.Built) > 0
		}
		if e.ClusterId == clusterID && provesCommonInfra && extofu.SameCommonInfra(e.Nodepool, np) {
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

// failInfraTask marks the task of the entry as failed, so that it is scheduled again. The nodes a
// failed build or preparation may or may not have built are destroyed, so that no other task
// renders them before they are built again.
func failInfraTask(buffer map[string]*spec.InfraNodePool, key, description string) {
	e := buffer[key]
	e.Task.Status = spec.Workflow_ERROR
	e.Task.Description = description
	if update := e.Task.GetTask().GetUpdate(); builds(update) || prepares(update) {
		e.Destroyable = append(e.Destroyable, e.Building...)
		e.Building = nil
	}
}

// idle returns whether the buffer works on no task of the entry. A failed task is done with.
func idle(e *spec.InfraNodePool) bool {
	return e.GetTask() == nil || e.Task.Status == spec.Workflow_ERROR
}

// removingNodePool returns the entry of a destroyed nodepool of the clusters whose common
// infrastructure is still to be removed, if any.
func removingNodePool(buffer map[string]*spec.InfraNodePool, current *spec.Clusters) *spec.InfraNodePool {
	for _, key := range slices.Sorted(maps.Keys(buffer)) {
		if e := buffer[key]; e.Phase == phaseRemoving && current.NodePoolsForCluster(e.ClusterId) != nil {
			return e
		}
	}
	return nil
}

// ScheduleRemoveCommonInfra schedules the removal of the common infrastructure only the
// destroyed nodepool of the entry used, keeping what the other nodepools outside of the
// current state use, including those whose common infrastructure is removed after it.
func ScheduleRemoveCommonInfra(current *spec.Clusters, buffer map[string]*spec.InfraNodePool, removing *spec.InfraNodePool) *spec.TaskEvent {
	others := maps.Clone(buffer)
	delete(others, spec.WarmNodePoolBufferKey(removing.ClusterId, removing.Nodepool.Name))
	state := withBufferedNodePools(current, others)
	update := &spec.Update{State: &spec.Update_State{K8S: state.K8S, LoadBalancers: state.GetLoadBalancers().GetClusters()}}
	setDeletedNodes(update, removing.ClusterId, removing.Nodepool.Name, nil, proto.Clone(removing.Nodepool).(*spec.NodePool))

	return &spec.TaskEvent{
		Id:          uuid.New().String(),
		Timestamp:   timestamppb.New(time.Now().UTC()),
		Event:       spec.Event_UPDATE,
		Task:        &spec.Task{Do: &spec.Task_Update{Update: update}},
		Description: fmt.Sprintf("Removing common infrastructure of destroyed nodepool %q", removing.Nodepool.Name),
		Pipeline: []*spec.Stage{{
			StageKind: &spec.Stage_Terraformer{
				Terraformer: &spec.StageTerraformer{
					Description: &spec.StageDescription{
						About:      "Reconciling common infrastructure",
						ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
					},
					SubPasses: []*spec.StageTerraformer_SubPass{{
						Kind: spec.StageTerraformer_UPDATE_COMMON_INFRA,
						Description: &spec.StageDescription{
							About:      "Removing common infrastructure no longer used",
							ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
						},
					}},
				},
			},
		}},
	}
}
