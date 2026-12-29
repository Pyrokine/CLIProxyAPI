package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
)

func TestConfigCheckRequested(t *testing.T) {
	fs := flag.NewFlagSet("config", flag.ContinueOnError)
	fs.Bool("local-model", false, "")
	fs.String("config", "", "")
	for _, args := range []string{
		"-t", "-local-model --check-config", "-config input.yaml --check-config=1", "-t=false -check-config=true",
		"-plugin-option value -check-config", "-plugin-switch -t",
	} {
		if !configCheckRequested(fs, strings.Fields(args)) {
			t.Errorf("check not detected for %s", args)
		}
	}
	for _, args := range []string{
		"-config -check-config", "-config=-t", "-check-config -check-config=false",
		"-t=0", "-- -t", "path --check-config",
	} {
		if configCheckRequested(fs, strings.Fields(args)) {
			t.Errorf("unexpected check mode for %s", args)
		}
	}
}

func TestConfigCheckReadOnlyJSON(t *testing.T) {
	const valid = "port: 8317\napi-keys: [private-client, private-client]\nrouting: {strategy: qa}\n" +
		"remote-management: {secret-key: private-management}\nplugins: {enabled: true, dir: plugins}\n" +
		"openai-compatibility: [{name: private-name, base-url: 'https://example.invalid', " +
		"api-key-entries: [{api-key: private-upstream}]}]\n"
	for _, tc := range []struct {
		name, data, errorCode, warningCode string
	}{
		{name: "valid", data: valid},
		{name: "warning", data: "port: 0\napi-keys: [your-api-key-1]\n", warningCode: "ephemeral_port"},
		{name: "missing", errorCode: "config_read_failed"},
		{name: "invalid YAML", data: "api-keys: private-malformed\n", errorCode: "config_parse_failed"},
		{name: "invalid archive", data: valid + "---\ninvalid: [\n", errorCode: "config_parse_failed"},
		{name: "invalid port", data: "port: 65536\n", errorCode: "invalid_port"},
		{name: "missing tls", data: valid + "tls: {enable: true}\n", errorCode: "invalid_tls_config"},
		{
			name: "invalid proxy", data: valid + "proxy-url: https://private-user:private-pass@example.invalid:99999\n",
			errorCode: "invalid_proxy_url",
		},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				dir := t.TempDir()
				path := filepath.Join(dir, "config.yaml")
				if tc.data != "" {
					if err := os.WriteFile(path, []byte(tc.data), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				backup := config.LastGoodPath(path)
				if err := os.WriteFile(backup, []byte(valid), 0o600); err != nil {
					t.Fatal(err)
				}
				before, err := os.ReadDir(dir)
				if err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
				defer cancel()
				cmd := exec.CommandContext(
					ctx,
					os.Args[0],
					"-test.run=^TestConfigurationCheckCommand$",
					"--",
					"-local-model",
					"--check-config",
				)
				cmd.Dir = dir
				cmd.Env = []string{
					"CPA_CONFIG_CHECK_HELPER=1",
					"HOME=" + dir,
					"DEPLOY=cloud",
					"HOME_JWT=unused",
					"GOMAXPROCS=2",
				}
				var out, diagnostic bytes.Buffer
				cmd.Stdout, cmd.Stderr = &out, &diagnostic
				err = cmd.Run()
				wantValid := tc.errorCode == ""
				if (err == nil) != wantValid ||
					!wantValid && (cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 1) {
					t.Fatalf("unexpected exit: %v; stderr=%s", err, &diagnostic)
				}
				if strings.Contains(out.String()+diagnostic.String(), "private-") {
					t.Fatal("configuration value in preflight output")
				}
				var report configCheckReport
				if err := json.Unmarshal(out.Bytes(), &report); err != nil || report.Valid != wantValid ||
					report.ConfigPath != path ||
					report.Errors == nil ||
					report.Warnings == nil {
					t.Fatalf("invalid JSON report: %v, %s", err, &out)
				}
				if tc.errorCode != "" && (len(report.Errors) == 0 || report.Errors[0].Code != tc.errorCode) {
					t.Errorf("expected %s, got %v", tc.errorCode, report.Errors)
				}
				if tc.warningCode != "" && (len(report.Warnings) != 2 ||
					report.Warnings[0].Code != tc.warningCode || report.Warnings[1].Code != "example_api_keys") {
					t.Errorf("incorrect warnings: %v", report.Warnings)
				}
				if summary := report.Summary; tc.data == valid && (summary == nil || summary.APIKeyCount != 1 ||
					summary.Routing.Strategy != "quota-aware" ||
					summary.Routing.CredentialsByProvider["openai-compatibility"] != 1) {
					t.Errorf("incorrect summary: %+v", summary)
				}
				if tc.data != "" && report.SourceHash != fmt.Sprintf("%x", sha256.Sum256([]byte(tc.data))) {
					t.Error("incorrect source hash")
				}
				after, err := os.ReadDir(dir)
				if err != nil || len(before) != len(after) {
					t.Fatalf("preflight created artifacts: %v (%v)", after, err)
				}
				for file, want := range map[string]string{path: tc.data, backup: valid} {
					if want != "" {
						if data, err := os.ReadFile(file); err != nil || string(data) != want {
							t.Errorf("preflight modified %s", file)
						}
					}
				}
			},
		)
	}
}

type configCheckWriter struct {
	writes int
	failAt int
}

func (w *configCheckWriter) Write(data []byte) (int, error) {
	w.writes++
	if w.writes == w.failAt {
		return 0, os.ErrClosed
	}
	return len(data), nil
}

func TestConfigCheckStopsAtFirstWriteError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("port: 0\napi-keys: [your-api-key-1]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		structured bool
		failAt     int
	}{
		{structured: true, failAt: 1},
		{failAt: 1},
		{failAt: 2},
	} {
		out := &configCheckWriter{failAt: test.failAt}
		if runConfigCheck(path, test.structured, out) || out.writes != test.failAt {
			t.Fatalf("structured=%t: got %d writes, want %d", test.structured, out.writes, test.failAt)
		}
	}
}

func TestConfigCheckTextRemainsStrict(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("port: 0\napi-keys: [sample-key]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if runConfigCheck(path, false, &out) || !strings.Contains(out.String(), "configuration has 1 warning(s)") {
		t.Fatalf("-t ignored a warning: %s", &out)
	}
}
