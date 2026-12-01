package api

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/api/handlers/management"
	"github.com/tidwall/gjson"
)

func TestFusionRegisteredManagementIdentityAndCapabilities(t *testing.T) {
	t.Setenv("MANAGEMENT_PASSWORD", "")
	server := newTestServerWithOptions(t, WithLocalManagementPassword("fixture-management-key"))
	t.Cleanup(server.quotaScheduler.Stop)
	request := func(method, path, token string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, nil)
		req.RemoteAddr = "127.0.0.1:43117"
		req.Header.Set("Origin", "https://management.example.invalid")
		if token != "" {
			req.Header.Set(management.SessionTokenHeader, token)
		}
		if method == http.MethodPost {
			req.Header.Set("Authorization", "Bearer fixture-management-key")
		}
		if method == http.MethodOptions {
			req.Header.Set("Access-Control-Request-Method", http.MethodGet)
		}
		rec := httptest.NewRecorder()
		server.engine.ServeHTTP(rec, req)
		return rec
	}
	const idPath = "/v0/management/server-id"
	const versionPath = "/v0/management/version"
	const sessionPath = "/v0/management/session"
	login := request(http.MethodPost, sessionPath, "")
	token := gjson.Get(login.Body.String(), "session_token").String()
	if login.Code != http.StatusCreated || token == "" {
		t.Fatalf("registered login returned %d", login.Code)
	}
	for _, method := range []string{http.MethodGet, http.MethodOptions} {
		rec := request(method, idPath, "")
		if method == http.MethodGet && rec.Code != http.StatusUnauthorized ||
			gjson.Get(rec.Body.String(), "server-id").Exists() {
			t.Fatalf(
				"unauthenticated %s exposed server identity or returned an unexpected status: %d", method, rec.Code,
			)
		}
	}
	first := request(http.MethodGet, idPath, token)
	second := request(http.MethodGet, idPath, token)
	id := gjson.Get(first.Body.String(), "server-id").String()
	if first.Code != http.StatusOK || second.Code != http.StatusOK || id == "" ||
		gjson.Get(
			second.Body.String(), "server-id",
		).String() != id || first.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("registered server identity did not remain stable and private: %d %d", first.Code, second.Code)
	}
	version := request(http.MethodGet, versionPath, token)
	for _, field := range []string{
		"plugins", "management_session_ttl", "payload_replace", "deployment_config_settings", "tls_handshake_timeout", "claude_native_tool_search_override", "vertex_openapi", "oauth_targeted_relogin", "oauth_session_proxy",
	} {
		if version.Code != http.StatusOK || gjson.Get(version.Body.String(), "features."+field).Type != gjson.True {
			t.Fatalf("version omitted enabled feature %s: %d", field, version.Code)
		}
	}
	if denied := request(http.MethodGet, versionPath, ""); denied.Code != http.StatusUnauthorized ||
		gjson.Get(denied.Body.String(), "features").Exists() {
		t.Fatal("an unauthenticated version request exposed management capability data")
	}
	if revoked := request(http.MethodDelete, sessionPath, token); revoked.Code != http.StatusNoContent {
		t.Fatalf("session revocation status=%d", revoked.Code)
	}
	if after := request(http.MethodGet, idPath, token); after.Code != http.StatusUnauthorized ||
		gjson.Get(after.Body.String(), "server-id").Exists() {
		t.Fatal("revoked session was accepted for management identity")
	}
}
