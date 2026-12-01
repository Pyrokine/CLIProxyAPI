package config

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	log "github.com/sirupsen/logrus"
)

func TestPortValidationUsesBothConfigEntrypoints(t *testing.T) {
	for _, port := range []int{-1, 0, 1, 8317, 65535, 65536, 70000} {
		t.Run(
			strconv.Itoa(port), func(t *testing.T) {
				data := []byte(fmt.Sprintf("port: %d\n", port))
				path := filepath.Join(t.TempDir(), "config.yaml")
				if err := os.WriteFile(path, data, 0o600); err != nil {
					t.Fatal(err)
				}
				for _, entry := range []struct {
					name string
					load func() (*Config, error)
				}{
					{"bytes", func() (*Config, error) { return ParseConfigBytes(data) }},
					{"file", func() (*Config, error) { return LoadConfig(path) }},
				} {
					t.Run(
						entry.name, func(t *testing.T) {
							cfg, err := entry.load()
							if port < 0 || port > 65535 {
								if err == nil || cfg != nil || !strings.Contains(err.Error(), "out of range") {
									t.Fatalf("invalid port accepted: cfg=%+v error=%v", cfg, err)
								}
								return
							}
							if err != nil || cfg == nil || cfg.Port != port {
								t.Fatalf("valid port changed: cfg=%+v error=%v", cfg, err)
							}
						},
					)
				}
			},
		)
	}
}

func TestDeploymentSettingsValidationUsesBothConfigEntrypoints(t *testing.T) {
	for _, tc := range []struct{ field, source string }{
		{"max-request-body-bytes", "max-request-body-bytes: 10.5\n"},
		{"response-compression.min-bytes", "limits: &limits {min-bytes: 1.5}\nresponse-compression: {<<: *limits}\n"},
		{
			"codex.upstream-request-compression-min-bytes",
			"limit: &limit 9.5\ncodex: {upstream-request-compression-min-bytes: *limit}\n",
		},
		{"client.codex.web-search-result-cache.ttl", "client: {codex: {web-search-result-cache: {ttl: 25h}}}\n"},
		{"client.codex.web-search-result-cache.limit", "client: {codex: {web-search-result-cache: {limit: 1025}}}\n"},
		{"codex-siwc-client-id", "codex-siwc-client-id: not-an-application-id\n"},
	} {
		t.Run(
			tc.field, func(t *testing.T) {
				data := []byte(tc.source)
				path := filepath.Join(t.TempDir(), "config.yaml")
				if err := os.WriteFile(path, data, 0o600); err != nil {
					t.Fatal(err)
				}
				_, parseErr := ParseConfigBytes(data)
				_, loadErr := LoadConfig(path)
				for _, err := range []error{parseErr, loadErr} {
					if err == nil || !strings.Contains(err.Error(), tc.field) {
						t.Fatalf("expected error for %s, got %v", tc.field, err)
					}
				}
			},
		)
	}
	data := []byte(`limit: &limit 9007199254740993
max-request-body-bytes: *limit
response-compression: {enabled: true, min-bytes: -1}
codex: {upstream-request-compression: true, upstream-request-compression-min-bytes: 256}
codex-siwc-client-id: " oaiapp_fixture "
`)
	cfg, err := ParseConfigBytes(data)
	if err != nil || cfg.MaxRequestBodyBytes != 9007199254740993 || !cfg.ResponseCompression.Enabled ||
		cfg.ResponseCompression.MinBytes != -1 || !cfg.Codex.UpstreamRequestCompression ||
		cfg.Codex.UpstreamRequestCompressionMinBytes != 256 || cfg.CodexSIWCClientID != "oaiapp_fixture" {
		t.Fatalf("valid deployment settings not read: %v", err)
	}
}

func TestSaveConfigRejectsNilConfigWithoutWriting(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	const existing = "port: 8317\n"
	if err := os.WriteFile(path, []byte(existing), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := SaveConfigPreserveComments(path, nil); err == nil {
		t.Fatal("saved a nil config")
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != existing {
		t.Fatalf("existing config changed: data=%q err=%v", data, err)
	}
}

func TestSaveConfigPreservesExplicitlyDisabledCodexWebsocketCompression(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := &Config{Codex: CodexConfig{WebsocketCompression: new(false)}}
	if err := SaveConfigPreserveComments(path, cfg); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadConfig(path)
	if err != nil || loaded.Codex.WebsocketCompression == nil || *loaded.Codex.WebsocketCompression {
		t.Fatalf("explicit false did not survive save and reload: %v", err)
	}
}

func TestLoadWithFallbackReportsBackupSaveFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("port: 8317\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	backup := LastGoodPath(path)
	if err := os.Mkdir(backup, 0o700); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(backup, "sentinel")
	if err := os.WriteFile(sentinel, []byte("retained backup state"), 0o600); err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	previous := log.StandardLogger().Out
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(previous) })
	cfg, actualPath, fallback, err := LoadWithFallback(path)
	if err != nil || fallback || actualPath != path || cfg == nil || cfg.Port != 8317 {
		t.Fatalf(
			"valid primary config was rejected: cfg=%+v path=%q fallback=%v error=%v", cfg, actualPath, fallback, err,
		)
	}
	if !strings.Contains(output.String(), "failed to save last-good config") {
		t.Fatalf("backup failure was not reported: %s", output.String())
	}
	if data, err := os.ReadFile(sentinel); err != nil || string(data) != "retained backup state" {
		t.Fatalf("existing backup state changed: data=%q error=%v", data, err)
	}
}
