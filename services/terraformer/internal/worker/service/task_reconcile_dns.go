package service

import (
	"context"

	"github.com/berops/claudie/internal/clusters"
	"github.com/berops/claudie/proto/pb/spec"
	"github.com/berops/claudie/services/terraformer/internal/worker/service/internal/loadbalancer"
	"github.com/rs/zerolog"

	"golang.org/x/sync/semaphore"
)

// reconcileDns handles the UPDATE_DNS pass. It points the DNS records of the loadbalancer
// whose nodes the task changes to the nodes of the loadbalancer in the state of the task.
func reconcileDns(
	logger zerolog.Logger,
	projectName string,
	processLimit *semaphore.Weighted,
	tracker Tracker,
) {
	action, ok := tracker.Task.Do.(*spec.Task_Update)
	if !ok {
		logger.
			Warn().
			Msgf("Received task with action %T while wanting to reconcile DNS, assuming the task was misscheduled, ignoring", tracker.Task.Do)
		return
	}

	handle := changedLoadBalancer(action.Update)
	idx := clusters.IndexLoadbalancerById(handle, action.Update.GetState().GetLoadBalancers())
	if idx < 0 {
		logger.
			Warn().
			Msgf("Received update task with action %T for loadbalancer %q missing from the received state, ignoring", action.Update.Delta, handle)
		return
	}

	lb := loadbalancer.LBcluster{
		ProjectName:       projectName,
		Cluster:           action.Update.State.LoadBalancers[idx],
		SpawnProcessLimit: processLimit,
	}

	logger = logger.With().Str("cluster", lb.Id()).Logger()
	if err := lb.Dns(context.Background(), logger); err != nil {
		logger.Err(err).Msg("Failed to reconcile DNS records")
		tracker.Diagnostics.Push(err)
		return
	}

	update := tracker.Result.Update()
	update.Loadbalancers(lb.Cluster)
	update.Commit()
}

// changedLoadBalancer returns the id of the loadbalancer whose nodes the update changes.
func changedLoadBalancer(update *spec.Update) string {
	switch delta := update.GetDelta().(type) {
	case *spec.Update_AddedLoadBalancerNodes_:
		return delta.AddedLoadBalancerNodes.Handle
	case *spec.Update_DeletedLoadBalancerNodes_:
		return delta.DeletedLoadBalancerNodes.Handle
	case *spec.Update_TfAddLoadBalancerNodes:
		return delta.TfAddLoadBalancerNodes.Handle
	default:
		return ""
	}
}
