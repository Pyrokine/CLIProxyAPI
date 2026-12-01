package openai

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	codexmodels "github.com/Pyrokine/CLIProxyAPI/v6/internal/client/codex/models"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	runtimeexecutor "github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/api/handlers"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

func TestCodexClientModelsResponseDelegatesToBuilder(t *testing.T) {
	models := []map[string]any{{"id": "gpt-5.6-sol"}}
	got := CodexClientModelsResponse(models)
	want := codexmodels.BuildResponse(models, nil, false)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("response = %#v, want %#v", got, want)
	}
}

func TestCodexClientModelsResponseForClientDelegatesVersion(t *testing.T) {
	models := []map[string]any{{"id": "gpt-5.6-sol"}}
	got := CodexClientModelsResponseForClient(models, "0.143.9", true)
	want := codexmodels.BuildResponseForClient(models, nil, true, "0.143.9")
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("response = %#v, want %#v", got, want)
	}
}

func TestCodexClientModelsResponseWithCapabilitiesDelegates(t *testing.T) {
	models := []map[string]any{{"id": "gpt-5.6-sol"}}
	providersForModel := func(string) []string { return []string{"codex"} }
	webSearchCapabilityForModel := func(string) *bool {
		supported := true
		return &supported
	}
	got := codexClientModelsResponseWithCPACapabilities(
		models,
		providersForModel,
		webSearchCapabilityForModel,
		true,
		"cpa",
	)
	want := codexmodels.BuildResponseForClientWithCPACapabilities(
		models,
		providersForModel,
		webSearchCapabilityForModel,
		true,
		"cpa",
	)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("response = %#v, want %#v", got, want)
	}
}

func TestClaudeNativeToolSearchLocalCodexCatalog(t *testing.T) {
	const publicModel, nativeClaudeSearchModel = "fixture-native-order-search", "claude-sonnet-5-5"
	for _, tc := range []struct {
		name, model                   string
		on, compat, mixed, pool, want bool
	}{
		{name: "off", model: nativeClaudeSearchModel},
		{name: "alias to known wire model", model: nativeClaudeSearchModel, on: true, want: true},
		{name: "alias to legacy", model: "claude-sonnet-4-20250514", on: true},
		{name: "compatible", model: nativeClaudeSearchModel, on: true, compat: true},
		{name: "mixed", model: nativeClaudeSearchModel, on: true, mixed: true},
		{name: "mixed wire alias pool", model: nativeClaudeSearchModel, on: true, pool: true},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				models := []config.ClaudeModel{{Name: tc.model, Alias: publicModel, IsCompat: tc.compat}}
				if tc.pool {
					models = append(models, config.ClaudeModel{Name: "claude-sonnet-4-20250514", Alias: publicModel})
				}
				cfg := &config.Config{
					Claude:    config.ClaudeConfig{ToolSearch: tc.on},
					ClaudeKey: []config.ClaudeKey{{APIKey: "synthetic-catalog-key", Models: models}},
				}
				manager := cliproxyauth.NewManager(nil, nil, nil)
				manager.SetConfig(cfg)
				manager.RegisterExecutor(runtimeexecutor.NewClaudeExecutor(cfg))
				auth := &cliproxyauth.Auth{
					ID: t.Name(), Provider: "claude", Attributes: map[string]string{"api_key": "synthetic-catalog-key"},
				}
				catalog := registry.GetGlobalRegistry()
				catalog.RegisterClient(
					auth.ID, "claude",
					[]*registry.ModelInfo{{ID: publicModel, CatalogName: tc.model, IsCompat: tc.compat}},
				)
				t.Cleanup(func() { catalog.UnregisterClient(auth.ID) })
				if _, err := manager.Register(t.Context(), auth); err != nil {
					t.Fatal(err)
				}
				if tc.mixed {
					id := t.Name() + "/other"
					catalog.RegisterClient(id, "gemini", []*registry.ModelInfo{{ID: publicModel}})
					t.Cleanup(func() { catalog.UnregisterClient(id) })
				}
				handler := NewAPIHandler(handlers.NewBaseAPIHandlers(&cfg.SDKConfig, manager))
				response := httptest.NewRecorder()
				ctx, _ := gin.CreateTestContext(response)
				ctx.Request = httptest.NewRequest(http.MethodGet, "/v1/models?client_version=cpa", nil)
				handler.OpenAIModels(ctx)
				entry := gjson.GetBytes(response.Body.Bytes(), fmt.Sprintf(`models.#(slug==%q)`, publicModel))
				if response.Code != 200 || !entry.Exists() || entry.Get("supports_search_tool").Bool() != tc.want {
					t.Fatalf("status=%d catalog=%s, support want %t", response.Code, response.Body, tc.want)
				}
			},
		)
	}
}
