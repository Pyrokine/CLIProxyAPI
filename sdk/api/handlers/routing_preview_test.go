package handlers

import (
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	"github.com/gin-gonic/gin"
)

func TestAPIKeyRouteListUsesExecutionPolicyAndAllowedCapacity(t *testing.T) {
	const (
		model  = "test-shared-model-preview"
		source = "test-client-model-preview"
		key    = "synthetic-preview-key"
	)
	reg := registry.GetGlobalRegistry()
	for _, channel := range []struct {
		name            string
		context, output int
	}{{"tall", 128000, 8192}, {"short", 32000, 4096}} {
		id := t.Name() + channel.name
		reg.RegisterClient(
			id, "openai-compatible-"+channel.name, []*registry.ModelInfo{
				{
					ID: model, ContextLength: channel.context, MaxCompletionTokens: channel.output,
					OwnedBy:             channel.name,
					SupportedParameters: []string{"temperature"},
					Thinking:            &registry.ThinkingSupport{Levels: []string{"high"}},
				},
			},
		)
		t.Cleanup(func() { reg.UnregisterClient(id) })
	}
	registerAPIKeyPolicyModel(t, t.Name()+"other", "other", "test-forbidden-model-preview")
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx.Set("apiKey", key)
	cfg := &config.SDKConfig{APIKeyRules: map[string]config.APIKeyRule{}}
	h := NewBaseAPIHandlers(cfg, nil)
	store := &apiKeyPolicyStoreStub{}
	h.SetAPIKeyPolicyStore(store)
	for _, tc := range []struct {
		name                          string
		providers, canonical, blocked []string
		reason                        string
		want                          int
	}{
		{"both", nil, []string{model}, nil, "", 32000},
		{"named", []string{"Tall"}, []string{model}, nil, "", 128000},
		{"exact provider", []string{"openai-compatible-tall"}, nil, nil, "", 128000},
		{"missing provider", []string{"other"}, nil, nil, "provider_not_allowed", 0},
		{"canonical denied", nil, []string{source}, nil, "model_not_allowed", 0},
		{"source blocked", nil, nil, []string{source}, "model_blocked", 0},
		{"target blocked", nil, nil, []string{model}, "model_blocked", 0},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				cfg.APIKeyRules[key] = config.APIKeyRule{
					Providers: tc.providers, CanonicalModels: tc.canonical, BlockedModels: tc.blocked,
					ModelMappings: map[string]string{source: model},
				}
				preview := h.PreviewAPIKeyRoute(key, "openai", source, false)
				_, providers, target, _, err := h.prepareAPIKeyExecution(
					apiKeyPolicyContext(key, t.Name()), "openai", source, false, t.Name(),
				)
				if preview.Reason != tc.reason || (err == nil) != (tc.want > 0) ||
					!slices.Equal(preview.Providers, providers) || err == nil && target != preview.Model {
					t.Fatalf("preview = %+v, execution = %s %v %v", preview, target, providers, err)
				}
				for _, format := range []string{"openai", "claude", "gemini"} {
					models := h.FilterModelsForCurrentAPIKey(ctx, reg.GetAvailableModels(format))
					found := false
					for _, entry := range models {
						name := modelNameFromMap(entry)
						if tc.name == "named" && name == "test-forbidden-model-preview" {
							t.Fatal("unrelated model escaped")
						}
						if name != source {
							continue
						}
						found = true
						field := map[string]string{
							"openai": "context_length", "claude": "max_input_tokens", "gemini": "inputTokenLimit",
						}[format]
						if entry[field] != tc.want {
							t.Fatalf("%s: %+v", format, entry)
						}
						if format == "openai" && (entry["thinking"] == nil || entry["supported_parameters"] == nil ||
							tc.want == 128000 &&
								(entry["owned_by"] != "tall" || entry["max_completion_tokens"] != 8192)) {
							t.Fatalf("lost route metadata: %+v", entry)
						}
					}
					if found != (tc.want > 0) {
						t.Fatalf("%s list = %+v", format, models)
					}
				}
			},
		)
	}
	if _, calls, _ := store.snapshot(); calls != 0 {
		t.Fatalf("preview reserved %d times", calls)
	}
}

func TestAPIKeyRouteListRequiresAllowedLongContextCandidate(t *testing.T) {
	const model, alias, key = "preview-long-context", "mapped-long-context", "fixture"
	reg := registry.GetGlobalRegistry()
	for provider, limit := range map[string]int{"long-channel": 1000000, "short-channel": 32000} {
		id := t.Name() + provider
		reg.RegisterClient(id, provider, []*registry.ModelInfo{{ID: model, ContextLength: limit, OwnedBy: provider}})
		t.Cleanup(func() { reg.UnregisterClient(id) })
	}
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx.Set("apiKey", key)
	for _, restricted := range []bool{false, true} {
		rule := config.APIKeyRule{ModelMappings: map[string]string{alias: model + "[1m]"}}
		if restricted {
			rule.Providers = []string{"short-channel"}
		}
		h := NewBaseAPIHandlers(&config.SDKConfig{APIKeyRules: map[string]config.APIKeyRule{key: rule}}, nil)
		got := h.FilterModelsForCurrentAPIKey(ctx, reg.GetAvailableModels("openai"))
		found := false
		for _, row := range got {
			if row["id"] == alias {
				found = true
				if row["context_length"] != 1000000 || row["owned_by"] == "short-channel" {
					t.Fatal(row)
				}
			}
		}
		if found == restricted {
			t.Fatalf("restricted=%v: %+v", restricted, got)
		}
	}
}
