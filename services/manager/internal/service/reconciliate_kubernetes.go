package service

import (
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

// Wraps data and diffs needed by the reconciliation
// for kubernetes cluster.
//
// The Kubernetes reconciliation will only consider
// fixing drifts in the passed [KubernetesDiffResult].
//
// Others will only be used for guiding the decisions
// when scheduling the tasks and will not schedule tasks
// that will fix the drift in other Diff Results.
type KubernetesReconciliate struct {
	Hc      *HealthCheckStatus
	Diff    *KubernetesDiffResult
	Current *spec.Clusters
	Desired *spec.Clusters

	// Buffer is the warm nodepool buffer of the cluster.
	Buffer map[string]*spec.InfraNodePool
}

// KubernetesModifications returns kubernetes cluster changes that can be done/executed before
// handling any deletion changes of clusters either, kubernetes of loadbalancers. Assumes that
// both the current and desired [spec.Clusters] were not modified since the [HealthCheckStatus]
// and [KubernetesDiffResult] was computed, and that all of the Cached Indices within the
// [KubernetesDiffResult] are not invalidated. This function does not modify the input in any
// way and also the returned [spec.TaskEvent] does not hold or share any memory to related to the input.
func KubernetesModifications(r KubernetesReconciliate) *spec.TaskEvent {
	if r.Diff.ApiEndpoint.Current != "" && r.Diff.ApiEndpoint.Desired != "" {
		// make sure the desired node is already in the current state.
		transfer := r.Diff.ApiEndpoint.Current != r.Diff.ApiEndpoint.Desired
		transfer = transfer && nodepools.ContainsNode(r.Current.K8S.ClusterInfo.NodePools, r.Diff.ApiEndpoint.Desired)
		if transfer {
			return ScheduleTransferApiEndpoint(r.Current, r.Diff.ApiEndpoint.DesiredNodePool, r.Diff.ApiEndpoint.Desired)
		}
	}

	if len(r.Diff.Dynamic.Added) > 0 || len(r.Diff.Dynamic.PartiallyAdded) > 0 {
		opts := K8sNodeAdditionOptions{
			UseProxy:     r.Diff.Proxy.CurrentUsed,
			HasApiServer: r.Diff.ApiEndpoint.Current != "",
			Built:        true,
		}
		return ScheduleJoinsInNodePools(r.Current, r.Desired, &r.Diff.Dynamic, r.Buffer, opts)
	}

	if len(r.Diff.Static.Added) > 0 || len(r.Diff.Static.PartiallyAdded) > 0 {
		opts := K8sNodeAdditionOptions{
			UseProxy:     r.Diff.Proxy.CurrentUsed,
			HasApiServer: r.Diff.ApiEndpoint.Current != "",
			IsStatic:     true,
		}
		return ScheduleAdditionsInNodePools(r.Current, r.Desired, &r.Diff.Static, opts)
	}

	return nil
}

// ScheduleJoinsInNodePools schedules joining the added nodes of one nodepool whose
// infrastructure was built, control nodepools first, or adding a new nodepool without nodes
// whose common infrastructure exists. Without any, it schedules building the common
// infrastructure of a new nodepool that needs it, so that the buffer can build its nodes.
// Returns nil while the buffer still builds every added node.
func ScheduleJoinsInNodePools(
	current, desired *spec.Clusters,
	diff *NodePoolsDiffResult,
	buffer map[string]*spec.InfraNodePool,
	opts K8sNodeAdditionOptions,
) *spec.TaskEvent {
	desiredNodePools := desired.K8S.ClusterInfo.NodePools
	k8sID := current.K8S.ClusterInfo.Id()

	// Control nodepools first; in each group, added nodepools before those the diff adds nodes to.
	var control, workers []string
	for _, name := range slices.Concat(slices.Sorted(maps.Keys(diff.Added)), slices.Sorted(maps.Keys(diff.PartiallyAdded))) {
		if nodepools.FindByName(name, desiredNodePools).GetIsControl() {
			control = append(control, name)
		} else {
			workers = append(workers, name)
		}
	}
	names := slices.Concat(control, workers)

	// Join the first nodepool with something ready to join.
	for _, name := range names {
		nodepool := nodepools.FindByName(name, desiredNodePools)
		_, isNew := diff.Added[name]

		// Spare nodes prepared for an older version are discarded first, not joined.
		if preparationOutdated(current, buffer[spec.WarmNodePoolBufferKey(k8sID, name)], nodepool) {
			continue
		}
		built := builtNodes(name, nodepool, diff)
		// A new nodepool without nodes joins empty once its common infrastructure exists.
		joinsEmpty := isNew && joinsWithoutNodes(buffer, current, k8sID, nodepool)
		if len(built) == 0 && !joinsEmpty {
			continue
		}

		// Only the built nodes join: a new nodepool joins holding only them, and its other
		// nodes join once they are built.
		joining := proto.Clone(desired).(*spec.Clusters)
		var joinBuilt NodePoolsDiffResult
		if isNew {
			joiningNodePool := nodepools.FindByName(name, joining.K8S.ClusterInfo.NodePools)
			nodepools.KeepNodes(joiningNodePool, built)
			joinBuilt.Added = NodePoolsViewType{name: built}
		} else {
			joinBuilt.PartiallyAdded = NodePoolsViewType{name: built}
		}
		return ScheduleAdditionsInNodePools(current, joining, &joinBuilt, opts)
	}

	// Nothing is ready: build the common infrastructure of a new nodepool, so the buffer can build its nodes.
	if nodepool := firstDynamicNodePoolMissingCommonInfra(buffer, current, k8sID, names, desiredNodePools, diff); nodepool != nil {
		return ScheduleRegisterNodePool(current, nodepool)
	}
	return nil
}

// builtNodes returns the added nodes of the nodepool the buffer already built, as they have their IPs.
func builtNodes(name string, nodepool *spec.NodePool, diff *NodePoolsDiffResult) []string {
	added, isNew := diff.Added[name]
	if !isNew {
		added = diff.PartiallyAdded[name]
	}
	var built []string
	for _, n := range nodepool.GetNodes() {
		if n.Public != "" && slices.Contains(added, n.Name) {
			built = append(built, n.Name)
		}
	}
	return built
}

// joinsWithoutNodes returns whether the new nodepool has no nodes and can join right away,
// as its common infrastructure exists.
func joinsWithoutNodes(buffer map[string]*spec.InfraNodePool, current *spec.Clusters, clusterID string, nodepool *spec.NodePool) bool {
	e := buffer[spec.WarmNodePoolBufferKey(clusterID, nodepool.Name)]
	withoutNodes := len(nodepool.GetNodes()) == 0
	commonInfraReady := hasCommonInfra(buffer, current, clusterID, nodepool) && !waitsForTeardown(e, nodepool)
	return withoutNodes && commonInfraReady
}

// firstDynamicNodePoolMissingCommonInfra returns the first new dynamic nodepool whose common infrastructure has
// to be built, because none exists yet and no old entry of the nodepool is still being torn down.
func firstDynamicNodePoolMissingCommonInfra(buffer map[string]*spec.InfraNodePool, current *spec.Clusters, clusterID string, names []string, desired []*spec.NodePool, diff *NodePoolsDiffResult) *spec.NodePool {
	for _, name := range names {
		nodepool := nodepools.FindByName(name, desired)
		_, isNew := diff.Added[name]
		isDynamic := nodepool.GetDynamicNodePool() != nil
		if !isNew || !isDynamic {
			continue
		}

		e := buffer[spec.WarmNodePoolBufferKey(clusterID, name)]
		alreadyBuilt := hasCommonInfra(buffer, current, clusterID, nodepool)
		oldEntryInTheWay := waitsForTeardown(e, nodepool)
		if alreadyBuilt || oldEntryInTheWay {
			continue
		}
		return nodepool
	}
	return nil
}

// ScheduleRegisterNodePool schedules building the common infrastructure the new nodepool needs,
// before the buffer builds its nodes.
func ScheduleRegisterNodePool(current *spec.Clusters, np *spec.NodePool) *spec.TaskEvent {
	inFlight := proto.Clone(current).(*spec.Clusters)
	registered := proto.Clone(np).(*spec.NodePool)
	registered.Nodes = nil

	return &spec.TaskEvent{
		Id:        uuid.New().String(),
		Timestamp: timestamppb.New(time.Now().UTC()),
		Event:     spec.Event_UPDATE,
		Task: &spec.Task{
			Do: &spec.Task_Update{
				Update: &spec.Update{
					State: &spec.Update_State{
						K8S:           inFlight.K8S,
						LoadBalancers: inFlight.LoadBalancers.Clusters,
					},
					Delta: &spec.Update_TfAddK8SNodes{
						TfAddK8SNodes: &spec.Update_TerraformerAddK8SNodes{
							Kind: &spec.Update_TerraformerAddK8SNodes_New_{
								New: &spec.Update_TerraformerAddK8SNodes_New{
									Nodepool: registered,
								},
							},
						},
					},
				},
			},
		},
		Description: fmt.Sprintf("Building common infrastructure for nodepool %s", np.Name),
		Pipeline: []*spec.Stage{
			{
				StageKind: &spec.Stage_Terraformer{
					Terraformer: &spec.StageTerraformer{
						Description: &spec.StageDescription{
							About:      "Reconciling infrastructure for kubernetes cluster",
							ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
						},
						SubPasses: []*spec.StageTerraformer_SubPass{
							{
								Kind: spec.StageTerraformer_UPDATE_COMMON_INFRA,
								Description: &spec.StageDescription{
									About:      "Reconciling common infrastructure for the new nodepool",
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

// KubernetesDeletions returns kubernetes cluster changes can be done/executed after handling
// addition/modification changes to the kubernetes clusters, and deletions of loadbalancers.
// Assumes that both the current and desired [spec.Clusters] were not modified since the
// [HealthCheckStatus] and [KubernetesDiffResult] was computed, and that all of the Cached
// Indices within the [KubernetesDiffResult] are not invalidated. This function does not modify
// the input in any way and also the returned [spec.TaskEvent] does not hold or share any
// memory to related to the input.
func KubernetesDeletions(r KubernetesReconciliate) *spec.TaskEvent {
	if len(r.Diff.Dynamic.Deleted) > 0 || len(r.Diff.Dynamic.PartiallyDeleted) > 0 {
		opts := K8sNodeDeletionOptions{
			UseProxy:     r.Diff.Proxy.CurrentUsed,
			HasApiServer: r.Diff.ApiEndpoint.Current != "",
			IsStatic:     false,
		}
		return ScheduleDeletionsInNodePools(r.Current, &r.Diff.Dynamic, opts)
	}

	if len(r.Diff.Static.Deleted) > 0 || len(r.Diff.Static.PartiallyDeleted) > 0 {
		opts := K8sNodeDeletionOptions{
			UseProxy:     r.Diff.Proxy.CurrentUsed,
			HasApiServer: r.Diff.ApiEndpoint.Current != "",
			IsStatic:     true,
		}
		return ScheduleDeletionsInNodePools(r.Current, &r.Diff.Static, opts)
	}

	if len(r.Diff.PendingDynamicDeletions) > 0 {
		opts := K8sNodeDeletionOptions{
			UseProxy:     r.Diff.Proxy.CurrentUsed,
			HasApiServer: r.Diff.ApiEndpoint.Current != "",
			IsStatic:     false,
		}

		// Only schedule one node deletion at a time.
		for np, nodes := range r.Diff.PendingDynamicDeletions {
			diff := NodePoolsDiffResult{
				PartiallyDeleted: NodePoolsViewType{
					np: []string{nodes[0]},
				},
			}
			return ScheduleDeletionsInNodePools(r.Current, &diff, opts)
		}
	}

	if len(r.Diff.PendingStaticDeletions) > 0 {
		opts := K8sNodeDeletionOptions{
			UseProxy:     r.Diff.Proxy.CurrentUsed,
			HasApiServer: r.Diff.ApiEndpoint.Current != "",
			IsStatic:     true,
		}

		// Only schedule one node deletion at a time.
		for np, nodes := range r.Diff.PendingStaticDeletions {
			diff := NodePoolsDiffResult{
				PartiallyDeleted: NodePoolsViewType{
					np: []string{nodes[0]},
				},
			}
			return ScheduleDeletionsInNodePools(r.Current, &diff, opts)
		}
	}

	return nil
}

// KubernetesLowPriority handles the very last low priority tasks that should be worked on,
// after all the other changes are done. Assumes that both the current and desired [spec.Clusters]
// were not modified since the [HealthCheckStatus] and [KubernetesDiffResult] was computed,
// and that all of the Cached Indices within the [KubernetesDiffResult] are not invalidated.
// This function does not modify the input in any way and also the returned [spec.TaskEvent]
// does not hold or share any memory to related to the input.
func KubernetesLowPriority(r KubernetesReconciliate) *spec.TaskEvent {
	if r.Diff.Version {
		return ScheduleUpgradeKubernetesVersion(r.Current, r.Desired)
	}

	switch r.Diff.Proxy.Change {
	case ProxyOff:
		return ScheduleProxyOff(r.Current, r.Desired)
	case ProxyOn, ProxyRefresh:
		return ScheduleProxyOn(r.Current, r.Desired)
	}

	labels := len(r.Diff.LabelsTaintsAnnotations.Added.Labels) > 0
	labels = labels || len(r.Diff.LabelsTaintsAnnotations.Deleted.LabelKeys) > 0

	annotations := len(r.Diff.LabelsTaintsAnnotations.Added.Annotations) > 0
	annotations = annotations || len(r.Diff.LabelsTaintsAnnotations.Deleted.AnnotationsKeys) > 0

	taints := len(r.Diff.LabelsTaintsAnnotations.Added.Taints) > 0
	taints = taints || len(r.Diff.LabelsTaintsAnnotations.Deleted.TaintKeys) > 0

	if labels || annotations || taints {
		return SchedulePatchNodes(r.Current, r.Diff.LabelsTaintsAnnotations)
	}

	for np, config := range r.Diff.ContainerdConfigs {
		return ScheduleReconcileContainerdConfig(r.Current, np, config)
	}

	// If this path gets hit, means that there are no changes to the counts
	// of the nodepools and just that the Autoscaler config was changed but
	// the count of nodes remains same.
	if len(r.Diff.ChangedToAutoscaled) > 0 {
		for np, conf := range r.Diff.ChangedToAutoscaled {
			return ScheduleMoveNodePoolToAutoscaled(
				r.Current,
				np,
				conf,
			)
		}
	}

	// If this path gets hit, means that there are no changes to the counts
	// of the nodepools and just that the Autoscaler config was changed but
	// the count of nodes remains same.
	if len(r.Diff.ChangedToFixed) > 0 {
		for np := range r.Diff.ChangedToFixed {
			return ScheduleMoveNodePoolFromAutoscaled(r.Current, np)
		}
	}

	if len(r.Diff.RollingUpdates) > 0 {
		for np, tpl := range r.Diff.RollingUpdates {
			opts := K8sNodeAdditionOptions{
				UseProxy:     r.Diff.Proxy.CurrentUsed,
				HasApiServer: r.Diff.ApiEndpoint.Current != "",
				IsStatic:     false,
			}

			return ScheduleRollingUpdate(
				r.Current,
				r.Buffer,
				np,
				tpl,
				opts,
			)
		}
	}

	return nil
}

// Schedules a task that will update the kubernetes version to the new desired version of the cluster.
//
// The returned [spec.TaskEvent] does not point to or share any memory with the two passed in states.
func ScheduleUpgradeKubernetesVersion(current, desired *spec.Clusters) *spec.TaskEvent {
	inFlight := proto.Clone(current).(*spec.Clusters)
	toReplace := desired.K8S.Kubernetes

	return &spec.TaskEvent{
		Id:        uuid.New().String(),
		Timestamp: timestamppb.New(time.Now().UTC()),
		Event:     spec.Event_UPDATE,
		Task: &spec.Task{
			Do: &spec.Task_Update{
				Update: &spec.Update{
					State: &spec.Update_State{
						K8S:           inFlight.K8S,
						LoadBalancers: inFlight.LoadBalancers.Clusters,
					},
					Delta: &spec.Update_UpgradeVersion_{
						UpgradeVersion: &spec.Update_UpgradeVersion{
							Version: toReplace,
						},
					},
				},
			},
		},
		Description: "Updating kubernetes version",
		Pipeline: []*spec.Stage{
			{
				StageKind: &spec.Stage_Ansibler{
					Ansibler: &spec.StageAnsibler{
						Description: &spec.StageDescription{
							About:      "Upgrading kubernetes cluster",
							ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
						},
						SubPasses: []*spec.StageAnsibler_SubPass{
							{
								Kind: spec.StageAnsibler_UPGRADE_K8S_VERSION,
								Description: &spec.StageDescription{
									About:      "Rolling upgrade of the nodes using kubeadm",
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

// Schedules a task that will write the desired containerd drop-in on the nodes of the nodepool
// and restart containerd on them one node at a time.
//
// The returned [spec.TaskEvent] does not point to or share any memory with the passed in state.
func ScheduleReconcileContainerdConfig(current *spec.Clusters, nodepool, config string) *spec.TaskEvent {
	inFlight := proto.Clone(current).(*spec.Clusters)

	return &spec.TaskEvent{
		Id:        uuid.New().String(),
		Timestamp: timestamppb.New(time.Now().UTC()),
		Event:     spec.Event_UPDATE,
		Task: &spec.Task{
			Do: &spec.Task_Update{
				Update: &spec.Update{
					State: &spec.Update_State{
						K8S:           inFlight.K8S,
						LoadBalancers: inFlight.LoadBalancers.Clusters,
					},
					Delta: &spec.Update_ReconcileContainerdConfig_{
						ReconcileContainerdConfig: &spec.Update_ReconcileContainerdConfig{
							Nodepool: nodepool,
							Config:   config,
						},
					},
				},
			},
		},
		Description: fmt.Sprintf("Updating containerd configuration of nodepool %q", nodepool),
		Pipeline: []*spec.Stage{
			{
				StageKind: &spec.Stage_Ansibler{
					Ansibler: &spec.StageAnsibler{
						Description: &spec.StageDescription{
							About:      "Configuring containerd",
							ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
						},
						SubPasses: []*spec.StageAnsibler_SubPass{
							{
								Kind: spec.StageAnsibler_RECONCILE_CONTAINERD_CONFIG,
								Description: &spec.StageDescription{
									About:      "Writing the containerd drop-in and restarting containerd node by node",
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

// Schedules a task that will turn off the HttpProxy and NoProxy env variables across the nodes
// of the cluster.
//
// The returned [spec.TaskEvent] does not point to or share any memory with the two passed in states.
func ScheduleProxyOff(current, desired *spec.Clusters) *spec.TaskEvent {
	toReplace := proto.Clone(desired.K8S.InstallationProxy).(*spec.InstallationProxy)
	inFlight := proto.Clone(current).(*spec.Clusters)

	return &spec.TaskEvent{
		Id:        uuid.New().String(),
		Timestamp: timestamppb.New(time.Now().UTC()),
		Event:     spec.Event_UPDATE,
		Task: &spec.Task{
			Do: &spec.Task_Update{
				Update: &spec.Update{
					State: &spec.Update_State{
						K8S:           inFlight.K8S,
						LoadBalancers: inFlight.LoadBalancers.Clusters,
					},
					Delta: &spec.Update_AnsReplaceProxy{
						AnsReplaceProxy: &spec.Update_AnsiblerReplaceProxySettings{
							Proxy: toReplace,
						},
					},
				},
			},
		},
		Description: "Refreshing Proxy Environment",
		Pipeline: []*spec.Stage{
			{
				StageKind: &spec.Stage_Ansibler{
					Ansibler: &spec.StageAnsibler{
						Description: &spec.StageDescription{
							About:      "Configuring infrastructure",
							ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
						},
						SubPasses: []*spec.StageAnsibler_SubPass{
							{
								Kind: spec.StageAnsibler_CLEAR_PROXY_ENVS_ON_NODES,
								Description: &spec.StageDescription{
									About:      "Clearing Proxy environment variables across nodes of the cluster",
									ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
								},
							},
							{
								Kind: spec.StageAnsibler_COMMIT_PROXY_ENVS,
								Description: &spec.StageDescription{
									About:      "Committing proxy environment variables",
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

// Schedules a task that will turn on the HttpProxy and NoProxy env variables across the nodes
// of the cluster.
//
// The returned [spec.TaskEvent] does not point to or share any memory with the two passed in states.
func ScheduleProxyOn(current, desired *spec.Clusters) *spec.TaskEvent {
	toReplace := proto.Clone(desired.K8S.InstallationProxy).(*spec.InstallationProxy)
	inFlight := proto.Clone(current).(*spec.Clusters)

	return &spec.TaskEvent{
		Id:        uuid.New().String(),
		Timestamp: timestamppb.New(time.Now().UTC()),
		Event:     spec.Event_UPDATE,
		Task: &spec.Task{
			Do: &spec.Task_Update{
				Update: &spec.Update{
					State: &spec.Update_State{
						K8S:           inFlight.K8S,
						LoadBalancers: inFlight.LoadBalancers.Clusters,
					},
					Delta: &spec.Update_AnsReplaceProxy{
						AnsReplaceProxy: &spec.Update_AnsiblerReplaceProxySettings{
							Proxy: toReplace,
						},
					},
				},
			},
		},
		Description: "Refreshing Proxy Environment",
		Pipeline: []*spec.Stage{
			{
				StageKind: &spec.Stage_Ansibler{
					Ansibler: &spec.StageAnsibler{
						Description: &spec.StageDescription{
							About:      "Configuring infrastructure",
							ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
						},
						SubPasses: []*spec.StageAnsibler_SubPass{
							{
								Kind: spec.StageAnsibler_UPDATE_PROXY_ENVS_ON_NODES,
								Description: &spec.StageDescription{
									About:      "Updating Proxy environment variables across nodes of the cluster",
									ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
								},
							},
							{
								Kind: spec.StageAnsibler_COMMIT_PROXY_ENVS,
								Description: &spec.StageDescription{
									About:      "Committing proxy environment variables",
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

// Schedules a task that will re-patch the nodes with the new `taints`,`annotations`,`labels`
// of the cluster.
//
// The returned [spec.TaskEvent] does not point to or share any memory with the two passed in states.
func SchedulePatchNodes(current *spec.Clusters, diff LabelsTaintsAnnotationsDiffResult) *spec.TaskEvent {
	var (
		inFlight = proto.Clone(current).(*spec.Clusters)
		toPatch  = spec.Update_KuberPatchNodes{
			Add: &spec.Update_KuberPatchNodes_AddBatch{
				Taints:      make(map[string]*spec.Update_KuberPatchNodes_ListOfTaints),
				Labels:      make(map[string]*spec.Update_KuberPatchNodes_MapOfLabels),
				Annotations: make(map[string]*spec.Update_KuberPatchNodes_MapOfAnnotations),
			},
			Remove: &spec.Update_KuberPatchNodes_RemoveBatch{
				Taints:      make(map[string]*spec.Update_KuberPatchNodes_ListOfTaints),
				Annotations: make(map[string]*spec.Update_KuberPatchNodes_ListOfAnnotationKeys),
				Labels:      make(map[string]*spec.Update_KuberPatchNodes_ListOfLabelKeys),
			},
		}
	)

	for np, labels := range diff.Added.Labels {
		toPatch.Add.Labels[np] = &spec.Update_KuberPatchNodes_MapOfLabels{
			Labels: labels,
		}
	}

	for np, annotations := range diff.Added.Annotations {
		toPatch.Add.Annotations[np] = &spec.Update_KuberPatchNodes_MapOfAnnotations{
			Annotations: annotations,
		}
	}

	for np, taints := range diff.Added.Taints {
		toPatch.Add.Taints[np] = &spec.Update_KuberPatchNodes_ListOfTaints{
			Taints: taints,
		}
	}

	for np, keys := range diff.Deleted.LabelKeys {
		toPatch.Remove.Labels[np] = &spec.Update_KuberPatchNodes_ListOfLabelKeys{
			Labels: keys,
		}
	}

	for np, keys := range diff.Deleted.AnnotationsKeys {
		toPatch.Remove.Annotations[np] = &spec.Update_KuberPatchNodes_ListOfAnnotationKeys{
			Annotations: keys,
		}
	}

	for np, taints := range diff.Deleted.TaintKeys {
		toPatch.Remove.Taints[np] = &spec.Update_KuberPatchNodes_ListOfTaints{
			Taints: taints,
		}
	}

	return &spec.TaskEvent{
		Id:        uuid.New().String(),
		Timestamp: timestamppb.New(time.Now().UTC()),
		Event:     spec.Event_UPDATE,
		Task: &spec.Task{
			Do: &spec.Task_Update{
				Update: &spec.Update{
					State: &spec.Update_State{
						K8S:           inFlight.K8S,
						LoadBalancers: inFlight.LoadBalancers.Clusters,
					},
					Delta: &spec.Update_KpatchNodes{
						KpatchNodes: &toPatch,
					},
				},
			},
		},
		Description: "Patching kubernetes nodes",
		Pipeline: []*spec.Stage{
			{
				StageKind: &spec.Stage_Kuber{
					Kuber: &spec.StageKuber{
						Description: &spec.StageDescription{
							About:      "Reconciling changes to Taints/Annotaions/Labels",
							ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
						},
						SubPasses: []*spec.StageKuber_SubPass{
							{
								Kind: spec.StageKuber_PATCH_NODES,
								Description: &spec.StageDescription{
									About:      "Reconciling changes",
									ErrorLevel: spec.ErrorLevel_ERROR_WARN,
								},
							},
						},
					},
				},
			},
		},
	}
}

// Schedules a task that transfer the Api endpoint from the current node of the kubernetes
// cluster to the new desired node within the cluster
//
// The returned [spec.TaskEvent] does not point to or share any memory with the two passed in states.
func ScheduleTransferApiEndpoint(current *spec.Clusters, nodepool, node string) *spec.TaskEvent {
	inFlight := proto.Clone(current).(*spec.Clusters)
	return &spec.TaskEvent{
		Id:        uuid.New().String(),
		Timestamp: timestamppb.New(time.Now().UTC()),
		Event:     spec.Event_UPDATE,
		Task: &spec.Task{
			Do: &spec.Task_Update{
				Update: &spec.Update{
					State: &spec.Update_State{
						K8S:           inFlight.K8S,
						LoadBalancers: inFlight.LoadBalancers.Clusters,
					},
					Delta: &spec.Update_K8SApiEndpoint{
						K8SApiEndpoint: &spec.Update_K8SOnlyApiEndpoint{
							Nodepool: nodepool,
							Node:     node,
						},
					},
				},
			},
		},
		Description: fmt.Sprintf("Transferring Api endpoint to %s from nodepool %s", node, nodepool),
		Pipeline: []*spec.Stage{
			{
				StageKind: &spec.Stage_Ansibler{
					Ansibler: &spec.StageAnsibler{
						Description: &spec.StageDescription{
							About:      "Configuring infrastructure",
							ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
						},
						SubPasses: []*spec.StageAnsibler_SubPass{
							{
								Kind: spec.StageAnsibler_UPDATE_API_ENDPOINT,
								Description: &spec.StageDescription{
									About:      "Transferring api endpoint",
									ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
								},
							},
						},
					},
				},
			},
			{
				StageKind: &spec.Stage_Kuber{
					Kuber: &spec.StageKuber{
						Description: &spec.StageDescription{
							About:      "Updating cluster after endpoint change",
							ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
						},
						SubPasses: []*spec.StageKuber_SubPass{
							{
								Kind: spec.StageKuber_PATCH_CLUSTER_INFO_CM,
								Description: &spec.StageDescription{
									About:      "Updating cluster-info cluster map with new endpoint",
									ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
								},
							},
							{
								Kind: spec.StageKuber_RECONCILE_CILIUM,
								Description: &spec.StageDescription{
									About:      "Pointing Cilium at the new endpoint",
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

type K8sNodeAdditionOptions struct {
	UseProxy     bool
	HasApiServer bool
	IsStatic     bool

	// Built is whether the dynamic nodes were already built and are only joined.
	Built bool
}

// Schedules a task that will add new nodes/nodepools into the current state of the cluster.
// Nodes added into existing nodepools need no infrastructure built: they are static or built
// by the buffer.
//
// The returned [spec.TaskEvent] does not point to or share any memory with the two passed in states.
func ScheduleAdditionsInNodePools(
	current *spec.Clusters,
	desired *spec.Clusters,
	diff *NodePoolsDiffResult,
	opts K8sNodeAdditionOptions,
) *spec.TaskEvent {
	var (
		inFlight = proto.Clone(current).(*spec.Clusters)

		terraformerStage *spec.Stage
		ansiblerStage    *spec.Stage
		kuberStage       *spec.Stage
	)

	if !opts.IsStatic && !opts.Built {
		terraformerStage = &spec.Stage{
			StageKind: &spec.Stage_Terraformer{
				Terraformer: &spec.StageTerraformer{
					Description: &spec.StageDescription{
						About:      "Reconciling infrastructure for kubernetes cluster",
						ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
					},
					SubPasses: []*spec.StageTerraformer_SubPass{
						{
							Kind: spec.StageTerraformer_UPDATE_NODEPOOLS,
							Description: &spec.StageDescription{
								About:      "Spawning VMs for new nodes",
								ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
							},
						},
					},
				},
			},
		}
	}

	ans := spec.Stage_Ansibler{
		Ansibler: &spec.StageAnsibler{
			Description: &spec.StageDescription{
				About:      "Configuring nodes of the cluster and its loadbalancers",
				ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
			},
			SubPasses: []*spec.StageAnsibler_SubPass{},
		},
	}

	ansiblerStage = &spec.Stage{StageKind: &ans}

	if opts.UseProxy {
		ans.Ansibler.SubPasses = append(ans.Ansibler.SubPasses, []*spec.StageAnsibler_SubPass{
			{
				Kind: spec.StageAnsibler_UPDATE_PROXY_ENVS_ON_NODES,
				Description: &spec.StageDescription{
					About:      "Updating HttpProxy,NoProxy environment variables to be used by the package manager",
					ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
				},
			},
			{
				Kind: spec.StageAnsibler_INSTALL_VPN,
				Description: &spec.StageDescription{
					About:      "Installing VPN and interconnect new nodes with existing infrastructure",
					ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
				},
			},
			{
				Kind: spec.StageAnsibler_INSTALL_NODE_REQUIREMENTS,
				Description: &spec.StageDescription{
					About:      "Installing node requirments for newly added nodes",
					ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
				},
			},
			{
				Kind: spec.StageAnsibler_COMMIT_PROXY_ENVS,
				Description: &spec.StageDescription{
					About:      "Committing proxy environment variables",
					ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
				},
			},
		}...)
	} else {
		ans.Ansibler.SubPasses = append(ans.Ansibler.SubPasses, []*spec.StageAnsibler_SubPass{
			{
				Kind: spec.StageAnsibler_INSTALL_VPN,
				Description: &spec.StageDescription{
					About:      "Installing VPN and interconnect new nodes with existing infrastructure",
					ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
				},
			},
			{
				Kind: spec.StageAnsibler_INSTALL_NODE_REQUIREMENTS,
				Description: &spec.StageDescription{
					About:      "Installing node requirments for newly added nodes",
					ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
				},
			},
		}...)
	}

	if opts.Built {
		// The buffer prepared the nodes it built.
		ans.Ansibler.SubPasses = slices.DeleteFunc(ans.Ansibler.SubPasses, func(p *spec.StageAnsibler_SubPass) bool {
			return p.Kind == spec.StageAnsibler_INSTALL_NODE_REQUIREMENTS
		})
	}

	// Last, so that the subpasses above already configured the new nodes.
	ans.Ansibler.SubPasses = append(ans.Ansibler.SubPasses, &spec.StageAnsibler_SubPass{
		Kind: spec.StageAnsibler_NODE_ADDITION,
		Description: &spec.StageDescription{
			About:      "Joining new nodes into the kubernetes cluster",
			ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
		},
	})

	kuber := spec.Stage_Kuber{
		Kuber: &spec.StageKuber{
			Description: &spec.StageDescription{
				About:      "Configuring kubernetes cluster",
				ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
			},
			SubPasses: []*spec.StageKuber_SubPass{
				{
					Kind: spec.StageKuber_PATCH_NODES,
					Description: &spec.StageDescription{
						About:      "Patching newly added nodes",
						ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
					},
				},
			},
		},
	}

	kuberStage = &spec.Stage{StageKind: &kuber}

	for np, nodes := range diff.Added {
		toAdd := nodepools.FindByName(np, desired.K8S.ClusterInfo.NodePools)
		if toAdd == nil {
			// Not possible to add an unknown nodepool.
			continue
		}
		toAdd = proto.Clone(toAdd).(*spec.NodePool)

		// Only a rolling update spawns the VMs of a new nodepool in this task; its new templates may need
		// common infrastructure no nodepool has yet, which is then built before its VMs.
		if terraformerStage != nil && extofu.NeedsCommonInfra(current.K8S.ClusterInfo.NodePools, toAdd) {
			terraformerStage.GetTerraformer().SubPasses = []*spec.StageTerraformer_SubPass{
				{
					Kind: spec.StageTerraformer_UPDATE_COMMON_INFRA,
					Description: &spec.StageDescription{
						About:      "Reconciling common infrastructure for the new nodepool",
						ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
					},
				},
				{
					Kind: spec.StageTerraformer_UPDATE_NODEPOOLS,
					Description: &spec.StageDescription{
						About:      "Spawning VMs for the new nodepool",
						ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
					},
				},
			}
		}

		enableCA := len(nodepools.Autoscaled(current.K8S.ClusterInfo.NodePools)) == 0
		enableCA = enableCA && nodepools.IsAutoscaled(toAdd)
		if enableCA {
			kuber.Kuber.SubPasses = append(kuber.Kuber.SubPasses, &spec.StageKuber_SubPass{
				Kind: spec.StageKuber_ENABLE_LONGHORN_CA,
				Description: &spec.StageDescription{
					About:      "Enable cluster-autoscaler support for longhorn",
					ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
				},
			})
		}

		// On Addition of a new nodepool, reconcile the storage classes for longhorn.
		kuber.Kuber.SubPasses = append(kuber.Kuber.SubPasses, &spec.StageKuber_SubPass{
			Kind: spec.StageKuber_RECONCILE_LONGHORN_STORAGE_CLASSES,
			Description: &spec.StageDescription{
				About:      "Reconciling claudie longhorn storage classes after new nodepool",
				ErrorLevel: spec.ErrorLevel_ERROR_WARN,
			},
		})

		// This is a separate stage
		// as it depends on the success on all of the
		// previous stages to complete successfully.
		//
		// This stage commits the newly added nodes into
		// the loadbalancers (if any) so that new traffic
		// can be routed through them.
		var updateLoadBalancersStage *spec.Stage

		// If changes to the nodepool affects any loadbalancer
		// also schedule a reconciliation of loadbalancers, as
		// the envoy targets needs to be regenerated.
	lbrefresh2:
		for _, lb := range current.LoadBalancers.Clusters {
			for _, r := range lb.Roles {
				for _, tg := range r.TargetPools {
					// Need to match against only the nodepool name without the hash.
					dynamicNodePoolUpdate := nodepools.HasNodePoolTypeOf(tg, np)
					// Static nodepools don't have any hashes.
					staticNodePoolUpdate := opts.IsStatic && tg == np
					if dynamicNodePoolUpdate || staticNodePoolUpdate {
						updateLoadBalancersStage = &spec.Stage{
							StageKind: &spec.Stage_Ansibler{
								Ansibler: &spec.StageAnsibler{
									Description: &spec.StageDescription{
										About:      "Updating Envoy configuration on the LoadBalancers",
										ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
									},
									SubPasses: []*spec.StageAnsibler_SubPass{
										{
											Kind: spec.StageAnsibler_RECONCILE_LOADBALANCERS,
											Description: &spec.StageDescription{
												About:      "Reconciling Envoy settings after changes to nodepool",
												ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
											},
										},
									},
								},
							},
						}
						break lbrefresh2
					}
				}
			}
		}

		update := spec.Task_Update{
			Update: &spec.Update{
				State: &spec.Update_State{
					K8S:           inFlight.K8S,
					LoadBalancers: inFlight.LoadBalancers.Clusters,
				},
				Delta: nil,
			},
		}

		if opts.IsStatic || opts.Built {
			// Static and built nodes are merged into the inFlight state right away,
			// as they need no infrastructure to be built.
			inFlight.K8S.ClusterInfo.NodePools = append(inFlight.K8S.ClusterInfo.NodePools, toAdd)
			update.Update.Delta = &spec.Update_AddedK8SNodes_{
				AddedK8SNodes: &spec.Update_AddedK8SNodes{
					NewNodePool: true,
					Nodepool:    np,
					Nodes:       nodes,
				},
			}
		} else {
			update.Update.Delta = &spec.Update_TfAddK8SNodes{
				TfAddK8SNodes: &spec.Update_TerraformerAddK8SNodes{
					Kind: &spec.Update_TerraformerAddK8SNodes_New_{
						New: &spec.Update_TerraformerAddK8SNodes_New{
							Nodepool: toAdd,
						},
					},
				},
			}
		}

		var pipeline []*spec.Stage

		if terraformerStage != nil {
			pipeline = append(pipeline, terraformerStage)
		}

		if len(toAdd.Nodes) != 0 {
			// If the ApiServer is on the kubernetes cluster on addition of the
			// control plane nodes the Kubeadm config map needs to be updated which
			// is used during the join operation of new nodes, thus the update is
			// scheduled before the stage that joins them.
			if opts.HasApiServer && toAdd.IsControl {
				pipeline = append(pipeline, &spec.Stage{
					StageKind: &spec.Stage_Kuber{
						Kuber: &spec.StageKuber{
							Description: &spec.StageDescription{
								About:      "Preparing kubernetes cluster for new control nodes",
								ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
							},
							SubPasses: []*spec.StageKuber_SubPass{
								{
									Kind: spec.StageKuber_PATCH_KUBEADM,
									Description: &spec.StageDescription{
										About:      "Updating Kubeadm certSANs",
										ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
									},
								},
							},
						},
					},
				})
			}
			pipeline = append(pipeline, ansiblerStage)
			pipeline = append(pipeline, kuberStage)

			if updateLoadBalancersStage != nil {
				pipeline = append(pipeline, updateLoadBalancersStage)
			}
		} else {
			// A nodepool without nodes only configures the cluster for it, e.g. the
			// cluster-autoscaler support for longhorn, before scaling up from zero.
			pipeline = append(pipeline, kuberStage)
		}

		return &spec.TaskEvent{
			Id:        uuid.New().String(),
			Timestamp: timestamppb.New(time.Now().UTC()),
			Event:     spec.Event_UPDATE,
			Task: &spec.Task{
				Do: &update,
			},
			Description: fmt.Sprintf("Adding nodepool %s", np),
			Pipeline:    pipeline,
		}
	}

	for np, nodes := range diff.PartiallyAdded {
		// Not possible to add nodes into a nodepool that is not tracked.
		matchedNodePool := nodepools.FindByName(np, current.K8S.ClusterInfo.NodePools)
		if matchedNodePool == nil {
			continue
		}

		// This is a separate stage
		// as it depends on the success on all of the
		// previous stages to complete successfully.
		//
		// This stage commits the newly added nodes into
		// the loadbalancers (if any) so that new traffic
		// can be routed through them.
		var updateLoadBalancersStage *spec.Stage

		// If changes to the nodepool affects any loadbalancer
		// also schedule a reconciliation of loadbalancers, as
		// the envoy targets needs to be regenerated.
	lbrefresh1:
		for _, lb := range current.LoadBalancers.Clusters {
			for _, r := range lb.Roles {
				for _, tg := range r.TargetPools {
					// Need to match against only the nodepool name without the hash.
					dynamicNodePoolUpdate := nodepools.HasNodePoolTypeOf(tg, np)
					// Static nodepools don't have any hashes.
					staticNodePoolUpdate := opts.IsStatic && tg == np
					if dynamicNodePoolUpdate || staticNodePoolUpdate {
						updateLoadBalancersStage = &spec.Stage{
							StageKind: &spec.Stage_Ansibler{
								Ansibler: &spec.StageAnsibler{
									Description: &spec.StageDescription{
										About:      "Updating Envoy configuration on the LoadBalancers",
										ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
									},
									SubPasses: []*spec.StageAnsibler_SubPass{
										{
											Kind: spec.StageAnsibler_RECONCILE_LOADBALANCERS,
											Description: &spec.StageDescription{
												About:      "Reconciling Envoy settings after changes to nodepool",
												ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
											},
										},
									},
								},
							},
						}
						break lbrefresh1
					}
				}
			}
		}

		// The nodes are merged into the inFlight state right away, as they need no infrastructure built.
		dst := nodepools.FindByName(np, inFlight.K8S.ClusterInfo.NodePools)
		src := nodepools.FindByName(np, desired.K8S.ClusterInfo.NodePools)
		nodepools.CopyNodes(dst, src, nodes)

		update := spec.Task_Update{
			Update: &spec.Update{
				State: &spec.Update_State{
					K8S:           inFlight.K8S,
					LoadBalancers: inFlight.LoadBalancers.Clusters,
				},
				Delta: &spec.Update_AddedK8SNodes_{
					AddedK8SNodes: &spec.Update_AddedK8SNodes{
						Nodepool:    np,
						Nodes:       nodes,
						NewNodePool: false,
					},
				},
			},
		}

		var pipeline []*spec.Stage

		// If the ApiServer is on the kubernetes cluster on addition of the
		// control plane nodes the Kubeadm config map needs to be updated which
		// is used during the join operation of new nodes, thus the update is
		// scheduled before the stage that joins them.
		if opts.HasApiServer && matchedNodePool.IsControl {
			pipeline = append(pipeline, &spec.Stage{
				StageKind: &spec.Stage_Kuber{
					Kuber: &spec.StageKuber{
						Description: &spec.StageDescription{
							About:      "Preparing kubernetes cluster for new control nodes",
							ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
						},
						SubPasses: []*spec.StageKuber_SubPass{
							{
								Kind: spec.StageKuber_PATCH_KUBEADM,
								Description: &spec.StageDescription{
									About:      "Updating Kubeadm certSANs",
									ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
								},
							},
						},
					},
				},
			})
		}
		pipeline = append(pipeline, ansiblerStage)
		pipeline = append(pipeline, kuberStage)

		if updateLoadBalancersStage != nil {
			pipeline = append(pipeline, updateLoadBalancersStage)
		}

		return &spec.TaskEvent{
			Id:        uuid.New().String(),
			Timestamp: timestamppb.New(time.Now().UTC()),
			Event:     spec.Event_UPDATE,
			Task: &spec.Task{
				Do: &update,
			},
			Description: fmt.Sprintf("Adding %v nodes into nodepool %s", len(nodes), np),
			Pipeline:    pipeline,
		}
	}

	return nil
}

// K8sNodeDeletionOptions are options to be passed into the [ScheduleDeletionsInNodePools]
// function to configure aspects of the pipeline for the deletion.
type K8sNodeDeletionOptions struct {
	// UseProxy switch for scheduling proxy related tasks within the workflow.
	UseProxy bool

	// Whether the kubernetes cluster has one of its control nodes as the API server.
	HasApiServer bool

	// Whether the nodes are from a static nodepool or not.
	IsStatic bool

	// Optional unreachable infrastructure that will
	// be passed along the scheduled deletion [spec.TaskEvent]
	Unreachable *spec.Unreachable
}

// Schedules a task that will delete nodes/nodepools from the current state of the cluster.
//
// The returned [spec.TaskEvent] does not point to or share any memory with the two passed in states.
func ScheduleDeletionsInNodePools(
	current *spec.Clusters,
	diff *NodePoolsDiffResult,
	opts K8sNodeDeletionOptions,
) *spec.TaskEvent {
	var (
		inFlight = proto.Clone(current).(*spec.Clusters)

		removeFromTrackedStage *spec.Stage
		removeFromClusterStage *spec.Stage
		cleanUpStage           *spec.Stage
	)

	// Removes the nodes from the scheduled 'InFlight' state.
	removeFromTrackedStage = &spec.Stage{
		StageKind: &spec.Stage_Kuber{
			Kuber: &spec.StageKuber{
				Description: &spec.StageDescription{
					About:      "Removing Nodes from tracked state",
					ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
				},
				SubPasses: []*spec.StageKuber_SubPass{
					{
						Kind: spec.StageKuber_DELETE_NODES,
						Description: &spec.StageDescription{
							About:      "Updating tracked state",
							ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
						},
					},
				},
			},
		},
	}

	// Remove the nodes from the kubernetes cluster itself.
	//
	// NOTE: while this will receive a different message
	// than the [removeFromTackedStage] kuber stage and thus
	// will trigger a different code path.
	kuber := spec.Stage_Kuber{
		Kuber: &spec.StageKuber{
			Description: &spec.StageDescription{
				About:      "Reconciling cluster",
				ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
			},
			SubPasses: []*spec.StageKuber_SubPass{
				{
					Kind: spec.StageKuber_DELETE_NODES,
					Description: &spec.StageDescription{
						About:      "Deleting nodes from cluster",
						ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
					},
				},
			},
		},
	}
	removeFromClusterStage = &spec.Stage{StageKind: &kuber}

	// For deletion, the Ansible stage does not need to be executed
	// as there is no need to refresh/reconcile the modified nodepools
	// as the deletion deletes the infrastructure and leaves the remaining
	// infrastructure unchanged. Does not affect the cluster or the loadbalancers
	// in any way.
	//
	// The healthcheck within the reconciliation loop will trigger a refresh
	// of the VPN, which is the only action to do on deletion, but leaving it
	// to the healthcheck may buffer more nodes in a single update.
	ans := spec.Stage_Ansibler{
		Ansibler: &spec.StageAnsibler{
			Description: &spec.StageDescription{
				About:      "Configuring nodes of the cluster and its loadbalancers",
				ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
			},
		},
	}

	// Unless static nodes are being deleted in which case a cleanup
	// needs to be executed that resets the nodes and removes claudie
	// installed utilities, same as on the deletion of the whole cluster.
	if opts.IsStatic {
		ans.Ansibler.SubPasses = append(ans.Ansibler.SubPasses, []*spec.StageAnsibler_SubPass{
			{
				Kind: spec.StageAnsibler_RESET_STATIC_NODES,
				Description: &spec.StageDescription{
					About: "Resetting static nodes and removing kubernetes packages",
					// Failing to reset the nodes is not considered as a fatal error.
					ErrorLevel: spec.ErrorLevel_ERROR_WARN,
				},
			},
			{
				Kind: spec.StageAnsibler_REMOVE_CLAUDIE_UTILITIES,
				Description: &spec.StageDescription{
					About: "Removing claudie install utilities",
					// Failing to remove the utilities is not considered as a fatal error.
					ErrorLevel: spec.ErrorLevel_ERROR_WARN,
				},
			},
		}...)
	}

	// Unless the proxy is in use, in which case the task needs to also
	// update proxy environment variables after deletion, in which case
	// the task will also bundle the update of the VPN as there is a call
	// to be made to the Ansibler stage.
	if opts.UseProxy {
		ans.Ansibler.SubPasses = append(ans.Ansibler.SubPasses, []*spec.StageAnsibler_SubPass{
			{
				Kind: spec.StageAnsibler_INSTALL_VPN,
				Description: &spec.StageDescription{
					About:      "Refreshing VPN on nodes after deletion",
					ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
				},
			},
			{
				Kind: spec.StageAnsibler_UPDATE_PROXY_ENVS_ON_NODES,
				Description: &spec.StageDescription{
					About:      "Updating HttpProxy,NoProxy environment variables",
					ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
				},
			},
			{
				Kind: spec.StageAnsibler_COMMIT_PROXY_ENVS,
				Description: &spec.StageDescription{
					About:      "Committing proxy environment variables",
					ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
				},
			},
		}...)
	}

	// The infrastructure of dynamic nodes is destroyed by the warm nodepool buffer, once
	// the deletion drained them and committed.

	for np, nodes := range diff.PartiallyDeleted {
		currentStateNodePool := nodepools.FindByName(np, current.K8S.ClusterInfo.NodePools)

		if currentStateNodePool != nil {
			// If the ApiServer is on the kubernetes cluster on deletion of the
			// control plane nodes the Kubeadm config map needs to be updated which
			// is used during the join operation of new nodes.
			if opts.HasApiServer && currentStateNodePool.IsControl {
				kuber.Kuber.SubPasses = append(kuber.Kuber.SubPasses, &spec.StageKuber_SubPass{
					Kind: spec.StageKuber_PATCH_KUBEADM,
					Description: &spec.StageDescription{
						About:      "Updating Kubeadm certSANs",
						ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
					},
				})
			}
		}

		// This is a separate stage
		// as it depends on the success on all of the
		// previous stages to complete successfully.
		//
		// This stage commits the deleted nodes and removes
		// them from the loadbalancers (if any) so that traffic
		// stops flowing through them.
		var removeFromLBStage *spec.Stage

		// Contrary to addition, when deleting we do not skip if the nodepool is not found.
		// As deleting from a not found nodepool should be handled gracefully by the existing
		// services.

		// If changes to the nodepool affects any loadbalancer
		// also schedule a reconciliation of loadbalancers, as
		// the envoy targets needs to be regenerated.
	lbrefresh1:
		for _, lb := range current.LoadBalancers.Clusters {
			for _, r := range lb.Roles {
				for _, tg := range r.TargetPools {
					// Need to match against only the nodepool name without the hash.
					dynamicNodePoolUpdate := nodepools.HasNodePoolTypeOf(tg, np)
					// Static nodepools don't have any hashes.
					staticNodePoolUpdate := opts.IsStatic && tg == np
					if dynamicNodePoolUpdate || staticNodePoolUpdate {
						removeFromLBStage = &spec.Stage{
							StageKind: &spec.Stage_Ansibler{
								Ansibler: &spec.StageAnsibler{
									Description: &spec.StageDescription{
										About:      "Updating envoy configuration",
										ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
									},
									SubPasses: []*spec.StageAnsibler_SubPass{
										{
											Kind: spec.StageAnsibler_RECONCILE_LOADBALANCERS,
											Description: &spec.StageDescription{
												About:      "Removing deleted nodes from envoy",
												ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
											},
										},
									},
								},
							},
						}
						break lbrefresh1
					}
				}
			}
		}

		pipeline := []*spec.Stage{
			removeFromTrackedStage,
		}

		// If the nodepool is missing from the current state
		// and this function was called it means that the
		// reconciliate_unreachable_nodes logic was involved.
		//
		// Scheduling a node/nodepool deletion that is not part
		// of the tracked state is a valid operation, as the node
		// may have been unreachable, claudie decided to delete it
		// but it may have come back online and re-connected to the
		// cluster. Therefore the following stages are only to be
		// considered when the node/nodepool is part of the claudie
		// tracked state.
		if currentStateNodePool != nil {
			if removeFromLBStage != nil {
				pipeline = append(pipeline, removeFromLBStage)
			}
			pipeline = append(pipeline, removeFromClusterStage)
			if len(ans.Ansibler.SubPasses) > 0 {
				cleanUpStage = &spec.Stage{StageKind: &ans}
				pipeline = append(pipeline, cleanUpStage)
			}
		}

		return &spec.TaskEvent{
			Id:        uuid.New().String(),
			Timestamp: timestamppb.New(time.Now().UTC()),
			Event:     spec.Event_UPDATE,
			Task: &spec.Task{
				Do: &spec.Task_Update{
					Update: &spec.Update{
						State: &spec.Update_State{
							K8S:           inFlight.K8S,
							LoadBalancers: inFlight.LoadBalancers.Clusters,
						},
						Delta: &spec.Update_KDeleteNodes{
							KDeleteNodes: &spec.Update_KuberDeleteK8SNodes{
								WithNodePool: false,
								Nodepool:     np,
								Nodes:        nodes,
								Unreachable:  opts.Unreachable,
							},
						},
					},
				},
			},
			Description: fmt.Sprintf("Deleting %v nodes from nodepool %q", len(nodes), np),
			Pipeline:    pipeline,
		}
	}

	for np, nodes := range diff.Deleted {
		// Nodepools deleted as a whole are always part of the claudie tracked
		// state. [NodePoolsDiff] fills [NodePoolsDiffResult.Deleted] from the
		// current state and the reconciliate_unreachable_nodes drift logic only
		// ever fills [NodePoolsDiffResult.PartiallyDeleted], thus the lookup
		// cannot return nil.
		currentStateNodePool := nodepools.FindByName(np, current.K8S.ClusterInfo.NodePools)

		// If the ApiServer is on the kubernetes cluster on deletion of the
		// control plane nodes the Kubeadm config map needs to be updated which
		// is used during the join operation of new nodes.
		if opts.HasApiServer && currentStateNodePool.IsControl {
			kuber.Kuber.SubPasses = append(kuber.Kuber.SubPasses, &spec.StageKuber_SubPass{
				Kind: spec.StageKuber_PATCH_KUBEADM,
				Description: &spec.StageDescription{
					About:      "Updating Kubeadm certSANs",
					ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
				},
			})
		}

		// If the deletion of the last autoscaled nodepools is to be scheduled. Also remove
		// the CA requirement for the cluster.
		if a := nodepools.Autoscaled(current.K8S.ClusterInfo.NodePools); len(a) == 1 {
			if a[0].Name == np {
				kuber.Kuber.SubPasses = append(kuber.Kuber.SubPasses, &spec.StageKuber_SubPass{
					Kind: spec.StageKuber_DISABLE_LONGHORN_CA,
					Description: &spec.StageDescription{
						About:      "Disabling Longhorn cluster autoscaler setting",
						ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
					},
				})
			}
		}

		// On deletion of the whole nodepool, reconcile the storage classes for longhorn.
		kuber.Kuber.SubPasses = append(kuber.Kuber.SubPasses, &spec.StageKuber_SubPass{
			Kind: spec.StageKuber_RECONCILE_LONGHORN_STORAGE_CLASSES,
			Description: &spec.StageDescription{
				About:      "Reconciling claudie longhorn storage classes after nodepool deletion",
				ErrorLevel: spec.ErrorLevel_ERROR_WARN,
			},
		})

		// This is a separate stage
		// as it depends on the success on all of the
		// previous stages to complete successfully.
		//
		// This stage commits the deleted nodes and removes
		// them from the loadbalancers (if any) so that traffic
		// stops flowing through them.
		var removeFromLBStage *spec.Stage

		// If changes to the nodepool affects any loadbalancer
		// also schedule a reconciliation of loadbalancers, as
		// the envoy targets needs to be regenerated.
	lbrefresh2:
		for _, lb := range current.LoadBalancers.Clusters {
			for _, r := range lb.Roles {
				for _, tg := range r.TargetPools {
					// Need to match against only the nodepool name without the hash.
					dynamicNodePoolUpdate := nodepools.HasNodePoolTypeOf(tg, np)
					// Static nodepools don't have any hashes.
					staticNodePoolUpdate := opts.IsStatic && tg == np
					if dynamicNodePoolUpdate || staticNodePoolUpdate {
						removeFromLBStage = &spec.Stage{
							StageKind: &spec.Stage_Ansibler{
								Ansibler: &spec.StageAnsibler{
									Description: &spec.StageDescription{
										About:      "Updating envoy configuration",
										ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
									},
									SubPasses: []*spec.StageAnsibler_SubPass{
										{
											Kind: spec.StageAnsibler_RECONCILE_LOADBALANCERS,
											Description: &spec.StageDescription{
												About:      "Removing deleted nodes from envoy",
												ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
											},
										},
									},
								},
							},
						}
						break lbrefresh2
					}
				}
			}
		}

		pipeline := []*spec.Stage{
			removeFromTrackedStage,
		}
		if removeFromLBStage != nil {
			pipeline = append(pipeline, removeFromLBStage)
		}
		pipeline = append(pipeline, removeFromClusterStage)
		if len(ans.Ansibler.SubPasses) > 0 {
			cleanUpStage = &spec.Stage{StageKind: &ans}
			pipeline = append(pipeline, cleanUpStage)
		}

		return &spec.TaskEvent{
			Id:        uuid.New().String(),
			Timestamp: timestamppb.New(time.Now().UTC()),
			Event:     spec.Event_UPDATE,
			Task: &spec.Task{
				Do: &spec.Task_Update{
					Update: &spec.Update{
						State: &spec.Update_State{
							K8S:           inFlight.K8S,
							LoadBalancers: inFlight.LoadBalancers.Clusters,
						},
						Delta: &spec.Update_KDeleteNodes{
							KDeleteNodes: &spec.Update_KuberDeleteK8SNodes{
								WithNodePool: true,
								Nodepool:     np,
								Nodes:        nodes,
								Unreachable:  opts.Unreachable,
							},
						},
					},
				},
			},
			Description: fmt.Sprintf("Deleting nodepool %q", np),
			Pipeline:    pipeline,
		}
	}

	return nil
}

// Schedules a task that will move the nodepool from the current state of the cluster from a fixed size to autoscaled type.
//
// The returned [spec.TaskEvent] does not point to or share any memory with the two passed in states.
func ScheduleMoveNodePoolToAutoscaled(
	current *spec.Clusters,
	nodepool string,
	config *spec.AutoscalerConf,
) *spec.TaskEvent {
	// For the move nothing needs to be build as all of the infra,
	// with the same number of nodes and everything is just moved
	// to an autoscaled nodepool, thus just schedule the move operation.
	//
	// Since this can only be scheduled for dynamic nodepools omit
	// any static nodepool pipeline paths.

	inFlight := proto.Clone(current).(*spec.Clusters)
	pipeline := []*spec.Stage{
		{
			StageKind: &spec.Stage_Terraformer{
				Terraformer: &spec.StageTerraformer{
					Description: &spec.StageDescription{
						About:      "Reconciling infrastructure for cluster",
						ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
					},
					SubPasses: []*spec.StageTerraformer_SubPass{
						{
							Kind: spec.StageTerraformer_UPDATE_INFRASTRUCTURE,
							Description: &spec.StageDescription{
								About:      "Moving nodepool to autoscaled type",
								ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
							},
						},
					},
				},
			},
		},
	}

	enableCA := len(nodepools.Autoscaled(current.K8S.ClusterInfo.NodePools)) == 0
	if enableCA {
		pipeline = append(pipeline, &spec.Stage{
			StageKind: &spec.Stage_Kuber{
				Kuber: &spec.StageKuber{
					Description: &spec.StageDescription{
						About:      "Configuring cluster after move to autoscaled nodepool",
						ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
					},
					SubPasses: []*spec.StageKuber_SubPass{
						{
							Kind: spec.StageKuber_ENABLE_LONGHORN_CA,
							Description: &spec.StageDescription{
								About:      "Enable cluster-autoscaler support for longhorn",
								ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
							},
						},
					},
				},
			},
		})
	}

	return &spec.TaskEvent{
		Id:        uuid.New().String(),
		Timestamp: timestamppb.New(time.Now().UTC()),
		Event:     spec.Event_UPDATE,
		Task: &spec.Task{
			Do: &spec.Task_Update{
				Update: &spec.Update{
					State: &spec.Update_State{
						K8S:           inFlight.K8S,
						LoadBalancers: inFlight.LoadBalancers.Clusters,
					},
					Delta: &spec.Update_TfMoveNodePoolToAutoscaled{
						TfMoveNodePoolToAutoscaled: &spec.Update_TerraformerMoveNodePoolToAutoscaled{
							Nodepool: nodepool,
							Config:   proto.Clone(config).(*spec.AutoscalerConf),
						},
					},
				},
			},
		},
		Description: fmt.Sprintf("Moving nodepool %q to autoscaled type", nodepool),
		Pipeline:    pipeline,
	}
}

// Schedules a task that will move the nodepool from the current state of the cluster from being autoscaled to fixed.
//
// The returned [spec.TaskEvent] does not point to or share any memory with the two passed in states.
func ScheduleMoveNodePoolFromAutoscaled(
	current *spec.Clusters,
	nodepool string,
) *spec.TaskEvent {
	// For the move nothing needs to be build as all of the infra,
	// with the same number of nodes and everything is just moved
	// from an autoscaled nodepool, thus just schedule the move operation.
	//
	// Since this can only be scheduled for dynamic nodepools omit
	// any static nodepool pipeline paths.
	inFlight := proto.Clone(current).(*spec.Clusters)
	pipeline := []*spec.Stage{
		{
			StageKind: &spec.Stage_Terraformer{
				Terraformer: &spec.StageTerraformer{
					Description: &spec.StageDescription{
						About:      "Reconciling infrastructure for cluster",
						ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
					},
					SubPasses: []*spec.StageTerraformer_SubPass{
						{
							Kind: spec.StageTerraformer_UPDATE_INFRASTRUCTURE,
							Description: &spec.StageDescription{
								About:      "Moving nodepool from autoscaled type to fixed",
								ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
							},
						},
					},
				},
			},
		},
	}

	// If the deletion of the last autoscaled nodepools is to be scheduled. Also remove
	// the CA requirement for the cluster.
	if a := nodepools.Autoscaled(current.K8S.ClusterInfo.NodePools); len(a) == 1 {
		if a[0].Name == nodepool {
			pipeline = append(pipeline, &spec.Stage{
				StageKind: &spec.Stage_Kuber{
					Kuber: &spec.StageKuber{
						Description: &spec.StageDescription{
							About:      "Configuring cluster after move from autoscaled nodepool",
							ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
						},
						SubPasses: []*spec.StageKuber_SubPass{
							{
								Description: &spec.StageDescription{
									About:      "Disabling Longhorn cluster autoscaler setting",
									ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
								},
							},
						},
					},
				},
			})
		}
	}

	return &spec.TaskEvent{
		Id:        uuid.New().String(),
		Timestamp: timestamppb.New(time.Now().UTC()),
		Event:     spec.Event_UPDATE,
		Task: &spec.Task{
			Do: &spec.Task_Update{
				Update: &spec.Update{
					State: &spec.Update_State{
						K8S:           inFlight.K8S,
						LoadBalancers: inFlight.LoadBalancers.Clusters,
					},
					Delta: &spec.Update_TfMoveNodePoolFromAutoscaled{
						TfMoveNodePoolFromAutoscaled: &spec.Update_TerraformerMoveNodePoolFromAutoscaled{
							Nodepool: nodepool,
						},
					},
				},
			},
		},
		Description: fmt.Sprintf("Moving nodepool %q from autoscaled type to fixed", nodepool),
		Pipeline:    pipeline,
	}
}

// Schedules the addition of a new nodepool with the new templates
//
// The returned [spec.TaskEvent] does not point to or share any
// memory with the two passed in states.
func ScheduleRollingUpdate(
	current *spec.Clusters,
	buffer map[string]*spec.InfraNodePool,
	np string,
	templates *spec.TemplateRepository,
	opts K8sNodeAdditionOptions,
) *spec.TaskEvent {
	// The new nodepool must not reuse what nodepools outside of the current state hold.
	newNodePool, err := CreateNodePoolForRollingUpdate(
		withBufferedNodePools(current, buffer),
		nil,
		np,
		templates,
	)
	if err != nil {
		log.
			Err(err).
			Msgf(
				"Failed to create a new nodepool for rolling update for cluster %q nodepool %q",
				current.K8S.ClusterInfo.Id(),
				np,
			)
		return nil
	}

	var nodesAdded []string
	for _, n := range newNodePool.Nodes {
		nodesAdded = append(nodesAdded, n.Name)
	}

	desired := proto.Clone(current).(*spec.Clusters)
	desired.K8S.ClusterInfo.NodePools = append(desired.K8S.ClusterInfo.NodePools, newNodePool)

	diff := NodePoolsDiffResult{
		Added: NodePoolsViewType{
			newNodePool.Name: nodesAdded,
		},
	}

	return ScheduleAdditionsInNodePools(
		current,
		desired,
		&diff,
		opts,
	)
}
