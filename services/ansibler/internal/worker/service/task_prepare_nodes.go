package service

import (
	"errors"

	"github.com/berops/claudie/internal/nodepools"
	"github.com/berops/claudie/proto/pb/spec"
	"github.com/rs/zerolog"
	"golang.org/x/sync/semaphore"
)

const (
	prepareNodesPlaybook             = "../../ansible-playbooks/prepare-nodes.yml"
	prepareLoadBalancerNodesPlaybook = "../../ansible-playbooks/prepare-loadbalancer-nodes.yml"
)

// PrepareNodes prepares the nodes the task added to a nodepool of the kubernetes cluster, or of a
// loadbalancer, for joining, touching no other node.
func PrepareNodes(
	logger zerolog.Logger,
	projectName string,
	processLimit *semaphore.Weighted,
	tracker Tracker,
) {
	logger.Info().Msg("Preparing new nodes")

	do, ok := tracker.Task.Do.(*spec.Task_Update)
	if !ok {
		logger.
			Warn().
			Msgf("received task with action %T while wanting to prepare new nodes, assuming the task was misscheduled, ignoring", tracker.Task.GetDo())
		return
	}

	k8s := do.Update.State.K8S
	ni := NodepoolsInfo{ClusterNetwork: k8s.Network}

	var (
		np              *spec.NodePool
		playbook, flags string
	)
	if added := do.Update.GetAddedLoadBalancerNodes(); added != nil {
		np = DefaultLoadBalancerToNewNodesIfPossible(do)
		ni.ClusterID = added.Handle
		playbook = prepareLoadBalancerNodesPlaybook
	} else {
		np = DefaultKubernetesToNewNodesIfPossible(do)
		ni.ClusterID = k8s.ClusterInfo.Id()
		playbook, flags = prepareNodesPlaybook, kubernetesVersionFlags(k8s.Kubernetes)
	}
	if np == nil {
		err := errors.New("the task adds no nodes to prepare")
		logger.Err(err).Msg("Failed to prepare new nodes")
		tracker.Diagnostics.Push(err)
		return
	}
	ni.Nodepools = NodePools{
		Dynamic: nodepools.Dynamic([]*spec.NodePool{np}),
		Static:  nodepools.Static([]*spec.NodePool{np}),
	}

	if err := setUpNodes(&ni, playbook, flags, processLimit); err != nil {
		logger.Err(err).Msg("Failed to prepare new nodes")
		tracker.Diagnostics.Push(err)
		return
	}

	logger.Info().Msg("Successfully prepared new nodes")
}
