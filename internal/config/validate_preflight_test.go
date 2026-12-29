package config

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPreflightParseDiagnostic(t *testing.T) {
	for _, tc := range []struct {
		text, field, code, message string
	}{
		{"port -1 is out of range [0, 65535]", "port", "invalid_port", "port -1 is out of range [0, 65535]"},
		{
			"parse config payload: codex-api-key[2].base-url: invalid value", "codex-api-key[2].base-url",
			"invalid_base_url", "failed to parse config: invalid codex-api-key[2].base-url",
		},
		{
			"validate config payload: provider[1].keys[3].proxy-url is invalid", "provider[1].keys[3].proxy-url",
			"invalid_proxy_url", "failed to parse config: invalid provider[1].keys[3].proxy-url",
		},
		{"yaml: line 8: invalid value", "", "config_parse_failed", "failed to parse config at line 8"},
		{
			"yaml: unmarshal errors:\n  line 14: invalid value", "",
			"config_parse_failed", "failed to parse config at line 14",
		},
	} {
		got := parseDiagnostic(errors.New(tc.text))
		if got.Field != tc.field || got.Code != tc.code || got.Message != tc.message {
			t.Errorf("parseDiagnostic(%q) = %+v", tc.text, got)
		}
	}
}

func TestPreflightRouteDiagnostics(t *testing.T) {
	data := []byte(`port: 8317
host: "::1"
pprof: {enable: true, addr: localhost:70000}
proxy-url: "socks5://redact-me:redact-me@proxy.invalid:99999"
cooldown-status-code: 200
routing: {strategy: redact-me, session-affinity-ttl: -1s}
api-keys: [redact-me-1]
cors-allowed-origins: [redact-me]
api-key-aliases: {unknown: redact-me}
gemini-api-key: [{api-key: redact-me, base-url: "ftp://redact-me.example.invalid"}]
interactions-api-key: [{proxy-url: "https://:1234"}]
codex-api-key:
  - {api-key: redact-me}
  - {api-key: redact-me, base-url: "https://example.invalid:65536/redact-me"}
openai-compatibility:
  - {name: redact-me}
  - name: compat
    base-url: "https://example.invalid:0/redact-me?token=redact-me"
    api-key-entries: [{api-key: redact-me, proxy-url: "ssh://redact-me@proxy.invalid"}]
`)
	_, got := CheckConfigBytes(data)
	want := map[string]string{
		"host": "invalid_listen_address", "pprof.addr": "invalid_pprof_addr",
		"proxy-url": "invalid_proxy_url", "cooldown-status-code": "invalid_cooldown_status_code",
		"routing.strategy": "invalid_routing_strategy", "routing.session-affinity-ttl": "invalid_session_affinity_ttl",
		"gemini-api-key[0].base-url": "invalid_base_url", "interactions-api-key[0].proxy-url": "invalid_proxy_url",
		"codex-api-key[0].base-url": "invalid_base_url", "codex-api-key[1].base-url": "invalid_base_url",
		"openai-compatibility[0].base-url": "invalid_base_url", "openai-compatibility[1].base-url": "invalid_base_url",
		"openai-compatibility[1].api-key-entries[0].proxy-url": "invalid_proxy_url",
	}
	for _, issue := range got.Errors {
		if want[issue.Field] != issue.Code || issue.Stage == "" || issue.Message == "" {
			t.Errorf("unexpected issue: %+v", issue)
		}
		delete(want, issue.Field)
	}
	if len(want) != 0 || len(got.Warnings) != 2 {
		t.Errorf("missing errors=%v, warnings=%v", want, got.Warnings)
	}
	if encoded, err := json.Marshal(got); err != nil || strings.Contains(string(encoded), "redact-me") {
		t.Fatalf("unsafe diagnostics or JSON error: %v", err)
	}
}

func TestPreflightKeepsNormalizedWarningsAndRejectsInvalidArchive(t *testing.T) {
	const text = `port: 8317
api-keys: [test-client]
redis-usage-queue-retention-seconds: 9999
payload:
  override-raw:
    - params: {private-field: 'malformed-json'}
`
	data := PreserveConfigYAMLBOM([]byte{0xff, 0xfe}, []byte(text))
	cfg, issues := CheckConfigBytes(data)
	if cfg == nil || cfg.RedisUsageQueueRetentionSeconds != 3600 || len(issues.Errors) > 0 ||
		len(issues.Warnings) != 2 || issues.Warnings[0].Code != "retention_clamped" ||
		issues.Warnings[1].Field != "payload.override-raw[0].params" {
		t.Fatalf("unexpected diagnostics: %+v", issues)
	}
	for _, text := range []string{"port: malformed-value\n", text + "---\nmalformed-value: [\n"} {
		_, issues := CheckConfigBytes([]byte(text))
		if len(issues.Errors) != 1 || issues.Errors[0].Code != "config_parse_failed" ||
			strings.Contains(issues.Errors[0].Message, "malformed-value") {
			t.Fatalf("expected a safe parse failure: %+v", issues)
		}
	}
}

func TestPreflightTLSChecksMatchingFiles(t *testing.T) {
	dir := t.TempDir()
	certPath, keyPath := filepath.Join(dir, "test.crt"), filepath.Join(dir, "test.key")
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1)}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(
		certPath,
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600,
	); err != nil {
		t.Fatal(err)
	}
	data := []byte(
		"port: 8317\napi-keys: [test-example]\ntls:\n  enable: true\n  cert: " +
			certPath + "\n  key: " + keyPath + "\n",
	)
	for _, match := range []bool{true, false} {
		if !match {
			key, err = rsa.GenerateKey(rand.Reader, 2048)
			if err != nil {
				t.Fatal(err)
			}
		}
		keyPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
		if err := os.WriteFile(keyPath, keyPEM, 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, checks := CheckConfigBytes(data)
		if match && len(checks.Errors) != 0 ||
			!match && (len(checks.Errors) != 1 || checks.Errors[0].Code != "invalid_tls_keypair") {
			t.Fatalf("match=%t: %+v", match, checks)
		}
		if warnings := ValidateConfig(cfg); len(warnings) != 0 {
			t.Fatalf("management validation should check only the paths: %v", warnings)
		}
	}
}

func TestPreflightAcceptsRuntimeStrategiesAndDirectProxy(t *testing.T) {
	for alias, want := range map[string]string{
		"RR": "round-robin", "ff": "fill-first", "wrr": "weighted-round-robin", "qa": "quota-aware",
	} {
		data := []byte("port: 8317\napi-keys: [example-test]\nproxy-url: direct\nrouting: {strategy: " + alias + "}\n" +
			"claude-api-key: [{api-key: fixture, proxy-url: none}]\nvertex-api-key: [{api-key: fixture}]\n" +
			"openai-compatibility: [{name: test, base-url: 'http://[::1]:8000'}]\n")
		cfg, checks := CheckConfigBytes(data)
		if cfg == nil || cfg.Routing.NormalizedStrategy() != want || len(checks.Errors)+len(checks.Warnings) != 0 {
			t.Fatalf("strategy=%s, checks=%+v", alias, checks)
		}
	}
}
