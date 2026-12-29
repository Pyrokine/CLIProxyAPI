package management

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/watcher/synthesizer"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
)

const syntheticClaudeModelsKey = "synthetic-stored-claude-key"

func newAPICallClaudeModelsHandler(t *testing.T, baseURL string, mutate func(*coreauth.Auth)) (
	*Handler,
	*coreauth.Auth,
) {
	t.Helper()
	cfg := &config.Config{ClaudeKey: []config.ClaudeKey{{APIKey: syntheticClaudeModelsKey, BaseURL: baseURL}}}
	auths, err := synthesizer.NewConfigSynthesizer().Synthesize(
		&synthesizer.SynthesisContext{
			Config: cfg, Now: time.Now(), IDGenerator: synthesizer.NewStableIDGenerator(),
		},
	)
	if err != nil || len(auths) != 1 {
		t.Fatalf("synthesize Claude credential: count=%d error=%v", len(auths), err)
	}
	auth := auths[0]
	if mutate != nil {
		mutate(auth)
	}
	manager := coreauth.NewManager(nil, nil, nil)
	registered, err := manager.Register(coreauth.WithSkipPersist(context.Background()), auth)
	if err != nil {
		t.Fatal(err)
	}
	h := newConfigListTestHandler(t, cfg)
	h.authManager = manager
	return h, registered
}

func runAPICallClaudeModels(
	t *testing.T,
	h *Handler,
	authIndex, targetURL, draftToken string,
	mutate func(map[string]any),
) *httptest.ResponseRecorder {
	t.Helper()
	payload := map[string]any{
		"method": http.MethodGet,
		"url":    targetURL,
		"header": map[string]string{"x-api-key": "$TOKEN$", "anthropic-version": "2023-06-01"},
	}
	if authIndex != "" {
		payload["authIndex"] = authIndex
	}
	if draftToken != "" {
		payload["draftToken"] = draftToken
	}
	if mutate != nil {
		mutate(payload)
	}
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	return runConfigListRequest(h.APICall, http.MethodPost, "/api-call", string(body))
}

func decodeClaudeProbeResponse(t *testing.T, recorder *httptest.ResponseRecorder, calls int32) apiCallResponse {
	t.Helper()
	if recorder.Code != http.StatusOK || calls != 1 {
		t.Fatalf(
			"status=%d requests=%d response=%s", recorder.Code, calls, recorder.Body.String(),
		)
	}
	var response apiCallResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	return response
}

func TestAPICallClaudeModelsReturnsConfiguredAndDraftModels(t *testing.T) {
	for _, tc := range []struct {
		name, baseURL, targetURL, draftToken string
		mutate                               func(*coreauth.Auth)
	}{
		{
			name: "saved root", baseURL: "https://claude.example.test",
			targetURL: "https://claude.example.test/v1/models",
		},
		{
			name: "saved prefix", baseURL: "https://claude.example.test/anthropic/",
			targetURL: "https://claude.example.test/anthropic/v1/models",
		},
		{
			name: "saved messages URL", baseURL: "https://claude.example.test/anthropic/v1/messages",
			targetURL: "https://claude.example.test/anthropic/v1/models",
		},
		{
			name: "saved v1", baseURL: "https://claude.example.test/anthropic/v1",
			targetURL: "https://claude.example.test/anthropic/v1/models",
		},
		{
			name: "saved models URL", baseURL: "https://claude.example.test/anthropic/v1/models",
			targetURL: "https://claude.example.test/anthropic/v1/models",
		},
		{
			name: "saved equivalent origin", baseURL: "https://CLAUDE.example.test:443",
			targetURL: "https://claude.example.test/v1/models",
		},
		{
			name: "saved explicit port", baseURL: "https://claude.example.test:8443/prefix",
			targetURL: "https://claude.example.test:8443/prefix/v1/models",
		},
		{
			name: "draft root", baseURL: "https://stored.example.test",
			targetURL: "https://draft.example.test/v1/models", draftToken: "synthetic-draft-key",
		},
		{
			name: "draft prefix", baseURL: "https://stored.example.test",
			targetURL: "https://draft.example.test:8443/anthropic/v1/models", draftToken: "synthetic-draft-key",
		},
		{
			name: "draft overrides unrelated expired OAuth", baseURL: "https://stored.example.test",
			targetURL: "https://draft.example.test/v1/models", draftToken: "synthetic-draft-key",
			mutate: func(auth *coreauth.Auth) {
				auth.Provider = "antigravity"
				auth.Metadata = map[string]any{
					"access_token": "synthetic-oauth-access", "refresh_token": "synthetic-refresh",
					"expired": "2000-01-01T00:00:00Z",
				}
			},
		},
		{
			name: "saved API key ignores OAuth-shaped metadata", baseURL: "https://claude.example.test",
			targetURL: "https://claude.example.test/v1/models",
			mutate: func(auth *coreauth.Auth) {
				auth.Metadata = map[string]any{
					"access_token": "synthetic-unrelated-access", "refresh_token": "synthetic-refresh",
					"expired": "2000-01-01T00:00:00Z",
				}
			},
		},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				var requests atomic.Int32
				wantToken := syntheticClaudeModelsKey
				if tc.draftToken != "" {
					wantToken = tc.draftToken
				}
				server := httptest.NewTLSServer(
					http.HandlerFunc(
						func(w http.ResponseWriter, req *http.Request) {
							requests.Add(1)
							if req.Method != http.MethodGet ||
								req.Header.Get("x-api-key") != wantToken ||
								req.Header.Get("anthropic-version") != "2023-06-01" {
								t.Error("model discovery did not preserve method, API key or Anthropic version")
							}
							w.Header().Set("Content-Type", "application/json")
							_, _ = w.Write(
								[]byte(`{"data":[{"id":"synthetic-claude-sonnet",` +
									`"display_name":"Synthetic Sonnet","type":"model"}]}`),
							)
						},
					),
				)
				t.Cleanup(server.Close)
				installAPICallTLSTestTransport(t, server)
				h, auth := newAPICallClaudeModelsHandler(t, tc.baseURL, tc.mutate)
				recorder := runAPICallClaudeModels(t, h, auth.Index, tc.targetURL, tc.draftToken, nil)
				response := decodeClaudeProbeResponse(t, recorder, requests.Load())
				if response.StatusCode != http.StatusOK || !strings.Contains(
					response.Body, `"id":"synthetic-claude-sonnet"`,
				) {
					t.Fatalf("models response=%+v", response)
				}
				current, ok := h.authManager.GetByID(auth.ID)
				if !ok || tokenValueFromMetadata(current.Metadata) != tokenValueFromMetadata(auth.Metadata) ||
					!current.LastRefreshedAt.Equal(auth.LastRefreshedAt) {
					t.Fatal("model discovery changed stored OAuth state")
				}
			},
		)
	}
}

func TestAPICallClaudeModelsRejectsUnboundStoredCredentials(t *testing.T) {
	for _, tc := range []struct {
		name, baseURL, targetURL string
		mutate                   func(*coreauth.Auth)
	}{
		{name: "other host", targetURL: "https://other.example.test/anthropic/v1/models"},
		{name: "hostname suffix", targetURL: "https://claude.example.test.evil.test/anthropic/v1/models"},
		{name: "other port", targetURL: "https://claude.example.test:8443/anthropic/v1/models"},
		{name: "other prefix", targetURL: "https://claude.example.test/other/v1/models"},
		{name: "root prefix", targetURL: "https://claude.example.test/v1/models"},
		{name: "messages path", targetURL: "https://claude.example.test/anthropic/v1/messages"},
		{name: "models suffix", targetURL: "https://claude.example.test/anthropic/v1/models/extra"},
		{name: "query", targetURL: "https://claude.example.test/anthropic/v1/models?redirect=evil"},
		{name: "empty query", targetURL: "https://claude.example.test/anthropic/v1/models?"},
		{name: "fragment", targetURL: "https://claude.example.test/anthropic/v1/models#other"},
		{name: "userinfo", targetURL: "https://other@claude.example.test/anthropic/v1/models"},
		{name: "missing configured base", mutate: func(auth *coreauth.Auth) { delete(auth.Attributes, "base_url") }},
		{name: "insecure configured base", baseURL: "http://claude.example.test/anthropic"},
		{name: "configured userinfo", baseURL: "https://user@claude.example.test/anthropic"},
		{name: "configured query", baseURL: "https://claude.example.test/anthropic?probe=true"},
		{name: "other provider", mutate: func(auth *coreauth.Auth) { auth.Provider = "codex" }},
		{
			name:   "explicit OAuth kind",
			mutate: func(auth *coreauth.Auth) { auth.Attributes[coreauth.AttributeAuthKind] = coreauth.AuthKindOAuth },
		},
		{name: "file source", mutate: func(auth *coreauth.Auth) { auth.Attributes[coreauth.AttributeSource] = "file" }},
		{name: "SDK source", mutate: func(auth *coreauth.Auth) { auth.Runtime = nil }},
		{name: "missing API key", mutate: func(auth *coreauth.Auth) { delete(auth.Attributes, "api_key") }},
		{
			name: "metadata-only API key", mutate: func(auth *coreauth.Auth) {
				delete(auth.Attributes, "api_key")
				auth.Metadata = map[string]any{"api_key": syntheticClaudeModelsKey}
			},
		},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				var requests atomic.Int32
				server := httptest.NewTLSServer(
					http.HandlerFunc(
						func(w http.ResponseWriter, _ *http.Request) {
							requests.Add(1)
							w.WriteHeader(http.StatusOK)
						},
					),
				)
				t.Cleanup(server.Close)
				installAPICallTLSTestTransport(t, server)
				baseURL := tc.baseURL
				if baseURL == "" {
					baseURL = "https://claude.example.test/anthropic"
				}
				targetURL := tc.targetURL
				if targetURL == "" {
					targetURL = "https://claude.example.test/anthropic/v1/models"
				}
				h, auth := newAPICallClaudeModelsHandler(t, baseURL, tc.mutate)
				recorder := runAPICallClaudeModels(t, h, auth.Index, targetURL, "", nil)
				if recorder.Code != http.StatusForbidden || requests.Load() != 0 {
					t.Fatalf(
						"status=%d requests=%d response=%s", recorder.Code, requests.Load(), recorder.Body.String(),
					)
				}
			},
		)
	}
}

func TestAPICallClaudeModelsLimitsDiscoveryPurpose(t *testing.T) {
	for _, draft := range []string{"", "synthetic-draft-key"} {
		for _, tc := range []struct {
			name   string
			mutate func(map[string]any)
			status int
		}{
			{name: "POST", mutate: func(p map[string]any) { p["method"] = http.MethodPost }},
			{name: "GET body", mutate: func(p map[string]any) { p["data"] = `{"probe":true}` }},
			{name: "body placeholder", mutate: func(p map[string]any) { p["data"] = `{"token":"$TOKEN$"}` }},
			{name: "bare models", mutate: func(p map[string]any) { p["url"] = "https://claude.example.test/models" }},
			{
				name:   "missing version",
				mutate: func(p map[string]any) { delete(p["header"].(map[string]string), "anthropic-version") },
			},
			{
				name:   "bearer only",
				mutate: func(p map[string]any) { p["header"] = map[string]string{"Authorization": "Bearer $TOKEN$"} },
			},
			{
				name:   "credential cookie",
				mutate: func(p map[string]any) { p["header"].(map[string]string)["Cookie"] = "$TOKEN$" },
			},
			{
				name:   "host override",
				mutate: func(p map[string]any) { p["header"].(map[string]string)["Host"] = "other.example.test" },
				status: http.StatusBadRequest,
			},
			{
				name: "literal secret header",
				mutate: func(p map[string]any) {
					p["header"].(map[string]string)["Authorization"] = "Bearer synthetic-literal"
				},
				status: http.StatusBadRequest,
			},
			{
				name: "HTTP", mutate: func(p map[string]any) { p["url"] = "http://claude.example.test/v1/models" },
				status: http.StatusBadRequest,
			},
			{
				name:   "known provider alternate port",
				mutate: func(p map[string]any) { p["url"] = "https://api.deepseek.com:8443/v1/models" },
			},
			{name: "private loopback", mutate: func(p map[string]any) { p["url"] = "https://127.0.0.1/v1/models" }},
			{
				name:   "private metadata",
				mutate: func(p map[string]any) { p["url"] = "https://169.254.169.254/v1/models" },
			},
			{name: "private IPv6", mutate: func(p map[string]any) { p["url"] = "https://[::1]/v1/models" }},
		} {
			t.Run(
				tc.name+"/draft="+draft, func(t *testing.T) {
					var requests atomic.Int32
					server := httptest.NewTLSServer(
						http.HandlerFunc(
							func(w http.ResponseWriter, _ *http.Request) {
								requests.Add(1)
								w.WriteHeader(http.StatusOK)
							},
						),
					)
					t.Cleanup(server.Close)
					installAPICallTLSTestTransport(t, server)
					h, auth := newAPICallClaudeModelsHandler(t, "https://claude.example.test", nil)
					recorder := runAPICallClaudeModels(
						t, h, auth.Index, "https://claude.example.test/v1/models", draft, tc.mutate,
					)
					status := tc.status
					if status == 0 {
						status = http.StatusForbidden
					}
					if recorder.Code != status || requests.Load() != 0 {
						t.Fatalf(
							"status=%d requests=%d response=%s", recorder.Code, requests.Load(), recorder.Body.String(),
						)
					}
				},
			)
		}
	}
}

func TestAPICallClaudeModelsDraftNeedsNoStoredIdentity(t *testing.T) {
	for _, authIndex := range []string{"", "missing-auth-index"} {
		t.Run(
			authIndex, func(t *testing.T) {
				var requests atomic.Int32
				server := httptest.NewTLSServer(
					http.HandlerFunc(
						func(w http.ResponseWriter, req *http.Request) {
							requests.Add(1)
							if req.Header.Get("x-api-key") != "synthetic-draft-key" {
								t.Error("draft credential was not used")
							}
							_, _ = w.Write([]byte(`{"data":[]}`))
						},
					),
				)
				t.Cleanup(server.Close)
				installAPICallTLSTestTransport(t, server)
				h := newConfigListTestHandler(t, &config.Config{})
				recorder := runAPICallClaudeModels(
					t, h, authIndex, "https://draft.example.test/v1/models", "synthetic-draft-key", nil,
				)
				if recorder.Code != http.StatusOK || requests.Load() != 1 {
					t.Fatalf(
						"status=%d requests=%d response=%s", recorder.Code, requests.Load(), recorder.Body.String(),
					)
				}
				rejected := runAPICallClaudeModels(t, h, authIndex, "https://draft.example.test/v1/models", "", nil)
				if rejected.Code != http.StatusForbidden || requests.Load() != 1 {
					t.Fatalf(
						"missing stored identity: status=%d requests=%d response=%s", rejected.Code, requests.Load(),
						rejected.Body.String(),
					)
				}
			},
		)
	}
}

func TestAPICallClaudeModelsRedirectsStayOnInitialOrigin(t *testing.T) {
	for _, draft := range []string{"", "synthetic-draft-key"} {
		for _, tc := range []struct {
			name, location string
			allowed        bool
		}{
			{name: "relative", location: "/redirected-models", allowed: true},
			{
				name: "explicit default port", location: "https://claude.example.test:443/redirected-models",
				allowed: true,
			},
			{name: "other custom host", location: "https://other.example.test/redirected-models"},
			{name: "known provider host", location: "https://api.anthropic.com/v1/models"},
			{name: "other port", location: "https://claude.example.test:8443/redirected-models"},
			{name: "scheme downgrade", location: "http://claude.example.test/redirected-models"},
			{name: "private host", location: "https://127.0.0.1/redirected-models"},
			{name: "URL userinfo", location: "https://user@claude.example.test/redirected-models"},
		} {
			t.Run(
				tc.name+"/draft="+draft, func(t *testing.T) {
					var requests atomic.Int32
					server := httptest.NewTLSServer(
						http.HandlerFunc(
							func(w http.ResponseWriter, req *http.Request) {
								requests.Add(1)
								wantKey := syntheticClaudeModelsKey
								if draft != "" {
									wantKey = draft
								}
								if req.Header.Get("x-api-key") != wantKey {
									t.Error("model discovery lost the bound API key")
								}
								if req.URL.Path == "/v1/models" {
									http.Redirect(w, req, tc.location, http.StatusTemporaryRedirect)
									return
								}
								_, _ = w.Write([]byte(`{"data":[{"id":"redirected-synthetic-model"}]}`))
							},
						),
					)
					t.Cleanup(server.Close)
					installAPICallTLSTestTransport(t, server)
					h, auth := newAPICallClaudeModelsHandler(t, "https://claude.example.test", nil)
					recorder := runAPICallClaudeModels(
						t, h, auth.Index, "https://claude.example.test/v1/models", draft, nil,
					)
					wantStatus, wantRequests := http.StatusBadGateway, int32(1)
					if tc.allowed {
						wantStatus, wantRequests = http.StatusOK, 2
					}
					if recorder.Code != wantStatus || requests.Load() != wantRequests {
						t.Fatalf(
							"status=%d requests=%d response=%s", recorder.Code, requests.Load(), recorder.Body.String(),
						)
					}
				},
			)
		}
	}
}
