package cluster_builder

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rs/zerolog"
	"golang.org/x/sync/semaphore"
)

// networkFailingFirstCreate is common infrastructure whose first create fails after the object exists,
// leaving it tainted, as a cloud resource whose create times out waiting after it got its ID.
const networkFailingFirstCreate = `resource "terraform_data" "network" {
  input = "us-east-1"
  provisioner "local-exec" {
    command = "test -e attempted || { touch attempted; exit 1; }"
  }
}
`

// localBackendOverride replaces the S3 backend the builder renders with a local state file.
const localBackendOverride = `terraform {
  backend "local" {
    path = "common.tfstate"
  }
}
`

func TestReconcileCommonNoReplaceRecoversFromATaintedCreate(t *testing.T) {
	if _, err := exec.LookPath("tofu"); err != nil {
		t.Skip("tofu not installed")
	}
	t.Chdir(t.TempDir())
	builder := commonOnlyBuilder(t, networkFailingFirstCreate)

	if _, err := builder.ReconcileCommonNoReplace(); err == nil {
		t.Fatal("first reconcile succeeded, want the create of the network to fail and leave it tainted")
	}
	if got := taintedObjectsOf(t, builder); got != 1 {
		t.Fatalf("tainted objects in the state after the failed create = %d, want 1", got)
	}

	if _, err := builder.ReconcileCommonNoReplace(); err != nil {
		t.Fatalf("reconcile after the failed create: got %v, want the tainted network replaced", err)
	}
}

// commonOnlyBuilder returns a builder whose common infrastructure is the passed in config, kept in a local state.
func commonOnlyBuilder(t *testing.T, config string) *ClusterBuilder {
	t.Helper()
	dir, err := filepath.Abs("common-networking")
	if err != nil {
		t.Fatalf("networking directory: %v", err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("create networking directory: %v", err)
	}
	for name, content := range map[string]string{"network.tf": config, "backend_override.tf": localBackendOverride} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}

	builder := &ClusterBuilder{ClusterId: "tainted-abcdefg", InputManifest: "tainted", SpawnProcessLimit: semaphore.NewWeighted(1)}
	builder.inner.log = zerolog.Nop()
	builder.inner.networkingDir = dir
	return builder
}

// taintedObjectsOf returns the number of tainted objects in the local state of the common infrastructure.
func taintedObjectsOf(t *testing.T, builder *ClusterBuilder) int {
	t.Helper()
	state, err := os.ReadFile(filepath.Join(builder.inner.networkingDir, "common.tfstate"))
	if err != nil {
		t.Fatalf("read the state: %v", err)
	}
	return strings.Count(string(state), `"status": "tainted"`)
}
