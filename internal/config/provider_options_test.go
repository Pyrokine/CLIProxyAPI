package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestProviderOptionsRoundTrip(t *testing.T) {
	data := []byte(`google-ultra:
  client-id: ' test-application '
  client-secret: ' synthetic-only '
  client-version: ' 1.0 '
meta:
  connection-pool:
    enabled: true
    idle-conn-timeout: 45s
    max-idle-conns-per-host: 3
    extension: keep
claude:
  upstream-request-compression: true
cooldown-status-code: 503
client:
  codex:
    extra-user-agents: [' editor ', Editor, '', '/', console]
codex-api-key:
  - api-key: key-one
    base-url: https://example.invalid
    http-to-websockets: true
    disable-image-generation: false
  - api-key: key-two
    base-url: https://example.invalid
    websockets: true
vertex-api-key:
  - api-key: vertex-sample
    base-url: https://example.invalid
    stream-function-call-arguments: true
    models:
      - name: gemini-test
        alias: demo
        max-context-length: 40000
`)
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := ParseConfigBytes(data)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err = Clone(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.GoogleUltra.ClientID != "test-application" || cfg.GoogleUltra.ClientSecret != "synthetic-only" ||
		cfg.GoogleUltra.ClientVersion != "1.0" || !cfg.Claude.UpstreamRequestCompression ||
		cfg.EffectiveCooldownStatusCode() != 503 ||
		!slices.Equal(cfg.Client.Codex.ExtraUserAgents, []string{"editor", "console"}) {
		t.Fatal("provider settings lost on load or clone")
	}
	encoded, err := json.Marshal(cfg)
	if err != nil || strings.Contains(string(encoded), "synthetic-only") ||
		strings.Contains(string(encoded), "test-application") {
		t.Fatal("public configuration must not include private client settings")
	}
	if len(cfg.CodexKey) != 2 || cfg.CodexKey[0].DisableImageGeneration == nil ||
		*cfg.CodexKey[0].DisableImageGeneration != DisableImageGenerationOff ||
		cfg.CodexKey[1].DisableImageGeneration != nil ||
		!cfg.CodexKey[0].HTTPToWebsockets || cfg.CodexKey[0].Websockets || cfg.CodexKey[1].HTTPToWebsockets ||
		!cfg.CodexKey[1].Websockets {
		t.Fatal("independent Codex settings lost on clone")
	}
	if len(cfg.VertexCompatAPIKey) != 1 || !cfg.VertexCompatAPIKey[0].StreamFunctionCallArguments ||
		len(cfg.VertexCompatAPIKey[0].Models) != 1 ||
		cfg.VertexCompatAPIKey[0].Models[0].GetMaxContextLength() != 40000 {
		t.Fatal("Vertex settings lost on clone")
	}
	save := func() {
		t.Helper()
		if err := SaveConfigPreserveComments(path, cfg); err != nil {
			t.Fatal(err)
		}
		cfg, err = LoadConfig(path)
		if err != nil {
			t.Fatal(err)
		}
	}
	cfg.Meta.ConnectionPool.Enabled = new(false)
	cfg.Meta.ConnectionPool.MaxIdleConnsPerHost = new(0)
	cfg.GoogleUltra = GoogleUltraConfig{}
	cfg.CooldownStatusCode = 0
	cfg.Client.Codex.ExtraUserAgents = nil
	cfg.Claude.UpstreamRequestCompression = false
	cfg.CodexKey[0].HTTPToWebsockets = false
	cfg.CodexKey[0].DisableImageGeneration = nil
	cfg.VertexCompatAPIKey[0].StreamFunctionCallArguments = false
	cfg.VertexCompatAPIKey[0].Models[0].MaxContextLength = 0
	save()
	pool := cfg.Meta.ConnectionPool
	if pool.Enabled == nil || *pool.Enabled || pool.MaxIdleConnsPerHost == nil || *pool.MaxIdleConnsPerHost != 0 {
		t.Fatal("explicit false and zero must survive reload")
	}
	if cfg.GoogleUltra != (GoogleUltraConfig{}) || cfg.Claude.UpstreamRequestCompression ||
		cfg.EffectiveCooldownStatusCode() != 429 || len(cfg.Client.Codex.ExtraUserAgents) != 0 ||
		cfg.CodexKey[0].HTTPToWebsockets || cfg.CodexKey[0].DisableImageGeneration != nil ||
		cfg.VertexCompatAPIKey[0].StreamFunctionCallArguments ||
		cfg.VertexCompatAPIKey[0].Models[0].MaxContextLength != 0 {
		t.Error("cleared provider options reappeared on reload")
	}
	cfg.Meta = MetaConfig{}
	save()
	if cfg.Meta.ConnectionPool != (MetaConnectionPoolConfig{}) {
		t.Error("cleared Meta pool must revert to inherited behavior")
	}
	written, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(written), "extension: keep") {
		t.Error("unknown pool options must survive the change")
	}
}

func TestProviderOptionValidation(t *testing.T) {
	for _, raw := range []string{
		`google-ultra: {client-version: "v1\nextra"}`,
		`meta: {connection-pool: {idle-conn-timeout: -1s}}`,
	} {
		if _, err := ParseConfigBytes([]byte(raw)); err == nil {
			t.Errorf("invalid settings accepted: %s", raw)
		}
	}
	for input, want := range map[int]int{0: 429, 399: 429, 400: 400, 503: 503, 599: 599, 600: 429} {
		if got := (&SDKConfig{CooldownStatusCode: input}).EffectiveCooldownStatusCode(); got != want {
			t.Errorf("cooldown status for %d = %d, want %d", input, got, want)
		}
	}
}
