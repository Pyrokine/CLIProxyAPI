package models

import (
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
)

func TestCodexUpstreamTemplatesNeverAdvertiseDecisions(t *testing.T) {
	original, revision := registry.GetCodexClientModelsSnapshot()
	t.Cleanup(
		func() {
			if _, _, err := loadCodexClientModelTemplatesSnapshot(original, revision); err != nil {
				t.Error(err)
			}
		},
	)
	for i, raw := range []string{
		`{"models":[{"slug":"gpt-fixture","supports_decisions":true},{"slug":"another","supports_decisions":false}]}`,
		`{"models":[{"slug":"gpt-fixture","supports_decisions":false}]}`,
	} {
		templates, fallback, err := loadCodexClientModelTemplatesSnapshot([]byte(raw), revision+100+uint64(i))
		if err != nil {
			t.Fatal(err)
		}
		for slug, model := range templates {
			if _, exists := model["supports_decisions"]; exists {
				t.Fatalf("%s advertised Decisions", slug)
			}
		}
		if _, exists := fallback["supports_decisions"]; exists {
			t.Fatal("fallback advertised Decisions")
		}
	}
}
