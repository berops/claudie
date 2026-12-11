package service

import (
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/berops/claudie/api/manifest"
	"github.com/berops/claudie/internal/clusters"
	"github.com/berops/claudie/internal/extemplates/extofu"
	"github.com/berops/claudie/internal/nodepools"
	"github.com/berops/claudie/proto/pb/spec"
	"github.com/google/uuid"
	"github.com/rs/zerolog/log"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Wraps data and diffs needed by the reconciliation
// for loadbalancers attached to the kubernetes cluster.
//
// The LoadBalancer reconciliation will only consider
// fixing drifts in the passed [LoadBalancerDiffResult]
// Others will only be used for guiding the decisions
// when scheduling the tasks and will not schedule tasks
// that will fix the drift in other Diff Results.
type LoadBalancersReconciliate struct {
	Hc      *HealthCheckStatus
	Diff    *LoadBalancersDiffResult
	Proxy   *ProxyDiffResult
	Current *spec.Clusters
	Desired *spec.Clusters
	Buffer  map[string]*spec.InfraNodePool
}

// PreKubernetesDiff returns load balancer changes that can be done/executed before
// handling any changes to the kubernetes clusters. Assumes that both the current and
// desired [spec.Clusters] were not modified since the [HealthCheckStatus] and
// [LoadBalancersDiffResult] was computed, and that all of the Cached Indices within
// the [LoadBalancersDiffResult] are not invalidated. This function does not modify the
// input in any way and also the returned [spec.TaskEvent] does not hold or share any
// memory to related to the input.
func PreKubernetesDiff(r LoadBalancersReconciliate) *spec.TaskEvent {
	switch r.Diff.ApiEndpoint.State {
	case spec.ApiEndpointChangeState_AttachingLoadBalancer:
		// make sure the new lb is already in the cluster.
		// and that the roles of the LB already have the Api port available.
		i := clusters.IndexLoadbalancerById(r.Diff.ApiEndpoint.New, r.Current.LoadBalancers.Clusters)
		if i >= 0 {
			if r.Current.LoadBalancers.Clusters[i].HasApiRole() {
				return ScheduleMoveApiEndpoint(r.Current, r.Diff.ApiEndpoint.Current, r.Diff.ApiEndpoint.New, r.Diff.ApiEndpoint.State)
			}
		}
	case spec.ApiEndpointChangeState_DetachingLoadBalancer:
		if !r.Hc.Cluster.ControlNodesHave6443 {
			return ScheduleControlNodesPort6443(r.Current, true)
		}
		return ScheduleMoveApiEndpoint(r.Current, r.Diff.ApiEndpoint.Current, r.Diff.ApiEndpoint.New, r.Diff.ApiEndpoint.State)
	case spec.ApiEndpointChangeState_MoveEndpoint:
		// make sure both are in the current cluster and that the roles have been synced.
		old := clusters.IndexLoadbalancerById(r.Diff.ApiEndpoint.Current, r.Current.LoadBalancers.Clusters)
		desired := clusters.IndexLoadbalancerById(r.Diff.ApiEndpoint.New, r.Current.LoadBalancers.Clusters)
		oldRolesSynced := len(r.Diff.Modified[r.Diff.ApiEndpoint.Current].Roles.Added) == 0
		newRolesSynced := len(r.Diff.Modified[r.Diff.ApiEndpoint.New].Roles.Added) == 0
		if old >= 0 && desired >= 0 && oldRolesSynced && newRolesSynced {
			return ScheduleMoveApiEndpoint(r.Current, r.Diff.ApiEndpoint.Current, r.Diff.ApiEndpoint.New, r.Diff.ApiEndpoint.State)
		}
	case spec.ApiEndpointChangeState_EndpointRenamed:
		for lb, modified := range r.Diff.Modified {
			if modified.DNS && lb == r.Diff.ApiEndpoint.Current {
				cid := LoadBalancerIdentifier{
					Id:    lb,
					Index: modified.CurrentIdx,
				}
				did := LoadBalancerIdentifier{
					Id:    lb,
					Index: modified.DesiredIdx,
				}
				return ScheduleReplaceDns(r.Proxy.CurrentUsed, r.Current, r.Desired, cid, did, true)
			}
		}
	case spec.ApiEndpointChangeState_NoChange:
		// Nothing to do.
	}

	// Handle modifications that do not rely on the desired state of
	// the Kubernetes infrastructure to be already existing.
	for lb, modified := range r.Diff.Modified {
		cid := LoadBalancerIdentifier{
			Id:    lb,
			Index: modified.CurrentIdx,
		}
		did := LoadBalancerIdentifier{
			Id:    lb,
			Index: modified.DesiredIdx,
		}

		if modified.DNS {
			return ScheduleReplaceDns(r.Proxy.CurrentUsed, r.Current, r.Desired, cid, did, false)
		}

		if len(modified.Dynamic.Added) > 0 || len(modified.Dynamic.PartiallyAdded) > 0 {
			opts := LoadBalancerNodePoolsOptions{
				UseProxy: r.Proxy.CurrentUsed,
				Built:    true,
			}
			if next := ScheduleJoinsInLoadBalancerNodePools(r.Current, r.Desired, cid, did, &modified.Dynamic, r.Buffer, opts); next != nil {
				return next
			}
			// Changes to the nodepools of the loadbalancer wait until the buffer built and they joined the missing nodes.
			continue
		}

		if len(modified.Static.Added) > 0 || len(modified.Static.PartiallyAdded) > 0 {
			opts := LoadBalancerNodePoolsOptions{
				UseProxy: r.Proxy.CurrentUsed,
				IsStatic: true,
			}
			return ScheduleAdditionLoadBalancerNodePools(r.Current, r.Desired, cid, did, &modified.Static, opts)
		}

		deletion := LoadBalancerNodePoolsOptions{UseProxy: r.Proxy.CurrentUsed}
		for _, deleted := range []*NodePoolsDiffResult{&modified.Dynamic, &modified.Static} {
			if len(deleted.Deleted) > 0 || len(deleted.PartiallyDeleted) > 0 {
				return ScheduleDeletionLoadBalancerNodePools(r.Current, cid, deleted, deletion)
			}
		}

		for _, pending := range []PendingDeletionsViewType{modified.PendingDynamicDeletions, modified.PendingStaticDeletions} {
			// Only schedule one node deletion at a time.
			for np, nodes := range pending {
				diff := NodePoolsDiffResult{
					PartiallyDeleted: NodePoolsViewType{
						np: []string{nodes[0]},
					},
				}
				return ScheduleDeletionLoadBalancerNodePools(r.Current, cid, &diff, deletion)
			}
		}
	}

	return nil
}

// PostKubernetesDiff returns load balancer changes can be done/executed after handling
// addition/modification changes to the kubernetes clusters. Assumes that both the current
// and desired [spec.Clusters] were not modified since the [LoadBalancersDiffResult]
// was computed, and that all of the Cached Indices within the [LoadBalancersDiffResult]
// are not invalidated. This function does not modify the input in any way and also the
// returned [spec.TaskEvent] does not hold or share any memory to related to the input.
func PostKubernetesDiff(r LoadBalancersReconciliate) *spec.TaskEvent {
	// Additions must also be handled after additions/modifications to the kubernetes cluster
	// due to the possiblity of having new roles/targetpools that may not yet exist in the
	// current state otherwise.
	for _, lb := range r.Diff.Added {
		return ScheduleJoinLoadBalancer(r.Proxy.CurrentUsed, r.Current, r.Desired, lb)
	}

	for lb, modified := range r.Diff.Modified {
		cid := LoadBalancerIdentifier{
			Id:    lb,
			Index: modified.CurrentIdx,
		}
		did := LoadBalancerIdentifier{
			Id:    lb,
			Index: modified.DesiredIdx,
		}

		// Role modifications need to be handled after changes to the kubernetes cluster
		// namely after halding modifications and additions, as roles from the desired
		// state may reference nodepools that are not yet in the current state which
		// would result in inproper updating of the envoy service on the loadbalancers.
		if len(modified.Roles.Added) > 0 {
			return ScheduleAddRoles(r.Current, r.Desired, cid, did, modified.Roles.Added)
		}
	}

	for lb, modified := range r.Diff.Modified {
		cid := LoadBalancerIdentifier{
			Id:    lb,
			Index: modified.CurrentIdx,
		}
		did := LoadBalancerIdentifier{
			Id:    lb,
			Index: modified.DesiredIdx,
		}

		if len(modified.Roles.Deleted) > 0 {
			return ScheduleDeleteRoles(r.Current, cid, modified.Roles.Deleted)
		}

		// TargetPools modifications needs to be handled after changes to the kubernetes
		// cluster, namely after adding new nodepools as old targetPools could be replaced
		// by new and this could not be handled before the kubernetes changes, as the nodepools
		// would not exist in the cluster yet and would make the workflow break.
		if len(modified.Roles.TargetPoolsAdded) > 0 || len(modified.Roles.TargetPoolsDeleted) > 0 {
			return ScheduleReconcileRoleTargetPools(r.Current, r.Desired, cid, did)
		}
	}

	// Deletion need to follow after addition/modifications.
	for _, lb := range r.Diff.Deleted {
		// Deleting the loadbalancer also destroys the infrastructure of its nodepools outside of the current state.
		return ScheduleDeleteLoadBalancer(r.Proxy.CurrentUsed, withBufferedNodePools(r.Current, r.Buffer), lb)
	}

	return nil
}

// LoadBalancersLowPriority handles the very last low priority tasks that should be worked on,
// after all the other changes are done. Assumes that both the current and desired [spec.Clusters]
// were not modified since the [HealthCheckStatus] and [LoadBalancersDiffResult] was computed,
// and that all of the Cached Indices within the [LoadBalancersDiffResult] are not invalidated.
// This function does not modify the input in any way and also the returned [spec.TaskEvent]
// does not hold or share any memory to related to the input.
func LoadBalancersLowPriority(r LoadBalancersReconciliate) *spec.TaskEvent {
	for lb, modified := range r.Diff.Modified {
		cid := LoadBalancerIdentifier{
			Id:    lb,
			Index: modified.CurrentIdx,
		}
		did := LoadBalancerIdentifier{
			Id:    lb,
			Index: modified.DesiredIdx,
		}

		for _, role := range modified.Roles.InternalSettingsChanged {
			return ScheduleRefreshLoadBalancerRoleInternalSettings(
				r.Current,
				r.Desired,
				cid,
				did,
				role,
			)
		}

		for _, role := range modified.Roles.ExternalSettingsChanged {
			return ScheduleRefreshLoadBalancerRoleExternalSettings(
				r.Current,
				r.Desired,
				cid,
				did,
				role,
			)
		}

		for np, tpl := range modified.RollingUpdate {
			opts := LoadBalancerNodePoolsOptions{UseProxy: r.Proxy.CurrentUsed}

			return ScheduleRollingUpdateLoadBalancer(
				r.Current,
				r.Buffer,
				cid,
				np,
				tpl,
				opts,
			)
		}
	}

	return nil
}

type LoadBalancerNodePoolsOptions struct {
	UseProxy    bool
	IsStatic    bool
	Unreachable *spec.Unreachable

	// Built joins nodes the buffer built, which need no infrastructure to be built.
	Built bool
}

// Schedules a task that will remove nodes/nodepools from the current state of the loadbalancer.
// The removed nodes are taken out of the DNS of the loadbalancer, the infrastructure of dynamic
// nodes is destroyed by the buffer once the task commits.
//
// The returned [spec.TaskEvent] does not point to or share any memory with the two passed in states.
func ScheduleDeletionLoadBalancerNodePools(
	current *spec.Clusters,
	cid LoadBalancerIdentifier,
	diff *NodePoolsDiffResult,
	opts LoadBalancerNodePoolsOptions,
) *spec.TaskEvent {
	pipeline := []*spec.Stage{{
		StageKind: &spec.Stage_Terraformer{
			Terraformer: &spec.StageTerraformer{
				Description: &spec.StageDescription{
					About:      "Reconciling DNS of the load balancer",
					ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
				},
				SubPasses: []*spec.StageTerraformer_SubPass{
					{
						Kind: spec.StageTerraformer_UPDATE_DNS,
						Description: &spec.StageDescription{
							About:      "Removing the deleted nodes from the DNS",
							ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
						},
					},
				},
			},
		},
	}}

	// The healthcheck within the reconciliation loop will trigger a refresh of
	// the VPN, unless the proxy is in use, in which case the task also updates
	// the proxy environment variables, bundling the update of the VPN.
	if opts.UseProxy {
		pipeline = append(pipeline, &spec.Stage{
			StageKind: &spec.Stage_Ansibler{
				Ansibler: &spec.StageAnsibler{
					Description: &spec.StageDescription{
						About:      "Configuring nodes of the cluster and the loadbalancers",
						ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
					},
					SubPasses: []*spec.StageAnsibler_SubPass{
						{
							Kind: spec.StageAnsibler_INSTALL_VPN,
							Description: &spec.StageDescription{
								About:      "Refreshing VPN on nodes of the cluster after nodes/nodepool deletion",
								ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
							},
						},
						{
							Kind: spec.StageAnsibler_UPDATE_PROXY_ENVS_ON_NODES,
							Description: &spec.StageDescription{
								About:      "Updating HttpProxy,NoProxy environment variables, after node/nodepool removal",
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
		})
	}
	pipeline = append(pipeline, &spec.Stage{
		StageKind: &spec.Stage_Kuber{
			Kuber: &spec.StageKuber{
				Description: &spec.StageDescription{
					About:      "Configuring kubernetes cluster",
					ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
				},
				SubPasses: []*spec.StageKuber_SubPass{
					{
						Kind: spec.StageKuber_STORE_LB_SCRAPE_CONFIG,
						Description: &spec.StageDescription{
							About: "Reconciling scrape config",
							// Failing to reconcile scrape config is not a fatal error.
							ErrorLevel: spec.ErrorLevel_ERROR_WARN,
						},
					},
				},
			},
		},
	})

	inFlight := proto.Clone(current).(*spec.Clusters)
	lb := inFlight.LoadBalancers.Clusters[cid.Index]
	del := &spec.Update_DeletedLoadBalancerNodes{Unreachable: opts.Unreachable, Handle: cid.Id}
	task := func(description string) *spec.TaskEvent {
		return &spec.TaskEvent{
			Id:        uuid.New().String(),
			Timestamp: timestamppb.New(time.Now().UTC()),
			Event:     spec.Event_UPDATE,
			Task: &spec.Task{Do: &spec.Task_Update{Update: &spec.Update{
				State: &spec.Update_State{K8S: inFlight.K8S, LoadBalancers: inFlight.LoadBalancers.Clusters},
				Delta: &spec.Update_DeletedLoadBalancerNodes_{DeletedLoadBalancerNodes: del},
			}}},
			Description: description,
			Pipeline:    pipeline,
		}
	}

	for np, nodes := range diff.PartiallyDeleted {
		affected := nodepools.FindByName(np, lb.ClusterInfo.NodePools)
		removed := nodepools.CloneTargetNodes(affected, nodes)
		keys := make(map[string]string)
		if stt := affected.GetStaticNodePool(); stt != nil {
			for _, n := range removed {
				keys[n.Public] = stt.NodeKeys[n.Public]
			}
		}
		nodepools.DeleteNodes(affected, nodes)

		del.Kind = &spec.Update_DeletedLoadBalancerNodes_Partial_{Partial: &spec.Update_DeletedLoadBalancerNodes_Partial{
			Nodepool:       np,
			Nodes:          removed,
			StaticNodeKeys: keys,
		}}
		return task(fmt.Sprintf("Deleting %v nodes from nodepool %q of load balancer %q", len(nodes), np, cid.Id))
	}

	for np := range diff.Deleted {
		removed := nodepools.FindByName(np, lb.ClusterInfo.NodePools)
		lb.ClusterInfo.NodePools = nodepools.DeleteByName(lb.ClusterInfo.NodePools, np)

		del.Kind = &spec.Update_DeletedLoadBalancerNodes_Whole{Whole: &spec.Update_DeletedLoadBalancerNodes_WholeNodePool{
			Nodepool: removed,
		}}
		return task(fmt.Sprintf("Deleting nodepool %q from load balancer %q", np, cid.Id))
	}

	return nil
}

// ScheduleJoinsInLoadBalancerNodePools schedules joining the nodes the buffer built for the
// nodepools of the loadbalancer the diff adds, or adding a new nodepool without nodes whose
// common infrastructure exists. Without any, the first new nodepool whose common
// infrastructure does not exist yet is registered, so that the buffer can build its nodes.
func ScheduleJoinsInLoadBalancerNodePools(
	current, desired *spec.Clusters,
	cid, did LoadBalancerIdentifier,
	diff *NodePoolsDiffResult,
	buffer map[string]*spec.InfraNodePool,
	opts LoadBalancerNodePoolsOptions,
) *spec.TaskEvent {
	desiredNodePools := desired.LoadBalancers.Clusters[did.Index].ClusterInfo.NodePools
	// Nodepools the diff adds come first, then those it adds nodes to, each sorted.
	names := slices.Concat(slices.Sorted(maps.Keys(diff.Added)), slices.Sorted(maps.Keys(diff.PartiallyAdded)))

	// Join the first nodepool with something ready to join.
	for _, name := range names {
		nodepool := nodepools.FindByName(name, desiredNodePools)
		_, isNew := diff.Added[name]

		built := builtNodes(name, nodepool, diff)
		// A new nodepool without nodes joins empty once its common infrastructure exists.
		joinsEmpty := isNew && joinsWithoutNodes(buffer, current, cid.Id, nodepool)
		if len(built) == 0 && !joinsEmpty {
			continue
		}

		// Only the built nodes join: a new nodepool joins holding only them, and its other
		// nodes join once they are built.
		joining := proto.Clone(desired).(*spec.Clusters)
		var joinBuilt NodePoolsDiffResult
		if isNew {
			joiningNodePool := nodepools.FindByName(name, joining.LoadBalancers.Clusters[did.Index].ClusterInfo.NodePools)
			nodepools.KeepNodes(joiningNodePool, built)
			joinBuilt.Added = NodePoolsViewType{name: built}
		} else {
			joinBuilt.PartiallyAdded = NodePoolsViewType{name: built}
		}
		return ScheduleAdditionLoadBalancerNodePools(current, joining, cid, did, &joinBuilt, opts)
	}

	// Nothing is ready: build the common infrastructure of a new nodepool, so the buffer can build its nodes.
	if nodepool := firstDynamicNodePoolMissingCommonInfra(buffer, current, cid.Id, names, desiredNodePools, diff); nodepool != nil {
		return ScheduleRegisterLoadBalancerNodePool(current, cid.Id, nodepool)
	}
	return nil
}

// ScheduleRegisterLoadBalancerNodePool schedules building the common infrastructure the new
// nodepool of the loadbalancer needs, before the buffer builds its nodes.
func ScheduleRegisterLoadBalancerNodePool(current *spec.Clusters, handle string, np *spec.NodePool) *spec.TaskEvent {
	inFlight := proto.Clone(current).(*spec.Clusters)
	registered := proto.Clone(np).(*spec.NodePool)
	registered.Nodes = nil

	return &spec.TaskEvent{
		Id:        uuid.New().String(),
		Timestamp: timestamppb.New(time.Now().UTC()),
		Event:     spec.Event_UPDATE,
		Task: &spec.Task{Do: &spec.Task_Update{Update: &spec.Update{
			State: &spec.Update_State{K8S: inFlight.K8S, LoadBalancers: inFlight.LoadBalancers.Clusters},
			Delta: &spec.Update_TfAddLoadBalancerNodes{TfAddLoadBalancerNodes: &spec.Update_TerraformerAddLoadBalancerNodes{
				Handle: handle,
				Kind:   &spec.Update_TerraformerAddLoadBalancerNodes_New_{New: &spec.Update_TerraformerAddLoadBalancerNodes_New{Nodepool: registered}},
			}},
		}}},
		Description: fmt.Sprintf("Building common infrastructure for nodepool %s of load balancer %s", np.Name, handle),
		Pipeline: []*spec.Stage{{
			StageKind: &spec.Stage_Terraformer{
				Terraformer: &spec.StageTerraformer{
					Description: &spec.StageDescription{
						About:      "Reconciling infrastructure for the load balancer",
						ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
					},
					SubPasses: []*spec.StageTerraformer_SubPass{{
						Kind: spec.StageTerraformer_UPDATE_COMMON_INFRA,
						Description: &spec.StageDescription{
							About:      "Reconciling common infrastructure for the new nodepool",
							ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
						},
					}},
				},
			},
		}},
	}
}

// Schedules a task that will add new nodes/nodepools into the current state of the loadbalancer.
// The DNS of the loadbalancer points to the new nodes once envoy runs on them. Nodes added into
// existing nodepools need no infrastructure built: they are static or built by the buffer.
//
// The returned [spec.TaskEvent] does not point to or share any memory with the two passed in states.
func ScheduleAdditionLoadBalancerNodePools(
	current *spec.Clusters,
	desired *spec.Clusters,
	cid LoadBalancerIdentifier,
	did LoadBalancerIdentifier,
	diff *NodePoolsDiffResult,
	opts LoadBalancerNodePoolsOptions,
) *spec.TaskEvent {
	var (
		pipeline  []*spec.Stage
		terraform *spec.StageTerraformer
		merge     = opts.IsStatic || opts.Built
	)

	if !merge {
		terraform = &spec.StageTerraformer{
			Description: &spec.StageDescription{
				About:      "Reconciling infrastructure for the load balancer",
				ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
			},
			SubPasses: []*spec.StageTerraformer_SubPass{
				{
					Kind: spec.StageTerraformer_UPDATE_NODEPOOLS,
					Description: &spec.StageDescription{
						About:      "Reconciling VMs for new nodes",
						ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
					},
				},
			},
		}
		pipeline = append(pipeline, &spec.Stage{StageKind: &spec.Stage_Terraformer{Terraformer: terraform}})
	}

	ans := spec.Stage_Ansibler{
		Ansibler: &spec.StageAnsibler{
			Description: &spec.StageDescription{
				About:      "Configuring newly added nodes of the load balancer",
				ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
			},
			SubPasses: []*spec.StageAnsibler_SubPass{},
		},
	}

	pipeline = append(pipeline, &spec.Stage{StageKind: &ans})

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
					About:      "Installing VPN and interconnect new nodes/nodepools with existing infrastructure",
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
			{
				Kind: spec.StageAnsibler_RECONCILE_LOADBALANCERS,
				Description: &spec.StageDescription{
					About:      "Refreshing/Deploying envoy services for new nodes/nodepools",
					ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
				},
			},
		}...)
	} else {
		ans.Ansibler.SubPasses = append(ans.Ansibler.SubPasses, []*spec.StageAnsibler_SubPass{
			{
				Kind: spec.StageAnsibler_INSTALL_VPN,
				Description: &spec.StageDescription{
					About:      "Installing VPN and interconnect new nodes/nodepools with existing infrastructure",
					ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
				},
			},
			{
				Kind: spec.StageAnsibler_RECONCILE_LOADBALANCERS,
				Description: &spec.StageDescription{
					About:      "Refreshing/Deploying envoy services for new nodes/nodepools",
					ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
				},
			},
		}...)
	}

	pipeline = append(pipeline, &spec.Stage{
		StageKind: &spec.Stage_Terraformer{
			Terraformer: &spec.StageTerraformer{
				Description: &spec.StageDescription{
					About:      "Reconciling DNS of the load balancer",
					ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
				},
				SubPasses: []*spec.StageTerraformer_SubPass{
					{
						Kind: spec.StageTerraformer_UPDATE_DNS,
						Description: &spec.StageDescription{
							About:      "Pointing the DNS to the new nodes",
							ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
						},
					},
				},
			},
		},
	}, &spec.Stage{
		StageKind: &spec.Stage_Kuber{
			Kuber: &spec.StageKuber{
				Description: &spec.StageDescription{
					About:      "Configuring kubernetes cluster",
					ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
				},
				SubPasses: []*spec.StageKuber_SubPass{
					{
						Kind: spec.StageKuber_STORE_LB_SCRAPE_CONFIG,
						Description: &spec.StageDescription{
							About: "Reconciling scrape config",
							// Failing to reconcile scrape config is not a fatal error.
							ErrorLevel: spec.ErrorLevel_ERROR_WARN,
						},
					},
				},
			},
		},
	})

	inFlight := proto.Clone(current).(*spec.Clusters)
	update := &spec.Update{State: &spec.Update_State{K8S: inFlight.K8S, LoadBalancers: inFlight.LoadBalancers.Clusters}}
	task := func(description string) *spec.TaskEvent {
		return &spec.TaskEvent{
			Id:          uuid.New().String(),
			Timestamp:   timestamppb.New(time.Now().UTC()),
			Event:       spec.Event_UPDATE,
			Task:        &spec.Task{Do: &spec.Task_Update{Update: update}},
			Description: description,
			Pipeline:    pipeline,
		}
	}

	for np, nodes := range diff.PartiallyAdded {
		// The nodes are merged into the inFlight state right away, as they need no infrastructure built.
		src := nodepools.FindByName(np, desired.LoadBalancers.Clusters[did.Index].ClusterInfo.NodePools)
		dst := nodepools.FindByName(np, inFlight.LoadBalancers.Clusters[cid.Index].ClusterInfo.NodePools)
		nodepools.CopyNodes(dst, src, nodes)
		update.Delta = &spec.Update_AddedLoadBalancerNodes_{AddedLoadBalancerNodes: &spec.Update_AddedLoadBalancerNodes{
			Handle:   cid.Id,
			NodePool: np,
			Nodes:    nodes,
		}}
		return task(fmt.Sprintf("Adding %v nodes to nodepool %q for loadbalancer %q", len(nodes), np, cid.Id))
	}

	for np, nodes := range diff.Added {
		toAdd := proto.Clone(nodepools.FindByName(np, desired.LoadBalancers.Clusters[did.Index].ClusterInfo.NodePools)).(*spec.NodePool)
		description := fmt.Sprintf("Adding nodepool %q for loadbalancer %q", np, cid.Id)

		if merge {
			// Same reason as with partial additions.
			dst := inFlight.LoadBalancers.Clusters[cid.Index]
			dst.ClusterInfo.NodePools = append(dst.ClusterInfo.NodePools, toAdd)
			update.Delta = &spec.Update_AddedLoadBalancerNodes_{AddedLoadBalancerNodes: &spec.Update_AddedLoadBalancerNodes{
				Handle:      cid.Id,
				NewNodePool: true,
				NodePool:    np,
				Nodes:       nodes,
			}}
			return task(description)
		}

		// Only a rolling update spawns the VMs of a new nodepool in this task; its new templates may need
		// common infrastructure no nodepool has yet, which is then built before its VMs.
		if extofu.NeedsCommonInfra(current.LoadBalancers.Clusters[cid.Index].ClusterInfo.NodePools, toAdd) {
			terraform.SubPasses = []*spec.StageTerraformer_SubPass{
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
		update.Delta = &spec.Update_TfAddLoadBalancerNodes{TfAddLoadBalancerNodes: &spec.Update_TerraformerAddLoadBalancerNodes{
			Handle: cid.Id,
			Kind:   &spec.Update_TerraformerAddLoadBalancerNodes_New_{New: &spec.Update_TerraformerAddLoadBalancerNodes_New{Nodepool: toAdd}},
		}}
		return task(description)
	}

	return nil
}

// Replaces the [spec.DNS] in the current state with the [spec.DNS] from the desired state. Based
// on additional provided information via the apiEndpoint boolean, the function will include in
// the scheduled task, steps to interpret the old [spec.DNS] to be the API endpoint and move it
// to the new [spec.DNS.Endpoint].
//
// The returned [spec.TaskEvent] does not point to or share any memory with the two passed in states.
func ScheduleReplaceDns(
	useProxy bool,
	current *spec.Clusters,
	desired *spec.Clusters,
	cid LoadBalancerIdentifier,
	did LoadBalancerIdentifier,
	apiEndpoint bool,
) *spec.TaskEvent {
	var (
		dns       = proto.Clone(desired.LoadBalancers.Clusters[did.Index].Dns).(*spec.DNS)
		inFlight  = proto.Clone(current).(*spec.Clusters)
		toReplace = spec.Update_TerraformerReplaceDns{
			Handle: cid.Id,
			Dns:    dns,
		}
	)

	pipeline := []*spec.Stage{
		{
			StageKind: &spec.Stage_Terraformer{
				Terraformer: &spec.StageTerraformer{
					Description: &spec.StageDescription{
						About:      "Reconciling infrastructure",
						ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
					},
					SubPasses: []*spec.StageTerraformer_SubPass{
						{
							Kind: spec.StageTerraformer_UPDATE_INFRASTRUCTURE,
							Description: &spec.StageDescription{
								About:      "Replacing old DNS infrastructure with new",
								ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
							},
						},
					},
				},
			},
		},
	}

	if desired.LoadBalancers.Clusters[did.Index].IsApiEndpoint() && apiEndpoint {
		prev := current.LoadBalancers.Clusters[cid.Index].Dns.GetEndpoint()
		toReplace.OldApiEndpoint = &prev

		ansStage := spec.Stage_Ansibler{
			Ansibler: &spec.StageAnsibler{
				Description: &spec.StageDescription{
					About:      "Configuring infrastructure of the cluster",
					ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
				},
				SubPasses: []*spec.StageAnsibler_SubPass{},
			},
		}

		if useProxy {
			ansStage.Ansibler.SubPasses = []*spec.StageAnsibler_SubPass{
				{
					Kind: spec.StageAnsibler_UPDATE_PROXY_ENVS_ON_NODES,
					Description: &spec.StageDescription{
						About:      "Updating HttpProxy,NoProxy environment variables",
						ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
					},
				},
				{
					Kind: spec.StageAnsibler_DETERMINE_API_ENDPOINT_CHANGE,
					Description: &spec.StageDescription{
						About:      fmt.Sprintf("Moving API endpoint from %q to the newly configured DNS", prev),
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
			}
		} else {
			ansStage.Ansibler.SubPasses = []*spec.StageAnsibler_SubPass{
				{
					Kind: spec.StageAnsibler_DETERMINE_API_ENDPOINT_CHANGE,
					Description: &spec.StageDescription{
						About:      fmt.Sprintf("Moving API endpoint from %q to the newly configured DNS", prev),
						ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
					},
				},
			}
		}

		pipeline = append(pipeline, &spec.Stage{StageKind: &ansStage})
		pipeline = append(pipeline, &spec.Stage{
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
		})
	} else if useProxy {
		pipeline = append(pipeline, &spec.Stage{StageKind: &spec.Stage_Ansibler{
			Ansibler: &spec.StageAnsibler{
				Description: &spec.StageDescription{
					About:      "Configuring nodes after DNS change",
					ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
				},
				SubPasses: []*spec.StageAnsibler_SubPass{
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
				},
			},
		}})
	}

	updateOp := spec.Update{
		State: &spec.Update_State{
			K8S:           inFlight.K8S,
			LoadBalancers: inFlight.LoadBalancers.Clusters,
		},
		Delta: &spec.Update_TfReplaceDns{
			TfReplaceDns: &toReplace,
		},
	}

	task := spec.TaskEvent{
		Id:        uuid.New().String(),
		Timestamp: timestamppb.New(time.Now().UTC()),
		Event:     spec.Event_UPDATE,
		Task: &spec.Task{
			Do: &spec.Task_Update{
				Update: &updateOp,
			},
		},
		Description: fmt.Sprintf("Reconciling DNS for load balancer %q", cid.Id),
		Pipeline:    pipeline,
	}

	return &task
}

// Configures the port 6443 [manifest.APIServerPort] on the control nodes of the [spec.Clusters] state.
// Based on the supplied value of open, the port is either opened or closed on all of the control nodes.
//
// The returned [spec.TaskEvent] does not point to or share any memory with the two passed in states.
func ScheduleControlNodesPort6443(current *spec.Clusters, open bool) *spec.TaskEvent {
	inFlight := proto.Clone(current).(*spec.Clusters)
	updateOp := spec.Update{
		State: &spec.Update_State{
			K8S:           inFlight.K8S,
			LoadBalancers: inFlight.LoadBalancers.Clusters,
		},
		Delta: &spec.Update_ClusterApiPort{
			ClusterApiPort: &spec.Update_ApiPortOnCluster{
				Open: open,
			},
		},
	}

	return &spec.TaskEvent{
		Id:        uuid.New().String(),
		Timestamp: timestamppb.New(time.Now().UTC()),
		Event:     spec.Event_UPDATE,
		Task: &spec.Task{
			Do: &spec.Task_Update{
				Update: &updateOp,
			},
		},
		Description: fmt.Sprintf("Reconciling API endpoint port for cluster %q", current.K8S.ClusterInfo.Id()),
		Pipeline: []*spec.Stage{
			{
				StageKind: &spec.Stage_Terraformer{
					Terraformer: &spec.StageTerraformer{
						Description: &spec.StageDescription{
							About:      "Reconciling infrastructure",
							ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
						},
						SubPasses: []*spec.StageTerraformer_SubPass{
							{
								Kind: spec.StageTerraformer_API_PORT_ON_KUBERNETES,
								Description: &spec.StageDescription{
									About:      "Adjusting firewall rules",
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

// Moves the api endpoint of the kubernetes cluster from the source [spec.Clusters] state to the
// destination [spec.Clusters] state. The API endpoint is moved based on the provided [spec.ApiEndpointChangeState].
// The supplied cid, and did which identify the ID's of the loadbalancers must be valid, if they're not
// the move may fail and yield a broken cluster. This function does not handle moving the api endpoint
// if the kuberentes cluster in [spec.Clusters] does not have Loadbalancers, i.e. only has kubernetes nodes.
//
// The returned [spec.TaskEvent] does not point to or share any memory with the two passed in states.
func ScheduleMoveApiEndpoint(
	current *spec.Clusters,
	cid string,
	did string,
	change spec.ApiEndpointChangeState,
) *spec.TaskEvent {
	inFlight := proto.Clone(current).(*spec.Clusters)
	updateOp := spec.Update{
		State: &spec.Update_State{
			K8S:           inFlight.K8S,
			LoadBalancers: inFlight.LoadBalancers.Clusters,
		},
		Delta: &spec.Update_ApiEndpoint_{
			ApiEndpoint: &spec.Update_ApiEndpoint{
				State:             change,
				CurrentEndpointId: cid,
				DesiredEndpointId: did,
			},
		},
	}

	return &spec.TaskEvent{
		Id:        uuid.New().String(),
		Timestamp: timestamppb.New(time.Now().UTC()),
		Event:     spec.Event_UPDATE,
		Task: &spec.Task{
			Do: &spec.Task_Update{
				Update: &updateOp,
			},
		},
		Description: fmt.Sprintf("Moving Api endpoint %s from %q to %q", change.String(), cid, did),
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
								Kind: spec.StageAnsibler_DETERMINE_API_ENDPOINT_CHANGE,
								Description: &spec.StageDescription{
									About:      "Moving api endpoint",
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

// Deletes the loadbalancer with the id specified in the passed in lb from the [spec.Clusters] state.
//
// The returned [spec.TaskEvent] does not point to or share any memory with the two passed in states.
func ScheduleDeleteLoadBalancer(useProxy bool, current *spec.Clusters, cid LoadBalancerIdentifier) *spec.TaskEvent {
	inFlight := proto.Clone(current).(*spec.Clusters)
	updateOp := spec.Update{
		State: &spec.Update_State{
			K8S:           inFlight.K8S,
			LoadBalancers: inFlight.LoadBalancers.Clusters,
		},
		Delta: &spec.Update_DeleteLoadBalancer_{
			DeleteLoadBalancer: &spec.Update_DeleteLoadBalancer{
				Handle: cid.Id,
			},
		},
	}

	// For deletion, the Ansible stage does not need to be executed
	// as there is no need to refresh/reconcile the deleted loadbalancer
	// as the deletion deletes the infrastructure and leaves the remaining
	// infrastructure unchanged. Does not affect the roles or the target pools
	// of the loadbalancers in any way.
	//
	// The healthcheck within the reconciliation loop will trigger a refresh
	// of the VPN.
	pipeline := []*spec.Stage{
		{
			StageKind: &spec.Stage_Terraformer{
				Terraformer: &spec.StageTerraformer{
					Description: &spec.StageDescription{
						About:      "Reconciling infrastructure",
						ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
					},
					SubPasses: []*spec.StageTerraformer_SubPass{
						{
							Kind: spec.StageTerraformer_UPDATE_INFRASTRUCTURE,
							Description: &spec.StageDescription{
								About:      "Destroying infrastructure",
								ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
							},
						},
					},
				},
			},
		},
	}

	// Unless the proxy is in use, in which case the task needs to also
	// update proxy environment variables after deletion, in which case
	// the task will also bundle the update of the VPN as there is a call
	// to be made to the Ansibler stage.
	if useProxy {
		pipeline = append(pipeline, &spec.Stage{StageKind: &spec.Stage_Ansibler{
			Ansibler: &spec.StageAnsibler{
				Description: &spec.StageDescription{
					About:      "Configuring nodes after Load Balancer deletion",
					ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
				},
				SubPasses: []*spec.StageAnsibler_SubPass{
					{
						Kind: spec.StageAnsibler_INSTALL_VPN,
						Description: &spec.StageDescription{
							About:      "Refreshing VPN on nodes of the cluster",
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
				},
			},
		}})
	}

	// If we are deleting the last loadbalancer delete scrape config.
	if len(current.LoadBalancers.Clusters) == 1 {
		pipeline = append(pipeline, &spec.Stage{
			StageKind: &spec.Stage_Kuber{
				Kuber: &spec.StageKuber{
					Description: &spec.StageDescription{
						About:      "Configuring cluster",
						ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
					},
					SubPasses: []*spec.StageKuber_SubPass{
						{
							Kind: spec.StageKuber_REMOVE_LB_SCRAPE_CONFIG,
							Description: &spec.StageDescription{
								About:      "Removing load balancer scrape config",
								ErrorLevel: spec.ErrorLevel_ERROR_WARN,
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
				Update: &updateOp,
			},
		},
		Description: fmt.Sprintf("Removing load balancer %q", cid.Id),
		Pipeline:    pipeline,
	}
}

// Joins the loadbalancer with the id specified in the passed in lb from the desired [spec.Clusters] state
// into the existing current infrastructure of [spec.Clusters].
//
// The returned [spec.TaskEvent] does not point to or share any memory with the two passed in states.
func ScheduleJoinLoadBalancer(useProxy bool, current, desired *spec.Clusters, did LoadBalancerIdentifier) *spec.TaskEvent {
	var (
		toJoin   = proto.Clone(desired.LoadBalancers.Clusters[did.Index]).(*spec.LBcluster)
		inFlight = proto.Clone(current).(*spec.Clusters)
	)

	// Pipeline stages
	var (
		tf = spec.Stage_Terraformer{
			Terraformer: &spec.StageTerraformer{
				Description: &spec.StageDescription{
					About:      "Creating infrastructure for newly added loadbalancer",
					ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
				},
				SubPasses: []*spec.StageTerraformer_SubPass{
					{
						Kind: spec.StageTerraformer_UPDATE_INFRASTRUCTURE,
						Description: &spec.StageDescription{
							About:      "Spawning infrastructure",
							ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
						},
					},
				},
			},
		}

		ans = spec.Stage_Ansibler{
			Ansibler: &spec.StageAnsibler{
				Description: &spec.StageDescription{
					About:      "Configuring newly spawned infrastructure",
					ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
				},
				SubPasses: []*spec.StageAnsibler_SubPass{
					{
						Kind: spec.StageAnsibler_INSTALL_VPN,
						Description: &spec.StageDescription{
							About:      "Installing VPN and interconnect with existing infrastructure",
							ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
						},
					},
					{
						Kind: spec.StageAnsibler_RECONCILE_LOADBALANCERS,
						Description: &spec.StageDescription{
							About:      "Setup envoy for roles of the loadbalancer",
							ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
						},
					},
				},
			},
		}

		ansProxy = spec.Stage_Ansibler{
			Ansibler: &spec.StageAnsibler{
				Description: &spec.StageDescription{
					About:      "Configuring newly spawned infrastructure",
					ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
				},
				SubPasses: []*spec.StageAnsibler_SubPass{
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
							About:      "Installing VPN and interconnect with existing infrastructure",
							ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
						},
					},
					{
						Kind: spec.StageAnsibler_RECONCILE_LOADBALANCERS,
						Description: &spec.StageDescription{
							About:      "Setup envoy for roles of the loadbalancer",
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
		}

		kuber = spec.Stage_Kuber{
			Kuber: &spec.StageKuber{
				Description: &spec.StageDescription{
					About:      "Configuring cluster",
					ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
				},
				SubPasses: []*spec.StageKuber_SubPass{
					{
						Kind: spec.StageKuber_STORE_LB_SCRAPE_CONFIG,
						Description: &spec.StageDescription{
							About:      "Reconciling load balancer scrape config",
							ErrorLevel: spec.ErrorLevel_ERROR_WARN,
						},
					},
				},
			},
		}
	)

	updateOp := spec.Update{
		State: &spec.Update_State{
			K8S:           inFlight.K8S,
			LoadBalancers: inFlight.LoadBalancers.Clusters,
		},
		Delta: &spec.Update_TfAddLoadBalancer{
			TfAddLoadBalancer: &spec.Update_TerraformerAddLoadBalancer{
				Handle: toJoin,
			},
		},
	}

	pipeline := []*spec.Stage{
		{StageKind: &tf},
		{StageKind: nil},
		{StageKind: &kuber},
	}

	if useProxy {
		pipeline[1].StageKind = &ansProxy
	} else {
		pipeline[1].StageKind = &ans
	}

	return &spec.TaskEvent{
		Id:        uuid.New().String(),
		Timestamp: timestamppb.New(time.Now().UTC()),
		Event:     spec.Event_UPDATE,
		Task: &spec.Task{
			Do: &spec.Task_Update{
				Update: &updateOp,
			},
		},
		Description: fmt.Sprintf("Joining loadbalancer %q into existing infrastructure", did.Id),
		Pipeline:    pipeline,
	}
}

// Removes the passed in roles from the loadbalancer with the id identified from the passed
// in lb string, from the current [spec.Clusters] state.
//
// The returned [spec.TaskEvent] does not point to or share any memory with the two passed in states.
func ScheduleDeleteRoles(current *spec.Clusters, cid LoadBalancerIdentifier, roles []string) *spec.TaskEvent {
	inFlight := proto.Clone(current).(*spec.Clusters)
	updateOp := spec.Task_Update{
		Update: &spec.Update{
			State: &spec.Update_State{
				K8S:           inFlight.K8S,
				LoadBalancers: inFlight.LoadBalancers.Clusters,
			},
			Delta: &spec.Update_DeleteLoadBalancerRoles_{
				DeleteLoadBalancerRoles: &spec.Update_DeleteLoadBalancerRoles{
					Handle: cid.Id,
					Roles:  roles,
				},
			},
		},
	}

	return &spec.TaskEvent{
		Id:          uuid.New().String(),
		Timestamp:   timestamppb.New(time.Now().UTC()),
		Event:       spec.Event_UPDATE,
		Task:        &spec.Task{Do: &updateOp},
		Description: fmt.Sprintf("Reconciling load balancer %q", cid.Id),
		Pipeline: []*spec.Stage{
			{
				StageKind: &spec.Stage_Terraformer{
					Terraformer: &spec.StageTerraformer{
						Description: &spec.StageDescription{
							About:      "Reconciling infrastructure for the load balancer",
							ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
						},
						SubPasses: []*spec.StageTerraformer_SubPass{
							{
								Kind: spec.StageTerraformer_UPDATE_COMMON_INFRA,
								Description: &spec.StageDescription{
									About:      "Adjusting firewalls rules after deletetion of roles",
									ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
								},
							},
						},
					},
				},
			},
			{
				StageKind: &spec.Stage_Ansibler{
					Ansibler: &spec.StageAnsibler{
						Description: &spec.StageDescription{
							About:      "Configuring nodes of the reconciled load balancer",
							ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
						},
						SubPasses: []*spec.StageAnsibler_SubPass{
							{
								Kind: spec.StageAnsibler_RECONCILE_LOADBALANCERS,
								Description: &spec.StageDescription{
									About:      "Refreshing existing envoy services and removing unused for deleted roles",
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
							About:      "Configuring cluster",
							ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
						},
						SubPasses: []*spec.StageKuber_SubPass{
							{
								Kind: spec.StageKuber_STORE_LB_SCRAPE_CONFIG,
								Description: &spec.StageDescription{
									About:      "Reconciling load balancer scrape config",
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

// Adds the passed in roles from the loadbalancer with the id identified from the passed
// in lb string, from the desired [spec.Clusters] state into the current [spec.Clusters] state.
//
// The returned [spec.TaskEvent] does not point to or share any memory with the two passed in states.
func ScheduleAddRoles(current, desired *spec.Clusters, cid, did LoadBalancerIdentifier, roles []string) *spec.TaskEvent {
	inFlight := proto.Clone(current).(*spec.Clusters)

	var toAdd []*spec.Role
	for _, role := range desired.LoadBalancers.Clusters[did.Index].Roles {
		if slices.Contains(roles, role.Name) {
			toAdd = append(toAdd, proto.Clone(role).(*spec.Role))
		}
	}

	// For duplicate ports assign a 0 which will result
	// in the OS chosing an ephemeral port, which will
	// later be overwritten by the actual requested port
	// by future reconciliation loops.
	currentEnvoyAdminPorts := make(map[int32]struct{})
	for _, lb := range inFlight.LoadBalancers.Clusters {
		for _, role := range lb.Roles {
			currentEnvoyAdminPorts[role.Settings.EnvoyAdminPort] = struct{}{}
		}
	}
	for _, n := range toAdd {
		if _, ok := currentEnvoyAdminPorts[n.Settings.EnvoyAdminPort]; ok {
			n.Settings.EnvoyAdminPort = 0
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
					Delta: &spec.Update_TfAddLoadBalancerRoles{
						TfAddLoadBalancerRoles: &spec.Update_TerraformerAddLoadBalancerRoles{
							Handle: cid.Id,
							Roles:  toAdd,
						},
					},
				},
			},
		},
		Description: fmt.Sprintf("Reconciling load balancer %q", cid.Id),
		Pipeline: []*spec.Stage{
			{
				StageKind: &spec.Stage_Terraformer{
					Terraformer: &spec.StageTerraformer{
						Description: &spec.StageDescription{
							About:      "Reconciling infrastructure for the load balancer",
							ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
						},
						SubPasses: []*spec.StageTerraformer_SubPass{
							{
								Kind: spec.StageTerraformer_UPDATE_COMMON_INFRA,
								Description: &spec.StageDescription{
									About:      "Reconciling firewalls for new roles",
									ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
								},
							},
						},
					},
				},
			},
			{
				StageKind: &spec.Stage_Ansibler{
					Ansibler: &spec.StageAnsibler{
						Description: &spec.StageDescription{
							About:      "Configuring nodes of the reconciled load balancer",
							ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
						},
						SubPasses: []*spec.StageAnsibler_SubPass{
							{
								Kind: spec.StageAnsibler_RECONCILE_LOADBALANCERS,
								Description: &spec.StageDescription{
									About:      "Refreshing existing envoy services and deploy new for newly added roles",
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
							About:      "Configuring cluster",
							ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
						},
						SubPasses: []*spec.StageKuber_SubPass{
							{
								Kind: spec.StageKuber_STORE_LB_SCRAPE_CONFIG,
								Description: &spec.StageDescription{
									About:      "Reconciling load balancer scrape config",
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

// Reconciles the TargetPools in roles from the loadbalancer
// with the id identified from the passed in lb string, from
// the desired [spec.Clusters] state into the current [spec.Clusters]
// state.
//
// The returned [spec.TaskEvent] does not point to or share any
// memory with the two passed in states.
func ScheduleReconcileRoleTargetPools(
	current *spec.Clusters,
	desired *spec.Clusters,
	cid LoadBalancerIdentifier,
	did LoadBalancerIdentifier,
) *spec.TaskEvent {
	inFlight := proto.Clone(current).(*spec.Clusters)
	toReconcile := make(map[string]*spec.Update_AnsiblerReplaceTargetPools_TargetPools)

	for _, cr := range inFlight.LoadBalancers.Clusters[cid.Index].Roles {
		for _, dr := range desired.LoadBalancers.Clusters[did.Index].Roles {
			if cr.Name == dr.Name {
				toReconcile[cr.Name] = &spec.Update_AnsiblerReplaceTargetPools_TargetPools{
					Pools: slices.Clone(dr.TargetPools),
				}
				break
			}
		}
	}

	// For changing the TargetPools only the envoy services on the LoadBalancer
	// need to be regenerated.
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

					Delta: &spec.Update_AnsReplaceTargetPools{
						AnsReplaceTargetPools: &spec.Update_AnsiblerReplaceTargetPools{
							Handle: cid.Id,
							Roles:  toReconcile,
						},
					},
				},
			},
		},
		Description: fmt.Sprintf("Reconciling load balancer %q", cid.Id),
		Pipeline: []*spec.Stage{
			{
				StageKind: &spec.Stage_Ansibler{
					Ansibler: &spec.StageAnsibler{
						Description: &spec.StageDescription{
							About:      "Configuring nodes of the reconciled load balancer",
							ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
						},
						SubPasses: []*spec.StageAnsibler_SubPass{
							{
								Kind: spec.StageAnsibler_RECONCILE_LOADBALANCERS,
								Description: &spec.StageDescription{
									About:      "Refreshing existing envoy services and deploy new for changed target pools of role",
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
							About:      "Configuring cluster",
							ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
						},
						SubPasses: []*spec.StageKuber_SubPass{
							{
								Kind: spec.StageKuber_STORE_LB_SCRAPE_CONFIG,
								Description: &spec.StageDescription{
									About:      "Reconciling load balancer scrape config",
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

// Schedules the addition of a new nodepool with the new templates
//
// The returned [spec.TaskEvent] does not point to or share any
// memory with the two passed in states.
func ScheduleRollingUpdateLoadBalancer(
	current *spec.Clusters,
	buffer map[string]*spec.InfraNodePool,
	cid LoadBalancerIdentifier,
	np string,
	templates *spec.TemplateRepository,
	opts LoadBalancerNodePoolsOptions,
) *spec.TaskEvent {
	// The new nodepool must not reuse what nodepools outside of the current state hold.
	newNodePool, err := CreateNodePoolForRollingUpdate(
		withBufferedNodePools(current, buffer),
		&cid,
		np,
		templates,
	)
	if err != nil {
		log.
			Err(err).
			Msgf(
				"Failed to create a new nodepool for rolling update for cluster %q nodepool %q",
				cid.Id,
				np,
			)
		return nil
	}

	var nodesAdded []string
	for _, n := range newNodePool.Nodes {
		nodesAdded = append(nodesAdded, n.Name)
	}

	desired := proto.Clone(current).(*spec.Clusters)
	desiredLb := desired.LoadBalancers.Clusters[cid.Index]
	desiredLb.ClusterInfo.NodePools = append(desiredLb.ClusterInfo.NodePools, newNodePool)

	diff := NodePoolsDiffResult{
		Added: NodePoolsViewType{
			newNodePool.Name: nodesAdded,
		},
	}

	return ScheduleAdditionLoadBalancerNodePools(
		current,
		desired,
		cid,
		cid,
		&diff,
		opts,
	)
}

// Schedules the refresh of the loadbalancer after the role settings
// were adjusted.
//
// The returned [spec.TaskEvent] does not point to or share any
// memory with the two passed in states.
func ScheduleRefreshLoadBalancerRoleInternalSettings(
	current *spec.Clusters,
	desired *spec.Clusters,
	cid LoadBalancerIdentifier,
	did LoadBalancerIdentifier,
	role string,
) *spec.TaskEvent {
	inFlight := proto.Clone(current).(*spec.Clusters)

	settings := spec.Update_AnsReplaceRoleInternalSettings{
		AnsReplaceRoleInternalSettings: &spec.Update_AnsiblerReplaceRoleInternalSettings{
			Handle: cid.Id,
			Role:   role,
		},
	}

	for _, dr := range desired.LoadBalancers.Clusters[did.Index].Roles {
		if dr.Name == role {
			settings.AnsReplaceRoleInternalSettings.TargetPort = dr.TargetPort
			settings.AnsReplaceRoleInternalSettings.Settings = proto.Clone(dr.Settings).(*spec.Role_Settings)
			break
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
					Delta: &settings,
				},
			},
		},
		Description: fmt.Sprintf("Updating internal settings for role %q loadbalancer %q", role, cid.Id),
		Pipeline: []*spec.Stage{
			{
				StageKind: &spec.Stage_Ansibler{
					Ansibler: &spec.StageAnsibler{
						Description: &spec.StageDescription{
							About:      "Configuring nodes of the reconciled load balancer",
							ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
						},
						SubPasses: []*spec.StageAnsibler_SubPass{
							{
								Kind: spec.StageAnsibler_RECONCILE_LOADBALANCERS,
								Description: &spec.StageDescription{
									About:      "Refreshing existing envoy services for changed settings of the role",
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

// Schedules the refresh of the loadbalancer after the role settings
// were adjusted.
//
// The returned [spec.TaskEvent] does not point to or share any
// memory with the two passed in states.
func ScheduleRefreshLoadBalancerRoleExternalSettings(
	current *spec.Clusters,
	desired *spec.Clusters,
	cid LoadBalancerIdentifier,
	did LoadBalancerIdentifier,
	role string,
) *spec.TaskEvent {
	inFlight := proto.Clone(current).(*spec.Clusters)

	settings := spec.Update_TfReplaceRoleExternalSettings{
		TfReplaceRoleExternalSettings: &spec.Update_TerraformerReplaceRoleExternalSettings{
			Handle: cid.Id,
			Role:   role,
		},
	}

	for _, dr := range desired.LoadBalancers.Clusters[did.Index].Roles {
		if dr.Name == role {
			settings.TfReplaceRoleExternalSettings.Protocol = dr.Protocol
			settings.TfReplaceRoleExternalSettings.Port = dr.Port
			if dr.Port == manifest.APIServerPort {
				settings.TfReplaceRoleExternalSettings.RoleType = spec.RoleType_ApiServer
			} else {
				settings.TfReplaceRoleExternalSettings.RoleType = spec.RoleType_Ingress
			}
			break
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
					Delta: &settings,
				},
			},
		},
		Description: fmt.Sprintf("Updating external settings for role %q loadbalancer %q", role, cid.Id),
		Pipeline: []*spec.Stage{
			{
				StageKind: &spec.Stage_Terraformer{
					Terraformer: &spec.StageTerraformer{
						Description: &spec.StageDescription{
							About:      "Reconciling infrastructure for the load balancer",
							ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
						},
						SubPasses: []*spec.StageTerraformer_SubPass{
							{
								Kind: spec.StageTerraformer_UPDATE_COMMON_INFRA,
								Description: &spec.StageDescription{
									About:      "Reconciling firewalls for role",
									ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
								},
							},
						},
					},
				},
			},
			{
				StageKind: &spec.Stage_Ansibler{
					Ansibler: &spec.StageAnsibler{
						Description: &spec.StageDescription{
							About:      "Configuring nodes of the reconciled load balancer",
							ErrorLevel: spec.ErrorLevel_ERROR_FATAL,
						},
						SubPasses: []*spec.StageAnsibler_SubPass{
							{
								Kind: spec.StageAnsibler_RECONCILE_LOADBALANCERS,
								Description: &spec.StageDescription{
									About:      "Refreshing existing envoy services for changed settings of the role",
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
