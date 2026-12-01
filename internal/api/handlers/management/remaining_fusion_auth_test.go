package management

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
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
	"github.com/gin-gonic/gin"
)

const managementFixturePassword = "fixture-management-password"

func requestFusionManagement(
	router http.Handler,
	method, path, body string,
	authenticated bool,
) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, "/v0/management"+path, strings.NewReader(body))
	request.RemoteAddr = "127.0.0.1:43117"
	if authenticated {
		request.Header.Set("Authorization", "Bearer "+managementFixturePassword)
	}
	if body != "" {
		request.Header.Set("Content-Type", "application/json")
	}
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request)
	return recorder
}

func newFusionAuthRouter(t *testing.T, cfg *config.Config) (*Handler, *gin.Engine) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	store := sdkAuth.NewFileTokenStore()
	store.SetBaseDir(cfg.AuthDir)
	manager := coreauth.NewManager(store, nil, nil)
	h := NewHandlerWithoutConfigFilePath(cfg, manager, withEnvSecret(""), withTokenStore(store))
	h.SetLocalPassword(managementFixturePassword)
	t.Cleanup(func() { _ = h.Close() })
	router := gin.New()
	group := router.Group("/v0/management", h.middleware())
	group.GET("/auth-files", h.ListAuthFiles)
	group.POST("/auth-files", h.UploadAuthFile)
	group.PATCH("/auth-files/fields", h.PatchAuthFileFields)
	group.GET("/antigravity-auth-url", h.RequestAntigravityToken)
	group.GET("/anthropic-auth-url", h.RequestAnthropicToken)
	group.POST("/oauth-callback", h.PostOAuthCallback)
	group.POST("/oauth/start", h.StartOAuth)
	group.GET("/get-auth-status", h.GetAuthStatus)
	return h, router
}

func TestFusionAuthFileExclusionsValidateBeforePublication(t *testing.T) {
	dir := t.TempDir()
	h, router := newFusionAuthRouter(
		t, &config.Config{
			AuthDir: dir, OAuthExcludedModels: map[string][]string{"codex": {"global-*"}},
		},
	)
	const name = "fixture.json"
	const path = "/auth-files?name=" + name
	const valid = `{"type":"codex","auth_kind":"oauth","access_token":"fixture-access"}`
	if rec := requestFusionManagement(router, http.MethodPost, path, valid, true); rec.Code != http.StatusOK {
		t.Fatalf("upload status=%d: %s", rec.Code, rec.Body)
	}
	file := filepath.Join(dir, name)
	before, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{
		`{`, `{"type":42}`, `{"type":"codex","excluded_models":"fixture"}`,
		`{"type":"codex","excluded_models":["fixture",null]}`,
	} {
		if rec := requestFusionManagement(router, http.MethodPost, path, bad, true); rec.Code != http.StatusBadRequest {
			t.Fatalf("invalid upload status=%d: %s", rec.Code, rec.Body)
		}
	}
	tooLarge := valid + strings.Repeat(" ", authUploadByteLimit+1-len(valid))
	if rec := requestFusionManagement(
		router, http.MethodPost, path, tooLarge, true,
	); rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized upload status=%d: %s", rec.Code, rec.Body)
	}
	var upload bytes.Buffer
	writer := multipart.NewWriter(&upload)
	for _, item := range []struct{ name, data string }{
		{"second.json", valid}, {name, `{"type":"codex","excluded_models":[42]}`},
	} {
		part, err := writer.CreateFormFile("file", item.name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(part, item.data); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/v0/management/auth-files", &upload)
	request.RemoteAddr = "127.0.0.1:43117"
	request.Header.Set("Authorization", "Bearer "+managementFixturePassword)
	request.Header.Set("Content-Type", writer.FormDataContentType())
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request)
	var mixed struct {
		Uploaded int
		Files    []string
		Failed   []struct{ Name string }
	}
	if recorder.Code != http.StatusMultiStatus || json.Unmarshal(recorder.Body.Bytes(), &mixed) != nil ||
		mixed.Uploaded != 1 || !slices.Equal(mixed.Files, []string{"second.json"}) ||
		len(mixed.Failed) != 1 || mixed.Failed[0].Name != name {
		t.Fatalf("mixed multipart result: %d %s", recorder.Code, recorder.Body)
	}
	const edit = "/auth-files/fields"
	for _, bad := range []string{`42`, `{"bad":"rule"}`, `[null]`, `["fixture",42]`} {
		payload := `{"name":"` + name + `","excluded_models":` + bad + `}`
		if rec := requestFusionManagement(
			router, http.MethodPatch, edit, payload, true,
		); rec.Code != http.StatusBadRequest {
			t.Fatalf("invalid edit status=%d: %s", rec.Code, rec.Body)
		}
	}
	if after, err := os.ReadFile(file); err != nil || !bytes.Equal(before, after) {
		t.Fatalf("invalid input changed existing file: %v", err)
	}
	for _, tt := range []struct {
		payload string
		local   []string
		merged  string
	}{
		{`"excluded_models":[" Local-* ","LOCAL-*"]`, []string{"local-*"}, "global-*,local-*"},
		{`"excluded_models":null,"excluded-models":["legacy-*"]`, nil, "global-*"},
	} {
		payload := `{"name":"` + name + `",` + tt.payload + `}`
		if rec := requestFusionManagement(router, http.MethodPatch, edit, payload, true); rec.Code != http.StatusOK {
			t.Fatalf("valid edit status=%d: %s", rec.Code, rec.Body)
		}
		current, found := h.authManager.GetByID(name)
		if !found || current.Attributes["excluded_models"] != tt.merged {
			t.Fatal("file and global exclusions were not published together")
		}
		rec := requestFusionManagement(
			router, http.MethodGet, "/auth-files?auth_index="+current.EnsureIndex(), "", true,
		)
		var response struct {
			Files []struct {
				Name     string   `json:"name"`
				Excluded []string `json:"excluded_models"`
			} `json:"files"`
		}
		if rec.Code != http.StatusOK || json.Unmarshal(
			rec.Body.Bytes(), &response,
		) != nil || len(response.Files) != 1 ||
			response.Files[0].Name != name || !slices.Equal(response.Files[0].Excluded, tt.local) {
			t.Fatalf("readback did not return only the selected file and its exclusions: %s", rec.Body)
		}
	}
	cfgAuth := &coreauth.Auth{
		ID: "configuration", Provider: "codex", Attributes: map[string]string{
			"source": "config:codex[fixture]", "auth_kind": "apikey",
		},
	}
	if _, err := h.authManager.Register(coreauth.WithSkipPersist(t.Context()), cfgAuth); err != nil {
		t.Fatal(err)
	}
	if rec := requestFusionManagement(
		router, http.MethodPatch, edit, `{"name":"configuration","excluded_models":[]}`, true,
	); rec.Code != http.StatusNotFound {
		t.Fatalf("file edit accepted a configuration credential: %d", rec.Code)
	}
}

func TestFusionAuthUploadPreservesRefreshTimingOnlyForSameGrant(t *testing.T) {
	dir := t.TempDir()
	h, router := newFusionAuthRouter(t, &config.Config{AuthDir: dir})
	const path = "/auth-files?name=fixture-renewal.json"
	const original = (`{"type":"codex","auth_kind":"oauth","access_token":"fixture-access",` +
		`"refresh_token":"fixture-grant"}`)
	if rec := requestFusionManagement(router, http.MethodPost, path, original, true); rec.Code != http.StatusOK {
		t.Fatalf("initial upload status=%d: %s", rec.Code, rec.Body)
	}
	current, found := h.authManager.GetByID("fixture-renewal.json")
	if !found {
		t.Fatal("initial upload did not publish a runtime credential")
	}
	last := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	next := last.Add(2 * time.Hour)
	// Register the timing of a previous refresh without changing the credential on disk.
	current.LastRefreshedAt, current.NextRefreshAfter = last, next
	if _, err := h.authManager.Register(coreauth.WithSkipPersist(t.Context()), current); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		payload string
		last    time.Time
		next    time.Time
	}{
		{original, last, next},
		{strings.Replace(original, "fixture-grant", "replacement-grant", 1), time.Time{}, time.Time{}},
	} {
		if rec := requestFusionManagement(router, http.MethodPost, path, tc.payload, true); rec.Code != http.StatusOK {
			t.Fatalf("replacement upload status=%d: %s", rec.Code, rec.Body)
		}
		current, ok := h.authManager.GetByID("fixture-renewal.json")
		if !ok || !current.LastRefreshedAt.Equal(tc.last) || !current.NextRefreshAfter.Equal(tc.next) {
			t.Fatal("refresh timing did not follow the grant that owns it")
		}
	}
}

func TestFusionAuthFileReadbackDistinguishesTerminalRenewal(t *testing.T) {
	manager := coreauth.NewManager(nil, nil, nil)
	for _, name := range []string{"expired-grant", "temporary-cooldown", "operator-disabled"} {
		auth := &coreauth.Auth{
			ID: name, Provider: "codex", Status: coreauth.StatusActive,
			Metadata: map[string]any{"type": "codex", "auth_kind": "oauth", "refresh_token": "synthetic-only"},
		}
		switch name {
		case "expired-grant":
			auth.Status, auth.Unavailable = coreauth.StatusError, true
			auth.LastError = &coreauth.Error{
				Code: "unauthorized", Message: "invalid_grant", HTTPStatus: http.StatusUnauthorized,
			}
		case "temporary-cooldown":
			auth.Status, auth.Unavailable = coreauth.StatusError, true
			auth.NextRetryAfter = time.Now().Add(time.Minute)
			auth.LastError = &coreauth.Error{Code: "rate_limit", HTTPStatus: http.StatusTooManyRequests}
		case "operator-disabled":
			auth.Disabled, auth.Status = true, coreauth.StatusDisabled
		}
		registerCooldownTestAuth(t, manager, auth)
	}
	h := NewHandlerWithoutConfigFilePath(&config.Config{}, manager, withEnvSecret(""))
	t.Cleanup(func() { _ = h.Close() })
	var result struct {
		Files []struct {
			Name        string `json:"name"`
			SignIn      bool   `json:"requires_sign_in"`
			Renewal     string `json:"renewal_state"`
			Description string `json:"status_message"`
		} `json:"files"`
	}
	if err := json.Unmarshal(requestAuthFileList(t, h), &result); err != nil || len(result.Files) != 3 {
		t.Fatalf("read three auth-file states: %v", err)
	}
	for _, file := range result.Files {
		terminal := file.Name == "expired-grant.json"
		if file.SignIn != terminal || terminal && (file.Renewal != "sign_in_required" || file.Description == "") {
			t.Fatalf("wrong published renewal state: %+v", file)
		}
	}
}

func TestFusionAntigravityManagementSavesOnlyAfterProjectDiscovery(t *testing.T) {
	for _, success := range []bool{false, true} {
		t.Run(
			fmt.Sprintf("project-%v", success), func(t *testing.T) {
				isolateDevinOAuthSessions(t)
				original := http.DefaultTransport
				t.Cleanup(func() { http.DefaultTransport = original })
				http.DefaultTransport = roundTripFunc(
					func(req *http.Request) (*http.Response, error) {
						status, body := http.StatusOK, ""
						switch {
						case req.URL.Host == "oauth2.googleapis.com" && req.URL.Path == "/token":
							body =
								`{"access_token":"fixture-access","refresh_token":"fixture-refresh","expires_in":3600}`
						case strings.HasPrefix(req.URL.Path, "/oauth2/") && strings.HasSuffix(
							req.URL.Path, "/userinfo",
						):
							body = `{"email":"fixture@example.invalid"}`
						case strings.HasSuffix(req.URL.Path, ":loadCodeAssist"):
							if success {
								body = `{"cloudaicompanionProject":" fixture-project "}`
							} else {
								status, body = http.StatusServiceUnavailable, `{}`
							}
						default:
							return nil, fmt.Errorf("unexpected synthetic provider request: %s", req.URL.Path)
						}
						return &http.Response{
							StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)),
						}, nil
					},
				)
				dir := t.TempDir()
				h, router := newFusionAuthRouter(t, &config.Config{AuthDir: dir})
				const startPath = "/antigravity-auth-url"
				if got := requestFusionManagement(
					router, http.MethodGet, startPath, "", false,
				).Code; got != http.StatusUnauthorized {
					t.Fatalf("unauthenticated OAuth start status=%d", got)
				}
				rec := requestFusionManagement(router, http.MethodGet, startPath, "", true)
				var started struct{ State string }
				if rec.Code != http.StatusOK || json.Unmarshal(
					rec.Body.Bytes(), &started,
				) != nil || started.State == "" {
					t.Fatalf("OAuth start failed: %d %s", rec.Code, rec.Body)
				}
				payload := fmt.Sprintf(`{"provider":"antigravity","state":%q,"code":"fixture-code"}`, started.State)
				if rec = requestFusionManagement(
					router, http.MethodPost, "/oauth-callback", payload, true,
				); rec.Code != http.StatusOK {
					t.Fatalf("OAuth callback failed: %d %s", rec.Code, rec.Body)
				}
				wantError := "Failed to fetch project ID"
				if success {
					wantError = ""
				}
				waitXAIManagementLogin(t, started.State, wantError)
				rec = requestFusionManagement(router, http.MethodGet, "/get-auth-status?state="+started.State, "", true)
				files, err := filepath.Glob(filepath.Join(dir, "*.json"))
				if err != nil || !success && (len(files) != 0 || len(h.authManager.List()) != 0 || !strings.Contains(
					rec.Body.String(), wantError,
				)) {
					t.Fatalf("failed project discovery was not surfaced without publishing auth: %v, %s", err, rec.Body)
				}
				if !success {
					return
				}
				if len(files) != 1 || len(h.authManager.List()) != 1 || rec.Code != http.StatusOK ||
					!strings.Contains(rec.Body.String(), `"status":"ok"`) {
					t.Fatalf("successful discovery did not publish one credential: %s", rec.Body)
				}
				data, err := os.ReadFile(files[0])
				var saved struct {
					Project string `json:"project_id"`
					Email   string `json:"email"`
				}
				if err != nil || json.Unmarshal(
					data, &saved,
				) != nil || saved.Project != "fixture-project" || saved.Email != "fixture@example.invalid" {
					t.Fatalf("project metadata was not normalized and saved: %v", err)
				}
			},
		)
	}
}

func TestFusionOAuthStartSelectsOnlySupportedKimiDomains(t *testing.T) {
	_, router := newFusionAuthRouter(t, &config.Config{AuthDir: t.TempDir()})
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	var host string
	http.DefaultTransport = roundTripFunc(
		func(req *http.Request) (*http.Response, error) {
			host = req.URL.Host
			return &http.Response{
				StatusCode: http.StatusServiceUnavailable, Body: io.NopCloser(strings.NewReader(`{}`)),
			}, nil
		},
	)
	for _, tc := range []struct {
		provider string
		domain   string
		host     string
		status   int
	}{
		{"kimi", "kimi.com", "auth.kimi.com", http.StatusBadGateway},
		{"kimi", "kimi.ai", "auth.kimi.ai", http.StatusBadGateway},
		{"kimi-ai", "kimi.ai", "auth.kimi.ai", http.StatusBadGateway},
		{"kimi-ai", "kimi.com", "", http.StatusBadRequest},
		{"kimi", "fixture.example.invalid", "", http.StatusBadRequest},
		{"codex", "kimi.ai", "", http.StatusBadRequest},
	} {
		host = ""
		body := fmt.Sprintf(`{"provider":%q,"nonce":"fixture-nonce","domain":%q}`, tc.provider, tc.domain)
		if rec := requestFusionManagement(
			router, http.MethodPost, "/oauth/start", body, true,
		); rec.Code != tc.status || host != tc.host {
			t.Fatalf("domain %s / %s: status=%d host=%q", tc.provider, tc.domain, rec.Code, host)
		}
	}
}

func TestFusionClaudeManagementNativeStateKeepsExistingScope(t *testing.T) {
	isolateDevinOAuthSessions(t)
	_, router := newFusionAuthRouter(t, &config.Config{AuthDir: t.TempDir()})
	rec := requestFusionManagement(router, http.MethodGet, "/anthropic-auth-url", "", true)
	var response struct{ State, URL string }
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &response) != nil || response.State == "" {
		t.Fatalf("Claude OAuth start status=%d", rec.Code)
	}
	t.Cleanup(
		func() {
			if _, err := WriteOAuthCallbackFileForPendingSession(
				"anthropic", response.State, "", "access_denied",
			); err != nil {
				t.Errorf("retire synthetic OAuth flow: %v", err)
				return
			}
			waitForOAuthSessionDone(t, response.State)
		},
	)
	u, err := url.Parse(response.URL)
	state, errState := base64.RawURLEncoding.DecodeString(response.State)
	if err != nil || errState != nil || len(state) != 32 || u.Query().Get("state") != response.State ||
		u.Query().Get("code_challenge_method") != "S256" || u.Query().Get("code_challenge") == "" ||
		!slices.Contains(
			strings.Fields(u.Query().Get("scope")), "user:inference",
		) || strings.Contains(u.Query().Get("scope"), "org:create_api_key") {
		t.Fatal("Claude authorization URL did not preserve its native state, PKCE and existing permissions")
	}
}
