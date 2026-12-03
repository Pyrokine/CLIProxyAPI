package cliproxy

import (
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
)

func TestConfigUpdateRejectsStaleSynthesizedModelBinding(t *testing.T) {
	row := func(model string) config.CodexKey {
		return config.CodexKey{
			APIKey: "synthetic-key", BaseURL: "https://example.invalid/v1",
			Models: []config.CodexModel{{Name: model}},
		}
	}
	cfg := &config.Config{CodexKey: []config.CodexKey{row("original"), row("retained")}}
	next := &config.Config{CodexKey: []config.CodexKey{cfg.CodexKey[1], row("replacement")}}
	svc := newModelRefreshTestService(t, cfg)
	models := GlobalModelRegistry()
	synthesize := func(cfg *config.Config) []*coreauth.Auth {
		t.Helper()
		auths, err := synthesizeServiceConfigAPIKeyAuths(cfg)
		if err != nil {
			t.Fatal(err)
		}
		for _, auth := range auths {
			t.Cleanup(func() { models.UnregisterClient(auth.ID) })
		}
		return auths
	}
	original, current := synthesize(cfg), synthesize(next)
	if err := svc.registerConfigAPIKeyAuths(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
	svc.reprojectModelsForCurrentAuths()
	if !models.ClientSupportsModel(original[0].ID, "original") {
		t.Fatal("initial configuration did not register its model")
	}
	if err := svc.applyConfigUpdateRuntime(t.Context(), next); err != nil {
		t.Fatal(err)
	}
	if _, ok := svc.coreManager.GetByID(original[0].ID); !ok {
		t.Fatal("test must observe the old auth before the watcher deletes it")
	}
	if got := models.GetModelsForClient(original[0].ID); len(got) != 0 {
		t.Fatal("removed auth retained models after its config index was reused")
	}
	if current[0].ID != original[1].ID || !models.ClientSupportsModel(original[1].ID, "retained") ||
		models.ClientSupportsModel(original[1].ID, "replacement") {
		t.Fatal("reordered auth did not retain only its own model binding")
	}
	if !models.ClientSupportsModel(current[1].ID, "replacement") {
		t.Fatal("replacement auth did not register its model")
	}

	lateUpdate := AuthUpdate{Action: AuthUpdateActionModify, Auth: original[1]}
	if err := svc.handleAuthUpdate(t.Context(), lateUpdate); err != nil {
		t.Fatal(err)
	}
	retained, ok := svc.coreManager.GetByID(original[1].ID)
	if !ok || retained.Attributes[coreauth.AttributeConfigIndex] != "0" ||
		!models.ClientSupportsModel(original[1].ID, "retained") {
		t.Fatal("late watcher update displaced the current binding")
	}

	legacy := &coreauth.Auth{
		ID: "external-config-index", Provider: "codex", Attributes: map[string]string{
			coreauth.AttributeSource:      coreauth.AuthSourceConfig,
			coreauth.AttributeAuthKind:    coreauth.AuthKindAPIKey,
			coreauth.AttributeConfigIndex: "1",
			coreauth.AttributeAPIKey:      "external-key",
			"base_url":                    "https://external.example.invalid/v1",
		},
	}
	t.Cleanup(func() { models.UnregisterClient(legacy.ID) })
	svc.registerModelsForAuth(legacy)
	if models.ClientSupportsModel(legacy.ID, "replacement") {
		t.Fatal("SDK-provided auth with mismatched credentials inherited the indexed model")
	}

	delete(legacy.Attributes, coreauth.AttributeAPIKey)
	delete(legacy.Attributes, "base_url")
	svc.registerModelsForAuth(legacy)
	if !models.ClientSupportsModel(legacy.ID, "replacement") {
		t.Fatal("index-only SDK-provided auth did not receive its indexed model")
	}

	if err := svc.applyConfigUpdateRuntime(t.Context(), &config.Config{}); err != nil {
		t.Fatal(err)
	}
	for _, auth := range current {
		if len(models.GetModelsForClient(auth.ID)) != 0 {
			t.Fatal("removing all config rows left a synthesized model registered")
		}
	}
}
