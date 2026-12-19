package management

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
)

const syntheticClaudeConnectivityData = `{"model":"synthetic-qwen-model","max_tokens":8,` +
	`"messages":[{"role":"user","content":"Hi"}]}`

func runAPICallClaudeConnectivity(
	t *testing.T,
	h *Handler,
	authIndex, targetURL, draftToken string,
	mutate func(map[string]any),
) *httptest.ResponseRecorder {
	t.Helper()
	return runAPICallClaudeModels(
		t, h, authIndex, targetURL, draftToken, func(payload map[string]any) {
			payload["method"] = http.MethodPost
			payload["data"] = syntheticClaudeConnectivityData
			payload["header"].(map[string]string)["Content-Type"] = "application/json"
			if mutate != nil {
				mutate(payload)
			}
		},
	)
}

func TestAPICallClaudeConnectivityUsesConfiguredAndDraftAPIKeys(t *testing.T) {
	for _, tc := range []struct {
		name, baseURL, targetURL, draftToken string
		mutate                               func(*coreauth.Auth)
	}{
		{
			name: "saved root", baseURL: "https://claude.example.test",
			targetURL: "https://claude.example.test/v1/messages",
		},
		{
			name: "saved prefix", baseURL: "https://claude.example.test/anthropic/",
			targetURL: "https://claude.example.test/anthropic/v1/messages",
		},
		{
			name: "saved messages URL", baseURL: "https://claude.example.test/anthropic/v1/messages",
			targetURL: "https://claude.example.test/anthropic/v1/messages",
		},
		{
			name: "saved v1", baseURL: "https://claude.example.test/anthropic/v1",
			targetURL: "https://claude.example.test/anthropic/v1/messages",
		},
		{
			name: "saved equivalent origin", baseURL: "https://CLAUDE.example.test:443",
			targetURL: "https://claude.example.test/v1/messages",
		},
		{
			name: "saved explicit port", baseURL: "https://claude.example.test:8443/prefix",
			targetURL: "https://claude.example.test:8443/prefix/v1/messages",
		},
		{
			name: "draft root", baseURL: "https://stored.example.test",
			targetURL: "https://draft.example.test/v1/messages", draftToken: "synthetic-draft-key",
		},
		{
			name: "draft prefix", baseURL: "https://stored.example.test",
			targetURL: "https://draft.example.test:8443/anthropic/v1/messages", draftToken: "synthetic-draft-key",
		},
		{
			name: "draft overrides unrelated expired OAuth", baseURL: "https://stored.example.test",
			targetURL: "https://draft.example.test/v1/messages", draftToken: "synthetic-draft-key",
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
			targetURL: "https://claude.example.test/v1/messages",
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
							if req.Method != http.MethodPost ||
								req.Header.Get("x-api-key") != wantToken ||
								req.Header.Get("anthropic-version") != "2023-06-01" ||
								req.Header.Get("Content-Type") != "application/json" {
								t.Error(
									"connectivity probe did not preserve method, API key, version or JSON content type",
								)
							}
							var payload map[string]any
							if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
								t.Errorf("decode connectivity payload: %v", err)
							}
							if len(payload) != 3 || payload["model"] != "synthetic-qwen-model" ||
								payload["max_tokens"] != float64(8) {
								t.Errorf("unexpected connectivity payload: %v", payload)
							}
							w.Header().Set("Content-Type", "application/json")
							_, _ = w.Write([]byte(`{"type":"message","content":[{"type":"text","text":"Hi"}]}`))
						},
					),
				)
				t.Cleanup(server.Close)
				installAPICallTLSTestTransport(t, server)
				h, auth := newAPICallClaudeModelsHandler(t, tc.baseURL, tc.mutate)
				recorder := runAPICallClaudeConnectivity(t, h, auth.Index, tc.targetURL, tc.draftToken, nil)
				if recorder.Code != http.StatusOK || requests.Load() != 1 {
					t.Fatalf(
						"status=%d requests=%d response=%s", recorder.Code, requests.Load(), recorder.Body.String(),
					)
				}
				var response apiCallResponse
				if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
					t.Fatal(err)
				}
				if response.StatusCode != http.StatusOK || !strings.Contains(response.Body, `"type":"message"`) {
					t.Fatalf("connectivity response=%+v", response)
				}
				current, ok := h.authManager.GetByID(auth.ID)
				if !ok || tokenValueFromMetadata(current.Metadata) != tokenValueFromMetadata(auth.Metadata) ||
					!current.LastRefreshedAt.Equal(auth.LastRefreshedAt) {
					t.Fatal("connectivity probe changed stored OAuth state")
				}
			},
		)
	}
}

func TestAPICallClaudeConnectivityRejectsUnboundStoredCredentials(t *testing.T) {
	for _, tc := range []struct {
		name, baseURL, targetURL string
		mutate                   func(*coreauth.Auth)
	}{
		{name: "other host", targetURL: "https://other.example.test/anthropic/v1/messages"},
		{name: "hostname suffix", targetURL: "https://claude.example.test.evil.test/anthropic/v1/messages"},
		{name: "other port", targetURL: "https://claude.example.test:8443/anthropic/v1/messages"},
		{name: "other prefix", targetURL: "https://claude.example.test/other/v1/messages"},
		{name: "root prefix", targetURL: "https://claude.example.test/v1/messages"},
		{name: "models path", targetURL: "https://claude.example.test/anthropic/v1/models"},
		{name: "messages suffix", targetURL: "https://claude.example.test/anthropic/v1/messages/extra"},
		{name: "query", targetURL: "https://claude.example.test/anthropic/v1/messages?redirect=evil"},
		{name: "empty query", targetURL: "https://claude.example.test/anthropic/v1/messages?"},
		{name: "fragment", targetURL: "https://claude.example.test/anthropic/v1/messages#other"},
		{name: "userinfo", targetURL: "https://other@claude.example.test/anthropic/v1/messages"},
		{name: "encoded endpoint", targetURL: "https://claude.example.test/anthropic/v1/%6dessages"},
		{name: "missing configured base", mutate: func(auth *coreauth.Auth) { delete(auth.Attributes, "base_url") }},
		{name: "insecure configured base", baseURL: "http://claude.example.test/anthropic"},
		{name: "configured userinfo", baseURL: "https://user@claude.example.test/anthropic"},
		{name: "configured query", baseURL: "https://claude.example.test/anthropic?probe=true"},
		{name: "configured fragment", baseURL: "https://claude.example.test/anthropic#probe"},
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
					targetURL = "https://claude.example.test/anthropic/v1/messages"
				}
				h, auth := newAPICallClaudeModelsHandler(t, baseURL, tc.mutate)
				recorder := runAPICallClaudeConnectivity(t, h, auth.Index, targetURL, "", nil)
				if recorder.Code != http.StatusForbidden || requests.Load() != 0 {
					t.Fatalf(
						"status=%d requests=%d response=%s", recorder.Code, requests.Load(), recorder.Body.String(),
					)
				}
			},
		)
	}
}

func TestAPICallClaudeConnectivityLimitsProbeBody(t *testing.T) {
	for _, draft := range []string{"", "synthetic-draft-key"} {
		for _, tc := range []struct {
			name, data string
		}{
			{name: "empty"},
			{name: "invalid JSON", data: `{`},
			{name: "null", data: `null`},
			{name: "array", data: `[]`},
			{name: "trailing JSON", data: syntheticClaudeConnectivityData + `{}`},
			{name: "missing model", data: `{"max_tokens":8,"messages":[{"role":"user","content":"Hi"}]}`},
			{
				name: "empty model",
				data: strings.Replace(syntheticClaudeConnectivityData, "synthetic-qwen-model", "", 1),
			},
			{
				name: "untrimmed model", data: strings.Replace(
					syntheticClaudeConnectivityData, "synthetic-qwen-model", " synthetic-qwen-model ", 1,
				),
			},
			{
				name: "non-string model",
				data: strings.Replace(syntheticClaudeConnectivityData, `"synthetic-qwen-model"`, `8`, 1),
			},
			{
				name: "model placeholder",
				data: strings.Replace(syntheticClaudeConnectivityData, "synthetic-qwen-model", "$TOKEN$", 1),
			},
			{
				name: "escaped model placeholder", data: strings.Replace(
					syntheticClaudeConnectivityData, "synthetic-qwen-model", `\u0024TOKEN\u0024`,
					1,
				),
			},
			{
				name: "large token budget",
				data: strings.Replace(syntheticClaudeConnectivityData, `"max_tokens":8`, `"max_tokens":8000`, 1),
			},
			{
				name: "zero token budget",
				data: strings.Replace(syntheticClaudeConnectivityData, `"max_tokens":8`, `"max_tokens":0`, 1),
			},
			{
				name: "negative token budget",
				data: strings.Replace(syntheticClaudeConnectivityData, `"max_tokens":8`, `"max_tokens":-1`, 1),
			},
			{
				name: "non-integer token budget",
				data: strings.Replace(syntheticClaudeConnectivityData, `"max_tokens":8`, `"max_tokens":8.1`, 1),
			},
			{
				name: "string token budget",
				data: strings.Replace(syntheticClaudeConnectivityData, `"max_tokens":8`, `"max_tokens":"8"`, 1),
			},
			{
				name: "arbitrary user content",
				data: strings.Replace(syntheticClaudeConnectivityData, `"Hi"`, `"write a report"`, 1),
			},
			{
				name: "content block array",
				data: strings.Replace(syntheticClaudeConnectivityData, `"Hi"`, `[{"type":"text","text":"Hi"}]`, 1),
			},
			{
				name: "assistant role",
				data: strings.Replace(syntheticClaudeConnectivityData, `"role":"user"`, `"role":"assistant"`, 1),
			},
			{
				name: "extra message field", data: strings.Replace(
					syntheticClaudeConnectivityData, `"content":"Hi"`,
					`"content":"Hi","cache_control":{"type":"ephemeral"}`, 1,
				),
			},
			{
				name: "extra message", data: strings.Replace(
					syntheticClaudeConnectivityData, `"messages":[`, `"messages":[{"role":"user","content":"Hi"},`, 1,
				),
			},
			{name: "empty messages", data: `{"model":"synthetic-qwen-model","max_tokens":8,"messages":[]}`},
			{name: "null messages", data: `{"model":"synthetic-qwen-model","max_tokens":8,"messages":null}`},
			{name: "non-object message", data: `{"model":"synthetic-qwen-model","max_tokens":8,"messages":[null]}`},
			{name: "streaming", data: strings.TrimSuffix(syntheticClaudeConnectivityData, "}") + `,"stream":true}`},
			{
				name: "system prompt",
				data: strings.TrimSuffix(syntheticClaudeConnectivityData, "}") + `,"system":"business request"}`,
			},
			{name: "tools", data: strings.TrimSuffix(syntheticClaudeConnectivityData, "}") + `,"tools":[]}`},
			{
				name: "case variant field",
				data: strings.Replace(syntheticClaudeConnectivityData, `"model"`, `"Model"`, 1),
			},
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
					recorder := runAPICallClaudeConnectivity(
						t, h, auth.Index, "https://claude.example.test/v1/messages", draft,
						func(p map[string]any) { p["data"] = tc.data },
					)
					if recorder.Code != http.StatusForbidden || requests.Load() != 0 {
						t.Fatalf(
							"status=%d requests=%d response=%s", recorder.Code, requests.Load(), recorder.Body.String(),
						)
					}
				},
			)
		}
	}
}

func TestAPICallClaudeConnectivityLimitsMethodTargetAndHeaders(t *testing.T) {
	for _, draft := range []string{"", "synthetic-draft-key"} {
		for _, tc := range []struct {
			name   string
			mutate func(map[string]any)
			status int
		}{
			{name: "GET body", mutate: func(p map[string]any) { p["method"] = http.MethodGet }},
			{name: "PUT", mutate: func(p map[string]any) { p["method"] = http.MethodPut }},
			{
				name:   "POST models",
				mutate: func(p map[string]any) { p["url"] = "https://claude.example.test/v1/models" },
			},
			{
				name:   "missing version",
				mutate: func(p map[string]any) { delete(p["header"].(map[string]string), "anthropic-version") },
			},
			{
				name:   "missing content type",
				mutate: func(p map[string]any) { delete(p["header"].(map[string]string), "Content-Type") },
			},
			{
				name:   "non-JSON content type",
				mutate: func(p map[string]any) { p["header"].(map[string]string)["Content-Type"] = "text/plain" },
			},
			{
				name:   "conflicting content type casing",
				mutate: func(p map[string]any) { p["header"].(map[string]string)["content-type"] = "text/plain" },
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
				name:   "extra token header",
				mutate: func(p map[string]any) { p["header"].(map[string]string)["X-Extra"] = "$TOKEN$" },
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
				name: "HTTP", mutate: func(p map[string]any) { p["url"] = "http://claude.example.test/v1/messages" },
				status: http.StatusBadRequest,
			},
			{
				name:   "known provider alternate port",
				mutate: func(p map[string]any) { p["url"] = "https://api.deepseek.com:8443/v1/messages" },
			},
			{name: "private loopback", mutate: func(p map[string]any) { p["url"] = "https://127.0.0.1/v1/messages" }},
			{
				name:   "private metadata",
				mutate: func(p map[string]any) { p["url"] = "https://169.254.169.254/v1/messages" },
			},
			{name: "private IPv6", mutate: func(p map[string]any) { p["url"] = "https://[::1]/v1/messages" }},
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
					recorder := runAPICallClaudeConnectivity(
						t, h, auth.Index, "https://claude.example.test/v1/messages", draft, tc.mutate,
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

func TestAPICallClaudeConnectivityDraftRemainsRequestScoped(t *testing.T) {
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
							_, _ = w.Write([]byte(`{"type":"message"}`))
						},
					),
				)
				t.Cleanup(server.Close)
				installAPICallTLSTestTransport(t, server)
				h, _ := newAPICallClaudeModelsHandler(t, "https://stored.example.test", nil)
				recorder := runAPICallClaudeConnectivity(
					t, h, authIndex, "https://draft.example.test/v1/messages", "synthetic-draft-key", nil,
				)
				if recorder.Code != http.StatusOK || requests.Load() != 1 {
					t.Fatalf(
						"status=%d requests=%d response=%s", recorder.Code, requests.Load(), recorder.Body.String(),
					)
				}
				rejected := runAPICallClaudeConnectivity(
					t, h, authIndex, "https://draft.example.test/v1/messages", "", nil,
				)
				if rejected.Code != http.StatusForbidden || requests.Load() != 1 {
					t.Fatalf(
						"draft was retained: status=%d requests=%d response=%s", rejected.Code, requests.Load(),
						rejected.Body.String(),
					)
				}
			},
		)
	}
}

func TestAPICallClaudeConnectivityRedirectsStayOnInitialOrigin(t *testing.T) {
	for _, draft := range []string{"", "synthetic-draft-key"} {
		for _, tc := range []struct {
			name, location string
			allowed        bool
		}{
			{name: "relative", location: "/redirected-messages", allowed: true},
			{
				name: "explicit default port", location: "https://claude.example.test:443/redirected-messages",
				allowed: true,
			},
			{name: "other custom host", location: "https://other.example.test/redirected-messages"},
			{name: "known provider host", location: "https://api.anthropic.com/v1/messages"},
			{name: "other port", location: "https://claude.example.test:8443/redirected-messages"},
			{name: "scheme downgrade", location: "http://claude.example.test/redirected-messages"},
			{name: "private host", location: "https://127.0.0.1/redirected-messages"},
			{name: "URL userinfo", location: "https://user@claude.example.test/redirected-messages"},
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
								if req.Method != http.MethodPost || req.Header.Get("x-api-key") != wantKey {
									t.Error("redirect changed the probe method or API key")
								}
								data, err := io.ReadAll(req.Body)
								if err != nil || !strings.Contains(
									string(data), `"max_tokens":8`,
								) || !strings.Contains(string(data), `"content":"Hi"`) {
									t.Errorf("redirect changed the probe data: %s, %v", data, err)
								}
								if req.URL.Path == "/v1/messages" {
									http.Redirect(w, req, tc.location, http.StatusTemporaryRedirect)
									return
								}
								_, _ = w.Write([]byte(`{"type":"message"}`))
							},
						),
					)
					t.Cleanup(server.Close)
					installAPICallTLSTestTransport(t, server)
					h, auth := newAPICallClaudeModelsHandler(t, "https://claude.example.test", nil)
					recorder := runAPICallClaudeConnectivity(
						t, h, auth.Index, "https://claude.example.test/v1/messages", draft, nil,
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

func TestAPICallClaudeConnectivityForwardsOnlyValidatedJSONValues(t *testing.T) {
	for _, data := range []string{
		` { "messages": [ { "content": "Hi", "role": "user" } ], "max_tokens": 8, "model": "synthetic-qwen-model" } `,
		`{"model":"synthetic-qwen-model","max_tokens":8000,"max_tokens":8,"messages":[{"role":"user","content":"Hi"}]}`,
		`{"model":"synthetic-qwen-model","max_tokens":8,` +
			`"messages":[{"role":"user","content":"business request","content":"Hi"}]}`,
	} {
		t.Run(
			data, func(t *testing.T) {
				var requests atomic.Int32
				server := httptest.NewTLSServer(
					http.HandlerFunc(
						func(w http.ResponseWriter, req *http.Request) {
							requests.Add(1)
							forwarded, err := io.ReadAll(req.Body)
							if err != nil {
								t.Errorf("read request: %v", err)
							}
							if string(forwarded) != `{"max_tokens":8,"messages":[{"content":"Hi","role":"user"}],`+
								`"model":"synthetic-qwen-model"}` {
								t.Errorf("unvalidated probe values were forwarded: %s", forwarded)
							}
							_, _ = w.Write([]byte(`{"type":"message"}`))
						},
					),
				)
				t.Cleanup(server.Close)
				installAPICallTLSTestTransport(t, server)
				h, auth := newAPICallClaudeModelsHandler(t, "https://claude.example.test", nil)
				recorder := runAPICallClaudeConnectivity(
					t, h, auth.Index, "https://claude.example.test/v1/messages", "",
					func(p map[string]any) { p["data"] = data },
				)
				if recorder.Code != http.StatusOK || requests.Load() != 1 {
					t.Fatalf(
						"status=%d requests=%d response=%s", recorder.Code, requests.Load(), recorder.Body.String(),
					)
				}
			},
		)
	}
}
