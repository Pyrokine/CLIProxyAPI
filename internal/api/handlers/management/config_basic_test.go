package management

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/auth/copilot"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	sdkAuth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/auth"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	"github.com/gin-gonic/gin"
)

func TestGetVersionIncludesFeatureCapabilities(t *testing.T) {
	for _, tc := range []struct {
		name, copilotID, siwcID string
		home, wantLocal         bool
		missingConfig           bool
	}{
		{name: "no configuration", missingConfig: true},
		{name: "unconfigured", wantLocal: true},
		{name: "configured", copilotID: "fixture-copilot", siwcID: "oaiapp_fixture", wantLocal: true},
		{name: "home", copilotID: "fixture-copilot", siwcID: "oaiapp_fixture", home: true},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				t.Setenv(copilot.OAuthClientIDEnv, tc.copilotID)
				store := sdkAuth.NewFileTokenStore()
				h := &Handler{
					cfg: &config.Config{
						AuthDir:           t.TempDir(),
						Home:              config.HomeConfig{Enabled: tc.home},
						CodexSIWCClientID: tc.siwcID,
					},
					authManager: coreauth.NewManager(store, nil, nil),
					tokenStore:  store,
				}
				if tc.missingConfig {
					h.cfg = nil
				}
				rec := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(rec)
				c.Request = httptest.NewRequest(http.MethodGet, "/v0/management/version", nil)
				h.GetVersion(c)
				if rec.Code != http.StatusOK {
					t.Fatalf("GetVersion status = %d", rec.Code)
				}
				var body struct {
					Features  map[string]bool `json:"features"`
					Providers []string        `json:"oauth_targeted_relogin_providers"`
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
					t.Fatalf("unmarshal version response: %v", err)
				}
				wantCopilot := tc.wantLocal && tc.copilotID != ""
				wantSIWC := tc.wantLocal && tc.siwcID != ""
				wantRouting := !tc.home && !tc.missingConfig
				if !body.Features["plugins"] || !body.Features["payload_replace"] || !body.Features["vertex_openapi"] ||
					!body.Features["credential_connection_pool"] || !body.Features["deployment_config_settings"] ||
					!body.Features["management_session_ttl"] || !body.Features["tls_handshake_timeout"] ||
					body.Features["session_affinity_rebind"] != wantRouting ||
					body.Features["session_affinity_rebind_on_models"] != wantRouting ||
					!body.Features["external_model_catalog_sources"] ||
					!body.Features["codex_quota_reset_credit_selection"] ||
					body.Features["streaming_keepalive_before_ft"] ||
					body.Features["antigravity_tos_pause"] != wantRouting ||
					!body.Features["claude_native_tool_search_override"] ||
					body.Features["vertex_oauth_openapi"] != tc.wantLocal ||
					body.Features["oauth_session_proxy"] != tc.wantLocal ||
					body.Features["oauth_targeted_relogin"] != tc.wantLocal ||
					body.Features["copilot_oauth"] != wantCopilot ||
					body.Features["codex_siwc"] != wantSIWC ||
					slices.Contains(body.Providers, "copilot") != wantCopilot ||
					slices.Contains(body.Providers, "devin") != tc.wantLocal {
					t.Fatalf("unexpected capabilities: %s", rec.Body.String())
				}
			},
		)
	}
}

func TestValidateConfigYAMLNamesDeploymentFieldsWithoutSaving(t *testing.T) {
	h := newConfigBasicTestHandler(t, &config.Config{})
	for _, tc := range []struct{ field, source string }{
		{"max-request-body-bytes", "max-request-body-bytes: 12.5\n"},
		{"response-compression.min-bytes", "response-compression: {min-bytes: 12.5}\n"},
		{"codex.upstream-request-compression-min-bytes", "codex: {upstream-request-compression-min-bytes: 12.5}\n"},
		{"client.codex.web-search-result-cache.limit", "client: {codex: {web-search-result-cache: {limit: 1025}}}\n"},
		{"codex-siwc-client-id", "codex-siwc-client-id: synthetic-invalid-id\n"},
		{"routing.session-affinity-rebind-on", "routing: {session-affinity-rebind-on: unsupported}\n"},
		{"tls-handshake-timeout-seconds", "tls-handshake-timeout-seconds: 9223372037\n"},
		{"remote-management.session-ttl-seconds", "remote-management: {session-ttl-seconds: -1}\n"},
		{"remote-management.session-ttl-seconds", "remote-management: {session-ttl-seconds: 9223372037}\n"},
		{"antigravity.tos-pause-window", "antigravity: {tos-pause-window: -1m}\n"},
		{"antigravity.tos-pause-window", "antigravity: {tos-pause-window: [30m]}\n"},
	} {
		rec := runConfigListRequest(h.ValidateConfigYAML, http.MethodPost, "/config.yaml/validate", tc.source)
		var body struct {
			Valid  bool                    `json:"valid"`
			Errors []configValidationError `json:"errors"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != http.StatusOK || body.Valid ||
			len(body.Errors) != 1 || body.Errors[0].Field != tc.field || strings.Contains(
			rec.Body.String(), "synthetic-invalid-id",
		) {
			t.Fatalf("unexpected validation result for %s: %d %s", tc.field, rec.Code, rec.Body.String())
		}
	}
	for _, value := range []string{"1h30m", "0", "null"} {
		source := "antigravity: {tos-pause-window: " + value + "}\n"
		rec := runConfigListRequest(h.ValidateConfigYAML, http.MethodPost, "/config.yaml/validate", source)
		var body struct {
			Valid bool `json:"valid"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != http.StatusOK || !body.Valid {
			t.Fatalf("unexpected duration validation for %s: %d %s", value, rec.Code, rec.Body.String())
		}
	}
	if data, err := os.ReadFile(h.configFilePath); err != nil || string(data) != "{}\n" {
		t.Fatalf("validation changed configuration: %v", err)
	}
}

func newConfigBasicTestHandler(t *testing.T, cfg *config.Config) *Handler {
	t.Helper()
	path := t.TempDir() + "/config.yaml"
	if err := os.WriteFile(path, []byte("{}\n"), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	handler := NewHandler(cfg, path, nil, withEnvSecret(""))
	t.Cleanup(
		func() {
			if err := handler.Close(); err != nil {
				t.Errorf("close management test handler: %v", err)
			}
		},
	)
	return handler
}

func newConditionalConfigYAMLHandler(t *testing.T) (*Handler, []byte) {
	t.Helper()
	configPath := filepath.Join(t.TempDir(), "config.yaml")
	original := []byte("port: 8317\ndebug: false\n")
	if err := os.WriteFile(configPath, original, 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	handler := NewHandler(&config.Config{Port: 8317}, configPath, nil, withEnvSecret(""))
	t.Cleanup(func() { _ = handler.Close() })
	return handler, original
}

func TestConfigYAMLConditionalWriteRejectsStaleETag(t *testing.T) {
	handler, original := newConditionalConfigYAMLHandler(t)
	configPath := handler.configFilePath
	getRecorder := httptest.NewRecorder()
	getContext, _ := gin.CreateTestContext(getRecorder)
	getContext.Request = httptest.NewRequest(http.MethodGet, "/config.yaml", nil)
	handler.GetConfigYAML(getContext)
	if getRecorder.Code != http.StatusOK {
		t.Fatalf("GetConfigYAML status = %d, body = %s", getRecorder.Code, getRecorder.Body.String())
	}
	etag := getRecorder.Header().Get("ETag")
	redactionKey, errKey := handler.configYAMLRedactionKey()
	if errKey != nil {
		t.Fatalf("configYAMLRedactionKey: %v", errKey)
	}
	if etag != configYAMLETag(original, redactionKey) {
		t.Fatalf("ETag = %q, want keyed config digest", etag)
	}

	external := []byte("port: 8317\ndebug: true\n")
	if err := os.WriteFile(configPath, external, 0o600); err != nil {
		t.Fatalf("write external config: %v", err)
	}
	putRecorder := httptest.NewRecorder()
	putContext, _ := gin.CreateTestContext(putRecorder)
	putContext.Request = httptest.NewRequest(
		http.MethodPut,
		"/config.yaml",
		strings.NewReader("port: 8317\ndebug: false\nproxy-url: https://example.com\n"),
	)
	putContext.Request.Header.Set("Content-Type", "application/yaml")
	putContext.Request.Header.Set("If-Match", etag)
	handler.PutConfigYAML(putContext)
	if putRecorder.Code != http.StatusPreconditionFailed {
		t.Fatalf(
			"PutConfigYAML status = %d, want %d: %s", putRecorder.Code, http.StatusPreconditionFailed,
			putRecorder.Body.String(),
		)
	}
	stored, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatalf("read config: %v", err)
	}
	if !bytes.Equal(stored, external) {
		t.Fatalf("stale write changed config: %q", stored)
	}
}

func TestConfigYAMLConditionalWriteAcceptsCurrentETag(t *testing.T) {
	handler, original := newConditionalConfigYAMLHandler(t)
	putRecorder := httptest.NewRecorder()
	putContext, _ := gin.CreateTestContext(putRecorder)
	putContext.Request = httptest.NewRequest(
		http.MethodPut,
		"/config.yaml",
		strings.NewReader("port: 8317\ndebug: true\n"),
	)
	putContext.Request.Header.Set("Content-Type", "application/yaml")
	redactionKey, errKey := handler.configYAMLRedactionKey()
	if errKey != nil {
		t.Fatalf("configYAMLRedactionKey: %v", errKey)
	}
	putContext.Request.Header.Set("If-Match", configYAMLETag(original, redactionKey))
	handler.PutConfigYAML(putContext)
	if putRecorder.Code != http.StatusOK {
		t.Fatalf("PutConfigYAML status = %d, want %d: %s", putRecorder.Code, http.StatusOK, putRecorder.Body.String())
	}
}

func TestConfigYAMLClaudeGPTCompaction(t *testing.T) {
	handler, _ := newConditionalConfigYAMLHandler(t)
	for _, value := range []string{"true", "false"} {
		get := httptest.NewRecorder()
		reader, _ := gin.CreateTestContext(get)
		reader.Request = httptest.NewRequest(http.MethodGet, "/config.yaml", nil)
		handler.GetConfigYAML(reader)
		if get.Code != http.StatusOK || get.Header().Get("ETag") == "" {
			t.Fatalf("configuration snapshot unavailable: %d", get.Code)
		}
		body := "port: 8317\nclaude-code:\n  disable-cloaking-model-list: true\n" +
			"  gpt-native-compaction: " + value + "\n"
		put := httptest.NewRecorder()
		writer, _ := gin.CreateTestContext(put)
		writer.Request = httptest.NewRequest(http.MethodPut, "/config.yaml", strings.NewReader(body))
		writer.Request.Header.Set("Content-Type", "application/yaml")
		writer.Request.Header.Set("If-Match", get.Header().Get("ETag"))
		handler.PutConfigYAML(writer)
		settings := handler.configSnapshot().ClaudeCode
		if put.Code != http.StatusOK || settings.GPTNativeCompaction != (value == "true") ||
			!settings.DisableCloakingModelList {
			t.Fatalf("save %s: HTTP %d, settings=%+v", value, put.Code, settings)
		}
		stored, err := config.LoadConfigOptional(handler.configFilePath, false)
		if err != nil || stored.ClaudeCode != settings {
			t.Fatalf("reload %s: settings changed, err=%v", value, err)
		}
	}
}

func TestConfigYAMLTypedSettingsSurviveRedactedRoundTrip(t *testing.T) {
	const clientKey = "sk-synthetic-client-secret-for-limits"
	const providerKey = "sk-synthetic-upstream-secret-for-model"
	const original = `port: 8317
credential-in-flight:
  snapshot-interval: 3s # Monitor interval
  stale-after: 12s
  max-part-bytes: 524288
  max-part-count: 48
  max-revision-bytes: 8388608
  max-aggregate-groups: 80000
  max-details: 5000
  max-string-bytes: 224
  staging-retention: 2m
  extension-private-field: monitor-private-value
extensions:
  credential-in-flight:
    snapshot-interval: 17s
api-keys: [` + clientKey + `]
api-key-rules:
  ` + clientKey + `:
    limits:
      - window: 24h
        tokens: 100 # Token budget
openai-compatibility:
  - name: fixture
    base-url: https://fixture.invalid/v1
    api-key-entries:
      - api-key: ` + providerKey + `
    models:
      - name: fixture-model
        alias: fixture-model
        use-max-completion-tokens: true
`
	handler := newConfigBasicTestHandler(t, &config.Config{Port: 8317})
	if err := os.WriteFile(handler.configFilePath, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	get := httptest.NewRecorder()
	getContext, _ := gin.CreateTestContext(get)
	getContext.Request = httptest.NewRequest(http.MethodGet, "/config.yaml", nil)
	handler.GetConfigYAML(getContext)
	yaml := get.Body.String()
	if get.Code != http.StatusOK || strings.Contains(yaml, clientKey) || strings.Contains(yaml, providerKey) {
		t.Fatalf("redacted config response status = %d or exposed a credential", get.Code)
	}
	for _, visible := range []string{
		"tokens: 100 # Token budget", "use-max-completion-tokens: true",
		"snapshot-interval: 3s # Monitor interval", "stale-after: 12s", "max-part-bytes: 524288",
		"max-part-count: 48", "max-revision-bytes: 8388608", "max-aggregate-groups: 80000",
		"max-details: 5000", "max-string-bytes: 224", "staging-retention: 2m",
	} {
		if !strings.Contains(yaml, visible) {
			t.Fatalf("redacted config omitted declared setting %q", visible)
		}
	}
	for _, hidden := range []string{"extension-private-field", "monitor-private-value", "snapshot-interval: 17s"} {
		if strings.Contains(yaml, hidden) {
			t.Fatal("redacted config exposed a value outside the declared monitor settings")
		}
	}
	updated := strings.NewReplacer(
		"tokens: 100", "tokens: 250", "use-max-completion-tokens: true", "use-max-completion-tokens: false",
		"snapshot-interval: 3s", "snapshot-interval: 4s", "max-details: 5000", "max-details: 6000",
	).Replace(yaml)
	put := httptest.NewRecorder()
	putContext, _ := gin.CreateTestContext(put)
	putContext.Request = httptest.NewRequest(http.MethodPut, "/config.yaml", strings.NewReader(updated))
	putContext.Request.Header.Set("Content-Type", "application/yaml")
	putContext.Request.Header.Set("If-Match", get.Header().Get("ETag"))
	handler.PutConfigYAML(putContext)
	if put.Code != http.StatusOK {
		t.Fatalf("save typed settings: status = %d, body = %s", put.Code, put.Body.String())
	}
	cfg := handler.configSnapshot()
	rule, ok := cfg.APIKeyRule(clientKey)
	if !ok || len(rule.Limits) != 1 || rule.Limits[0].Tokens != 250 {
		t.Fatal("saved client token budget was not applied")
	}
	providers := cfg.OpenAICompatibility
	if len(providers) != 1 || len(providers[0].APIKeyEntries) != 1 ||
		providers[0].APIKeyEntries[0].APIKey != providerKey || len(providers[0].Models) != 1 ||
		providers[0].Models[0].UseMaxCompletionTokens {
		t.Fatal("save did not preserve the provider key and apply the capability flag")
	}
	if cfg.CredentialInFlight.SnapshotInterval != "4s" || cfg.CredentialInFlight.MaxDetails != 6000 {
		t.Fatal("saved credential observation settings were not applied")
	}
	persisted, errRead := os.ReadFile(handler.configFilePath)
	if errRead != nil || !strings.Contains(string(persisted), "extension-private-field: monitor-private-value") ||
		!strings.Contains(string(persisted), "snapshot-interval: 17s") {
		t.Fatal("save did not preserve unknown settings")
	}
}

func TestConfigYAMLRedactionKeyPersistsAcrossHandlers(t *testing.T) {
	t.Setenv("WRITABLE_PATH", "")
	configPath := filepath.Join(t.TempDir(), "config.yaml")
	const rawSecret = "sk-persistent-redaction-key-secret"
	if err := os.WriteFile(
		configPath,
		[]byte("port: 8317\napi-keys:\n  - "+rawSecret+"\n"),
		0o600,
	); err != nil {
		t.Fatalf("write config: %v", err)
	}

	handler := NewHandler(&config.Config{}, configPath, nil, withEnvSecret(""))
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodGet, "/config.yaml", nil)
	handler.GetConfigYAML(c)
	if recorder.Code != http.StatusOK {
		t.Fatalf("GetConfigYAML status = %d, want %d: %s", recorder.Code, http.StatusOK, recorder.Body.String())
	}
	redacted := recorder.Body.String()
	if strings.Contains(redacted, rawSecret) || !strings.Contains(redacted, configYAMLPlaceholderPrefix) {
		t.Fatalf("GetConfigYAML redaction mismatch: %s", redacted)
	}
	firstKey, err := handler.configYAMLRedactionKey()
	if err != nil {
		t.Fatalf("configYAMLRedactionKey: %v", err)
	}
	if err = handler.Close(); err != nil {
		t.Fatalf("close first handler: %v", err)
	}

	keyPath, err := configYAMLRedactionKeyPath(configPath)
	if err != nil {
		t.Fatalf("configYAMLRedactionKeyPath: %v", err)
	}
	if os.PathSeparator == '/' {
		info, err := os.Stat(keyPath)
		if err != nil {
			t.Fatalf("stat redaction key: %v", err)
		}
		if got := info.Mode().Perm(); got != 0o600 {
			t.Fatalf("redaction key mode = %o, want 600", got)
		}
	}

	restarted := NewHandler(&config.Config{}, configPath, nil, withEnvSecret(""))
	defer func() { _ = restarted.Close() }()
	secondKey, err := restarted.configYAMLRedactionKey()
	if err != nil {
		t.Fatalf("restarted configYAMLRedactionKey: %v", err)
	}
	if firstKey != secondKey {
		t.Fatal("restarted handler loaded a different redaction key")
	}
	putRecorder := httptest.NewRecorder()
	putContext, _ := gin.CreateTestContext(putRecorder)
	putContext.Request = httptest.NewRequest(http.MethodPut, "/config.yaml", strings.NewReader(redacted))
	putContext.Request.Header.Set("Content-Type", "application/yaml")
	restarted.PutConfigYAML(putContext)
	if putRecorder.Code != http.StatusOK {
		t.Fatalf("PutConfigYAML status = %d, want %d: %s", putRecorder.Code, http.StatusOK, putRecorder.Body.String())
	}
	stored, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatalf("read stored config: %v", err)
	}
	if !strings.Contains(string(stored), rawSecret) {
		t.Fatalf("stored config omitted restored secret: %s", stored)
	}
}

func TestConfigYAMLRedactionKeyUsesPrivateStateWithoutChangingConfigDirectory(t *testing.T) {
	t.Setenv("WRITABLE_PATH", "")
	configDir := t.TempDir()
	if err := os.Chmod(configDir, 0o775); err != nil {
		t.Fatalf("chmod config directory: %v", err)
	}
	configPath := filepath.Join(configDir, "config.yaml")
	if err := os.WriteFile(configPath, []byte("port: 8317\n"), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	if _, err := loadOrCreateConfigYAMLRedactionKey(configPath); err != nil {
		t.Fatalf("loadOrCreateConfigYAMLRedactionKey() error = %v", err)
	}
	if os.PathSeparator == '/' {
		configDirInfo, err := os.Stat(configDir)
		if err != nil {
			t.Fatalf("stat config directory: %v", err)
		}
		if got := configDirInfo.Mode().Perm(); got != 0o775 {
			t.Fatalf("config directory mode = %o, want 775", got)
		}
	}
	keyPath, err := configYAMLRedactionKeyPath(configPath)
	if err != nil {
		t.Fatalf("configYAMLRedactionKeyPath() error = %v", err)
	}
	if os.PathSeparator == '/' {
		stateInfo, err := os.Stat(filepath.Dir(keyPath))
		if err != nil {
			t.Fatalf("stat redaction state directory: %v", err)
		}
		if got := stateInfo.Mode().Perm(); got != 0o700 {
			t.Fatalf("redaction state directory mode = %o, want 700", got)
		}
	}
}

func TestLoadOrCreateConfigYAMLRedactionKeyRejectsAncestorSymlink(t *testing.T) {
	t.Setenv("WRITABLE_PATH", "")
	base := t.TempDir()
	target := filepath.Join(t.TempDir(), "target")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatalf("mkdir target: %v", err)
	}
	link := filepath.Join(base, "linked")
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("symlink config ancestor: %v", err)
	}
	configPath := filepath.Join(link, "config.yaml")
	if err := os.WriteFile(configPath, []byte("port: 8317\n"), 0o600); err != nil {
		t.Fatalf("write config through symlink: %v", err)
	}

	if _, err := loadOrCreateConfigYAMLRedactionKey(configPath); err == nil {
		t.Fatal("loadOrCreateConfigYAMLRedactionKey accepted symlink ancestor")
	}
	entries, err := os.ReadDir(target)
	if err != nil {
		t.Fatalf("read symlink target: %v", err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".cliproxy-management-") {
			t.Fatalf("symlink target received redaction state %q", entry.Name())
		}
	}
}

func TestConfigYAMLRedactionKeyUsesDistinctStateDirectoriesPerConfig(t *testing.T) {
	t.Setenv("WRITABLE_PATH", "")
	dir := t.TempDir()
	firstPath := filepath.Join(dir, "first.yaml")
	secondPath := filepath.Join(dir, "second.yaml")
	for _, path := range []string{firstPath, secondPath} {
		if err := os.WriteFile(path, []byte("port: 8317\n"), 0o600); err != nil {
			t.Fatalf("write config %q: %v", path, err)
		}
	}
	firstKeyPath, err := configYAMLRedactionKeyPath(firstPath)
	if err != nil {
		t.Fatalf("first configYAMLRedactionKeyPath() error = %v", err)
	}
	secondKeyPath, err := configYAMLRedactionKeyPath(secondPath)
	if err != nil {
		t.Fatalf("second configYAMLRedactionKeyPath() error = %v", err)
	}
	if filepath.Dir(firstKeyPath) == filepath.Dir(secondKeyPath) {
		t.Fatalf("configs share state directory %q", filepath.Dir(firstKeyPath))
	}
	if _, err = loadOrCreateConfigYAMLRedactionKey(firstPath); err != nil {
		t.Fatalf("load first redaction key: %v", err)
	}
	if _, err = loadOrCreateConfigYAMLRedactionKey(secondPath); err != nil {
		t.Fatalf("load second redaction key: %v", err)
	}
}

func TestConfigYAMLRedactionKeySupportsLongConfigBasename(t *testing.T) {
	t.Setenv("WRITABLE_PATH", "")
	configPath := filepath.Join(t.TempDir(), strings.Repeat("c", 250))
	if err := os.WriteFile(configPath, []byte("port: 8317\n"), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	if _, err := loadOrCreateConfigYAMLRedactionKey(configPath); err != nil {
		t.Fatalf("loadOrCreateConfigYAMLRedactionKey() error = %v", err)
	}
	keyPath, err := configYAMLRedactionKeyPath(configPath)
	if err != nil {
		t.Fatalf("configYAMLRedactionKeyPath() error = %v", err)
	}
	if len(filepath.Base(keyPath)) >= 255 {
		t.Fatalf("redaction key basename length = %d", len(filepath.Base(keyPath)))
	}
	if _, err = os.Stat(keyPath); err != nil {
		t.Fatalf("stat redaction key: %v", err)
	}
}

func TestConfigYAMLRedactionKeyRejectsInvalidFiles(t *testing.T) {
	t.Setenv("WRITABLE_PATH", "")

	for _, test := range []struct {
		name    string
		prepare func(*testing.T, string)
	}{
		{
			name: "invalid length",
			prepare: func(t *testing.T, path string) {
				t.Helper()
				if err := os.WriteFile(path, []byte("short"), 0o600); err != nil {
					t.Fatalf("write invalid key: %v", err)
				}
			},
		},
		{
			name: "symlink",
			prepare: func(t *testing.T, path string) {
				t.Helper()
				target := filepath.Join(filepath.Dir(path), "key-target")
				if err := os.WriteFile(target, make([]byte, 32), 0o600); err != nil {
					t.Fatalf("write key target: %v", err)
				}
				if err := os.Symlink(target, path); err != nil {
					t.Fatalf("symlink key: %v", err)
				}
			},
		},
	} {
		t.Run(
			test.name, func(t *testing.T) {
				configPath := filepath.Join(t.TempDir(), "config.yaml")
				if err := os.WriteFile(configPath, []byte("port: 8317\n"), 0o600); err != nil {
					t.Fatalf("write config: %v", err)
				}
				keyPath, err := configYAMLRedactionKeyPath(configPath)
				if err != nil {
					t.Fatalf("configYAMLRedactionKeyPath: %v", err)
				}
				if err = os.MkdirAll(filepath.Dir(keyPath), 0o700); err != nil {
					t.Fatalf("mkdir redaction state: %v", err)
				}
				test.prepare(t, keyPath)
				handler := NewHandler(&config.Config{}, configPath, nil, withEnvSecret(""))
				defer func() { _ = handler.Close() }()
				recorder := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(recorder)
				c.Request = httptest.NewRequest(http.MethodGet, "/config.yaml", nil)
				handler.GetConfigYAML(c)
				if recorder.Code != http.StatusInternalServerError {
					t.Fatalf(
						"status = %d, want %d: %s", recorder.Code, http.StatusInternalServerError,
						recorder.Body.String(),
					)
				}
				if strings.Contains(recorder.Body.String(), keyPath) || strings.Contains(
					recorder.Body.String(), configPath,
				) {
					t.Fatalf("response leaked internal path: %s", recorder.Body.String())
				}
			},
		)
	}
}

func TestConfigYAMLWriteChecksBaseBeforeReplacing(t *testing.T) {
	for _, tc := range []struct {
		name              string
		validated, actual []byte
		conflict          bool
	}{
		{"changed", []byte("port: 8317\n"), []byte("port: 8319\n"), true},
		{"removed", []byte("port: 8317\n"), nil, true},
		{"created", nil, []byte("port: 8319\n"), true},
		{"same", []byte("port: 8317\n"), []byte("port: 8317\n"), false},
		{"still absent", nil, nil, false},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				dir := t.TempDir()
				path := filepath.Join(dir, "config.yaml")
				if tc.validated != nil {
					if err := os.WriteFile(path, tc.validated, 0o600); err != nil {
						t.Fatal(err)
					}
				}
				base, err := config.ReadConfigFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if tc.actual != nil {
					if err := os.WriteFile(path, tc.actual, 0o600); err != nil {
						t.Fatal(err)
					}
				} else if tc.validated != nil {
					if err := os.Remove(path); err != nil {
						t.Fatal(err)
					}
				}
				candidate := []byte("port: 8318\n")
				_, err = config.WriteConfigFile(path, candidate, &base)
				if tc.conflict && !errors.Is(err, errConfigYAMLChanged) || !tc.conflict && err != nil {
					t.Fatalf("write error = %v, conflict expected = %v", err, tc.conflict)
				}
				want := candidate
				if tc.conflict {
					want = tc.actual
				}
				data, err := os.ReadFile(path)
				if want == nil {
					if !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("expected config to remain absent, read result: %v", err)
					}
				} else if err != nil || !bytes.Equal(data, want) {
					t.Fatalf("config contents = %q, want %q; error = %v", data, want, err)
				}
				if staged, err := filepath.Glob(
					filepath.Join(
						dir, ".cpa-config-tmp-*",
					),
				); err != nil || len(staged) != 0 {
					t.Fatalf("staged config remains: %v; glob error = %v", staged, err)
				}
			},
		)
	}
}

func TestConfigYAMLChangeUsesConditionalConflictStatus(t *testing.T) {
	for _, tc := range []struct {
		conditional bool
		status      int
	}{{true, http.StatusPreconditionFailed}, {false, http.StatusConflict}} {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPut, "/v0/management/config.yaml", nil)
		respondConfigYAMLChanged(c, tc.conditional)
		if rec.Code != tc.status || !strings.Contains(rec.Body.String(), `"error":"config_changed"`) {
			t.Fatalf(
				"conditional=%v: want status %d and config_changed, got %d %s",
				tc.conditional, tc.status, rec.Code, rec.Body.String(),
			)
		}
	}
}

func prepareConfigYAMLRedactionKeyTestPaths(t *testing.T) (configPath, keyPath string) {
	t.Helper()
	t.Setenv("WRITABLE_PATH", "")
	configPath = filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(configPath, []byte("port: 8317\n"), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	keyPath, err := configYAMLRedactionKeyPath(configPath)
	if err != nil {
		t.Fatalf("configYAMLRedactionKeyPath: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(keyPath), 0o700); err != nil {
		t.Fatalf("mkdir redaction state: %v", err)
	}
	return configPath, keyPath
}

func TestPutConfigYAMLWithoutPlaceholdersOrIfMatchDoesNotNeedRedactionKey(t *testing.T) {
	configPath, keyPath := prepareConfigYAMLRedactionKeyTestPaths(t)
	if err := os.WriteFile(keyPath, []byte("invalid"), 0o600); err != nil {
		t.Fatalf("write invalid redaction key: %v", err)
	}

	handler := NewHandler(&config.Config{}, configPath, nil, withEnvSecret(""))
	defer func() { _ = handler.Close() }()
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPut, "/config.yaml", strings.NewReader("port: 8318\n"))
	handler.PutConfigYAML(c)

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d: %s", recorder.Code, http.StatusOK, recorder.Body.String())
	}
}

func TestLoadOrCreateConfigYAMLRedactionKeyRejectsWritableStateSymlink(t *testing.T) {
	writablePath := t.TempDir()
	target := filepath.Join(t.TempDir(), "state-target")
	if err := os.Mkdir(target, 0o755); err != nil {
		t.Fatalf("mkdir target: %v", err)
	}
	if err := os.Chmod(target, 0o755); err != nil {
		t.Fatalf("chmod target: %v", err)
	}
	if err := os.Symlink(target, filepath.Join(writablePath, "management-state")); err != nil {
		t.Fatalf("symlink management state: %v", err)
	}
	t.Setenv("WRITABLE_PATH", writablePath)

	if _, err := loadOrCreateConfigYAMLRedactionKey(filepath.Join(t.TempDir(), "config.yaml")); err == nil {
		t.Fatal("loadOrCreateConfigYAMLRedactionKey accepted symlink state directory")
	}
	info, err := os.Stat(target)
	if err != nil {
		t.Fatalf("stat target: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o755 {
		t.Fatalf("target mode = %o, want 755", got)
	}
	if _, err = os.Stat(filepath.Join(target, "config-redaction.key")); !os.IsNotExist(err) {
		t.Fatalf("symlink target received redaction key: %v", err)
	}
}

func TestConfigYAMLRedactionKeyRootRemainsAnchoredAfterDirectoryReplacement(t *testing.T) {
	writablePath := t.TempDir()
	t.Setenv("WRITABLE_PATH", writablePath)
	root, keyName, err := openConfigYAMLRedactionKeyRoot(filepath.Join(t.TempDir(), "config.yaml"))
	if err != nil {
		t.Fatalf("openConfigYAMLRedactionKeyRoot() error = %v", err)
	}
	defer func() { _ = root.Close() }()

	stateDir := filepath.Join(writablePath, "management-state")
	movedDir := filepath.Join(writablePath, "management-state-opened")
	if err = os.Rename(stateDir, movedDir); err != nil {
		t.Fatalf("rename management state: %v", err)
	}
	replacementTarget := filepath.Join(t.TempDir(), "replacement")
	if err = os.Mkdir(replacementTarget, 0o700); err != nil {
		t.Fatalf("mkdir replacement target: %v", err)
	}
	if err = os.Symlink(replacementTarget, stateDir); err != nil {
		t.Fatalf("replace management state with symlink: %v", err)
	}
	if err = root.WriteFile(keyName, make([]byte, 32), 0o600); err != nil {
		t.Fatalf("write through opened root: %v", err)
	}

	if _, err = os.Stat(filepath.Join(movedDir, keyName)); err != nil {
		t.Fatalf("opened management state did not receive key: %v", err)
	}
	if _, err = os.Stat(filepath.Join(replacementTarget, keyName)); !os.IsNotExist(err) {
		t.Fatalf("replacement target received key: %v", err)
	}
}

func TestLoadOrCreateConfigYAMLRedactionKeyConcurrent(t *testing.T) {
	t.Setenv("WRITABLE_PATH", "")
	configPath := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(configPath, []byte("port: 8317\n"), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	const workers = 8
	keys := make([][32]byte, workers)
	errs := make([]error, workers)
	var group sync.WaitGroup
	for index := range workers {
		group.Go(
			func() {
				keys[index], errs[index] = loadOrCreateConfigYAMLRedactionKey(configPath)
			},
		)
	}
	group.Wait()
	for index, err := range errs {
		if err != nil {
			t.Fatalf("worker %d: %v", index, err)
		}
		if keys[index] != keys[0] {
			t.Fatalf("worker %d loaded a different key", index)
		}
	}
}

func TestLoadOrCreateConfigYAMLRedactionKeyRejectsSymlinkLock(t *testing.T) {
	configPath, keyPath := prepareConfigYAMLRedactionKeyTestPaths(t)
	lockTarget := filepath.Join(filepath.Dir(keyPath), "missing-lock-target")
	if err := os.Symlink(lockTarget, keyPath+".lock"); err != nil {
		t.Fatalf("symlink lock: %v", err)
	}

	if _, err := loadOrCreateConfigYAMLRedactionKey(configPath); err == nil {
		t.Fatal("loadOrCreateConfigYAMLRedactionKey accepted symlink lock")
	}
	if _, err := os.Stat(lockTarget); !os.IsNotExist(err) {
		t.Fatalf("lock target was created: %v", err)
	}
}

func TestPutProxyURLAllowsPrivateAndRejectsInvalidScheme(t *testing.T) {
	cfg := &config.Config{}
	h := newConfigBasicTestHandler(t, cfg)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(
		http.MethodPut,
		"/config/proxy-url",
		bytes.NewBufferString(`{"value":"http://127.0.0.1:8080"}`),
	)
	c.Request.Header.Set("Content-Type", "application/json")

	h.PutProxyURL(c)
	if rec.Code != http.StatusOK {
		t.Fatalf("private proxy status = %d, want 200, body = %s", rec.Code, rec.Body.String())
	}
	if snapshot := h.configSnapshot(); snapshot.ProxyURL != "http://127.0.0.1:8080" {
		t.Fatalf("proxy URL = %q", snapshot.ProxyURL)
	}

	rec = httptest.NewRecorder()
	c, _ = gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(
		http.MethodPut,
		"/config/proxy-url",
		bytes.NewBufferString(`{"value":"file:///tmp/socket"}`),
	)
	c.Request.Header.Set("Content-Type", "application/json")

	h.PutProxyURL(c)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("invalid proxy status = %d, want 403, body = %s", rec.Code, rec.Body.String())
	}
	if snapshot := h.configSnapshot(); snapshot.ProxyURL != "http://127.0.0.1:8080" {
		t.Fatalf("proxy URL after invalid update = %q", snapshot.ProxyURL)
	}
}

func TestAPIKeyListRevisionRejectsStaleIndexMutations(t *testing.T) {
	keys := []string{"fixture-a-original", "fixture-b-original"}
	h := newConfigBasicTestHandler(t, &config.Config{APIKeys: keys})
	router := gin.New()
	router.GET("/api-keys", h.GetAPIKeys)
	router.PUT("/api-keys", h.PutAPIKeys)
	router.PATCH("/api-keys", h.PatchAPIKeys)
	router.DELETE("/api-keys", h.DeleteAPIKeys)
	request := func(method, path, body, rev string) *httptest.ResponseRecorder {
		t.Helper()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("If-Match", rev)
		req.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(rec, req)
		return rec
	}
	first := request(http.MethodGet, "/api-keys", "", "")
	revision := first.Header().Get("ETag")
	if revision == "" || strings.Contains(first.Body.String(), keys[0]) || strings.Contains(
		first.Body.String(), keys[1],
	) {
		t.Fatal("API key revision response did not preserve key masking")
	}
	if result := request(
		http.MethodPut, "/api-keys", `["fixture-b-original","fixture-a-original"]`, "",
	); result.Code != http.StatusOK {
		t.Fatalf("replace keys = %d %s", result.Code, result.Body)
	}
	for _, method := range []string{http.MethodPatch, http.MethodDelete, http.MethodPut} {
		body := `{"index":0,"value":"fixture-edited"}`
		if method == http.MethodPut {
			body = `["fixture-edited"]`
		}
		if result := request(
			method, "/api-keys?index=0", body, revision,
		); result.Code != http.StatusPreconditionFailed {
			t.Fatalf("stale %s = %d %s", method, result.Code, result.Body)
		}
	}
	current := request(http.MethodGet, "/api-keys", "", "").Header().Get("ETag")
	if current == revision || !slices.Equal(h.configSnapshot().APIKeys, []string{keys[1], keys[0]}) {
		t.Fatal("stale API key operation affected the updated list")
	}
	if result := request(
		http.MethodPatch, "/api-keys", `{"index":1,"value":"fixture-edited"}`, current,
	); result.Code != http.StatusOK {
		t.Fatalf("current patch = %d %s", result.Code, result.Body)
	}
	if got := h.configSnapshot().APIKeys; !slices.Equal(got, []string{keys[1], "fixture-edited"}) {
		t.Fatalf("unexpected updated list: %v", got)
	}
}
