package management

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/auth/claude"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	sdkAuth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/auth"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	"github.com/gin-gonic/gin"
)

func TestClaudeManagementLoginKeepsProfileFailureDistinct(t *testing.T) {
	for _, test := range []struct {
		name                                     string
		resolved                                 bool
		organization, wantOrganization, wantTier string
	}{
		{"successful-change", true, "pro", "pro", ""},
		{"successful-empty", true, "", "", ""},
		{"failed-profile", false, "", "max", "tier_20x"},
	} {
		t.Run(
			test.name, func(t *testing.T) {
				dir := t.TempDir()
				name := claude.CredentialFileName("user@example.invalid", "organization-a", "account-a")
				path := filepath.Join(dir, name)
				previous := map[string]any{
					"type": "claude", "email": "user@example.invalid", "organization_uuid": "organization-a",
					"account_uuid": "account-a", "organization_type": "max", "rate_limit_tier": "tier_20x",
					"note": "keep", "prefix": "team", "proxy_url": "http://proxy.example.invalid",
				}
				raw, err := json.Marshal(previous)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, raw, 0o600); err != nil {
					t.Fatal(err)
				}
				store := sdkAuth.NewFileTokenStore()
				store.SetBaseDir(dir)
				h := &Handler{cfg: &config.Config{AuthDir: dir}, tokenStore: store}
				storage := &claude.TokenStorage{
					Email: "user@example.invalid", OrganizationUUID: "organization-a", AccountUUID: "account-a",
					AccessToken: "new", OrganizationType: test.organization, ProfileResolved: test.resolved,
				}
				metadata := map[string]any{
					"email": storage.Email, "organization_uuid": storage.OrganizationUUID,
					"account_uuid": storage.AccountUUID,
				}
				if storage.OrganizationType != "" {
					metadata["organization_type"] = storage.OrganizationType
				}
				record := &coreauth.Auth{
					ID: name, FileName: name, Provider: "claude", Storage: storage, Metadata: metadata,
				}
				if _, err := h.saveTokenRecord(coreauth.WithAuthCreationIntent(t.Context()), dir, record); err != nil {
					t.Fatal(err)
				}
				raw, err = os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				saved, err := coreauth.DecodeCredentialMetadata(raw)
				if err != nil {
					t.Fatal(err)
				}
				for key, want := range map[string]string{
					"organization_type": test.wantOrganization, "rate_limit_tier": test.wantTier,
				} {
					got, exists := saved[key]
					if want == "" && exists || want != "" && got != want {
						t.Fatalf("saved %s = %#v, want %q", key, got, want)
					}
				}
				if saved["note"] != "keep" || saved["prefix"] != "team" ||
					saved["proxy_url"] != "http://proxy.example.invalid" || saved["access_token"] != "new" {
					t.Fatalf("login settings = %#v", saved)
				}
			},
		)
	}
}

func TestClaudePlanProjectionUsesCurrentMetadata(t *testing.T) {
	for _, test := range []struct {
		name, provider             string
		organization, tier         any
		wantOrganization, wantTier string
	}{
		{"claude", "claude", " max ", " tier_20x ", "max", "tier_20x"},
		{"removed-tier", "claude", "pro", nil, "pro", ""},
		{"empty", "claude", " ", "", "", ""},
		{"invalid", "claude", true, 7, "", ""},
		{"other-provider", "codex", "max", "tier_20x", "", ""},
	} {
		t.Run(
			test.name, func(t *testing.T) {
				dir := t.TempDir()
				metadata := map[string]any{
					"type": test.provider, "organization_type": test.organization, "rate_limit_tier": test.tier,
				}
				path := filepath.Join(dir, "credential.json")
				raw, err := json.Marshal(metadata)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, raw, 0o600); err != nil {
					t.Fatal(err)
				}
				h := &Handler{cfg: &config.Config{AuthDir: dir}}
				entry := h.buildAuthFileEntry(
					&coreauth.Auth{
						ID: "credential.json", Provider: test.provider, Metadata: metadata,
						Attributes: map[string]string{"path": path},
						Storage:    &claude.TokenStorage{OrganizationType: "stale-max", RateLimitTier: "stale-tier"},
					},
				)
				response := httptest.NewRecorder()
				ctx, _ := gin.CreateTestContext(response)
				ctx.Request = httptest.NewRequest(http.MethodGet, "/v0/management/auth-files", nil)
				h.ListAuthFiles(ctx)
				var payload struct {
					Files []map[string]any `json:"files"`
				}
				if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil || len(payload.Files) != 1 {
					t.Fatalf("disk list = %s, %v", response.Body, err)
				}
				for _, actual := range []map[string]any{entry, payload.Files[0]} {
					for key, want := range map[string]string{
						"organization_type": test.wantOrganization, "rate_limit_tier": test.wantTier,
					} {
						got, exists := actual[key]
						if want == "" && exists || want != "" && got != want {
							t.Fatalf("%s = %#v, want %q", key, got, want)
						}
					}
				}
			},
		)
	}
}

func TestAuthFileRecoveryProjectionUsesBooleanAndAction(t *testing.T) {
	h := &Handler{}
	auth := &coreauth.Auth{
		ID: "recovery.json", Provider: "claude", Metadata: map[string]any{"refresh_token": "synthetic"},
		Attributes: map[string]string{"path": filepath.Join(t.TempDir(), "recovery.json")},
	}
	entry := h.buildAuthFileEntry(auth)
	if required, ok := entry["requires_sign_in"].(bool); !ok || required {
		t.Fatalf("healthy renewal flag = %#v", entry["requires_sign_in"])
	}
	auth.LastError = &coreauth.Error{
		Code: "refresh_token_expired", Message: "expired", HTTPStatus: http.StatusUnauthorized,
	}
	entry = h.buildAuthFileEntry(auth)
	if entry["requires_sign_in"] != true || entry["renewal_state"] != "sign_in_required" ||
		entry["next_action"] != "sign_in" {
		t.Fatalf("recovery projection = %#v", entry)
	}
}

func TestClaudeManagementSavePreservesDifferentOrganizationsForSameEmail(t *testing.T) {
	previousSessions := oauthSessions
	oauthSessions = newOAuthSessionStore(time.Minute)
	t.Cleanup(func() { oauthSessions = previousSessions })
	const email, account = "synthetic-user@example.invalid", "synthetic-same-account"
	for _, withManager := range []bool{false, true} {
		name := "file_only"
		if withManager {
			name = "runtime_publication"
		}
		t.Run(
			name, func(t *testing.T) {
				dir := t.TempDir()
				store := sdkAuth.NewFileTokenStore()
				store.SetBaseDir(dir)
				h := &Handler{cfg: &config.Config{AuthDir: dir}, tokenStore: store}
				if withManager {
					h.authManager = coreauth.NewManager(store, nil, nil)
				}
				publications := 0
				h.postAuthPersistHook = func(_ context.Context, saved *coreauth.Auth) error {
					if saved.Provider != "claude" || saved.Metadata["email"] != email ||
						saved.Metadata["account_uuid"] != account {
						t.Fatalf("publication lost Claude identity: %+v", saved)
					}
					publications++
					return nil
				}
				for _, entry := range []struct{ organization, token string }{
					{"synthetic-org-a", "synthetic-token-a"},
					{"synthetic-org-b", "synthetic-token-b"},
					{"synthetic-org-a", "synthetic-token-a-updated"},
				} {
					storage := &claude.TokenStorage{
						Email: email, AccountUUID: account, OrganizationUUID: entry.organization,
						OrganizationName: entry.organization, AccessToken: entry.token,
					}
					fileName := claude.CredentialFileName(storage.Email, storage.OrganizationUUID, storage.AccountUUID)
					record := &coreauth.Auth{
						ID: fileName, FileName: fileName, Provider: "claude", Storage: storage,
						Metadata: map[string]any{
							"email": storage.Email, "account_uuid": storage.AccountUUID,
							"organization_uuid": storage.OrganizationUUID,
							"organization_name": storage.OrganizationName,
						},
					}
					state := "synthetic-save-" + entry.token
					registerOAuthSessionForAuthDir(state, "anthropic", "", dir)
					savedPath, err := h.saveOAuthTokenRecord(t.Context(), dir, state, "anthropic", record)
					if err != nil || savedPath != filepath.Join(dir, fileName) {
						t.Fatalf("saved path=%q err=%v", savedPath, err)
					}
					completeOAuthSession(state)
				}
				files, err := filepath.Glob(filepath.Join(dir, "*.json"))
				if err != nil || len(files) != 2 || publications != 3 {
					t.Fatalf("credential files=%d publications=%d err=%v", len(files), publications, err)
				}
				if withManager && len(h.authManager.List()) != 2 {
					t.Fatalf(
						"same-email organizations collapsed into %d runtime credentials", len(h.authManager.List()),
					)
				}
				for organization, token := range map[string]string{
					"synthetic-org-a": "synthetic-token-a-updated",
					"synthetic-org-b": "synthetic-token-b",
				} {
					fileName := claude.CredentialFileName(email, organization, account)
					raw, err := os.ReadFile(filepath.Join(dir, fileName))
					if err != nil {
						t.Fatal(err)
					}
					var saved map[string]any
					if err := json.Unmarshal(raw, &saved); err != nil {
						t.Fatal(err)
					}
					if saved["email"] != email || saved["organization_uuid"] != organization ||
						saved["organization_name"] != organization ||
						saved["account_uuid"] != account ||
						saved["access_token"] != token {
						t.Fatalf("persisted organization identity=%v", saved)
					}
					if withManager {
						current, exists := h.authManager.GetByID(fileName)
						if !exists || current.FileName != fileName ||
							current.Metadata["organization_uuid"] != organization ||
							current.Metadata["access_token"] != token {
							t.Fatalf("runtime organization credential=%+v", current)
						}
					}
				}
			},
		)
	}
}
