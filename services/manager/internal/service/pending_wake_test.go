package service

import (
	"context"
	"testing"
	"time"

	"github.com/berops/claudie/api/manifest"
	"github.com/berops/claudie/internal/nodepools"
	"github.com/berops/claudie/proto/pb/spec"
	"github.com/berops/claudie/services/manager/internal/store"
	"github.com/rs/zerolog"
)

func TestWakeRunsThePendingWatcherBeforeItsTick(t *testing.T) {
	s, runs := watchWithoutTick(t)

	s.wakePending()

	if got := runsWithin(runs, 300*time.Millisecond); got != 1 {
		t.Fatalf("runs within 300ms of a wake, with an hourly tick = %d, want 1", got)
	}
}

func TestWakesDuringARunCollapseIntoOneMoreRun(t *testing.T) {
	s, runs, release := watchHeldRuns(t)
	s.wakePending()
	<-runs

	for range 5 {
		s.wakePending()
	}
	close(release)

	if got := runsWithin(runs, time.Second); got != 1 {
		t.Fatalf("runs after 5 wakes made during a run = %d, want 1", got)
	}
}

func TestBufferResultsWakeThePendingWatcherOnlyForPendingManifests(t *testing.T) {
	for state, want := range map[manifest.State]bool{manifest.Pending: true, manifest.Scheduled: false} {
		if got := bufferResultWakes(t, state); got != want {
			t.Fatalf("buffer result of a %s manifest woke the Pending watcher = %v, want %v", state, got, want)
		}
	}
}

// watchWithoutTick runs the Pending watcher loop with an hourly tick, so that only wakes run
// it, and returns the service and a channel receiving a value per run.
func watchWithoutTick(t *testing.T) (*Service, <-chan struct{}) {
	t.Helper()
	s := &Service{done: make(chan struct{}), wake: make(chan struct{}, 1)}
	runs := make(chan struct{}, 16)
	go runOnTickOrWake(s.done, s.wake, time.Hour, 50*time.Millisecond, func() { runs <- struct{}{} })
	t.Cleanup(func() { close(s.done) })
	return s, runs
}

// watchHeldRuns runs the Pending watcher loop with an hourly tick and returns the service, a
// channel receiving a value as each run starts, and a channel whose closing lets runs finish.
func watchHeldRuns(t *testing.T) (*Service, <-chan struct{}, chan<- struct{}) {
	t.Helper()
	s := &Service{done: make(chan struct{}), wake: make(chan struct{}, 1)}
	runs, release := make(chan struct{}, 16), make(chan struct{})
	go runOnTickOrWake(s.done, s.wake, time.Hour, 50*time.Millisecond, func() {
		runs <- struct{}{}
		select {
		case <-release:
		case <-s.done:
		}
	})
	t.Cleanup(func() { close(s.done) })
	return s, runs, release
}

// runsWithin returns how many runs happen within d.
func runsWithin(runs <-chan struct{}, d time.Duration) int {
	deadline := time.After(d)
	var n int
	for {
		select {
		case <-runs:
			n++
		case <-deadline:
			return n
		}
	}
}

// bufferResultWakes records a failed result of a buffer task of a manifest in the passed in state
// and returns whether that woke the Pending watcher.
func bufferResultWakes(t *testing.T, state manifest.State) bool {
	t.Helper()
	ctx := context.Background()
	np := bufferNodePool("work", "work-1")
	current := bufferState(np)
	key := spec.WarmNodePoolBufferKey(current.K8S.ClusterInfo.Id(), np.Name)
	buffer, err := store.ConvertFromGRPCWarmNodePoolBuffer(map[string]*spec.InfraNodePool{key: {
		ClusterId:   current.K8S.ClusterInfo.Id(),
		Nodepool:    nodepools.WithoutNodes(np),
		Destroyable: []*spec.Node{{Name: "work-2"}},
		Task: &spec.InfraTask{
			Id:     "infra-task",
			Status: spec.Workflow_IN_PROGRESS,
			Task:   &spec.Task{Do: &spec.Task_Update{Update: &spec.Update{}}},
		},
	}})
	if err != nil {
		t.Fatalf("convert warm nodepool buffer: %v", err)
	}
	cluster := storedState(t, current)
	cluster.WarmNodePoolBuffer = buffer

	st := store.NewInMemoryStore()
	if err := st.CreateConfig(ctx, &store.Config{Name: "manifest", Clusters: map[string]*store.ClusterState{"sim": cluster}}); err != nil {
		t.Fatalf("create config: %v", err)
	}
	im, err := st.GetConfig(ctx, "manifest")
	if err != nil {
		t.Fatalf("get config: %v", err)
	}
	if state != manifest.Pending {
		im.Manifest.State = state.String()
		if err := st.UpdateConfig(ctx, im); err != nil {
			t.Fatalf("move config to %s: %v", state, err)
		}
		if im, err = st.GetConfig(ctx, "manifest"); err != nil {
			t.Fatalf("get config: %v", err)
		}
	}

	var woken bool
	stores := Stores{store: st, wake: func() { woken = true }}
	work := Work{
		InputManifest: "manifest",
		Cluster:       "sim",
		TaskID:        "infra-task",
		Stage:         store.Terraformer,
		Result:        &spec.TaskResult{Error: &spec.TaskResult_Error{Kind: spec.TaskResult_Error_FATAL, Description: "simulated failure"}},
	}
	if !processInfraTask(ctx, zerolog.Nop(), im, im.Clusters["sim"], stores, work) {
		t.Fatalf("result of the buffer task of a %s manifest was not acknowledged", state)
	}
	return woken
}
