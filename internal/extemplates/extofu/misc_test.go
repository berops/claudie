package extofu

import (
	"strings"
	"testing"

	"github.com/berops/claudie/proto/pb/spec"
)

func TestDownloadRetriesCloneAfterFailedClone(t *testing.T) {
	provider := &spec.Provider{
		SpecName:          "unreachable",
		CloudProviderName: "hetzner",
		Templates: &spec.TemplateRepository{
			Endpoint: &spec.TemplateRepository_Endpoint{
				Url:      "127.0.0.1:1/berops/claudie-config",
				Protocol: spec.TemplateRepository_Endpoint_PROTOCOL_HTTPS,
			},
			CommitHash: "42e963e4bcaa5cbf7ce3330c1b7a21ebaa30f79b",
			Paths:      &spec.TemplateRepository_TemplatePaths{Terraformer: "templates/terraformer"},
		},
	}
	downloadInto := t.TempDir()

	if err := Download(downloadInto, provider); err == nil || !strings.Contains(err.Error(), "failed to clone") {
		t.Fatalf("first Download of unreachable repository: got error %v, want a clone failure", err)
	}

	err := Download(downloadInto, provider)
	if err == nil || !strings.Contains(err.Error(), "failed to clone") {
		t.Fatalf("second Download after a failed clone: got error %v, want another clone attempt failing with \"failed to clone\"", err)
	}
}
