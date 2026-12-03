package management

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/modelcatalog"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/api/handlers"
	"github.com/gin-gonic/gin"
)

func TestModelCatalogKeepsReadyCredentialAcrossNormalizedRegistrations(t *testing.T) {
	const modelID, clientID = "fixture-duplicate-model", "fixture-duplicate-client"
	const prefixed = "models/FIXTURE-DUPLICATE-MODEL"
	models := registry.GetGlobalRegistry()
	models.RegisterClient(
		clientID, "codex", []*registry.ModelInfo{
			{ID: prefixed, DisplayName: "Alternate name"}, {ID: modelID, DisplayName: "Preferred name"},
		},
	)
	t.Cleanup(func() { models.UnregisterClient(clientID) })
	models.SuspendClientModel(clientID, prefixed, "maintenance")

	catalog := (&Handler{}).modelCatalogResponse(&config.Config{}, modelcatalog.File{})
	row, ok := findModelCatalogResponseRow(catalog.Models, modelID)
	if !ok || !row.RuntimeOnly || !row.Requestable || !row.RuntimeAvailable || row.Name != modelID ||
		row.RuntimeConfiguredClients != 1 || row.RuntimeAvailableClients != 1 || row.DisplayName != "Preferred name" {
		t.Fatalf("merged management catalog row = %+v", row)
	}
}

func TestModelCatalogRuntimeReadinessIgnoresCallerPolicy(t *testing.T) {
	const (
		ready    = "fixture-policy-ready"
		mapped   = "fixture-policy-mapped"
		noAuth   = "fixture-policy-no-credentials"
		disabled = "fixture-policy-disabled"
		basicKey = "fixture-without-rule"
		ruledKey = "fixture-with-rule"
		client   = "fixture-policy-client"
	)
	models := registry.GetGlobalRegistry()
	models.RegisterClient(client, "codex", []*registry.ModelInfo{{ID: ready}, {ID: mapped}, {ID: disabled}})
	t.Cleanup(func() { models.UnregisterClient(client) })

	path := filepath.Join(t.TempDir(), "config.yaml")
	doc := modelcatalog.File{
		Models: []modelcatalog.Model{
			{Name: ready, Enabled: true}, {Name: noAuth, Enabled: true}, {Name: disabled, Enabled: false},
		},
	}
	if err := modelcatalog.Save(path, doc); err != nil {
		t.Fatalf("save fixture catalog: %v", err)
	}

	for _, tc := range []struct {
		name          string
		rule          config.APIKeyRule
		resolvedModel string
		directBlocks  int
	}{
		{
			name: "explicit block alongside rule-free key", rule: config.APIKeyRule{BlockedModels: []string{ready}},
			directBlocks: 1,
		},
		{name: "restricted provider", rule: config.APIKeyRule{Providers: []string{"claude"}}},
		{name: "restricted canonical model", rule: config.APIKeyRule{CanonicalModels: []string{mapped}}},
		{
			name: "allowed after mapping", resolvedModel: mapped,
			rule: config.APIKeyRule{
				ModelMappings: map[string]string{ready: mapped}, CanonicalModels: []string{mapped},
				Providers: []string{"codex"},
			},
		},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				off := false
				cfg := &config.Config{
					SDKConfig: config.SDKConfig{
						APIKeys:     []string{basicKey, ruledKey},
						APIKeyRules: map[string]config.APIKeyRule{ruledKey: tc.rule},
						ModelCatalog: config.ModelCatalogConfig{
							Models: []config.ModelCatalogModel{{Name: disabled, Enabled: &off}},
						},
					},
				}
				h := &Handler{cfg: cfg, configFilePath: path}
				resp := performManagementJSONRequest(t, h.GetModelCatalog, http.MethodGet, "/model-catalog", nil)
				if resp.Code != http.StatusOK {
					t.Fatalf("catalog returned %d: %s", resp.Code, resp.Body.String())
				}
				var catalog modelCatalogResponse
				if err := json.Unmarshal(resp.Body.Bytes(), &catalog); err != nil {
					t.Fatal(err)
				}
				row, ok := findModelCatalogResponseRow(catalog.Models, ready)
				if !ok || !row.Requestable || !row.RuntimeAvailable || row.NotRequestableReason != "" {
					t.Fatalf("runtime-ready row = %+v", row)
				}
				if row.APIKeyBlockedCount != tc.directBlocks {
					t.Fatalf("blocked keys = %d, want %d", row.APIKeyBlockedCount, tc.directBlocks)
				}
				if scope := catalog.Meta["requestability_scope"]; scope != "runtime" {
					t.Fatalf("catalog request scope = %v", scope)
				}
				row, ok = findModelCatalogResponseRow(catalog.Models, noAuth)
				if !ok || !row.Enabled || row.Requestable || row.RuntimeAvailable {
					t.Fatalf("model without credentials = %+v", row)
				}
				if reason := row.NotRequestableReason; reason != "not_runtime" {
					t.Fatalf("model without credentials = %+v", row)
				}
				row, ok = findModelCatalogResponseRow(catalog.Models, disabled)
				if !ok || row.Enabled || row.Requestable || !row.RuntimeAvailable {
					t.Fatalf("globally disabled row = %+v", row)
				}
				if reason := row.NotRequestableReason; reason != "disabled" {
					t.Fatalf("globally disabled row = %+v", row)
				}

				public := handlers.NewBaseAPIHandlers(&cfg.SDKConfig, nil)
				for _, call := range []struct{ key, requested, want string }{
					{basicKey, ready, ready}, {ruledKey, ready, tc.resolvedModel},
					{basicKey, disabled, ""}, {ruledKey, disabled, ""},
				} {
					ginContext, _ := gin.CreateTestContext(httptest.NewRecorder())
					ginContext.Set("apiKey", call.key)
					ctx := util.WithGinContext(context.Background(), ginContext)
					resolved := ""
					failure := public.ExecuteHTTPWithAPIKeyPolicy(
						ctx, "openai", "codex", call.requested, call.requested,
						func(_ context.Context, model string, _ func()) *handlers.ErrorMessage {
							resolved = model
							return nil
						},
					)
					forbidden := failure != nil && failure.StatusCode == http.StatusForbidden
					if resolved != call.want || (call.want == "" && !forbidden) ||
						(call.want != "" && failure != nil) {
						t.Errorf("public policy for %+v: resolved=%q, error=%+v", call, resolved, failure)
					}
				}
			},
		)
	}
}
