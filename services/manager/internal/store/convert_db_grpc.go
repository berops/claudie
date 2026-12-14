package store

import (
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/berops/claudie/proto/pb/spec"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func ConvertToGRPCStages(stages []Stage) ([]*spec.Stage, error) {
	var out []*spec.Stage

	for _, dbStage := range stages {
		var stage *spec.Stage

		switch dbStage.Kind {
		case Ansibler:
			subpasses := make([]*spec.StageAnsibler_SubPass, 0, len(dbStage.SubPasses))
			for _, p := range dbStage.SubPasses {
				subpasses = append(subpasses, &spec.StageAnsibler_SubPass{
					Kind: spec.StageAnsibler_SubPassKind(spec.StageAnsibler_SubPassKind_value[p.Kind]),
					Description: &spec.StageDescription{
						About:      p.Description.About,
						ErrorLevel: spec.ErrorLevel(spec.ErrorLevel_value[p.Description.ErrorLevel]),
					},
				})
			}

			stage = &spec.Stage{
				StageKind: &spec.Stage_Ansibler{
					Ansibler: &spec.StageAnsibler{
						Description: &spec.StageDescription{
							About:      dbStage.Description.About,
							ErrorLevel: spec.ErrorLevel(spec.ErrorLevel_value[dbStage.Description.ErrorLevel]),
						},
						SubPasses: subpasses,
					},
				},
			}
		case Kuber:
			subpasses := make([]*spec.StageKuber_SubPass, 0, len(dbStage.SubPasses))
			for _, p := range dbStage.SubPasses {
				subpasses = append(subpasses, &spec.StageKuber_SubPass{
					Kind: spec.StageKuber_SubPassKind(spec.StageKuber_SubPassKind_value[p.Kind]),
					Description: &spec.StageDescription{
						About:      p.Description.About,
						ErrorLevel: spec.ErrorLevel(spec.ErrorLevel_value[p.Description.ErrorLevel]),
					},
				})
			}

			stage = &spec.Stage{
				StageKind: &spec.Stage_Kuber{
					Kuber: &spec.StageKuber{
						Description: &spec.StageDescription{
							About:      dbStage.Description.About,
							ErrorLevel: spec.ErrorLevel(spec.ErrorLevel_value[dbStage.Description.ErrorLevel]),
						},
						SubPasses: subpasses,
					},
				},
			}
		case Terraformer:
			subpasses := make([]*spec.StageTerraformer_SubPass, 0, len(dbStage.SubPasses))
			for _, p := range dbStage.SubPasses {
				subpasses = append(subpasses, &spec.StageTerraformer_SubPass{
					Kind: spec.StageTerraformer_SubPassKind(spec.StageTerraformer_SubPassKind_value[p.Kind]),
					Description: &spec.StageDescription{
						About:      p.Description.About,
						ErrorLevel: spec.ErrorLevel(spec.ErrorLevel_value[p.Description.ErrorLevel]),
					},
				})
			}

			stage = &spec.Stage{
				StageKind: &spec.Stage_Terraformer{
					Terraformer: &spec.StageTerraformer{
						Description: &spec.StageDescription{
							About:      dbStage.Description.About,
							ErrorLevel: spec.ErrorLevel(spec.ErrorLevel_value[dbStage.Description.ErrorLevel]),
						},
						SubPasses: subpasses,
					},
				},
			}
		case Unknown:
			fallthrough
		default:
			return nil, fmt.Errorf("unrecognized stage kind %s", dbStage.Kind)
		}

		out = append(out, stage)
	}

	return out, nil
}

func ConvertFromGRPCStages(stages []*spec.Stage) ([]Stage, error) {
	var out []Stage

	for _, stage := range stages {
		var (
			dbStage Stage

			stageDescription      *spec.StageDescription
			subpassesDescriptions []*spec.StageDescription
			subpassesKinds        []string
		)

		switch typ := stage.StageKind.(type) {
		case *spec.Stage_Ansibler:
			dbStage.Kind, stageDescription = Ansibler, typ.Ansibler.GetDescription()
			for _, p := range typ.Ansibler.GetSubPasses() {
				subpassesDescriptions = append(subpassesDescriptions, p.GetDescription())
				subpassesKinds = append(subpassesKinds, p.GetKind().String())
			}
		case *spec.Stage_Kuber:
			dbStage.Kind, stageDescription = Kuber, typ.Kuber.GetDescription()
			for _, p := range typ.Kuber.GetSubPasses() {
				subpassesDescriptions = append(subpassesDescriptions, p.GetDescription())
				subpassesKinds = append(subpassesKinds, p.GetKind().String())
			}
		case *spec.Stage_Terraformer:
			dbStage.Kind, stageDescription = Terraformer, typ.Terraformer.GetDescription()
			for _, p := range typ.Terraformer.GetSubPasses() {
				subpassesDescriptions = append(subpassesDescriptions, p.GetDescription())
				subpassesKinds = append(subpassesKinds, p.GetKind().String())
			}
		default:
			// left as unknown
		}

		if dbStage.Kind == Unknown {
			return nil, fmt.Errorf("task contains pipeline stage with unknown kind: %T", stage.GetStageKind())
		}

		dbStage.Description.About = stageDescription.GetAbout()
		dbStage.Description.ErrorLevel = stageDescription.GetErrorLevel().String()

		for i := range len(subpassesKinds) {
			dbStage.SubPasses = append(dbStage.SubPasses, SubPass{
				Kind: subpassesKinds[i],
				Description: StageDescription{
					About:      subpassesDescriptions[i].GetAbout(),
					ErrorLevel: subpassesDescriptions[i].GetErrorLevel().String(),
				},
			})
		}

		out = append(out, dbStage)
	}

	return out, nil
}

func ConvertFromGRPCTask(t *spec.Task) ([]byte, error) {
	marshaller := proto.MarshalOptions{Deterministic: true}
	return marshaller.Marshal(t)
}

func ConvertToGRPCTask(t []byte) (*spec.Task, error) {
	var task spec.Task
	if err := proto.Unmarshal(t, &task); err != nil {
		return nil, err
	}
	return &task, nil
}

func ConvertFromGRPCTaskEvent(te *spec.TaskEvent) (*TaskEvent, error) {
	if te == nil {
		return nil, nil
	}

	lowerPriority, err := ConvertFromGRPCTaskEvent(te.LowerPriority)
	if err != nil {
		return nil, err
	}

	task, err := ConvertFromGRPCTask(te.Task)
	if err != nil {
		return nil, err
	}

	var e TaskEvent
	{
		e.Id = te.Id
		e.Timestamp = te.Timestamp.AsTime().Format(time.RFC3339)
		e.Type = te.Event.String()
		e.Task = task
		e.Description = te.Description
		e.CurrentStage = te.CurrentStage

		e.Pipeline, err = ConvertFromGRPCStages(te.Pipeline)
		if err != nil {
			return nil, err
		}

		e.LowerPriority = lowerPriority
	}

	return &e, nil
}

func ConvertToGRPCTaskEvent(te *TaskEvent) (*spec.TaskEvent, error) {
	if te == nil {
		return nil, nil
	}

	lowerPriority, err := ConvertToGRPCTaskEvent(te.LowerPriority)
	if err != nil {
		return nil, err
	}

	task, err := ConvertToGRPCTask(te.Task)
	if err != nil {
		return nil, err
	}

	t, err := time.Parse(time.RFC3339, te.Timestamp)
	if err != nil {
		return nil, err
	}

	e := &spec.TaskEvent{
		Id:            te.Id,
		Timestamp:     timestamppb.New(t),
		Event:         spec.Event(spec.Event_value[te.Type]),
		Task:          task,
		Description:   te.Description,
		Pipeline:      nil,
		CurrentStage:  te.CurrentStage,
		LowerPriority: lowerPriority,
	}

	e.Pipeline, err = ConvertToGRPCStages(te.Pipeline)
	if err != nil {
		return nil, err
	}

	return e, nil
}

// ConvertFromGRPCWorkflow converts the workflow state data from GRPC to the database representation.
func ConvertFromGRPCWorkflow(w *spec.Workflow) Workflow {
	var previous []FinishedWorkflow
	for _, p := range w.Previous {
		fw := FinishedWorkflow{
			Status:          p.Status.String(),
			TaskDescription: p.TaskDescription,
			Stage:           StageKind(p.Stage),
			Timestamp:       p.Timestamp.AsTime().UTC().Format(time.RFC3339),
		}
		previous = append(previous, fw)
	}
	return Workflow{
		Status:            w.GetStatus().String(),
		Description:       w.GetDescription(),
		Timestamp:         time.Now().UTC().Format(time.RFC3339),
		Previous:          previous,
		TicksUntilRefresh: w.TicksUntilRefresh,
	}
}

// ConvertToGRPCWorkflow converts the database representation of the workflow state to GRPC.
func ConvertToGRPCWorkflow(w Workflow) *spec.Workflow {
	var previous []*spec.FinishedWorkflow
	for _, p := range w.Previous {
		var wftimestamp *timestamppb.Timestamp
		t, err := time.Parse(time.RFC3339, p.Timestamp)
		if err != nil {
			wftimestamp = nil
		} else {
			wftimestamp = timestamppb.New(t.UTC())
		}
		fw := &spec.FinishedWorkflow{
			Status:          spec.Workflow_Status(spec.Workflow_Status_value[p.Status]),
			TaskDescription: p.TaskDescription,
			Timestamp:       wftimestamp,
			Stage:           string(p.Stage),
		}
		previous = append(previous, fw)
	}

	return &spec.Workflow{
		Status:            spec.Workflow_Status(spec.Workflow_Status_value[w.Status]),
		Description:       w.Description,
		Previous:          previous,
		TicksUntilRefresh: w.TicksUntilRefresh,
	}
}

// ConvertFromGRPC converts the grpc representation to the database representation.
func ConvertFromGRPC(cfg *spec.Config) (*Config, error) {
	db := Config{
		Version: cfg.GetVersion(),
		Name:    cfg.GetName(),
		K8SCtx: KubernetesContext{
			Name:      cfg.GetK8SCtx().GetName(),
			Namespace: cfg.GetK8SCtx().GetNamespace(),
		},
		Manifest: Manifest{
			Raw:                 cfg.GetManifest().GetRaw(),
			Checksum:            cfg.GetManifest().GetChecksum(),
			LastAppliedChecksum: cfg.GetManifest().GetLastAppliedChecksum(),
			State:               cfg.GetManifest().GetState().String(),
			StateTimestamp:      cfg.GetManifest().GetStateTimestamp().AsTime().UTC().Format(time.RFC3339),
		},
		Clusters: nil,
	}

	clusters := make(map[string]*ClusterState, len(cfg.GetClusters()))

	for k8sName, cluster := range cfg.GetClusters() {
		c, err := ConvertFromGRPCClusterState(cluster)
		if err != nil {
			return nil, err
		}
		clusters[k8sName] = c
	}

	if len(clusters) > 0 {
		db.Clusters = clusters
	}

	return &db, nil
}

// ConvertToGRPC converts from database representation to GRPC representation.
// For clusters, it mimics the GRPC unmarshalling style where if a field was
// not set within a message it will be nil instead of a zero value for that type.
func ConvertToGRPC(cfg *Config) (*spec.Config, error) {
	var manifestStateTimestamp *timestamppb.Timestamp
	t, err := time.Parse(time.RFC3339, cfg.Manifest.StateTimestamp)
	if err != nil {
		manifestStateTimestamp = nil
	} else {
		manifestStateTimestamp = timestamppb.New(t)
	}

	grpc := spec.Config{
		Version: cfg.Version,
		Name:    cfg.Name,
		K8SCtx: &spec.KubernetesContext{
			Name:      cfg.K8SCtx.Name,
			Namespace: cfg.K8SCtx.Namespace,
		},
		Manifest: &spec.Manifest{
			Raw:                 cfg.Manifest.Raw,
			Checksum:            cfg.Manifest.Checksum,
			LastAppliedChecksum: cfg.Manifest.LastAppliedChecksum,
			State:               spec.Manifest_State(spec.Manifest_State_value[cfg.Manifest.State]),
			StateTimestamp:      manifestStateTimestamp,
		},
		Clusters: nil,
	}

	clusters := make(map[string]*spec.ClusterState)

	for k8sName, cluster := range cfg.Clusters {
		c, err := ConvertToGRPCClusterState(cluster)
		if err != nil {
			return nil, err
		}
		clusters[k8sName] = c
	}

	if len(clusters) > 0 {
		grpc.Clusters = clusters
	}

	return &grpc, nil
}

// convertClusters converts the database representation to the GRPC representation.
// If no error is returned, the result can still be nil. This is so that the GRPC
// representation will have a nil (essentially mimicking what the GRPC unmarshall does
// if the respective value is not set) value as well when converted which simplifies
// checking absence of a specific state (i.e. current, desired).
func ConvertToGRPCClusters(cluster Clusters) (*spec.Clusters, error) {
	out := spec.Clusters{
		K8S:           nil,
		LoadBalancers: &spec.LoadBalancers{},
	}

	if len(cluster.K8s) > 0 {
		k8s, err := ConvertToGRPCCluster(cluster.K8s)
		if err != nil {
			return nil, err
		}

		out.K8S = k8s

		if len(cluster.LoadBalancers) > 0 {
			lbs, err := ConvertToGRPCLoadBalancers(cluster.LoadBalancers)
			if err != nil {
				return nil, err
			}
			out.LoadBalancers = lbs
		}
	}

	return &out, nil
}

func ConvertFromGRPCClusters(cluster *spec.Clusters) (Clusters, error) {
	k8s, err := ConvertFromGRPCCluster(cluster.GetK8S())
	if err != nil {
		return Clusters{}, err
	}

	lbs, err := ConvertFromGRPCLoadBalancers(cluster.GetLoadBalancers())
	if err != nil {
		return Clusters{}, err
	}

	out := Clusters{
		K8s:           k8s,
		LoadBalancers: lbs,
	}

	return out, nil
}

// ConvertToGRPCCluster converts the database representation to the GRPC representation.
func ConvertToGRPCCluster(k8s []byte) (*spec.K8Scluster, error) {
	var cluster spec.K8Scluster
	if err := proto.Unmarshal(k8s, &cluster); err != nil {
		return nil, fmt.Errorf("failed to unmarshall kuberentes cluster: %w", err)
	}
	return &cluster, nil
}

// ConvertToGRPCLoadBalancers converts the database representation to the GRPC representation.
func ConvertToGRPCLoadBalancers(lbs []byte) (*spec.LoadBalancers, error) {
	var loadbalancers spec.LoadBalancers
	if err := proto.Unmarshal(lbs, &loadbalancers); err != nil {
		return nil, fmt.Errorf("failed to unmarshall load balancer clusters: %w", err)
	}
	return &loadbalancers, nil
}

// ConvertFromGRPCLoadBalancers deterministically converts the grpc representation to the database representation.
func ConvertFromGRPCLoadBalancers(lbs *spec.LoadBalancers) ([]byte, error) {
	marshaller := proto.MarshalOptions{Deterministic: true}
	b, err := marshaller.Marshal(lbs)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal loadbalancer cluster: %w", err)
	}
	return b, nil
}

// ConvertFromGRPCCluster deterministically converts the grpc representation to the database representation.
func ConvertFromGRPCCluster(k8s *spec.K8Scluster) ([]byte, error) {
	marshaller := proto.MarshalOptions{Deterministic: true}
	b, err := marshaller.Marshal(k8s)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal kubernetes cluster: %w", err)
	}
	return b, nil
}

func ConvertToGRPCClusterState(cluster *ClusterState) (*spec.ClusterState, error) {
	i, err := ConvertToGRPCTaskEvent(cluster.InFlight)
	if err != nil {
		return nil, fmt.Errorf("failed to convert db events back to grpc representation: %w", err)
	}

	// WARN:
	// If making changes to .proto files in the /spec directory
	// we need to always consider backwards compabitlity with the
	// version stored in the database. The database is the proto message
	// in the past and if we update the /spec directory by modifying fields
	// or changing their order we need to consider these changes when reading
	// it from the database aswell.
	current, err := ConvertToGRPCClusters(cluster.Current)
	if err != nil {
		return nil, fmt.Errorf("failed to convert db clusters back to grpc representation: %w", err)
	}

	out := spec.ClusterState{
		Current:  current,
		State:    ConvertToGRPCWorkflow(cluster.State),
		InFlight: i,
		Counters: &spec.Counters{
			K8SAutoscaledNodePoolScaleUpFailed:     maps.Clone(cluster.Counters.K8sAutoscaledNodePoolScaleUpFailed),
			K8SNodePoolConsecutiveAddNodesFailures: maps.Clone(cluster.Counters.K8sNodePoolConsecutiveAddNodesFailures),
			LbNodePoolConsecutiveAddNodesFailures:  maps.Clone(cluster.Counters.LbNodePoolConsecutiveAddNodesFailures),
			NodeSSHUnreachableSince:                maps.Clone(cluster.Counters.NodeSSHUnreachableSince),
		},
	}

	if out.Counters.K8SAutoscaledNodePoolScaleUpFailed == nil {
		out.Counters.K8SAutoscaledNodePoolScaleUpFailed = make(map[string]int64)
	}
	if out.Counters.K8SNodePoolConsecutiveAddNodesFailures == nil {
		out.Counters.K8SNodePoolConsecutiveAddNodesFailures = make(map[string]int64)
	}
	if out.Counters.LbNodePoolConsecutiveAddNodesFailures == nil {
		out.Counters.LbNodePoolConsecutiveAddNodesFailures = make(map[string]int64)
	}
	if out.Counters.NodeSSHUnreachableSince == nil {
		out.Counters.NodeSSHUnreachableSince = make(map[string]int64)
	}

	if out.WarmNodePoolBuffer, err = ConvertToGRPCWarmNodePoolBuffer(cluster.WarmNodePoolBuffer); err != nil {
		return nil, err
	}

	return &out, nil
}

func ConvertFromGRPCClusterState(cluster *spec.ClusterState) (*ClusterState, error) {
	clusters, err := ConvertFromGRPCClusters(cluster.GetCurrent())
	if err != nil {
		return nil, err
	}

	task, err := ConvertFromGRPCTaskEvent(cluster.GetInFlight())
	if err != nil {
		return nil, fmt.Errorf("failed to convert task to database representation: %w", err)
	}

	out := ClusterState{
		Current:  clusters,
		InFlight: task,
		State:    ConvertFromGRPCWorkflow(cluster.State),
		Counters: Counters{
			K8sAutoscaledNodePoolScaleUpFailed:     maps.Clone(cluster.GetCounters().GetK8SAutoscaledNodePoolScaleUpFailed()),
			K8sNodePoolConsecutiveAddNodesFailures: maps.Clone(cluster.GetCounters().GetK8SNodePoolConsecutiveAddNodesFailures()),
			LbNodePoolConsecutiveAddNodesFailures:  maps.Clone(cluster.GetCounters().GetLbNodePoolConsecutiveAddNodesFailures()),
			NodeSSHUnreachableSince:                maps.Clone(cluster.GetCounters().GetNodeSSHUnreachableSince()),
		},
	}

	if out.Counters.K8sAutoscaledNodePoolScaleUpFailed == nil {
		out.Counters.K8sAutoscaledNodePoolScaleUpFailed = make(map[string]int64)
	}
	if out.Counters.K8sNodePoolConsecutiveAddNodesFailures == nil {
		out.Counters.K8sNodePoolConsecutiveAddNodesFailures = make(map[string]int64)
	}
	if out.Counters.LbNodePoolConsecutiveAddNodesFailures == nil {
		out.Counters.LbNodePoolConsecutiveAddNodesFailures = make(map[string]int64)
	}
	if out.Counters.NodeSSHUnreachableSince == nil {
		out.Counters.NodeSSHUnreachableSince = make(map[string]int64)
	}

	if out.WarmNodePoolBuffer, err = ConvertFromGRPCWarmNodePoolBuffer(cluster.GetWarmNodePoolBuffer()); err != nil {
		return nil, err
	}

	return &out, nil
}

// ConvertToGRPCWarmNodePoolBuffer converts the database representation of the warm nodepool
// buffer to the grpc representation, keyed by [spec.WarmNodePoolBufferKey].
func ConvertToGRPCWarmNodePoolBuffer(buffer []InfraNodePool) (map[string]*spec.InfraNodePool, error) {
	out := make(map[string]*spec.InfraNodePool, len(buffer))
	for _, e := range buffer {
		entry := &spec.InfraNodePool{
			ClusterId:   e.ClusterId,
			Phase:       spec.InfraNodePool_Phase(spec.InfraNodePool_Phase_value[e.Phase]),
			Building:    convertToGRPCNodes(e.Building),
			Built:       convertToGRPCNodes(e.Built),
			Leaving:     convertToGRPCNodes(e.Leaving),
			Destroyable: convertToGRPCNodes(e.Destroyable),
			Preparation: convertToGRPCPreparation(e.Preparation),
		}
		if e.NodepoolSpec != nil {
			entry.Nodepool = new(spec.NodePool)
			if err := proto.Unmarshal(e.NodepoolSpec, entry.Nodepool); err != nil {
				return nil, fmt.Errorf("failed to unmarshal nodepool %q of warm nodepool buffer entry of cluster %q: %w", e.Nodepool, e.ClusterId, err)
			}
		}
		if e.Task != nil {
			entry.Task = &spec.InfraTask{
				Id:          e.Task.Id,
				Status:      spec.Workflow_Status(spec.Workflow_Status_value[e.Task.Status]),
				Description: e.Task.Description,
				Preparation: convertToGRPCPreparation(e.Task.Preparation),
			}
			if e.Task.Task != nil {
				task, err := ConvertToGRPCTask(e.Task.Task)
				if err != nil {
					return nil, fmt.Errorf("failed to unmarshal task %q of warm nodepool buffer entry %q of cluster %q: %w", e.Task.Id, e.Nodepool, e.ClusterId, err)
				}
				entry.Task.Task = task
			}
		}
		out[spec.WarmNodePoolBufferKey(entry.ClusterId, entry.GetNodepool().GetName())] = entry
	}
	return out, nil
}

// ConvertFromGRPCWarmNodePoolBuffer deterministically converts the grpc representation of the
// warm nodepool buffer to the database representation, ordered by the keys of the entries.
func ConvertFromGRPCWarmNodePoolBuffer(buffer map[string]*spec.InfraNodePool) ([]InfraNodePool, error) {
	marshaller := proto.MarshalOptions{Deterministic: true}
	var out []InfraNodePool
	for _, key := range slices.Sorted(maps.Keys(buffer)) {
		e := buffer[key]
		entry := InfraNodePool{
			ClusterId:   e.GetClusterId(),
			Nodepool:    e.GetNodepool().GetName(),
			Phase:       e.GetPhase().String(),
			Building:    convertFromGRPCNodes(e.GetBuilding()),
			Built:       convertFromGRPCNodes(e.GetBuilt()),
			Leaving:     convertFromGRPCNodes(e.GetLeaving()),
			Destroyable: convertFromGRPCNodes(e.GetDestroyable()),
			Preparation: convertFromGRPCPreparation(e.GetPreparation()),
		}
		if np := e.GetNodepool(); np != nil {
			b, err := marshaller.Marshal(np)
			if err != nil {
				return nil, fmt.Errorf("failed to marshal nodepool of warm nodepool buffer entry %q: %w", key, err)
			}
			entry.NodepoolSpec = b
		}
		if t := e.GetTask(); t != nil {
			entry.Task = &InfraTask{
				Id:          t.GetId(),
				Status:      t.GetStatus().String(),
				Description: t.GetDescription(),
				Preparation: convertFromGRPCPreparation(t.GetPreparation()),
			}
			if task := t.GetTask(); task != nil {
				b, err := ConvertFromGRPCTask(task)
				if err != nil {
					return nil, fmt.Errorf("failed to marshal task of warm nodepool buffer entry %q: %w", key, err)
				}
				entry.Task.Task = b
			}
		}
		out = append(out, entry)
	}
	return out, nil
}

func convertToGRPCPreparation(p *Preparation) *spec.Preparation {
	if p == nil {
		return nil
	}
	return &spec.Preparation{KubernetesVersion: p.KubernetesVersion, Proxy: p.Proxy, ContainerdConfig: p.ContainerdConfig}
}

func convertFromGRPCPreparation(p *spec.Preparation) *Preparation {
	if p == nil {
		return nil
	}
	return &Preparation{KubernetesVersion: p.GetKubernetesVersion(), Proxy: p.GetProxy(), ContainerdConfig: p.GetContainerdConfig()}
}

func convertToGRPCNodes(nodes []Node) []*spec.Node {
	var out []*spec.Node
	for _, n := range nodes {
		out = append(out, &spec.Node{
			Name:          n.Name,
			Private:       n.Private,
			Public:        n.Public,
			NodeType:      spec.NodeType(spec.NodeType_value[n.NodeType]),
			Username:      n.Username,
			Status:        spec.NodeStatus(spec.NodeStatus_value[n.Status]),
			SshPort:       n.SSHPort,
			WireguardPort: n.WireguardPort,
		})
	}
	return out
}

func convertFromGRPCNodes(nodes []*spec.Node) []Node {
	var out []Node
	for _, n := range nodes {
		out = append(out, Node{
			Name:          n.GetName(),
			Private:       n.GetPrivate(),
			Public:        n.GetPublic(),
			NodeType:      n.GetNodeType().String(),
			Username:      n.GetUsername(),
			Status:        n.GetStatus().String(),
			SSHPort:       n.GetSshPort(),
			WireguardPort: n.GetWireguardPort(),
		})
	}
	return out
}
