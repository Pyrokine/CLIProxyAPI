package diff

import (
	"slices"
	"strings"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
)

func TestVertexOpenAPIConfigDiffPreservesExplicitValues(t *testing.T) {
	from := &config.Config{
		VertexCompatAPIKey: []config.VertexCompatKey{
			{
				APIKey: "fixture-key", Models: []config.VertexCompatModel{{Name: "fixture", Alias: "model"}},
			},
		},
	}
	previous := summarizeVertexModels(from.VertexCompatAPIKey[0].Models).hash
	for _, value := range []bool{false, true} {
		target, err := config.Clone(from)
		if err != nil {
			t.Fatal(err)
		}
		entry := &target.VertexCompatAPIKey[0]
		entry.OpenAPI = &value
		entry.OpenAPILocation = "fixture-region"
		if value {
			entry.OpenAPILocation += "-alternate"
		}
		entry.Models[0].OpenAPI = &value
		if summarizeVertexModels(entry.Models).hash == previous {
			t.Fatal("model OpenAPI override did not change the model summary")
		}
		changes := BuildConfigChangeDetails(from, target)
		for _, prefix := range []string{"vertex[0].openapi:", "vertex[0].openapi-location:", "vertex[0].models:"} {
			if !slices.ContainsFunc(changes, func(line string) bool { return strings.HasPrefix(line, prefix) }) {
				t.Fatalf("missing %s in config changes: %v", prefix, changes)
			}
		}
		if slices.ContainsFunc(
			changes, func(line string) bool {
				return strings.Contains(line, "fixture-key") || strings.Contains(line, "fixture-region")
			},
		) {
			t.Fatal("configuration comparison published a raw credential or location")
		}
		from = target
		previous = summarizeVertexModels(entry.Models).hash
	}
}
