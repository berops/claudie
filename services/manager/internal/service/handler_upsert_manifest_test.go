package service

import (
	"context"
	"testing"

	"github.com/berops/claudie/api/manifest"
	"github.com/berops/claudie/internal/hash"
	"github.com/berops/claudie/proto/pb"
	"github.com/berops/claudie/proto/pb/spec"
	"github.com/berops/claudie/services/manager/internal/store"
)

func TestRestoringTheLastAppliedManifestReopensIt(t *testing.T) {
	const applied, edited = "name: manifest\n", "name: manifest\nkubernetes: {}\n"
	s := serviceWithDoneManifest(t, applied, edited)

	upsertManifest(t, s, applied)

	if got := stateAfterIdleWatch(t, s); got != manifest.Pending.String() {
		t.Fatalf("state of a Done manifest restored to the content applied last = %q, want %q", got, manifest.Pending)
	}
}

// serviceWithDoneManifest returns a service storing a Done manifest named "manifest" with the
// edited content, whose content applied last is the passed in one.
func serviceWithDoneManifest(t *testing.T, applied, edited string) *Service {
	t.Helper()
	ctx := context.Background()
	st := store.NewInMemoryStore()
	if err := st.CreateConfig(ctx, &store.Config{Name: "manifest", Manifest: store.Manifest{Raw: edited}}); err != nil {
		t.Fatalf("create config: %v", err)
	}
	cfg, err := st.GetConfig(ctx, "manifest")
	if err != nil {
		t.Fatalf("get config: %v", err)
	}
	cfg.Manifest.Checksum = hash.Digest(edited)
	cfg.Manifest.LastAppliedChecksum = hash.Digest(applied)
	cfg.Manifest.State = manifest.Done.String()
	if err := st.UpdateConfig(ctx, cfg); err != nil {
		t.Fatalf("move config to Done: %v", err)
	}
	return &Service{store: st, wake: &pendingWakes{names: make(chan string, pendingWakesCapacity)}}
}

// upsertManifest stores the passed in content as the manifest named "manifest".
func upsertManifest(t *testing.T, s *Service, raw string) {
	t.Helper()
	req := &pb.UpsertManifestRequest{Name: "manifest", Manifest: &spec.Manifest{Raw: raw}}
	if _, err := s.UpsertManifest(context.Background(), req); err != nil {
		t.Fatalf("upsert manifest: %v", err)
	}
}

// stateAfterIdleWatch runs the Done/Error watcher once and returns the state of the manifest
// named "manifest".
func stateAfterIdleWatch(t *testing.T, s *Service) string {
	t.Helper()
	ctx := context.Background()
	if err := s.WatchForDoneOrErrorDocuments(ctx); err != nil {
		t.Fatalf("watch Done and Error manifests: %v", err)
	}
	cfg, err := s.store.GetConfig(ctx, "manifest")
	if err != nil {
		t.Fatalf("get config: %v", err)
	}
	return cfg.Manifest.State
}
