package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) { return f(request) }

func TestCopilotCatalogCommand(t *testing.T) {
	const (
		stored  = "synthetic-copilot-stored"
		grant   = "synthetic-github-grant&fixture"
		fresh   = "synthetic-copilot-fresh"
		catalog = `{"data":[{"id":"unlisted-fixture","policy":{"state":"disabled"},` +
			`"future_limit":9007199254740993}],"new_field":true}`
		personalAPI = "api.individual.githubcopilot.com"
		businessAPI = "api.business.githubcopilot.com"
	)
	escapedGrant, err := json.Marshal(grant)
	if err != nil {
		t.Fatal(err)
	}
	expiry := time.Now().Add(time.Hour)
	refresh := []string{"/user", "/copilot_internal/v2/token", "/models"}
	for _, test := range []struct {
		name, wantError, body string
		paths                 []string
		modelStatus           int
		expired, noExpiry     bool
		selectID, mismatch    bool
		sameToken, pretty     bool
		grantReturned         bool
	}{
		{name: "first enabled OAuth account", paths: []string{"/models"}},
		{name: "specific file and override", paths: []string{"/models"}, selectID: true, pretty: true},
		{name: "expired token", paths: refresh, expired: true},
		{name: "unproven expiry", paths: refresh, noExpiry: true},
		{
			name: "unauthorized once", paths: append([]string{"/models"}, refresh...),
			modelStatus: http.StatusUnauthorized,
		},
		{name: "stored grant is never sent to models", paths: refresh, sameToken: true},
		{
			name: "returned grant is never sent to models", paths: refresh[:2], expired: true, grantReturned: true,
			wantError: "did not issue a separate inference credential",
		},
		{name: "account mismatch", paths: []string{"/user"}, expired: true, mismatch: true, wantError: "HTTP 401"},
		{
			name: "wrong directory shape", paths: []string{"/models"},
			body: `{"data":null}`, wantError: "does not contain a model directory",
		},
		{
			name: "escaped grant in unknown field", paths: []string{"/models"},
			body: `{"data":[],"other":` + string(escapedGrant) + `}`, wantError: "contains credential material",
		},
		{
			name: "fresh token in response", paths: refresh, expired: true,
			body: `{"data":[],"other":"synthetic-copilot-fresh"}`, wantError: "contains credential material",
		},
		{name: "forbidden", paths: []string{"/models"}, modelStatus: http.StatusForbidden, wantError: "HTTP 403"},
		{
			name: "redirect", paths: []string{"/models"}, modelStatus: http.StatusTemporaryRedirect,
			wantError: "HTTP 307",
		},
	} {
		t.Run(
			test.name, func(t *testing.T) {
				dir := t.TempDir()
				authDir := filepath.Join(dir, "auths")
				if err := os.MkdirAll(filepath.Join(authDir, "nested"), 0o700); err != nil {
					t.Fatal(err)
				}
				configPath := filepath.Join(dir, "config.yaml")
				configured := authDir
				if test.selectID {
					configured = filepath.Join(dir, "unused")
					writeFixture(
						t, filepath.Join(authDir, "01-other.json"),
						`{"type":"copilot","access_token":"synthetic-other-account"}`,
					)
				}
				writeFixture(t, configPath, fmt.Sprintf("auth-dir: %q\n", configured))
				writeFixture(
					t, filepath.Join(authDir, "00-disabled.json"),
					`{"type":"copilot","access_token":"synthetic-disabled-account","disabled":true}`,
				)
				writeFixture(
					t, filepath.Join(authDir, "01-api-key.json"),
					`{"type":"copilot","auth_kind":"api-key","access_token":"synthetic-api-key-account"}`,
				)
				access := stored
				if test.sameToken {
					access = grant
				}
				metadata := map[string]any{
					"type": "copilot", "auth_kind": "oauth", "account_id": "42", "base_url": "https://" + personalAPI,
					"access_token": access, "refresh_token": grant,
				}
				if !test.noExpiry {
					metadata["expired"] = expiry.Format(time.RFC3339)
					if test.expired {
						metadata["expired"] = expiry.Add(-2 * time.Hour).Format(time.RFC3339)
					}
				}
				credential, err := json.Marshal(metadata)
				if err != nil {
					t.Fatal(err)
				}
				accountPath := filepath.Join(authDir, "nested", "selected.json")
				writeFixture(t, accountPath, string(credential))
				outputPath := filepath.Join(dir, "catalog.json")
				writeFixture(t, outputPath, "previous contents")

				var paths []string
				exchanged := false
				ctx := util.WithRoundTripper(
					t.Context(), roundTripFunc(
						func(req *http.Request) (*http.Response, error) {
							paths = append(paths, req.URL.Path)
							if len(paths) > len(test.paths) || req.URL.Path != test.paths[len(paths)-1] {
								t.Fatalf("unexpected request path: %s", req.URL.Path)
							}
							if req.Method != http.MethodGet || req.URL.Scheme != "https" {
								t.Fatal("unexpected request method or scheme")
							}
							host, token, body, status := "api.github.com", grant, "", http.StatusOK
							switch req.URL.Path {
							case "/user":
								body = `{"id":42}`
								if test.mismatch {
									body = `{"id":99}`
								}
							case "/copilot_internal/v2/token":
								issued := fresh
								if test.grantReturned {
									issued = grant
								}
								body = fmt.Sprintf(
									`{"token":%q,"expires_at":%d,"endpoints":{"api":"https://%s"}}`,
									issued, expiry.Unix(), businessAPI,
								)
								exchanged = true
							case "/models":
								host, token, body = personalAPI, stored, catalog
								if test.body != "" {
									body = test.body
								}
								if exchanged {
									host, token = businessAPI, fresh
								} else if test.modelStatus != 0 {
									status = test.modelStatus
								}
							}
							if req.URL.Host != host || req.Header.Get("Authorization") != "Bearer "+token {
								t.Fatalf("unexpected destination or credential for %s", req.URL.Path)
							}
							return &http.Response{
								StatusCode: status, Body: io.NopCloser(strings.NewReader(body)),
								Header: http.Header{"Location": {"https://untrusted.invalid/models"}},
							}, nil
						},
					),
				)
				args := []string{
					"--config", configPath, "--output", outputPath, fmt.Sprintf("--pretty=%t", test.pretty),
				}
				if test.selectID {
					args = append(args, "--auths-dir", authDir, "--auth-id", "nested/selected.json")
				}
				var output bytes.Buffer
				err = run(ctx, args, &output, &output)
				raw, errRead := os.ReadFile(outputPath)
				if errRead != nil {
					t.Fatal(errRead)
				}
				if test.wantError != "" {
					if err == nil || !strings.Contains(
						err.Error(), test.wantError,
					) || string(raw) != "previous contents" {
						t.Fatalf("error=%v; original file preserved=%t", err, string(raw) == "previous contents")
					}
				} else {
					var compact bytes.Buffer
					if err != nil || json.Compact(&compact, raw) != nil || compact.String() != catalog ||
						(test.pretty && !bytes.HasSuffix(
							raw, []byte("\n"),
						)) || (!test.pretty && string(raw) != catalog) {
						t.Fatalf("incorrect catalog export: %v", err)
					}
				}
				if !slices.Equal(paths, test.paths) {
					t.Fatalf("request paths = %v, want %v", paths, test.paths)
				}
				if after, err := os.ReadFile(accountPath); err != nil || !bytes.Equal(after, credential) {
					t.Fatal("catalog command changed the credential file")
				}
				for _, secret := range []string{stored, fresh, grant} {
					if strings.Contains(output.String()+fmt.Sprint(err), secret) {
						t.Fatal("catalog command disclosed credential material")
					}
				}
			},
		)
	}
}

func TestCopilotCatalogOutputProtectsInputFiles(t *testing.T) {
	dir := t.TempDir()
	authDir := filepath.Join(dir, "auth")
	if err := os.Mkdir(authDir, 0o700); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(dir, "config.yaml")
	writeFixture(t, configPath, fmt.Sprintf("auth-dir: %q\n", authDir))
	for _, output := range []string{configPath, filepath.Join(authDir, "new", "catalog.json")} {
		if _, err := catalogOutputPath(output, configPath, authDir); err == nil {
			t.Fatalf("unsafe output path accepted: %s", output)
		}
	}
	t.Run(
		"alias into auth directory", func(t *testing.T) {
			alias := filepath.Join(dir, "alias")
			if err := os.Symlink(authDir, alias); err != nil {
				t.Skipf("symlink fixture unavailable: %v", err)
			}
			if _, err := catalogOutputPath(
				filepath.Join(alias, "new", "catalog.json"), configPath, authDir,
			); err == nil {
				t.Fatal("output directory alias bypassed the auth-directory check")
			}
		},
	)
}

func writeFixture(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}
