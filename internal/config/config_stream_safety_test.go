package config

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/bcrypt"
)

func TestConfigStreamReadsFirstDocumentAndRejectsLossySaves(t *testing.T) {
	valid := []byte("port: 8317\n---\nport: 8318\n# archive\n")
	path := filepath.Join(t.TempDir(), "fixture.yaml")
	if err := os.WriteFile(path, valid, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(path)
	if err != nil || cfg.Port != 8317 {
		t.Fatalf("load first document: config=%v error=%v", cfg != nil, err)
	}
	cfg.Port = 8319
	if err = SaveConfigPreserveComments(path, cfg); err != nil {
		t.Fatal(err)
	}
	if err = SaveConfigPreserveCommentsUpdateNestedScalar(
		path, []string{"remote-management", "secret-key"}, "fixture",
	); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(path); err != nil || !bytes.HasSuffix(got, []byte("---\nport: 8318\n# archive\n")) {
		t.Fatalf("save changed archived documents: %v", err)
	}
	if _, err = ParseConfigBytes([]byte("port: 8317\n---\nunknown: [\n")); err == nil {
		t.Fatal("parse accepted an incomplete trailing document")
	}
}

func TestConfigStreamKeepsBOMAndAliases(t *testing.T) {
	original := []byte(configUTF8BOM + "# example\nshared: &label 127.0.0.1\nhost: *label\nport: 8317\n")
	path := filepath.Join(t.TempDir(), "fixture.yaml")
	if err := os.WriteFile(path, original, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Port = 8318
	if err = SaveConfigPreserveComments(path, cfg); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil || !bytes.HasPrefix(got, []byte(configUTF8BOM+"# example")) || !bytes.Contains(
		got, []byte("&label"),
	) ||
		!bytes.Contains(got, []byte("*label")) {
		t.Fatalf("UTF-8 BOM, comment or alias was lost: %v", err)
	}
	utf16 := []byte{0xff, 0xfe, 'x', 0, ':', 0, ' ', 0, '1', 0}
	if got, err := MigrateRoutingSessionAffinityYAML(utf16); err != nil || !bytes.Equal(got, utf16) {
		t.Fatalf("UTF-16 no-op changed encoding: %v", err)
	}
}

func TestManagementSecretMayMatchSchemaField(t *testing.T) {
	for _, field := range []string{"port", "remote-management", "secret-key", "allow-remote"} {
		data := []byte("port: 8317\nremote-management:\n  allow-remote: false\n  secret-key: " + field + "\n")
		if _, cfg, err := PrepareRemoteConfig(data, false); err != nil || cfg == nil ||
			!looksLikeBcrypt(cfg.RemoteManagement.SecretKey) {
			t.Errorf("schema field %q was treated as a second plaintext value: %v", field, err)
		}
	}
}

func TestPrepareRemoteConfigRejectsRepeatedPlaintextAndTrailingDocuments(t *testing.T) {
	for _, data := range []string{
		"remote-management:\n  secret-key: fixture-config-key\n# fixture-config-key\n",
		"remote-management:\n  secret-key: fixture-config-key\ncopy: fixture-config-key\n",
		"remote-management:\n  secret-key: fixture-config-key\n---\nport: 8318\n",
	} {
		if seed, cfg, err := PrepareRemoteConfig([]byte(data), false); err == nil || seed != nil || cfg != nil ||
			strings.Contains(err.Error(), "fixture-config-key") {
			t.Fatal("invalid remote seed returned configuration or exposed its value")
		}
	}
	for _, null := range []string{"null", "Null", "~"} {
		data := []byte("port: 8317\nremote-management:\n  secret-key: " + null + "\n")
		seed, cfg, err := PrepareRemoteConfig(data, false)
		if err != nil || cfg.RemoteManagement.SecretKey != "" || !bytes.Equal(seed, data) {
			t.Fatalf("YAML null %q changed the seed or acquired a secret: %v", null, err)
		}
	}
}

func TestConfigEntryPointsValidateCompleteBcryptHash(t *testing.T) {
	hash, err := bcrypt.GenerateFromPassword([]byte("fixture-only-key"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name, input string
		valid       bool
	}{
		{"valid", string(hash), true},
		{"truncated", string(hash[:45]), false},
		{"cost", "$2a$00$" + string(hash[7:]), false},
		{"alphabet", string(hash[:59]) + "!", false},
	} {
		t.Run(
			tt.name, func(t *testing.T) {
				data := []byte("port: 8317\nremote-management:\n  secret-key: '" + tt.input + "'\n")
				path := filepath.Join(t.TempDir(), "fixture.yaml")
				if err := os.WriteFile(path, data, 0o600); err != nil {
					t.Fatal(err)
				}
				check := func(cfg *Config, err error) {
					t.Helper()
					if tt.valid {
						if err != nil || cfg.RemoteManagement.SecretKey != tt.input {
							t.Fatalf("valid stored hash was changed: %v", err)
						}
					} else if !errors.Is(err, errInvalidManagementSecretHash) || strings.Contains(
						err.Error(), tt.input,
					) {
						t.Fatal("malformed stored hash was not safely classified")
					}
				}
				check(ParseConfigBytes(data))
				check(LoadConfig(path))
				seed, cfg, err := PrepareRemoteConfig(data, false)
				check(cfg, err)
				if tt.valid && !bytes.Equal(seed, data) {
					t.Fatal("validated seed changed an existing hash")
				}
				if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, data) {
					t.Fatalf("loading changed existing hash bytes: %v", err)
				}
			},
		)
	}
}
