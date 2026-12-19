package management

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	sdkAuth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/auth"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
)

func TestGoogleUltraManagementLoginAndCallback(t *testing.T) {
	isolateDevinOAuthSessions(t)
	cfg := &config.Config{AuthDir: t.TempDir()}
	h := NewHandlerWithoutConfigFilePath(cfg, nil)
	const route = "/google-ultra-auth-url"
	rec := performOAuthSessionRequest(t, http.MethodGet, route, h.RequestGoogleUltraToken)
	if rec.Code != http.StatusServiceUnavailable || len(oauthSessions.sessions) != 0 {
		t.Fatalf("unconfigured OAuth status %d", rec.Code)
	}
	cfg.GoogleUltra = config.GoogleUltraConfig{
		ClientID: "synthetic", ClientSecret: "secret-fixture", ClientVersion: "test/1",
	}
	h = NewHandlerWithoutConfigFilePath(cfg, nil)
	router := newDevinOAuthTestRouter(h)
	router.POST("/oauth/start", h.StartOAuth)
	post := func(path, body, nonce string, want int) map[string]any {
		t.Helper()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(oauthNonceHeader, nonce)
		router.ServeHTTP(rec, req)
		if rec.Code != want || strings.Contains(rec.Body.String(), cfg.GoogleUltra.ClientSecret) {
			t.Fatalf("unexpected %s response, status=%d", path, rec.Code)
		}
		return decodeOAuthSessionResponse(t, rec)
	}
	start := post("/oauth/start", `{"provider":"google-ultra","nonce":"initiator"}`, "initiator", 200)
	state, _ := start["state"].(string)
	raw, _ := start["url"].(string)
	u, err := url.Parse(raw)
	if err != nil || state == "" || u.Query().Get("state") != state || u.Query().Get("nonce") == "initiator" ||
		u.Query().Get("code_challenge_method") != "S256" || u.Query().Has("code_verifier") {
		t.Fatal("management did not return an independent Google challenge")
	}
	callback := `{"provider":"google-ultra","state":"` + state + `","error":"access_denied"}`
	post("/oauth-callback", callback, "foreign", http.StatusForbidden)
	post("/oauth-callback", strings.Replace(callback, "google-ultra", "gemini", 1), "initiator", 400)
	if got := post("/oauth-callback", callback, "initiator", 200); got["phase"] != "accepted" {
		t.Fatal("callback was not accepted")
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if session, ok := oauthSessions.get(state); ok && session.Status != "" {
			if session.Completed || session.Saving || !strings.Contains(session.Status, "declined") {
				t.Fatalf("unexpected terminal state %q", session.Status)
			}
			if _, err := WriteOAuthCallbackFileForPendingSession("google-ultra", state, "synthetic", ""); err == nil {
				t.Fatal("completed callback reused")
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("OAuth callback did not terminate")
}

func TestGoogleUltraTargetIdentityAndStorage(t *testing.T) {
	isolateDevinOAuthSessions(t)
	if slices.Contains(oauthTargetedProviderNames(false, false), "google-ultra") ||
		!slices.Contains(oauthTargetedProviderNames(false, true), "google-ultra") {
		t.Fatal("targeted provider list ignored configuration")
	}
	dir := t.TempDir()
	store := sdkAuth.NewFileTokenStore()
	manager := coreauth.NewManager(store, nil, nil)
	h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: dir}, manager, withTokenStore(store))
	record := &coreauth.Auth{
		ID: "google-ultra-fixture.json", FileName: "google-ultra-fixture.json", Provider: "google-ultra",
		Metadata: map[string]any{
			"type": "google-ultra", "account_id": "first", "access_token": "fake-access",
			"refresh_token": "fake-refresh", "email": "example@example.invalid",
			"dpop": map[string]any{"nonce": "sample"},
		},
	}
	identity := oauthIdentityForAuth("google-ultra", record)
	other := record.Clone()
	other.Metadata["account_id"] = "other"
	if identity.matches(oauthIdentityForAuth("google-ultra", other)) {
		t.Fatal("matched an account by email")
	}
	const state = "google-ultra-save"
	registerOAuthSessionForAuthDir(state, record.Provider, "", dir)
	if _, err := h.saveOAuthTokenRecord(t.Context(), dir, state, record.Provider, record); err != nil {
		t.Fatal(err)
	}
	completeOAuthSession(state)
	fi, err := os.Stat(filepath.Join(dir, record.FileName))
	if err != nil || fi.Mode().Perm()&0077 != 0 || len(manager.List()) != 1 {
		t.Fatalf("credential publication: %v", err)
	}
	loaded := manager.List()[0]
	if loaded.AuthKind() != coreauth.AuthKindOAuth || loaded.Metadata["dpop"].(map[string]any)["nonce"] != "sample" {
		t.Fatal("manager lost grant binding")
	}
}
