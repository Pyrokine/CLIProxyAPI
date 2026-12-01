package cliproxy

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/watcher/synthesizer"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
)

type vertexOAuthTestTransport func(*http.Request) (*http.Response, error)

func (f vertexOAuthTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestVertexOAuthOpenAPICatalogAndRuntimeConfigReload(t *testing.T) {
	const model = "publishers/fixture/models/exact-001"
	configs := func(openAPI bool) *config.Config {
		return &config.Config{
			OAuthModelAlias: map[string][]config.OAuthModelAlias{
				"vertex": {
					{Name: model, Alias: "by-alias", OpenAPI: new(true)},
					{Name: model, Alias: "by-setting"},
					{Name: model, Alias: "blocked", OpenAPI: new(false)},
				},
			},
			OAuthSettings: map[string][]config.OAuthModelSetting{
				"vertex": {{Name: model, Alias: "by-setting", OpenAPI: &openAPI, MaxContextLength: 65536}},
			},
		}
	}
	cfg := configs(true)
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	fixture, err := json.Marshal(
		map[string]any{
			"type": "vertex", "prefix": "team", "project_id": "fixture-project", "location": "us-central1",
			"service_account": map[string]string{
				"type": "service_account", "client_email": "fixture@example.invalid",
				"private_key": string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})),
			},
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	auths, err := synthesizer.SynthesizeAuthFile(
		&synthesizer.SynthesisContext{Config: cfg},
		filepath.Join(t.TempDir(), "vertex-oauth-route-fixture.json"), fixture,
	)
	if err != nil || len(auths) != 1 || auths[0].AuthKind() != coreauth.AuthKindOAuth {
		t.Fatalf("synthetic Vertex auth was not loaded as OAuth: count=%d, err=%v", len(auths), err)
	}
	manager := coreauth.NewManager(nil, nil, nil)
	credential, err := manager.Register(coreauth.WithSkipPersist(t.Context()), auths[0])
	if err != nil {
		t.Fatal(err)
	}
	catalog := registry.GetGlobalRegistry()
	t.Cleanup(func() { catalog.UnregisterClient(credential.ID) })
	service := &Service{cfg: cfg, coreManager: manager}
	if err := service.applyConfigUpdateRuntime(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
	for _, alias := range []string{"team/by-alias", "team/by-setting"} {
		info := catalog.GetModelInfoForClient(credential.ID, alias)
		if info == nil || info.OwnedBy != "fixture" || info.CatalogName != model || info.Thinking == nil ||
			alias == "team/by-setting" && info.MaxContextLength != 65536 {
			t.Fatalf("catalog did not project %s: %+v", alias, info)
		}
	}
	if info := catalog.GetModelInfoForClient(credential.ID, "team/blocked"); info != nil {
		t.Fatalf("disabled partner alias was published: %+v", info)
	}

	calls := 0
	ctx := util.WithRoundTripper(
		t.Context(), vertexOAuthTestTransport(
			func(req *http.Request) (*http.Response, error) {
				calls++
				var body string
				switch req.URL.String() {
				case "https://oauth2.googleapis.com/token":
					body = `{"access_token":"fixture-service-token","expires_in":3600}`
				case ("https://us-central1-aiplatform.googleapis.com/v1/projects/fixture-project/locations/" +
					"us-central1/endpoints/openapi/chat/completions"):
					payload, err := io.ReadAll(req.Body)
					if err != nil || gjson.GetBytes(payload, "model").String() != "fixture/exact-001" ||
						req.Header.Get(
							"Authorization",
						) != "Bearer fixture-service-token" || req.Header.Get("X-Goog-Api-Key") != "" {
						t.Errorf("dispatch lost the exact model or credential: %s, %v", payload, err)
					}
					body =
						`{"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`
				default:
					return nil, fmt.Errorf("unexpected synthetic destination: %s", req.URL)
				}
				return &http.Response{
					StatusCode: http.StatusOK, Header: make(http.Header), Request: req,
					Body: io.NopCloser(strings.NewReader(body)),
				}, nil
			},
		),
	)
	req := cliproxyexecutor.Request{
		Model: "team/by-setting", Payload: []byte(`{"messages":[{"role":"user","content":"hello"}]}`),
	}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI}
	resp, err := manager.Execute(ctx, []string{"vertex"}, req, opts)
	if err != nil {
		t.Fatalf("SDK request failed after %d calls: %v", calls, err)
	}
	if calls != 2 || gjson.GetBytes(resp.Payload, "choices.0.message.content").String() != "ok" {
		t.Fatalf("SDK request did not reach the configured route: body=%s calls=%d", resp.Payload, calls)
	}

	if err = service.applyConfigUpdateRuntime(t.Context(), configs(false)); err != nil {
		t.Fatal(err)
	}
	native := registry.GetGeminiVertexModels()
	if len(native) == 0 {
		t.Fatal("Vertex model catalog has no native models")
	}
	for modelID, want := range map[string]bool{
		"team/by-setting": false, "team/by-alias": true, "team/" + native[0].ID: true,
	} {
		if present := catalog.GetModelInfoForClient(credential.ID, modelID) != nil; present != want {
			t.Errorf("after reload: %s present = %t, want %t", modelID, present, want)
		}
	}
	if _, err := manager.Execute(ctx, []string{"vertex"}, req, opts); err == nil || calls != 2 {
		t.Fatalf("disabled alias after reload reached transport: calls=%d, err=%v", calls, err)
	}
}
