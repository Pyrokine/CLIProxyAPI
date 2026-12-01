package executor

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/watcher/synthesizer"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
)

func TestVertexOpenAPIConfigRoutesRequests(t *testing.T) {
	const yaml = `
vertex-api-key:
  - api-key: fixture-only
    base-url: https://vertex-relay.invalid/v1/projects/fixture-project/locations/us-central1
    openapi: true
    openapi-location: " eu "
    models:
      - name: gemini-2.5-flash
        alias: inherited-openapi
      - name: gemini-2.5-flash
        alias: explicit-native
        openapi: false
  - api-key: fixture-native
    base-url: https://vertex-native.invalid
    models:
      - name: gemini-2.5-flash
        alias: inherited-native
      - name: gemini-2.5-flash
        alias: explicit-openapi
        openapi: true
`
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	auths, err := synthesizer.NewConfigSynthesizer().Synthesize(
		&synthesizer.SynthesisContext{
			Config: cfg, IDGenerator: synthesizer.NewStableIDGenerator(),
		},
	)
	if err != nil || len(auths) != 2 {
		t.Fatalf("synthesis returned %d credentials: %v", len(auths), err)
	}
	executor := NewGeminiVertexExecutor(cfg)
	for _, tc := range []struct {
		alias, host, path string
		index             int
		openAPI           bool
	}{
		{
			"inherited-openapi", "vertex-relay.invalid",
			"/v1/projects/fixture-project/locations/eu/endpoints/openapi/chat/completions", 0, true,
		},
		{"explicit-native", "vertex-relay.invalid", "", 0, false},
		{
			"inherited-native", "vertex-native.invalid",
			"/v1/publishers/google/models/gemini-2.5-flash:generateContent", 1, false,
		},
		{"explicit-openapi", "vertex-native.invalid", "/v1/endpoints/openapi/chat/completions", 1, true},
	} {
		t.Run(
			tc.alias, func(t *testing.T) {
				count := 0
				ctx := util.WithRoundTripper(
					t.Context(), googlePayloadTransport(
						func(req *http.Request) (*http.Response, error) {
							count++
							if req.URL.Hostname() != tc.host || (tc.path != "" && req.URL.Path != tc.path) {
								t.Fatalf("wrong Vertex target %s", req.URL)
							}
							if tc.openAPI {
								if req.Header.Get("Authorization") == "" || req.Header.Get("X-Goog-Api-Key") != "" {
									t.Fatal("OpenAPI did not select bearer authentication")
								}
								return googlePayloadResponse(
									req,
									(`{"id":"fixture","model":"google/gemini-2.5-flash","choices":[{"index":0,` +
										`"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`),
								), nil
							}
							if req.Header.Get("X-Goog-Api-Key") == "" || req.Header.Get("Authorization") != "" {
								t.Fatal("native Vertex did not select API key authentication")
							}
							return googlePayloadResponse(
								req,
								(`{"candidates":[{"index":0,"content":{"role":"model","parts":[{"text":"ok"}]},` +
									`"finishReason":"STOP"}]}`),
							), nil
						},
					),
				)
				_, err := executor.Execute(
					ctx, auths[tc.index], cliproxyexecutor.Request{
						Model:   "gemini-2.5-flash",
						Payload: []byte(`{"messages":[{"role":"user","content":"fixture"}]}`),
					}, cliproxyexecutor.Options{
						SourceFormat: sdktranslator.FormatOpenAI,
						Metadata:     map[string]any{cliproxyexecutor.RequestedModelMetadataKey: tc.alias},
					},
				)
				if err != nil || count != 1 {
					t.Fatalf("Vertex execution returned %v after %d synthetic requests", err, count)
				}
			},
		)
	}
}
