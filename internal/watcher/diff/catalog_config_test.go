package diff

import (
	"strings"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
)

func TestBuildConfigChangeDetailsAdoptedCatalogAndTTLFields(t *testing.T) {
	old := &config.Config{ClaudeKey: []config.ClaudeKey{{Cloak: &config.CloakConfig{CacheTTL: "1h"}}}}
	next := &config.Config{
		ModelsCatalogSource:      "https://example.invalid/catalog?token=synthetic-private",
		CodexModelsCatalogSource: "/tmp/codex.json", DevinModelsCatalogSource: "/tmp/devin.json",
		Claude: config.ClaudeConfig{CloakCacheTTL: "5m"}, Devin: config.DevinConfig{ModelLevelCooling: true},
		ClaudeKey: []config.ClaudeKey{{Cloak: &config.CloakConfig{CacheTTL: "5m"}}},
	}
	next.Routing.SessionAffinityRebindOnModels = []string{"gpt-*", "001"}
	changes := strings.Join(BuildConfigChangeDetails(old, next), "\n")
	for _, field := range []string{
		"models-catalog-source", "codex-models-catalog-source", "devin-models-catalog-source", "claude.cloak-cache-ttl",
		"claude[0].cloak.cache-ttl", "devin.model-level-cooling", "routing.session-affinity-rebind-on-models",
	} {
		if !strings.Contains(changes, field) {
			t.Fatalf("missing change %s: %s", field, changes)
		}
	}
	if strings.Contains(changes, "synthetic-private") {
		t.Fatal("catalog source credentials appeared in change details")
	}
	empty := *old
	empty.Routing.SessionAffinityRebindOnModels = []string{}
	if changes := strings.Join(BuildConfigChangeDetails(old, &empty), "\n"); strings.Contains(
		changes, "session-affinity-rebind-on-models",
	) {
		t.Fatal("empty routing list produced a false change")
	}
}
