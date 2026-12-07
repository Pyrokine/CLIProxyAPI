package auth_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/auth"
)

func TestAntigravityScopeSurvivesHeadlessOAuthAndPersistence(t *testing.T) {
	for _, scope := range []string{
		"", "https://www.googleapis.com/auth/cloud-platform",
		"scope-a https://www.googleapis.com/auth/cloud-platform scope-b",
	} {
		t.Run(
			scope, func(t *testing.T) {
				calls := 0
				client := &http.Client{
					Transport: antigravityRoundTripper(
						func(req *http.Request) (*http.Response, error) {
							calls++
							switch {
							case req.URL.Host == "oauth2.googleapis.com" && req.URL.Path == "/token":
								body, _ := json.Marshal(
									map[string]any{
										"access_token": "synthetic-access", "refresh_token": "synthetic-refresh",
										"expires_in": 3600, "scope": scope,
									},
								)
								return antigravityResponse(200, string(body)), nil
							case req.URL.Host == "www.googleapis.com":
								return antigravityResponse(200, `{"email":"scope-test@example.invalid"}`), nil
							case strings.HasSuffix(req.URL.Path, ":loadCodeAssist"):
								return antigravityResponse(200, `{"cloudaicompanionProject":"synthetic-project"}`), nil
							default:
								return nil, fmt.Errorf("unexpected synthetic OAuth request: %s", req.URL)
							}
						},
					),
				}
				record, err := auth.CompleteAntigravityOAuth(
					t.Context(), "synthetic-code", "http://127.0.0.1:1/oauth-callback", client,
				)
				if err != nil || calls != 3 {
					t.Fatalf("OAuth result=%v calls=%d", err, calls)
				}
				store := auth.NewFileTokenStore()
				store.SetBaseDir(t.TempDir())
				if _, err := store.Save(t.Context(), record); err != nil {
					t.Fatal(err)
				}
				loaded, err := store.List(t.Context())
				if err != nil || len(loaded) != 1 {
					t.Fatalf("persisted OAuth reload=%v records=%d", err, len(loaded))
				}
				for _, metadata := range []map[string]any{record.Metadata, loaded[0].Metadata} {
					value, present := metadata["scope"]
					if present != (scope != "") || present && value != scope {
						t.Fatalf("scope=%q, persisted value=%v present=%t", scope, value, present)
					}
				}
			},
		)
	}
}
