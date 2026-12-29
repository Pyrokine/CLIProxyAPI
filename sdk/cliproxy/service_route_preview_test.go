package cliproxy

import (
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
)

func TestRoutingPreviewPreservesAliasPoolExecutionLimits(t *testing.T) {
	const alias = "shared-context-alias"
	cfg := &config.Config{
		OpenAICompatibility: []config.OpenAICompatibility{
			{
				Name: "named-preview", Models: []config.OpenAICompatibilityModel{
					{Name: "upstream-a", Alias: alias, MaxContextLength: 1000000},
					{Name: "upstream-b", Alias: alias, MaxContextLength: 32000},
				},
			},
		},
	}
	a := &coreauth.Auth{
		ID: t.Name(), Provider: "openai-compatible-named-preview", Prefix: "team",
		Attributes: map[string]string{
			"compat_name": "named-preview", "provider_key": "openai-compatible-named-preview",
			"auth_kind": "apikey", "source": "config:named-preview",
		},
	}
	s := &Service{cfg: cfg}
	reg := registry.GetGlobalRegistry()
	t.Cleanup(func() { reg.UnregisterClient(a.ID) })
	s.registerModelsForAuthWithConfig(a, cfg)
	for _, name := range []string{alias, "team/" + alias} {
		info := reg.GetModelInfoForClient(a.ID, name)
		if info == nil || info.MaxContextLength != 1000000 || len(info.AliasTargets) != 2 {
			t.Fatalf("execution metadata: %+v", info)
		}
		entry := reg.ModelForProviders(name, "openai", []string{a.Provider}, 0)
		if entry["context_length"] != 32000 || entry["max_context_length"] != 32000 {
			t.Fatal(entry)
		}
		long := reg.ModelForProviders(name, "openai", []string{a.Provider}, 1_000_000)
		if long["context_length"] != 1_000_000 || long["max_context_length"] != 1_000_000 {
			t.Fatalf("explicit context was reduced to the ordinary alias: %+v", long)
		}
	}
	cfg.OpenAICompatibility[0].Models[1].MaxContextLength = 0
	s.registerModelsForAuthWithConfig(a, cfg)
	entry := reg.ModelForProviders(alias, "openai", []string{a.Provider}, 0)
	if entry == nil || entry["context_length"] != nil || entry["max_context_length"] != nil {
		t.Fatalf("invented capacity for an unknown route: %+v", entry)
	}
}
