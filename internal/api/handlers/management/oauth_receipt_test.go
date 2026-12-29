package management

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	sdkAuth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/auth"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
)

func loginReceiptStatus(t *testing.T, h *Handler, state string) map[string]any {
	t.Helper()
	response := performOAuthSessionRequest(t, http.MethodGet, "/?state="+state+"&nonce=fixture", h.GetAuthStatus)
	if response.Code != http.StatusOK || response.Header().Get("Cache-Control") != "no-store" ||
		strings.Contains(response.Body.String(), "synthetic-private") ||
		strings.Contains(response.Body.String(), h.cfg.AuthDir) {
		t.Fatalf("unexpected login response, HTTP %d", response.Code)
	}
	return decodeOAuthSessionResponse(t, response)
}

func loginReceiptRecord(provider string) *coreauth.Auth {
	name := provider + "-Example.json"
	return &coreauth.Auth{
		ID: name, FileName: name, Provider: provider,
		Metadata: map[string]any{
			"type": provider, "email": "fixture@example.invalid", "access_token": "synthetic-private",
		},
	}
}

func TestOrdinaryOAuthReceiptIdentifiesPublishedFile(t *testing.T) {
	for _, provider := range []string{"anthropic", "antigravity", "devin"} {
		t.Run(
			provider, func(t *testing.T) {
				isolateDevinOAuthSessions(t)
				dir := t.TempDir()
				store := sdkAuth.NewFileTokenStore()
				manager := coreauth.NewManager(store, nil, nil)
				h := &Handler{cfg: &config.Config{AuthDir: dir}, tokenStore: store, authManager: manager}
				var lastGeneration float64
				for _, state := range []string{"first", "reuse"} {
					registerOAuthSessionForAuthDir(state, provider, "fixture", dir)
					if before := loginReceiptStatus(
						t, h, state,
					); before["credential"] != nil || before["saved"] != nil {
						t.Fatal("receipt before authorization")
					}
					record := loginReceiptRecord(normalizeAuthProvider(provider))
					record.Metadata["access_token"] = "synthetic-private-" + state
					path, err := h.saveOAuthTokenRecord(t.Context(), dir, state, provider, record)
					if err != nil {
						t.Fatal(err)
					}
					completeOAuthSession(state)
					got := loginReceiptStatus(t, h, state)
					receipt, _ := got["credential"].(map[string]any)
					auth, found := manager.GetByID(authIDForPath(path, dir))
					if !found || got["status"] != "ok" || got["authorized"] != true ||
						got["saved"] != true || got["adopted"] != true || len(receipt) != 4 ||
						receipt["name"] != filepath.Base(path) || receipt["auth_id"] != auth.ID ||
						receipt["auth_index"] != auth.EnsureIndex() ||
						receipt["generation"] != float64(auth.Generation) ||
						float64(auth.Generation) <= lastGeneration || len(manager.List()) != 1 {
						t.Fatalf("published receipt = %v", got)
					}
					lastGeneration = float64(auth.Generation)
					wrong := performOAuthSessionRequest(
						t, http.MethodGet, "/?state="+state+"&nonce=wrong", h.GetAuthStatus,
					)
					if wrong.Code != http.StatusUnauthorized || strings.Contains(wrong.Body.String(), auth.ID) {
						t.Fatal("receipt not restricted to the original attempt")
					}
				}
				first := loginReceiptStatus(t, h, "first")["credential"].(map[string]any)
				if first["generation"] == lastGeneration {
					t.Fatal("old login was attributed to a later credential")
				}
			},
		)
	}
}

func TestOrdinaryOAuthReceiptAntigravityConsent(t *testing.T) {
	isolateDevinOAuthSessions(t)
	const client = "registered-fixture.apps.example.invalid"
	t.Setenv("CPA_ANTIGRAVITY_OAUTH_CLIENT_ID", client)
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	http.DefaultTransport = roundTripFunc(
		func(req *http.Request) (*http.Response, error) {
			var body string
			switch req.URL.Path {
			case "/token":
				if err := req.ParseForm(); err != nil || req.PostForm.Get("client_id") != client ||
					req.PostForm.Get("code_verifier") == "" || req.PostForm.Has("client_secret") {
					return nil, errors.New("unexpected public client exchange")
				}
				body = `{"access_token":"synthetic-private","refresh_token":"synthetic-private","expires_in":3600}`
			case "/oauth2/v2/userinfo":
				body = `{"email":"account@example.invalid","verified_email":true}`
			case "/v1internal:loadCodeAssist":
				if req.Header.Get("X-Aicode-Account-Track") != "consumer" {
					return nil, errors.New("missing login account track")
				}
				body = `{"cloudaicompanionProject":"fixture"}`
			default:
				return nil, errors.New("unexpected request")
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
		},
	)
	h, router := newFusionAuthRouter(t, &config.Config{AuthDir: t.TempDir()})
	start := requestFusionManagement(
		router, http.MethodPost, "/oauth/start",
		`{"provider":"antigravity","nonce":"fixture"}`, true,
	)
	var login struct{ State, URL string }
	if err := json.Unmarshal(start.Body.Bytes(), &login); err != nil || start.Code != http.StatusOK {
		t.Fatalf("start failed: %d, %v", start.Code, err)
	}
	consent, err := url.Parse(login.URL)
	if err != nil || consent.Query().Get("client_id") != client || consent.Query().Get("code_challenge") == "" {
		t.Fatal("login did not use the configured public client with PKCE")
	}
	_, err = WriteOAuthCallbackFileForPendingSession("antigravity", login.State, "fixture-code", "")
	if err != nil {
		t.Fatal(err)
	}
	waitXAIManagementLogin(t, login.State, "")
	got := loginReceiptStatus(t, h, login.State)
	receipt, _ := got["credential"].(map[string]any)
	var list struct{ Files []map[string]any }
	files := requestFusionManagement(router, http.MethodGet, "/auth-files", "", true)
	if err := json.Unmarshal(files.Body.Bytes(), &list); err != nil || len(list.Files) != 1 {
		t.Fatalf("account list: %v", err)
	}
	for key, field := range map[string]string{
		"auth_id": "id", "auth_index": "auth_index", "generation": "auth_generation", "name": "name",
	} {
		if receipt[key] == nil || receipt[key] != list.Files[0][field] {
			t.Errorf("receipt and account list disagree on %s", key)
		}
	}
	if got["saved"] != true || got["adopted"] != true {
		t.Fatal("completed login missing runtime status")
	}
}

func TestOrdinaryOAuthReceiptSeparatesFileAndRuntime(t *testing.T) {
	for _, scenario := range []string{"save-failed", "hook-failed", "delayed", "replaced"} {
		t.Run(
			scenario, func(t *testing.T) {
				isolateDevinOAuthSessions(t)
				dir := t.TempDir()
				store := sdkAuth.NewFileTokenStore()
				h := &Handler{cfg: &config.Config{AuthDir: dir}, tokenStore: store}
				registerOAuthSessionForAuthDir(scenario, "devin", "fixture", dir)
				fail := func(context.Context, *coreauth.Auth) error { return errors.New("synthetic-private") }
				switch scenario {
				case "save-failed":
					h.postAuthHook = fail
				case "hook-failed":
					h.authManager = coreauth.NewManager(store, nil, nil)
					h.SetPostAuthPersistHook(fail)
				}
				path, err := h.saveOAuthTokenRecord(t.Context(), dir, scenario, "devin", loginReceiptRecord("devin"))
				if err != nil {
					setOAuthSaveError(scenario, err, "failed to publish")
				} else {
					completeOAuthSession(scenario)
				}
				got := loginReceiptStatus(t, h, scenario)
				if got["authorized"] != true || got["adopted"] == true {
					t.Fatalf("premature adoption = %v", got)
				}
				if scenario == "save-failed" {
					if got["saved"] == true || got["credential"] != nil || got["status"] != "error" {
						t.Fatal(got)
					}
					return
				}
				if got["saved"] != true || got["adopted"] != false || got["credential"] == nil {
					t.Fatal(got)
				}
				if scenario == "hook-failed" {
					if got["status"] != "error" {
						t.Fatal(got)
					}
					return
				}
				h.authManager = coreauth.NewManager(store, nil, nil)
				var raw []byte
				if scenario == "replaced" {
					raw = []byte(`{"type":"devin","access_token":"replacement"}`)
				}
				if err := h.registerAuthFromFile(t.Context(), dir, path, raw); err != nil {
					t.Fatal(err)
				}
				got = loginReceiptStatus(t, h, scenario)
				if got["adopted"] != (scenario == "delayed") {
					t.Fatalf("delayed adoption = %v", got)
				}
			},
		)
	}
}
