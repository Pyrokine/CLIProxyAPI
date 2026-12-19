package claude

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/misc"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
)

func TestClaudeUpstreamProfilePlanAuthority(t *testing.T) {
	for _, tc := range []struct {
		name, profile, wantOrganization, wantTier string
		profileStatus                             int
		resolved                                  bool
	}{
		{
			"resolved",
			`{"account":{"uuid":"profile-account"},` +
				`"organization":{"organization_type":"team","rate_limit_tier":"tier-team"}}`,
			"team", "tier-team", 200, true,
		},
		{"omitted", `{"account":{"uuid":"new-account"},"organization":{}}`, "", "", 200, true},
		{"failed", `{"error":"unavailable"}`, "pro", "tier-pro", 503, false},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				service := &Auth{
					httpClient: &http.Client{
						Transport: roundTripFunc(
							func(req *http.Request) (*http.Response, error) {
								code := http.StatusOK
								body := `{"access_token":"synthetic-access","refresh_token":"synthetic-refresh",` +
									`"expires_in":3600,` +
									`"account":{"email_address":"fixture@example.invalid","uuid":"token-account"},` +
									`"organization":{"uuid":"token-org","organization_type":"pro",` +
									`"rate_limit_tier":"tier-pro"}}`
								if req.URL.Path == "/api/oauth/profile" {
									code, body = tc.profileStatus, tc.profile
								}
								if strings.Contains(req.URL.Path, "roles") {
									body = `{}`
								}
								return &http.Response{
									StatusCode: code, Header: make(http.Header),
									Body: io.NopCloser(strings.NewReader(body)), Request: req,
								}, nil
							},
						),
					},
				}
				for _, refresh := range []bool{false, true} {
					var data *TokenData
					if refresh {
						var err error
						data, err = service.RefreshTokens(t.Context(), "synthetic-refresh-"+tc.name)
						if err != nil {
							t.Fatal(err)
						}
					} else {
						bundle, err := service.ExchangeCodeForTokens(
							t.Context(), "synthetic-code", "synthetic-state",
							&misc.PKCECodes{CodeVerifier: "synthetic-verifier"},
						)
						if err != nil {
							t.Fatal(err)
						}
						data = &bundle.TokenData
					}
					if data.OrganizationType != tc.wantOrganization || data.RateLimitTier != tc.wantTier ||
						data.ProfileResolved != tc.resolved {
						t.Fatalf(
							"refresh=%v plan=%q/%q resolved=%v", refresh, data.OrganizationType, data.RateLimitTier,
							data.ProfileResolved,
						)
					}
					if data.Email != "fixture@example.invalid" || data.OrganizationUUID != "token-org" {
						t.Fatal("profile omissions erased token identity")
					}
				}
			},
		)
	}
}

func TestClaudeUpstreamApplyPlanAndPersistence(t *testing.T) {
	for _, tc := range []struct {
		name               string
		data               TokenData
		organization, tier string
	}{
		{"failed-profile", TokenData{AccessToken: "new-access"}, "pro", "old-tier"},
		{"resolved-empty", TokenData{AccessToken: "new-access", ProfileResolved: true}, "", ""},
		{"changed-organization", TokenData{AccessToken: "new-access", OrganizationType: "team"}, "team", ""},
		{"updated-tier", TokenData{RateLimitTier: "new-tier"}, "pro", "new-tier"},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				storage := &TokenStorage{
					AccessToken: "old-access", OrganizationType: "pro", RateLimitTier: "old-tier",
					DeviceIDs: []string{"device"},
				}
				a := &coreauth.Auth{
					Provider: "claude", Storage: storage, Metadata: map[string]any{
						"organization_type": "pro", "rate_limit_tier": "old-tier", "custom_note": "keep",
					}, Attributes: map[string]string{"organization_type": "pro", "rate_limit_tier": "old-tier"},
				}
				ApplyTokenData(a, &tc.data)
				current := a.Storage.(*TokenStorage)
				if current == storage || storage.OrganizationType != "pro" || storage.RateLimitTier != "old-tier" {
					t.Fatal("runtime mutated the storage snapshot")
				}
				if current.OrganizationType != tc.organization || current.RateLimitTier != tc.tier ||
					current.Metadata["custom_note"] != "keep" {
					t.Fatalf("storage=%+v", current)
				}
				path := filepath.Join(t.TempDir(), "credential.json")
				if err := current.SaveTokenToFile(path); err != nil {
					t.Fatal(err)
				}
				raw, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				var saved map[string]any
				if err = json.Unmarshal(raw, &saved); err != nil {
					t.Fatal(err)
				}
				for key, want := range map[string]string{
					"organization_type": tc.organization, "rate_limit_tier": tc.tier,
				} {
					actual, _ := saved[key].(string)
					if actual != want {
						t.Fatalf("%s=%q want %q", key, actual, want)
					}
				}
				if strings.Contains(string(raw), "ProfileResolved") || strings.Contains(
					string(raw), "profile_resolved",
				) {
					t.Fatal("transient profile outcome was persisted")
				}
			},
		)
	}
}

func TestClaudeUpstreamEmptyMetadataClearsStoredPlan(t *testing.T) {
	storage := &TokenStorage{OrganizationType: "stale", RateLimitTier: "stale", Metadata: map[string]any{}}
	path := filepath.Join(t.TempDir(), "credential.json")
	if err := storage.SaveTokenToFile(path); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "organization_type") || strings.Contains(string(raw), "rate_limit_tier") {
		t.Fatalf("stale storage restored plan: %s", raw)
	}
}
