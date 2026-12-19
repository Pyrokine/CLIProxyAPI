package management

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/auth/codex"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	sdkauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/auth"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	"github.com/gin-gonic/gin"
)

func TestListAuthFilesReportsSIWCStateWithoutPublishingGrant(t *testing.T) {
	const clientID = "oaiapp_fixture"
	now := time.Now()
	validExpiry := now.Add(time.Hour).UTC().Format(time.RFC3339Nano)
	expiredExpiry := now.Add(-time.Hour).UTC().Format(time.RFC3339Nano)
	dir := t.TempDir()
	manager := coreauth.NewManager(nil, nil, nil)
	tests := []struct {
		name, provider, app, expiry string
		enabled, disabled, runtime  bool
		wantStatus, wantExpiry      string
	}{
		{
			name: "valid", provider: "codex", app: clientID, expiry: validExpiry, enabled: true, wantStatus: "valid",
			wantExpiry: validExpiry,
		},
		{
			name: "expired", provider: "codex", app: clientID, expiry: expiredExpiry, enabled: true,
			wantStatus: "expired", wantExpiry: expiredExpiry,
		},
		{name: "off", provider: "codex", app: clientID, expiry: validExpiry, wantStatus: "off"},
		{
			name: "disabled", provider: "codex", app: clientID, expiry: validExpiry, enabled: true, disabled: true,
			wantStatus: "off",
		},
		{
			name: "wrong-app", provider: "codex", app: "oaiapp_other", expiry: validExpiry, enabled: true,
			wantStatus: "invalid",
		},
		{
			name: "invalid-expiry", provider: "codex", app: clientID, expiry: "unknown", enabled: true,
			wantStatus: "invalid",
		},
		{name: "another-provider", provider: "claude", app: clientID, expiry: validExpiry, enabled: true},
		{name: "runtime-only", provider: "codex", app: clientID, expiry: validExpiry, enabled: true, runtime: true},
	}
	for _, tc := range tests {
		grant := codex.SIWCTokenData{
			ClientID: tc.app, Expire: tc.expiry, AccessToken: "fixture-siwc-access",
			RefreshToken: "fixture-siwc-refresh", IDToken: "fixture-siwc-id",
			Resource: codex.SIWCResource, Scope: "chatgpt.tokens.use.direct", DeviceID: "fixture-siwc-device",
		}
		data, err := json.Marshal(
			map[string]any{
				"type": tc.provider, "access_token": "outer-fixture", "refresh_token": "outer-renew-fixture",
				"disabled": tc.disabled, "use_siwc": tc.enabled, "siwc": grant.Metadata(),
			},
		)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, tc.name+".json")
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		account, _, err := authFromFile(dir, path, data)
		if err != nil {
			t.Fatal(err)
		}
		if tc.runtime {
			account.Attributes[coreauth.AttributeRuntimeOnly] = "true"
		}
		if _, err := manager.Register(coreauth.WithSkipPersist(t.Context()), account); err != nil {
			t.Fatal(err)
		}
	}
	h := &Handler{
		cfg: &config.Config{AuthDir: dir, CodexSIWCClientID: clientID}, authManager: manager,
		tokenStore: sdkauth.NewFileTokenStore(),
	}
	router := gin.New()
	router.GET("/v0/management/auth-files", h.ListAuthFiles)
	router.GET("/v0/management/oauth/siwc/status", h.GetSIWCStatus)
	router.PATCH("/v0/management/auth-files/fields", h.PatchAuthFileFields)
	get := func(path string, result any) {
		t.Helper()
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path, nil))
		if recorder.Code != http.StatusOK {
			t.Fatalf("GET %s returned %d: %s", path, recorder.Code, recorder.Body.String())
		}
		if strings.Contains(recorder.Body.String(), "fixture-siwc-") || strings.Contains(
			recorder.Body.String(), "oaiapp_",
		) {
			t.Fatal("management response contains SIWC grant data")
		}
		if err := json.Unmarshal(recorder.Body.Bytes(), result); err != nil {
			t.Fatal(err)
		}
	}
	for _, configured := range []bool{true, false} {
		var result struct{ Files []map[string]any }
		get("/v0/management/auth-files", &result)
		files := make(map[string]map[string]any, len(result.Files))
		for _, row := range result.Files {
			files[fmt.Sprint(row["name"])] = row
		}
		for _, tc := range tests {
			row := files[tc.name+".json"]
			if row == nil {
				t.Fatalf("credential %s missing", tc.name)
			}
			for key, want := range map[string]string{"siwc_status": tc.wantStatus, "siwc_expires_at": tc.wantExpiry} {
				got, present := row[key]
				if configured && want != "" {
					if got != want {
						t.Errorf("%s %s = %v, want %s", tc.name, key, got, want)
					}
				} else if present {
					t.Errorf("%s unexpectedly has %s", tc.name, key)
				}
			}
			if configured && (tc.name == "expired" || tc.name == "wrong-app") {
				settings, _ := row["siwc_preference"].(map[string]any)
				revision, _ := settings["revision"].(string)
				if revision == "" || settings["can_enable"] != false {
					t.Fatalf("%s did not report an unusable grant", tc.name)
				}
				path := filepath.Join(dir, tc.name+".json")
				before, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				body := fmt.Sprintf(
					`{"name":%q,"auth-index":%q,"use_siwc":true,"siwc_revision":%q}`, tc.name+".json",
					row["auth_index"], revision,
				)
				recorder := httptest.NewRecorder()
				router.ServeHTTP(
					recorder,
					httptest.NewRequest(http.MethodPatch, "/v0/management/auth-files/fields", strings.NewReader(body)),
				)
				if recorder.Code != http.StatusConflict {
					t.Fatalf("%s PATCH returned %d, want 409", tc.name, recorder.Code)
				}
				if after, err := os.ReadFile(path); err != nil || string(after) != string(before) {
					t.Fatalf("%s rejected PATCH changed its credential file: %v", tc.name, err)
				}
			}
		}
		var legacy map[string]any
		get("/v0/management/oauth/siwc/status?name=expired.json", &legacy)
		want := "off"
		if configured {
			want = "invalid"
		}
		if len(legacy) != 2 || legacy["status"] != want || legacy["bindable"] != false {
			t.Errorf("legacy response = %#v, want %s and bindable=false", legacy, want)
		}
		h.SetConfig(&config.Config{AuthDir: dir})
	}
}

type siwcTestTransport func(*http.Request) (*http.Response, error)

func (f siwcTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestSIWCBindingRequiresConfiguredAppAndSession(t *testing.T) {
	for _, outcome := range []string{"success", "target-replaced", "cancelled"} {
		t.Run(
			outcome, func(t *testing.T) {
				previous := oauthSessions
				oauthSessions = newOAuthSessionStore(time.Minute)
				t.Cleanup(func() { oauthSessions = previous })
				gin.SetMode(gin.TestMode)
				const name = "codex-synthetic.json"
				const clientID = "oaiapp_fixture"
				const proof = "synthetic-management-proof"
				const subject = "synthetic-subject"
				owner, other := [32]byte{1}, [32]byte{2}
				jwt := func(nonce string) string {
					claims, _ := json.Marshal(
						map[string]any{
							"iss": "https://auth.openai.com", "sub": subject, "exp": time.Now().Add(time.Hour).Unix(),
							"aud": clientID, "nonce": nonce,
						},
					)
					return "e30." + base64.RawURLEncoding.EncodeToString(claims) + ".synthetic"
				}
				dir := t.TempDir()
				path := filepath.Join(dir, name)
				outer := []byte(fmt.Sprintf(
					`{"type":"codex","id_token":%q,"access_token":"outer","refresh_token":"outer-renew",`+
						`"plan_type":"plus"}`,
					jwt(""),
				))
				if err := os.WriteFile(path, outer, 0o600); err != nil {
					t.Fatal(err)
				}
				account, _, err := authFromFile(dir, path, outer)
				if err != nil {
					t.Fatal(err)
				}
				manager := coreauth.NewManager(nil, nil, nil)
				if _, err := manager.Register(coreauth.WithSkipPersist(t.Context()), account); err != nil {
					t.Fatal(err)
				}
				h := &Handler{cfg: &config.Config{AuthDir: dir}, authManager: manager}
				req := func(
					handler gin.HandlerFunc,
					method, path, body string,
					id [32]byte,
					proof string,
					status int,
				) map[string]any {
					t.Helper()
					w := httptest.NewRecorder()
					c, _ := gin.CreateTestContext(w)
					c.Request = httptest.NewRequest(method, path, strings.NewReader(body))
					c.Request = c.Request.WithContext(
						context.WithValue(
							c.Request.Context(), managementSessionContextKey{}, id,
						),
					)
					c.Request.Header.Set("Content-Type", "application/json")
					if proof != "" {
						c.Request.Header.Set(oauthNonceHeader, proof)
					}
					handler(c)
					if w.Code != status {
						t.Fatalf("%s %s = %d, want %d: %s", method, path, w.Code, status, w.Body.String())
					}
					var response map[string]any
					if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
						t.Fatal(err)
					}
					return response
				}
				startPath := "/oauth/siwc/bind"
				statusPath := "/oauth/siwc/status?name=" + name
				callbackPath := "/oauth/siwc/callback"
				startBody := fmt.Sprintf(`{"name":%q}`, name)
				disabled := req(h.GetSIWCStatus, http.MethodGet, statusPath, "", owner, "", http.StatusOK)
				if disabled["status"] != "off" || disabled["bindable"] != false {
					t.Fatalf("unconfigured response = %#v", disabled)
				}
				req(h.StartSIWCBind, http.MethodPost, startPath, startBody, owner, proof, http.StatusServiceUnavailable)
				h.SetConfig(&config.Config{AuthDir: dir, CodexSIWCClientID: clientID})
				status := req(h.GetSIWCStatus, http.MethodGet, statusPath, "", owner, "", http.StatusOK)
				if status["status"] != "off" || status["bindable"] != true {
					t.Fatalf("bindable status = %#v", status)
				}
				start := req(h.StartSIWCBind, http.MethodPost, startPath, startBody, owner, proof, http.StatusOK)
				req(h.StartSIWCBind, http.MethodPost, startPath, startBody, owner, proof, http.StatusConflict)
				state := start["state"].(string)
				link, err := url.Parse(start["url"].(string))
				if err != nil || link.Query().Get("client_id") != clientID || start["nonce"] != proof {
					t.Fatalf("unexpected bind result: %v", err)
				}
				redirect := "http://127.0.0.1:1455/auth/callback?state=" + state + "&code=synthetic-code"
				forward := callbackForwardHandler("codex", "http://127.0.0.1:8317/codex/callback")
				response := httptest.NewRecorder()
				forward.ServeHTTP(response, httptest.NewRequest(http.MethodGet, redirect, nil))
				if response.Code != http.StatusOK || response.Header().Get("Location") != "" ||
					response.Header().Get("Cache-Control") != "no-store" ||
					strings.Contains(response.Body.String(), "synthetic-code") {
					t.Fatal("Codex forwarder redirected or exposed a pending SIWC callback")
				}
				response = httptest.NewRecorder()
				forward.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/auth/callback?state=ordinary", nil))
				if response.Code != http.StatusFound ||
					!strings.HasSuffix(response.Header().Get("Location"), "?state=ordinary") {
					t.Fatal("ordinary Codex redirect changed")
				}
				callback := fmt.Sprintf(`{"state":%q,"provider":"siwc","redirect_url":%q}`, state, redirect)
				req(
					h.PostOAuthCallback, http.MethodPost, "/oauth-callback", callback, owner, proof,
					http.StatusBadRequest,
				)
				req(h.PostSIWCCallback, http.MethodPost, callbackPath, callback, other, proof, http.StatusForbidden)
				req(h.PostSIWCCallback, http.MethodPost, callbackPath, callback, owner, "", http.StatusForbidden)
				req(
					h.PostSIWCCallback, http.MethodPost, callbackPath,
					strings.Replace(callback, "127.0.0.1", "invalid.example", 1), owner, proof, http.StatusBadRequest,
				)
				entered, release, ended := make(chan struct{}), make(chan struct{}), make(chan struct{})
				oldTransport := http.DefaultTransport
				http.DefaultTransport = siwcTestTransport(
					func(r *http.Request) (*http.Response, error) {
						defer close(ended)
						close(entered)
						<-release
						if r.URL.String() != "https://auth.openai.com/api/accounts/oauth/token" {
							return nil, fmt.Errorf("unexpected token issuer")
						}
						if err := r.ParseForm(); err != nil || r.Form.Get("client_id") != clientID ||
							r.Form.Get("code") != "synthetic-code" {
							return nil, fmt.Errorf("unexpected grant parameters")
						}
						body := fmt.Sprintf(
							`{"access_token":"siwc-new","refresh_token":"siwc-renew","expires_in":3600,"id_token":%q}`,
							jwt(link.Query().Get("nonce")),
						)
						return &http.Response{
							StatusCode: http.StatusOK, Header: http.Header{}, Request: r,
							Body: io.NopCloser(strings.NewReader(body)),
						}, nil
					},
				)
				t.Cleanup(func() { http.DefaultTransport = oldTransport })
				req(h.PostSIWCCallback, http.MethodPost, callbackPath, callback, owner, proof, http.StatusOK)
				select {
				case <-entered:
				case <-time.After(time.Second):
					close(release)
					t.Fatal("issuer exchange did not start")
				}
				req(h.PostSIWCCallback, http.MethodPost, callbackPath, callback, owner, proof, http.StatusConflict)
				switch outcome {
				case "target-replaced":
					outer = []byte(strings.Replace(string(outer), `"plus"`, `"pro"`, 1))
					if err := os.WriteFile(path, outer, 0o600); err != nil {
						t.Fatal(err)
					}
				case "cancelled":
					cancelled := req(
						h.CancelAuthSession, http.MethodDelete, "/oauth-session?state="+state, "", owner, proof,
						http.StatusOK,
					)
					if cancelled["cancelled"] != true {
						t.Fatalf("cancelled session response=%#v", cancelled)
					}
				}
				close(release)
				<-ended
				deadline := time.Now().Add(time.Second)
				for {
					entry, exists := oauthSessions.get(state)
					if !exists || entry.Completed || entry.Status != "" {
						if outcome == "success" && !entry.Completed {
							t.Fatalf("binding did not complete: %s", entry.Status)
						}
						break
					}
					if time.Now().After(deadline) {
						t.Fatal("binding did not reach a terminal state")
					}
					time.Sleep(time.Millisecond)
				}
				raw, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if outcome == "success" {
					persisted, err := coreauth.DecodeCredentialMetadata(raw)
					if err != nil ||
						persisted["access_token"] != "outer" || persisted["refresh_token"] != "outer-renew" ||
						persisted["use_siwc"] != true ||
						persisted["plan_type"] != "plus" {
						t.Fatalf("outer authorization changed or SIWC was not persisted: %v", err)
					}
					status = req(h.GetSIWCStatus, http.MethodGet, statusPath, "", owner, "", http.StatusOK)
					if status["status"] != "valid" || status["bindable"] != true || len(status) != 2 {
						t.Fatalf("applied status had wrong shape: %#v", status)
					}

					preference := func(enabled bool) (string, string) {
						t.Helper()
						listed := req(
							h.ListAuthFiles, http.MethodGet, "/auth-files?name="+name, "", owner, "", http.StatusOK,
						)
						row := listed["files"].([]any)[0].(map[string]any)
						settings, _ := row["siwc_preference"].(map[string]any)
						if settings["enabled"] != enabled || settings["can_enable"] != true ||
							settings["revision"] == "" {
							t.Fatalf("unexpected SIWC preference for enabled=%t", enabled)
						}
						return row["auth_index"].(string), settings["revision"].(string)
					}
					patch := func(index, revision string, enabled bool, statusCode int) {
						t.Helper()
						body := fmt.Sprintf(
							`{"name":%q,"auth-index":%q,"use_siwc":%t,"siwc_revision":%q,"note":"retained edit"}`,
							name, index, enabled, revision,
						)
						req(h.PatchAuthFileFields, http.MethodPatch, "/auth-files/fields", body, owner, "", statusCode)
					}
					index, revision := preference(true)
					patch(index, "", false, http.StatusBadRequest)
					patch(index, revision, false, http.StatusOK)
					patch(index, revision, true, http.StatusPreconditionFailed)
					index, revision = preference(false)
					switched, err := os.ReadFile(path)
					if err != nil {
						t.Fatal(err)
					}
					stopped, err := coreauth.DecodeCredentialMetadata(switched)
					if err != nil || stopped["use_siwc"] != false || stopped["access_token"] != "outer" ||
						stopped["note"] != "retained edit" ||
						codex.SIWCFromMetadata(stopped) != codex.SIWCFromMetadata(persisted) {
						t.Fatalf("disabling SIWC changed unrelated credential data: %v", err)
					}
					patch(index, revision, true, http.StatusOK)
					index, revision = preference(true)
					current, err := os.ReadFile(path)
					if err != nil {
						t.Fatal(err)
					}
					changed := strings.Replace(string(current), "retained edit", "newer disk edit", 1)
					if err := os.WriteFile(path, []byte(changed), 0o600); err != nil {
						t.Fatal(err)
					}
					patch(index, revision, false, http.StatusPreconditionFailed)
					last, err := os.ReadFile(path)
					if err != nil || string(last) != changed {
						t.Fatalf("stale preference overwrote newer file state: %v", err)
					}
				} else if string(raw) != string(outer) {
					t.Fatal("late authorization changed an ineligible or cancelled credential")
				}
			},
		)
	}
}
