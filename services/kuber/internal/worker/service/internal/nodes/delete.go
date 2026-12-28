package nodes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/berops/claudie/internal/clusters"
	comm "github.com/berops/claudie/internal/command"
	"github.com/berops/claudie/internal/kubectl"
	"github.com/berops/claudie/internal/nodepools"
	"github.com/berops/claudie/proto/pb/spec"
	"github.com/rs/zerolog"
)

const (
	longhornNamespace = "longhorn-system"
	drainTimeout      = 30 * time.Minute

	// Label used to prevent deletion of a node
	// until the label itself is removed from the node.
	upgradeLockLabelKey = "claudie.io/upgrade-lock"
)

// ErrUpgradeLocked is returned when one or more nodes were skipped during
// drain because they have the claudie.io/upgrade-lock label set by the operator.
var ErrUpgradeLocked = errors.New("nodes with claudie.io/upgrade-lock label skipped, waiting for operator to remove label")

type (
	// etcdMemberList wraps parsed structures that are
	// needed from the output of the `etcdctl member list`
	// command, ignoring others.
	etcdMemberList struct {
		Members []etcdMember
	}

	// etcdMember is a single member of an [etcdMemberList].
	etcdMember struct {
		// Hex encoded id of the member within etcd.
		Id string

		// Name of the node within the cluster. Empty for a learner
		// member that was added but whose etcd never started.
		Name string

		// Peer URLs of the member, e.g. https://10.0.0.5:2380.
		PeerURLs []string `json:"peerURLs"`
	}

	NodeInfo struct {
		Fullname string
		K8sName  string
		// Private IP of the node, used to match its etcd member by peer URL
		// when the member has no name yet. May be empty.
		Private string
		Ep      clusters.NodeEndpoint
	}

	Deleter struct {
		masterNodes   []NodeInfo
		workerNodes   []NodeInfo
		kubeconfig    string
		clusterPrefix string
		controlNode   string
	}
)

// New returns new [Deleter] struct, used for node deletion from a k8s cluster
// The passed in [spec.K8Scluster] is not modified in any way by any of the
// functions of the deleter. The passed in deleteMaster and deleteWorker nodes
// are being worked with to delete them from the kubernetes cluster via the
// kubeconfig of the [spec.K8Scluster].
func NewDeleter(deleteMaster, deleteWorker []NodeInfo, cluster *spec.K8Scluster) (*Deleter, error) {
	var notDeleted string
	for cn := range nodepools.Control(cluster.ClusterInfo.NodePools) {
		for _, n := range cn.Nodes {
			if !slices.ContainsFunc(deleteMaster, func(o NodeInfo) bool { return o.Fullname == n.Name }) {
				// No need to check whether we are picking a deleted
				// node, since they are not longer part of the [spec.K8Scluster].
				notDeleted = n.Name
				break
			}
		}
	}

	if notDeleted == "" {
		return nil, fmt.Errorf("no control nodes, will remain after the deletion, invalid state")
	}

	return &Deleter{
		masterNodes:   deleteMaster,
		workerNodes:   deleteWorker,
		kubeconfig:    cluster.Kubeconfig,
		clusterPrefix: cluster.ClusterInfo.Id(),
		controlNode:   strings.TrimPrefix(notDeleted, fmt.Sprintf("%s-", cluster.ClusterInfo.Id())),
	}, nil
}

// DeleteNodes deletes nodes specified in d.masterNodes and d.workerNodes
// return nil if successful, error otherwise
func (d *Deleter) DeleteNodes(logger zerolog.Logger) error {
	kubectl := kubectl.Kubectl{
		Kubeconfig:        d.kubeconfig,
		MaxKubectlRetries: 3,
	}
	kubectl.Stdout = comm.GetStdOut(d.clusterPrefix)
	kubectl.Stderr = comm.GetStdErr(d.clusterPrefix)

	// get real node names
	n, err := kubectl.KubectlGetNodeNames()
	if err != nil {
		return fmt.Errorf("error while getting nodes from cluster: %w", err)
	}

	var k8snodes []string
	for node := range strings.SplitSeq(string(n), "\n") {
		if node := strings.TrimSpace(node); node != "" {
			k8snodes = append(k8snodes, node)
		}
	}
	var errDel error
	var locked bool

	// Remove master nodes sequentially to minimise risk of faults in etcd
	for _, master := range d.masterNodes {
		if !slices.Contains(k8snodes, master.K8sName) {
			logger.
				Warn().
				Msgf("Node with name %s not found in cluster", master.K8sName)
			// A missing Node object does not mean the etcd member is gone (e.g. kubectl delete node).
			if err := d.deleteFromEtcd(logger, kubectl, master); err != nil {
				return fmt.Errorf("error while deleting nodes from etcd: %w", err)
			}
			continue
		}

		hasLock, err := kubectl.KubectlNodeHasLabel(master.K8sName, upgradeLockLabelKey)
		if err != nil {
			// Fail closed: treat the node as locked so the task is retried
			// instead of draining on a transient kubectl failure.
			logger.Warn().Err(err).Msgf("failed to check upgrade-lock label on node %s, deferring drain", master.K8sName)
			locked = true
			continue
		}
		if hasLock {
			logger.Info().Msgf("node %s has upgrade-lock label, skipping drain", master.K8sName)
			locked = true
			continue
		}

		logger.
			Info().
			Msgf("verifying if node %s is reachable", master.K8sName)

		if err := clusters.SSHPing(logger, clusters.PingRetryCount, master.Ep); errors.Is(err, clusters.ErrUnreachable) {
			logger.
				Info().
				Msgf(
					"Node %s is unreachable, marking node with `out-of-service` taint "+
						"before deleting it from the cluster", master.K8sName,
				)

			if err := kubectl.KubectlTaintNodeShutdown(master.K8sName); err != nil {
				logger.
					Err(err).
					Msgf(
						"Failed to taint node %s with 'out-of-service' taint, proceeding with default deletion",
						master.K8sName,
					)
			}
		}

		// IMPORTANT: first you have to cordon and drain, and only after that you can remove from etcd
		// kubectl cordon <node-name> <args>
		if err := kubectl.KubectlCordon(master.K8sName); err != nil {
			errDel = errors.Join(errDel, fmt.Errorf("error while cordon master node %s from cluster: %w", master.K8sName, err))
			continue
		}

		// kubectl drain <node-name> --ignore-daemonsets --delete-emptydir-data
		if err := kubectl.KubectlDrainWithTimeout(drainTimeout, master.K8sName); err != nil {
			if !errors.Is(err, context.DeadlineExceeded) {
				return fmt.Errorf("error while draining node %s from cluster: %w", master.K8sName, err)
			}

			logger.
				Info().
				Msgf("timeout for draining node %q reached, continuing with deletion", master.K8sName)
		}

		// delete master nodes from etcd
		if err := d.deleteFromEtcd(logger, kubectl, master); err != nil {
			return fmt.Errorf("error while deleting nodes from etcd: %w", err)
		}

		// delete master nodes
		if err := d.deleteNodesByName(logger, kubectl, master, k8snodes); err != nil {
			return fmt.Errorf("error while deleting nodes from master nodes: %w", err)
		}
	}

	// Remove worker nodes sequentially to minimise risk of fault when replicating PVC
	for _, worker := range d.workerNodes {
		if !slices.Contains(k8snodes, worker.K8sName) {
			logger.
				Warn().
				Msgf("Node with name %s not found in cluster", worker.K8sName)
			continue
		}

		hasLock, err := kubectl.KubectlNodeHasLabel(worker.K8sName, upgradeLockLabelKey)
		if err != nil {
			// Fail closed: treat the node as locked so the task is retried
			// instead of draining on a transient kubectl failure.
			logger.Warn().Err(err).Msgf("failed to check upgrade-lock label on node %s, deferring drain", worker.K8sName)
			locked = true
			continue
		}
		if hasLock {
			logger.Info().Msgf("node %s has upgrade-lock label, skipping drain", worker.K8sName)
			locked = true
			continue
		}

		logger.
			Info().
			Msgf("verifying if node %s is reachable", worker.K8sName)

		if err := clusters.SSHPing(logger, clusters.PingRetryCount, worker.Ep); errors.Is(err, clusters.ErrUnreachable) {
			logger.
				Info().
				Msgf(
					"Node %s is unreachable, marking node with `out-of-service` taint "+
						"before deleting it from the cluster", worker.K8sName,
				)

			if err := kubectl.KubectlTaintNodeShutdown(worker.K8sName); err != nil {
				logger.
					Err(err).
					Msgf(
						"Failed to taint node %s with 'out-of-service' taint, proceeding with default deletion",
						worker.K8sName,
					)
			}
		}

		if err := disableDiskScheduling(kubectl, worker.K8sName); err != nil {
			// not a fatal error.
			logger.
				Warn().
				Msgf("failed to disable longhorn disk scheduling for node %q: %s", worker.K8sName, err)
		}

		// kubectl cordon <node-name> <args>
		if err := kubectl.KubectlCordon(worker.K8sName); err != nil {
			errDel = errors.Join(errDel, fmt.Errorf("error while cordon worker node %s from cluster: %w", worker.K8sName, err))
			continue
		}

		// kubectl drain <node-name> --ignore-daemonsets --delete-emptydir-data
		if err := kubectl.KubectlDrainWithTimeout(drainTimeout, worker.K8sName); err != nil {
			if !errors.Is(err, context.DeadlineExceeded) {
				return fmt.Errorf("error while draining node %s from cluster: %w", worker.K8sName, err)
			}

			logger.
				Info().
				Msgf("timeout for draining node %q reached, continuing with deletion", worker.K8sName)
		}

		if err := d.deleteNodesByName(logger, kubectl, worker, k8snodes); err != nil {
			errDel = errors.Join(errDel, fmt.Errorf("error while deleting node %s from cluster: %w", worker.K8sName, err))
			continue
		}

		if err := removeReplicasOnDeletedNode(kubectl, worker.K8sName); err != nil {
			// not a fatal error.
			logger.
				Warn().
				Msgf(
					"failed to delete unused replicas from replicas.longhorn.io, after node %s deletion: %s",
					worker.K8sName,
					err,
				)
		}
	}

	if locked {
		return errors.Join(errDel, ErrUpgradeLocked)
	}
	return errDel
}

// deleteNodesByName deletes node from the k8s cluster.
func (d *Deleter) deleteNodesByName(logger zerolog.Logger, kc kubectl.Kubectl, node NodeInfo, realNodeNames []string) error {
	if !slices.Contains(realNodeNames, node.K8sName) {
		logger.Warn().Msgf("Node with name %s not found in cluster", node.K8sName)
		return nil
	}

	logger.Info().Msgf("Deleting node %s from k8s cluster", node.K8sName)

	//kubectl delete node <node-name>
	if err := kc.KubectlDeleteResource("nodes", node.K8sName); err != nil {
		return fmt.Errorf("error while deleting node %s from cluster: %w", node.K8sName, err)
	}

	return nil
}

// deleteFromEtcd function deletes members of the etcd cluster. This needs to be done in order to prevent any data corruption in etcd
// return nil if successful, error otherwise
func (d *Deleter) deleteFromEtcd(logger zerolog.Logger, kc kubectl.Kubectl, node NodeInfo) error {
	etcdPods, err := getEtcdPodNames(kc, d.controlNode)
	if err != nil {
		return fmt.Errorf("cannot find etcd pods in cluster: %w", err)
	}

	etcd, err := getEtcdMembers(kc, etcdPods[0])
	if err != nil {
		return fmt.Errorf("cannot find etcd members in cluster: %w", err)
	}

	member, found := findEtcdMember(etcd, node)
	if !found {
		logger.Warn().Msgf("%v is not a member of etcd, ignoring", node.K8sName)
		return nil
	}

	logger.Debug().Msgf("Deleting etcd member %q, with hash %s", member.Name, member.Id)

	etcdctlCmd := fmt.Sprintf("member remove %s", member.Id)
	if _, err := kc.KubectlExecEtcd(etcdPods[0], etcdctlCmd); err != nil {
		return fmt.Errorf("error while executing \"etcdctl member remove\" on node %s, cluster: %w", node.K8sName, err)
	}

	return nil
}

// findEtcdMember returns the etcd member that belongs to the node. A member is
// matched by its name. A learner that was added by kubeadm but whose etcd never
// started has no name, only such members are matched by the host of a peer URL
// being the private IP of the node, so that a started member of another node is
// never returned.
func findEtcdMember(list etcdMemberList, node NodeInfo) (etcdMember, bool) {
	for _, member := range list.Members {
		if node.K8sName == member.Name {
			return member, true
		}
	}

	if node.Private == "" {
		return etcdMember{}, false
	}

	for _, member := range list.Members {
		if member.Name != "" {
			continue
		}

		for _, raw := range member.PeerURLs {
			if u, err := url.Parse(raw); err == nil && u.Hostname() == node.Private {
				return member, true
			}
		}
	}

	return etcdMember{}, false
}

// getEtcdPodNames returns slice of strings containing all etcd pod names
func getEtcdPodNames(kc kubectl.Kubectl, masterNodeName string) ([]string, error) {
	etcdPodsBytes, err := kc.KubectlGetEtcdPods(masterNodeName)
	if err != nil {
		return nil, fmt.Errorf("cannot find etcd pods in cluster with master node %s : %w", masterNodeName, err)
	}

	var lines []string
	for line := range strings.SplitSeq(string(etcdPodsBytes), "\n") {
		if line := strings.TrimSpace(line); line != "" {
			lines = append(lines, line)
		}
	}

	if len(lines) == 0 {
		return nil, errors.New("no etcd pods found in cluster")
	}

	return lines, nil
}

// getEtcdMembers returns [etcdMemberList], each element containing etcd member info from "etcdctl member list"
func getEtcdMembers(kc kubectl.Kubectl, etcdPod string) (etcdMemberList, error) {
	var out etcdMemberList

	// List all members known by etcd, printed as a json with Hexified strings.
	cmd := "member list -w json --hex=true"
	b, err := kc.KubectlExecEtcd(etcdPod, cmd)
	if err != nil {
		return out, fmt.Errorf("cannot find etcd members in cluster with etcd pod %s : %w", etcdPod, err)
	}

	if err := json.Unmarshal(b, &out); err != nil {
		return out, fmt.Errorf("failed to unmarshal etcd member list output: %w", err)
	}

	return out, nil
}
