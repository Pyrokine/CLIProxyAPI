package config

import "testing"

func TestMatchModelPattern(t *testing.T) {
	for _, tc := range []struct {
		pattern, model string
		want           bool
	}{
		{"*", "", false}, {"", "model", false}, {"*", "model", true},
		{"prefix**mid*end", "prefix-mid-1-end", true}, {"a*b*c", "acb", false},
		{"aa*aa", "aaa", false}, {"aa*aa", "aaaa", true}, {"a*b*bc", "abc", false},
		{"ab", "abc", false}, {"a?c", "abc", false}, {"a?c", "a?c", true},
	} {
		if got := MatchModelPattern(tc.pattern, tc.model); got != tc.want {
			t.Errorf("MatchModelPattern(%q, %q) = %t, want %t", tc.pattern, tc.model, got, tc.want)
		}
	}
}

func TestAPIKeyBlocksModel(t *testing.T) {
	cfg := &SDKConfig{
		APIKeyRules: map[string]APIKeyRule{
			"sk-test":  {BlockedModels: []string{"claude-opus-*", "models/gemini-2.5-pro", "gpt-5.5"}},
			"sk-alias": {BlockedModels: []string{"gpt-5.2"}},
		},
		ModelCatalog: ModelCatalogConfig{Models: []ModelCatalogModel{{Name: "gpt-5.2", Aliases: []string{"py-gpt"}}}},
	}

	for _, model := range []string{"claude-opus-4-7", "models/gemini-2.5-pro", "gpt-5.5(8192)"} {
		if !cfg.APIKeyBlocksModel("sk-test", model) {
			t.Fatalf("expected %q to be blocked", model)
		}
	}
	if cfg.APIKeyBlocksModel("sk-test", "claude-sonnet-4-6") {
		t.Fatal("expected claude-sonnet-4-6 to be allowed")
	}
	if !cfg.APIKeyBlocksModel("sk-alias", "py-gpt") {
		t.Fatal("expected canonical block to apply to model alias")
	}
	if cfg.APIKeyBlocksModel("sk-other", "claude-opus-4-7") {
		t.Fatal("expected key without rules to be allowed")
	}
}

func TestModelCatalogModelEnabled(t *testing.T) {
	enabled := true
	disabled := false
	cfg := &SDKConfig{
		ModelCatalog: ModelCatalogConfig{
			Models: []ModelCatalogModel{
				{Name: "models/gemini-2.5-pro", Enabled: &disabled},
				{Name: "claude-sonnet-4-6", Enabled: &enabled},
			},
		},
	}

	if cfg.ModelCatalogModelEnabled("gemini-2.5-pro") {
		t.Fatal("expected resource-prefixed disabled catalog entry to block bare model name")
	}
	if cfg.ModelCatalogModelEnabled("gemini-2.5-pro(8192)") {
		t.Fatal("expected disabled catalog entry to block suffixed model name")
	}
	if !cfg.ModelCatalogModelEnabled("claude-sonnet-4-6") {
		t.Fatal("expected explicitly enabled model to remain enabled")
	}
	if !cfg.ModelCatalogModelEnabled("gpt-5.5") {
		t.Fatal("expected missing catalog entry to default to enabled")
	}

	SetRuntimeModelCatalog([]ModelCatalogModel{{Name: "gpt-5.2", Aliases: []string{"py-gpt"}, Enabled: &disabled}})
	t.Cleanup(func() { runtimeModelCatalog.Store(runtimeModelCatalogSnapshot{}) })
	if cfg.ModelCatalogModelEnabled("gpt-5.2(8192)") {
		t.Fatal("expected runtime catalog snapshot to block suffixed disabled model name")
	}
	if cfg.ModelCatalogModelEnabled("py-gpt") {
		t.Fatal("expected runtime catalog snapshot to block disabled model alias")
	}
}

func TestPruneGloballyExcludedAPIKeyRulesPreservesSDKPolicy(t *testing.T) {
	cfg := &Config{
		APIKeyRules: map[string]APIKeyRule{
			"fixture-key": {BlockedModels: []string{"claude-opus-4-7"}},
		},
		OAuthExcludedModels: map[string][]string{"claude": {"claude-opus-*"}},
	}

	cfg.PruneGloballyExcludedAPIKeyRules()

	if !cfg.APIKeyBlocksModel("fixture-key", "claude-opus-4-7") {
		t.Fatal("provider exclusion changed the caller's model restrictions")
	}
}
