package cluster_builder

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// networkWithFar is common infrastructure of two regions, whose network is replaced once its trigger changes.
const networkWithFar = `resource "terraform_data" "network" {
  triggers_replace = "%s"
}
resource "terraform_data" "far" {
  input = "us-east-1"
}
`

// networkOnly is the common infrastructure once the region far is removed.
const networkOnly = `resource "terraform_data" "network" {
  triggers_replace = "%s"
}
`

// networkWithDependentFar is common infrastructure whose region far is built on the network.
const networkWithDependentFar = `resource "terraform_data" "network" {
  triggers_replace = "%s"
}
resource "terraform_data" "far" {
  input = terraform_data.network.id
}
`

func TestReconcileCommonNoReplaceLeavesAPendingReplacementOfAnotherObject(t *testing.T) {
	if _, err := exec.LookPath("tofu"); err != nil {
		t.Skip("tofu not installed")
	}

	for _, tc := range []struct {
		name          string
		before, after string
		wantFar       bool
	}{
		{name: "region removed", before: networkWithFar, after: networkOnly, wantFar: false},
		{name: "region added", before: networkOnly, after: networkWithFar, wantFar: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			builder := commonOnlyBuilder(t, fmt.Sprintf(tc.before, "v1"))
			if _, err := builder.ReconcileCommonNoReplace(); err != nil {
				t.Fatalf("reconcile of the initial common infrastructure: %v", err)
			}
			network := commonResourceIDs(t, builder)["network"]

			// The changed trigger stands for a replacement no nodepool change asked for, such as drift.
			builder = commonOnlyBuilder(t, fmt.Sprintf(tc.after, "v2"))
			if _, err := builder.ReconcileCommonNoReplace(); err != nil {
				t.Fatalf("reconcile with a pending replacement of the network: got %v, want the region changed", err)
			}

			ids := commonResourceIDs(t, builder)
			if got := ids["network"]; got != network {
				t.Fatalf("id of the network after the reconcile = %q, want it unchanged %q", got, network)
			}
			if _, got := ids["far"]; got != tc.wantFar {
				t.Fatalf("region far in the state after the reconcile = %v, want %v", got, tc.wantFar)
			}
		})
	}
}

func TestReconcileCommonNoReplaceRefusesAChangeThatNeedsTheReplacement(t *testing.T) {
	if _, err := exec.LookPath("tofu"); err != nil {
		t.Skip("tofu not installed")
	}
	t.Chdir(t.TempDir())
	builder := commonOnlyBuilder(t, fmt.Sprintf(networkOnly, "v1"))
	if _, err := builder.ReconcileCommonNoReplace(); err != nil {
		t.Fatalf("reconcile of the initial common infrastructure: %v", err)
	}

	builder = commonOnlyBuilder(t, fmt.Sprintf(networkWithDependentFar, "v2"))
	if _, err := builder.ReconcileCommonNoReplace(); err == nil {
		t.Fatal("reconcile adding a region built on the replaced network succeeded, want it refused")
	}
	if _, got := commonResourceIDs(t, builder)["far"]; got {
		t.Fatal("region far in the state after the refused reconcile, want it not created")
	}
}

// commonResourceIDs returns the id of each resource in the local state of the common infrastructure, by name.
func commonResourceIDs(t *testing.T, builder *ClusterBuilder) map[string]string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(builder.inner.networkingDir, "common.tfstate"))
	if err != nil {
		t.Fatalf("read the state: %v", err)
	}
	var state struct {
		Resources []struct {
			Name      string `json:"name"`
			Instances []struct {
				Attributes struct {
					ID string `json:"id"`
				} `json:"attributes"`
			} `json:"instances"`
		} `json:"resources"`
	}
	if err := json.Unmarshal(raw, &state); err != nil {
		t.Fatalf("decode the state: %v", err)
	}
	ids := make(map[string]string)
	for _, r := range state.Resources {
		for _, i := range r.Instances {
			ids[r.Name] = i.Attributes.ID
		}
	}
	return ids
}
