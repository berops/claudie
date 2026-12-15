package service

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/berops/claudie/internal/fileutils"
	"github.com/berops/claudie/internal/hash"
	"github.com/berops/claudie/internal/nodepools"
	"github.com/berops/claudie/proto/pb/spec"
	utils "github.com/berops/claudie/services/ansibler/internal/worker/service/internal"
	"github.com/berops/claudie/services/ansibler/templates"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"golang.org/x/sync/semaphore"
)

const nodeRequirementsPlayBook = "../../ansible-playbooks/node-setup.yml"

// InstallNodeRequirements install pre-requisite tools on all nodes, of the kubernetes cluster,
// that are required by Claudie to operate.
func InstallNodeRequirements(
	logger zerolog.Logger,
	projectName string,
	processLimit *semaphore.Weighted,
	tracker Tracker,
) {
	logger.
		Info().
		Msg("Installing node requirements")

	var (
		nps       []*spec.NodePool
		clusterId string
		network   string
		version   string
	)

	switch do := tracker.Task.Do.(type) {
	case *spec.Task_Create:
		nps = do.Create.K8S.ClusterInfo.NodePools
		clusterId = do.Create.K8S.ClusterInfo.Id()
		network = do.Create.K8S.Network
		version = do.Create.K8S.Kubernetes
	case *spec.Task_Update:
		clusterId = do.Update.State.K8S.ClusterInfo.Id()
		network = do.Update.State.K8S.Network
		version = do.Update.State.K8S.Kubernetes

		// Try to only launch the playbook on new nodes, if possible.
		// This is done to minimize the time for adding new nodes to
		// an existing cluster.
		if np := DefaultKubernetesToNewNodesIfPossible(do); np != nil {
			nps = []*spec.NodePool{np}
		} else {
			nps = do.Update.State.K8S.ClusterInfo.NodePools
		}
	default:
		logger.
			Warn().
			Msgf("received task with action %T while wanting to install node requirements, assuming the task was misscheduled, ignoring", tracker.Task.GetDo())
		return
	}

	ni := NodepoolsInfo{
		Nodepools: NodePools{
			Dynamic: nodepools.Dynamic(nps),
			Static:  nodepools.Static(nps),
		},
		ClusterID:      clusterId,
		ClusterNetwork: network,
	}

	if err := setUpNodes(&ni, nodeRequirementsPlayBook, kubernetesVersionFlags(version), processLimit); err != nil {
		logger.Err(err).Msg("Failed to install node requirements")
		tracker.Diagnostics.Push(err)
		return
	}

	logger.
		Info().
		Msg("Successfully installed node requirements")
}

// kubernetesVersionFlags returns the ansible flags passing the kubernetes version to the playbooks.
func kubernetesVersionFlags(version string) string {
	if v := strings.TrimPrefix(strings.TrimSpace(version), "v"); v != "" {
		return fmt.Sprintf("--extra-vars \"kubernetes_version=%s\"", v)
	}
	return ""
}

// setUpNodes runs the playbook setting up the nodes of the nodepools.
func setUpNodes(nodepoolsInfo *NodepoolsInfo, playbook, flags string, processLimit *semaphore.Weighted) error {
	clusterDirectory := filepath.Join(
		BaseDirectory,
		OutputDirectory,
		fmt.Sprintf("%s-%s", nodepoolsInfo.ClusterID, hash.Create(hash.Length)),
	)

	if err := fileutils.CreateDirectory(clusterDirectory); err != nil {
		return fmt.Errorf("failed to create directory %s : %w", clusterDirectory, err)
	}

	defer func() {
		if err := os.RemoveAll(clusterDirectory); err != nil {
			log.Err(err).Msgf("error while deleting files in %s", clusterDirectory)
		}
	}()

	if err := nodepools.DynamicGenerateKeys(nodepoolsInfo.Nodepools.Dynamic, clusterDirectory); err != nil {
		return fmt.Errorf("failed to create key file(s) for dynamic nodepools: %w", err)
	}

	if err := nodepools.StaticGenerateKeys(nodepoolsInfo.Nodepools.Static, clusterDirectory); err != nil {
		return fmt.Errorf("failed to create key file(s) for static nodes : %w", err)
	}

	nps := slices.Concat(nodepoolsInfo.Nodepools.Dynamic, nodepoolsInfo.Nodepools.Static)
	if err := writeContainerdConfigs(clusterDirectory, nodepoolsInfo.ClusterID, nps); err != nil {
		return err
	}

	data := AllNodesInventoryData{
		NodepoolsInfo: []*NodepoolsInfo{nodepoolsInfo},
	}

	if err := utils.GenerateInventoryFile(templates.AllNodesInventoryTemplate, clusterDirectory, data); err != nil {
		return fmt.Errorf("failed to generate inventory file for all nodes in %s : %w", clusterDirectory, err)
	}

	ansible := utils.Ansible{
		Playbook:          playbook,
		Inventory:         utils.InventoryFileName,
		Directory:         clusterDirectory,
		Flags:             flags,
		SpawnProcessLimit: processLimit,
	}

	if err := ansible.RunAnsiblePlaybook(fmt.Sprintf("%s - %s", filepath.Base(playbook), nodepoolsInfo.ClusterID)); err != nil {
		return fmt.Errorf("error while running ansible playbook %s at %s : %w", playbook, clusterDirectory, err)
	}

	return nil
}
