package auth_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	claudeauth "github.com/Pyrokine/CLIProxyAPI/v6/internal/auth/claude"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
)

func TestClaudeUpstreamReloginPlanAuthority(t *testing.T) {
	for _, tc := range []struct {
		name               string
		data               claudeauth.TokenData
		old                map[string]any
		organization, tier string
	}{
		{
			"failed-profile", claudeauth.TokenData{},
			map[string]any{"organization_type": "pro", "rate_limit_tier": "tier-old"}, "pro", "tier-old",
		},
		{
			"failed-profile-new-tier", claudeauth.TokenData{RateLimitTier: "tier-new"},
			map[string]any{"organization_type": "pro", "rate_limit_tier": "tier-old"}, "pro", "tier-new",
		},
		{
			"failed-profile-changed-organization", claudeauth.TokenData{OrganizationType: "team"},
			map[string]any{"organization_type": "pro", "rate_limit_tier": "tier-old"}, "team", "",
		},
		{
			"resolved-empty", claudeauth.TokenData{ProfileResolved: true},
			map[string]any{"organization_type": "pro", "rate_limit_tier": "tier-old"}, "", "",
		},
		{
			"resolved-partial", claudeauth.TokenData{ProfileResolved: true, OrganizationType: "team"},
			map[string]any{"organization_type": "pro", "rate_limit_tier": "tier-old"}, "team", "",
		},
		{
			"invalid-old", claudeauth.TokenData{}, map[string]any{"organization_type": 123, "rate_limit_tier": " "}, "",
			"",
		},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				service := &claudeauth.Auth{}
				storage := service.CreateTokenStorage(&claudeauth.AuthBundle{TokenData: tc.data})
				target := &coreauth.Auth{
					Provider: "claude", Storage: storage, Metadata: map[string]any{"email": "fixture@example.invalid"},
				}
				if storage.OrganizationType != "" {
					target.Metadata["organization_type"] = storage.OrganizationType
				}
				if storage.RateLimitTier != "" {
					target.Metadata["rate_limit_tier"] = storage.RateLimitTier
				}
				tc.old["weight"] = 7
				if err := coreauth.MergeExistingAuthMetadata(target, tc.old); err != nil {
					t.Fatal(err)
				}
				for key, want := range map[string]string{
					"organization_type": tc.organization, "rate_limit_tier": tc.tier,
				} {
					actual, _ := target.Metadata[key].(string)
					if actual != want {
						t.Fatalf("%s=%q want %q", key, actual, want)
					}
				}
				if target.Metadata["weight"] != int64(7) || target.Attributes["weight"] != "7" {
					t.Fatal("lost user settings")
				}
				path := filepath.Join(t.TempDir(), "auth.json")
				if err := storage.SaveTokenToFile(path); err != nil {
					t.Fatal(err)
				}
				raw, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				var loaded claudeauth.TokenStorage
				if err = json.Unmarshal(raw, &loaded); err != nil {
					t.Fatal(err)
				}
				if loaded.OrganizationType != tc.organization || loaded.RateLimitTier != tc.tier ||
					loaded.ClaudeProfileResolved() {
					t.Fatalf("persisted plan=%+v", loaded)
				}
				if strings.Contains(string(raw), "ProfileResolved") {
					t.Fatal("profile outcome persisted")
				}
			},
		)
	}
}
