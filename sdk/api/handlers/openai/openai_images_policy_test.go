package openai

import (
	"net/http"
	"strings"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/api/handlers"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	coreexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
)

func TestImagesCredentialEligibility(t *testing.T) {
	const key = "disable_image_generation"
	for _, tc := range []struct {
		name         string
		global       config.DisableImageGenerationMode
		apiKeyMode   string
		oauthMode    any
		disableOAuth bool
		want         string
	}{
		{"API key enabled", config.DisableImageGenerationAll, "false", nil, false, "api"},
		{"API key chat", config.DisableImageGenerationAll, "chat", nil, false, "api"},
		{"API key passthrough", config.DisableImageGenerationAll, "passthrough", nil, false, "api"},
		{"OAuth enabled", config.DisableImageGenerationAll, "", false, false, "oauth"},
		{"inactive OAuth", config.DisableImageGenerationAll, "", false, true, ""},
		{"invalid override", config.DisableImageGenerationAll, "invalid", nil, false, ""},
		{"API key disabled", config.DisableImageGenerationOff, "true", nil, false, "oauth"},
		{"pool disabled", config.DisableImageGenerationOff, "true", true, false, ""},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				manager := coreauth.NewManager(nil, &coreauth.FillFirstSelector{}, nil)
				manager.SetHomeClientProvider(func() coreauth.HomeClient { return nil })
				cfg := &config.Config{}
				cfg.DisableImageGeneration = tc.global
				manager.SetConfig(cfg)
				codex := &latestMediaCapture{provider: "codex"}
				manager.RegisterExecutor(codex)
				api := &coreauth.Auth{
					ID: t.Name() + "/api", Provider: "codex", Status: coreauth.StatusActive,
					Attributes: map[string]string{"auth_kind": "apikey", "priority": "10", key: tc.apiKeyMode},
				}
				oauth := &coreauth.Auth{
					ID: t.Name() + "/oauth", Provider: "codex", Status: coreauth.StatusActive,
					Disabled:   tc.disableOAuth,
					Attributes: map[string]string{"auth_kind": "oauth"}, Metadata: map[string]any{key: tc.oauthMode},
				}
				model := &registry.ModelInfo{ID: defaultImagesToolModel, Type: "codex"}
				registerImageTestAuth(t, manager, api, model)
				registerImageTestAuth(t, manager, oauth, model)
				base := handlers.NewBaseAPIHandlers(&cfg.SDKConfig, manager)
				setTestImageArtifactDeps(t, base)
				h := NewAPIHandler(base)
				for _, stream := range []bool{false, true} {
					path, handle := imagesGenerationsPath, h.ImagesGenerations
					body := `{"prompt":"draw"}`
					codex.response = []byte(`{"data":[{"b64_json":"` + testPNGBase64 + `"}]}`)
					if stream {
						path, handle = imagesEditsPath, h.ImagesEdits
						body = `{"prompt":"edit","image":"data:image/png;base64,AA==","stream":true}`
						image := `{"type":"image_edit.completed","b64_json":"` + testPNGBase64 + `"}`
						codex.response = []byte("data: " + image + "\n\n")
					}
					codex.authID = ""
					resp := audit68OriginalPerformImagesEndpointRequest(
						t, path, "application/json", strings.NewReader(body), handle,
					)
					if tc.want == "" {
						if resp.Code != http.StatusNotFound || codex.authID != "" {
							t.Fatalf("disabled %s: %d auth=%s %s", path, resp.Code, codex.authID, resp.Body.String())
						}
						continue
					}
					global, _ := codex.options.Metadata[coreexecutor.GlobalDisableImageGenerationAllMetadataKey].(bool)
					if resp.Code != http.StatusOK || codex.authID != t.Name()+"/"+tc.want ||
						codex.options.Metadata[coreexecutor.RequireImageGenerationMetadataKey] != true ||
						global != (tc.global == config.DisableImageGenerationAll) ||
						!strings.Contains(resp.Body.String(), "artifact_id") {
						t.Fatalf(
							"%s: %d auth=%s global=%t %s", path, resp.Code, codex.authID, global, resp.Body.String(),
						)
					}
				}
				for _, id := range []string{api.ID, oauth.ID} {
					got, ok := manager.GetByID(id)
					if !ok || got.Unavailable || !got.NextRetryAfter.IsZero() {
						t.Fatalf("image eligibility changed availability for %s", id)
					}
					state := got.ModelStates[model.ID]
					if state != nil && (state.Unavailable || !state.NextRetryAfter.IsZero()) {
						t.Fatalf("image eligibility cooled model for %s", id)
					}
				}
				if tc.global != config.DisableImageGenerationAll || tc.want == "" {
					return
				}
				for _, provider := range []string{"xai", "gemini"} {
					other := &latestMediaCapture{provider: provider}
					manager.RegisterExecutor(other)
					id := defaultXAIImagesModel
					if provider == "gemini" {
						id = "gemini-nano-banana-3"
					}
					registerImageTestAuth(
						t, manager, &coreauth.Auth{
							ID: t.Name() + "/" + provider, Provider: provider, Status: coreauth.StatusActive,
							Attributes: map[string]string{key: "false"},
						}, &registry.ModelInfo{ID: id, Type: provider, SupportedOutputModalities: []string{"image"}},
					)
					body := strings.NewReader(`{"model":"` + id + `","prompt":"blocked","stream":true}`)
					resp := audit68OriginalPerformImagesEndpointRequest(
						t, imagesGenerationsPath, "application/json", body, h.ImagesGenerations,
					)
					if resp.Code != http.StatusNotFound || other.authID != "" {
						t.Fatalf("%s: %d auth=%s %s", provider, resp.Code, other.authID, resp.Body.String())
					}
				}
			},
		)
	}
}
