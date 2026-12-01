package main

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	sdkauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/auth"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
)

func TestCatalogCredentialDetectionAllowsPublicPlanLabels(t *testing.T) {
	auth := &coreauth.Auth{
		Attributes: map[string]string{
			"plan_type":      "enterprise",
			"header:X-Token": "synthetic-attribute-secret",
		},
		Metadata: map[string]any{
			"plan_type": "enterprise", "access_token": "synthetic-access-secret",
			"refresh_token": "synthetic-refresh-secret",
		},
	}
	secrets := credentialSecrets(auth, "synthetic-explicit-secret")
	if containsCredentialMaterial(
		[]byte(`{"models":[{"slug":"gpt-fixture","description":"enterprise subscription"}]}`), secrets,
	) {
		t.Fatal("public subscription text treated as credential material")
	}
	for _, secret := range []string{
		"synthetic-access-secret", "synthetic-refresh-secret", "synthetic-attribute-secret", "synthetic-" +
			"explicit-secret",
	} {
		if !containsCredentialMaterial([]byte(secret), secrets) {
			t.Fatalf("credential detection lost %q", secret)
		}
	}
}

func TestCodexCatalogRefreshRespectsPersistedVersion(t *testing.T) {
	const original = (`{"type":"codex","access_token":"synthetic-expired-access",` +
		`"refresh_token":"synthetic-outgoing-grant",`) +
		`"id_token":"synthetic-existing-id","expired":"2000-01-01T00:00:00Z","extension":{"number":9007199254740993}}`
	const replacement = (`{"type":"codex","access_token":"synthetic-newer-access",` +
		`"refresh_token":"synthetic-newer-grant"}`)
	const refreshed = `{"access_token":"synthetic-renewed-access",` +
		`"refresh_token":"synthetic-rotated-grant","expires_in":3600}`
	for _, stage := range []string{"none", "before send", "in flight", "removed in flight"} {
		t.Run(
			stage, func(t *testing.T) {
				dir := t.TempDir()
				path := filepath.Join(dir, "codex.json")
				if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
					t.Fatal(err)
				}
				store := sdkauth.NewFileTokenStore()
				store.SetBaseDir(dir)
				accounts, err := store.List(t.Context())
				if err != nil || len(accounts) != 1 {
					t.Fatalf("list credentials: %v", err)
				}
				auth := accounts[0]
				replace := func() {
					t.Helper()
					if err := os.WriteFile(path, []byte(replacement), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				if stage == "before send" {
					replace()
				}
				calls := 0
				ctx := util.WithRoundTripper(
					t.Context(), roundTripFunc(
						func(request *http.Request) (*http.Response, error) {
							calls++
							if request.Method != http.MethodPost || request.URL.Host != "auth.openai.com" ||
								request.URL.Path != "/oauth/token" || request.ParseForm() != nil ||
								request.Form.Get("refresh_token") != "synthetic-outgoing-grant" {
								t.Fatal("unexpected synthetic refresh request")
							}
							if stage == "in flight" {
								replace()
							}
							if stage == "removed in flight" {
								if err := os.Remove(path); err != nil {
									t.Fatal(err)
								}
							}
							return response(http.StatusOK, refreshed), nil
						},
					),
				)

				token, changed, err := ensureAccessToken(ctx, store, auth)
				wantCalls := 1
				if stage == "before send" {
					wantCalls = 0
				}
				if calls != wantCalls {
					t.Fatalf("refresh sent %d requests, want %d", calls, wantCalls)
				}
				data, errRead := os.ReadFile(path)
				if stage != "none" {
					if err == nil || changed || token != "" ||
						auth.Metadata["access_token"] != "synthetic-expired-access" {
						t.Fatal("a stale refresh result was published")
					}
					if stage == "removed in flight" {
						if !os.IsNotExist(errRead) {
							t.Fatalf("removed credential reappeared: %v", errRead)
						}
					} else if errRead != nil || string(data) != replacement {
						t.Fatal("concurrent credential update was overwritten")
					}
					return
				}
				if err != nil || errRead != nil || !changed || token != "synthetic-renewed-access" {
					t.Fatalf("could not save the synthetic refresh: %v %v", err, errRead)
				}
				metadata, err := coreauth.DecodeCredentialMetadata(data)
				if err != nil || metadata["refresh_token"] != "synthetic-rotated-grant" ||
					metadata["access_token"] != token || metadata["id_token"] != "synthetic-existing-id" ||
					!strings.Contains(string(data), `"number":9007199254740993`) {
					t.Fatal("saved credential lost the rotated grant or existing metadata")
				}
			},
		)
	}
}
