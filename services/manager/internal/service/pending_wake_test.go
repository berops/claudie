package service

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/berops/claudie/api/manifest"
	"github.com/berops/claudie/internal/hash"
	"github.com/berops/claudie/internal/nodepools"
	"github.com/berops/claudie/proto/pb/spec"
	"github.com/berops/claudie/services/manager/internal/store"
	"github.com/rs/zerolog"
)

func TestWakeRunsThePendingWatcherBeforeItsTick(t *testing.T) {
	s, runs := watchWithoutTick(t)

	s.wake.add("manifest")

	if got := runsWithin(runs, 300*time.Millisecond); got != 1 {
		t.Fatalf("runs within 300ms of a wake, with an hourly tick = %d, want 1", got)
	}
}

func TestWakesDuringARunCollapseIntoOneMoreRun(t *testing.T) {
	s, runs, release := watchHeldRuns(t)
	s.wake.add("manifest")
	<-runs

	for range 5 {
		s.wake.add("manifest")
	}
	close(release)

	if got := runsWithin(runs, time.Second); got != 1 {
		t.Fatalf("runs after 5 wakes made during a run = %d, want 1", got)
	}
}

func TestWakeRunsThePendingWatcherOnlyForTheWokenManifests(t *testing.T) {
	s, runs, release := watchHeldRuns(t)
	s.wake.add("first")
	<-runs

	for _, name := range []string{"b", "a", "b"} {
		s.wake.add(name)
	}
	close(release)

	if got, want := <-runs, []string{"a", "b"}; !slices.Equal(got, want) {
		t.Fatalf("manifests reconciled by the run after waking b, a, b = %v, want %v", got, want)
	}
}

func TestTickRunsThePendingWatcherForEveryManifest(t *testing.T) {
	s := &Service{done: make(chan struct{}), wake: &pendingWakes{names: make(chan string, pendingWakesCapacity)}}
	runs := make(chan []string, 16)
	go runOnTickOrWake(s.done, s.wake, 50*time.Millisecond, time.Hour, func(woken []string) { runs <- woken })
	t.Cleanup(func() { close(s.done) })

	if got := <-runs; got != nil {
		t.Fatalf("manifests the tick restricts the run to = %v, want none, as it reconciles every manifest", got)
	}
}

func TestBufferResultsWakeThePendingWatcherOnlyForPendingManifests(t *testing.T) {
	for state, want := range map[manifest.State]string{manifest.Pending: "manifest", manifest.Scheduled: ""} {
		if got := bufferResultWakes(t, state); got != want {
			t.Fatalf("manifest woken by a buffer result of a %s manifest = %q, want %q", state, got, want)
		}
	}
}

// watchWithoutTick runs the Pending watcher loop with an hourly tick, so that only wakes run
// it, and returns the service and a channel receiving the woken manifests of each run.
func watchWithoutTick(t *testing.T) (*Service, <-chan []string) {
	t.Helper()
	s := &Service{done: make(chan struct{}), wake: &pendingWakes{names: make(chan string, pendingWakesCapacity)}}
	runs := make(chan []string, 16)
	go runOnTickOrWake(s.done, s.wake, time.Hour, 50*time.Millisecond, func(woken []string) { runs <- woken })
	t.Cleanup(func() { close(s.done) })
	return s, runs
}

// watchHeldRuns runs the Pending watcher loop with an hourly tick and returns the service, a
// channel receiving the woken manifests as each run starts, and a channel whose closing lets runs finish.
func watchHeldRuns(t *testing.T) (*Service, <-chan []string, chan<- struct{}) {
	t.Helper()
	s := &Service{done: make(chan struct{}), wake: &pendingWakes{names: make(chan string, pendingWakesCapacity)}}
	runs, release := make(chan []string, 16), make(chan struct{})
	go runOnTickOrWake(s.done, s.wake, time.Hour, 50*time.Millisecond, func(woken []string) {
		runs <- woken
		select {
		case <-release:
		case <-s.done:
		}
	})
	t.Cleanup(func() { close(s.done) })
	return s, runs, release
}

// runsWithin returns how many runs happen within d.
func runsWithin(runs <-chan []string, d time.Duration) int {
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
// and returns the manifest it woke the Pending watcher for, if any.
func bufferResultWakes(t *testing.T, state manifest.State) string {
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

	st := storeWithCluster(t, cluster)
	im, err := st.GetConfig(ctx, "manifest")
	if err != nil {
		t.Fatalf("get config: %v", err)
	}
	if state != manifest.Pending {
		im.Manifest.State = state.String()
		if err := st.UpdateConfig(ctx, im); err != nil {
			t.Fatalf("move config to %s: %v", state, err)
		}
	}

	var woken string
	stores := Stores{store: st, wake: func(name string) { woken = name }}
	work := Work{
		InputManifest: "manifest",
		Cluster:       "sim",
		TaskID:        "infra-task",
		Stage:         store.Terraformer,
		Result:        &spec.TaskResult{Error: &spec.TaskResult_Error{Kind: spec.TaskResult_Error_FATAL, Description: "simulated failure"}},
	}
	if !processNodePoolBufferTask(ctx, zerolog.Nop(), im, im.Clusters["sim"], stores, work) {
		t.Fatalf("result of the buffer task of a %s manifest was not acknowledged", state)
	}
	return woken
}

func TestUpsertAndReopenWakeThePendingWatcherOnlyForTheManifest(t *testing.T) {
	const applied, edited = "name: manifest\n", "name: manifest\nkubernetes: {}\n"
	s := serviceWithDoneManifest(t, applied, edited)

	upsertManifest(t, s, applied)
	stateAfterIdleWatch(t, s)

	if got, want := wokenManifests(s), []string{"manifest"}; !slices.Equal(got, want) {
		t.Fatalf("manifests woken by the upsert and the reopening = %v, want %v", got, want)
	}
}

func TestWokenRunReconcilesOnlyTheWokenManifests(t *testing.T) {
	s := serviceWithPendingManifests(t, "woken", "other")

	if err := s.WatchForPendingDocuments(context.Background(), "woken"); err != nil {
		t.Fatalf("watch Pending manifests: %v", err)
	}

	for name, want := range map[string]string{"woken": manifest.Scheduled.String(), "other": manifest.Pending.String()} {
		if got := manifestState(t, s, name); got != want {
			t.Fatalf("state of manifest %q after a run woken for manifest woken = %q, want %q", name, got, want)
		}
	}
}

// serviceWithPendingManifests returns a service storing a Pending manifest without clusters for each name.
func serviceWithPendingManifests(t *testing.T, names ...string) *Service {
	t.Helper()
	st := store.NewInMemoryStore()
	for _, name := range names {
		raw := "name: " + name + "\n"
		cfg := &store.Config{Name: name, Manifest: store.Manifest{Raw: raw, Checksum: hash.Digest(raw), State: manifest.Pending.String()}}
		if err := st.CreateConfig(context.Background(), cfg); err != nil {
			t.Fatalf("create config %q: %v", name, err)
		}
	}
	return &Service{store: st, wake: &pendingWakes{names: make(chan string, pendingWakesCapacity)}}
}

func manifestState(t *testing.T, s *Service, name string) string {
	t.Helper()
	cfg, err := s.store.GetConfig(context.Background(), name)
	if err != nil {
		t.Fatalf("get config %q: %v", name, err)
	}
	return cfg.Manifest.State
}

func TestWakesOfAFullQueueAreLeftToTheTick(t *testing.T) {
	s := &Service{wake: &pendingWakes{names: make(chan string, 1)}}

	s.wake.add("first")
	s.wake.add("dropped")

	if got, want := wokenManifests(s), []string{"first"}; !slices.Equal(got, want) {
		t.Fatalf("manifests woken after waking first and dropped into a queue of one = %v, want %v", got, want)
	}
}

// wokenManifests returns the manifests waiting to be reconciled by the Pending watcher.
func wokenManifests(s *Service) []string {
	select {
	case name := <-s.wake.names:
		return s.wake.takeWith(name)
	default:
		return nil
	}
}

func TestWakesDoNotPostponeTheTick(t *testing.T) {
	s := &Service{done: make(chan struct{}), wake: &pendingWakes{names: make(chan string, pendingWakesCapacity)}}
	sweeps := make(chan struct{}, 64)
	go runOnTickOrWake(s.done, s.wake, 200*time.Millisecond, 10*time.Millisecond, func(woken []string) {
		if woken == nil {
			sweeps <- struct{}{}
		}
	})
	t.Cleanup(func() { close(s.done) })

	if got := sweepsWhileWaking(s, sweeps, 50*time.Millisecond, time.Second); got < 3 {
		t.Fatalf("runs for every manifest within 1s of a 200ms tick, woken every 50ms = %d, want at least 3", got)
	}
}

// sweepsWhileWaking wakes manifest busy every interval for d and returns how many runs for every manifest happened.
func sweepsWhileWaking(s *Service, sweeps <-chan struct{}, interval, d time.Duration) int {
	wakes := time.NewTicker(interval)
	defer wakes.Stop()
	deadline := time.After(d)
	var n int
	for {
		select {
		case <-wakes.C:
			s.wake.add("busy")
		case <-sweeps:
			n++
		case <-deadline:
			return n
		}
	}
}
