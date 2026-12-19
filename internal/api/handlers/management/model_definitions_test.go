package management

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	"github.com/gin-gonic/gin"
)

type modelDefinitionsPluginHost struct{ pluginRuntimeHost }

func (modelDefinitionsPluginHost) ModelsForProvider(provider string) []*registry.ModelInfo {
	if provider == "fixture-portal" {
		return []*registry.ModelInfo{{ID: "fixture-plugin-model"}}
	}
	return nil
}

func TestGetStaticModelDefinitionsIncludesPluginAndRuntimeChannels(t *testing.T) {
	const clientID = "fixture-model-definitions-runtime"
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(clientID, "fixture-portal", []*registry.ModelInfo{{ID: "runtime-ignored"}})
	reg.RegisterClient(
		clientID+"-runtime", "fixture-runtime", []*registry.ModelInfo{{ID: "fixture-z"}, {ID: "fixture-a"}},
	)
	t.Cleanup(
		func() {
			reg.UnregisterClient(clientID)
			reg.UnregisterClient(clientID + "-runtime")
		},
	)
	h := &Handler{pluginHost: modelDefinitionsPluginHost{}}
	for _, tc := range []struct {
		channel string
		models  []string
		status  int
	}{
		{"FIXTURE-PORTAL", []string{"fixture-plugin-model"}, http.StatusOK},
		{"fixture-runtime", []string{"fixture-a", "fixture-z"}, http.StatusOK},
		{"fixture-unknown", nil, http.StatusBadRequest},
	} {
		t.Run(
			tc.channel, func(t *testing.T) {
				rec := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(rec)
				c.Request = httptest.NewRequest(
					http.MethodGet, "/v0/management/model-definitions?channel="+tc.channel, nil,
				)
				h.GetStaticModelDefinitions(c)
				if rec.Code != tc.status {
					t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
				}
				var payload struct {
					Models []registry.ModelInfo `json:"models"`
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
					t.Fatal(err)
				}
				var ids []string
				for _, model := range payload.Models {
					ids = append(ids, model.ID)
				}
				if !slices.Equal(ids, tc.models) {
					t.Fatalf("models=%q want=%q", ids, tc.models)
				}
			},
		)
	}
}

func TestGetStaticModelDefinitionsMergesNativeDiscoveryBeforeExclusions(t *testing.T) {
	h := &Handler{pluginHost: modelDefinitionsPluginHost{}}
	reg := registry.GetGlobalRegistry()
	for _, channel := range []string{"antigravity", "fixture-portal", "fixture-dynamic"} {
		t.Run(
			channel, func(t *testing.T) {
				client := t.Name()
				base := registry.GetStaticModelDefinitionsByChannel(channel)
				var routes []*registry.ModelInfo
				if channel == "fixture-portal" {
					base = modelDefinitionsPluginHost{}.ModelsForProvider(channel)
				}
				if channel == "fixture-dynamic" {
					routes = []*registry.ModelInfo{{ID: "tenant/alias"}}
				}
				candidates := []*registry.ModelInfo{
					{
						ID:     "z-native",
						Config: &registry.ModelConfig{OverrideHeader: map[string]string{"X-Test": "private"}},
					},
					{ID: "a-native"}, {ID: "A-NATIVE"},
				}
				if len(base) > 0 {
					candidates = append(candidates, &registry.ModelInfo{ID: base[0].ID, DisplayName: "ignored"})
				}
				if _, ok := reg.ReplaceClientModelsWithCandidates(
					client, channel, reg.ClientRegistrationEpoch(client), routes, candidates,
				); !ok {
					t.Fatal("registration failed")
				}
				t.Cleanup(func() { reg.UnregisterClient(client) })
				w := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(w)
				c.Params = gin.Params{{Key: "channel", Value: channel}}
				c.Request = httptest.NewRequest(http.MethodGet, "/v0/management/model-definitions/"+channel, nil)
				h.GetStaticModelDefinitions(c)
				var body struct {
					Channel string               `json:"channel"`
					Models  []registry.ModelInfo `json:"models"`
				}
				if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || w.Code != http.StatusOK ||
					body.Channel != channel || len(body.Models) != len(base)+2 {
					t.Fatalf("status=%d channel=%s count=%d err=%v", w.Code, body.Channel, len(body.Models), err)
				}
				for i, original := range base {
					if body.Models[i].ID != original.ID || body.Models[i].DisplayName != original.DisplayName {
						t.Fatalf("catalog entry %q was replaced", original.ID)
					}
				}
				extra := body.Models[len(base):]
				if extra[0].ID != "a-native" || extra[1].ID != "z-native" || extra[1].Config != nil ||
					reg.ClientSupportsModel(client, "a-native") {
					t.Fatalf("discovery mixed with runtime models: %+v", extra)
				}
			},
		)
	}
}

func TestGetRuntimeModelsReturnsUnfilteredRegistryModels(t *testing.T) {
	const clientID = "test-runtime-models-client"
	const modelID = "r600-runtime-visible"

	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(clientID, "openai", []*registry.ModelInfo{{ID: modelID, OwnedBy: "test"}})
	defer reg.UnregisterClient(clientID)

	h := NewHandler(&config.Config{}, "", nil)
	w := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(w)
	ctx.Request = httptest.NewRequest(http.MethodGet, "/runtime-models", nil)

	h.GetRuntimeModels(ctx)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body=%s", w.Code, http.StatusOK, w.Body.String())
	}

	var payload struct {
		Models []map[string]any `json:"models"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	for _, model := range payload.Models {
		if model["id"] == modelID {
			return
		}
	}
	t.Fatalf("model %q not found in response: %s", modelID, w.Body.String())
}
