package executor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	core "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

func TestGoogleRuntimeRealTerminals(t *testing.T) {
	for _, tc := range []struct {
		name, candidates string
		terminal         bool
	}{
		{"camel", `[{"finishReason":"STOP"}]`, true},
		{"snake candidate one", `[null,{"finish_reason":"MAX_TOKENS"}]`, true},
		{"valid snake after null", `[{"finishReason":null,"finish_reason":"STOP"}]`, true},
		{
			"valid snake after placeholder", `[{"finishReason":"FINISH_REASON_UNSPECIFIED","finish_reason":"STOP"}]`,
			true,
		},
		{"zero", `[{"finishReason":0},{"finish_reason":"0"}]`, false},
		{"unspecified", `[{"finishReason":"FINISH_REASON_UNSPECIFIED"}]`, false},
		{"continuation", `[{"finish_reason":"CONTINUATION"}]`, false},
		{"invalid object", `[{"finishReason":{}},{"finish_reason":[]}]`, false},
	} {
		for _, envelope := range []string{"bare", "wrapped"} {
			t.Run(
				tc.name+"/"+envelope, func(t *testing.T) {
					body := `{"candidates":` + tc.candidates + `}`
					if envelope == "wrapped" {
						body = `{"response":` + body + `}`
					}
					if got := antigravityStreamPayloadTerminal([]byte(body)); got != tc.terminal {
						t.Fatalf("raw terminal=%t, want %t", got, tc.terminal)
					}
					if got := isGeminiStreamTerminalChunk([]byte("data: " + body)); got != tc.terminal {
						t.Fatalf("delivered terminal=%t, want %t", got, tc.terminal)
					}
				},
			)
		}
	}
	for _, body := range []string{
		`{"response":{"candidates":[]},"candidates":[{"finishReason":"STOP"}]}`,
		`[DONE]`,
	} {
		if antigravityStreamPayloadTerminal([]byte(body)) {
			t.Fatalf("non-authoritative terminal accepted: %s", body)
		}
	}
	body := []byte(`{"response":{"candidates":[{"content":{"parts":[{"text":"retained"}]},` +
		`"finishReason":"0","finish_reason":"CONTINUATION"}]}}`)
	cleaned, changed := stripGeminiStreamContinuation(body)
	if !changed || gjson.GetBytes(cleaned, "response.candidates.0.finishReason").Exists() ||
		gjson.GetBytes(cleaned, "response.candidates.0.finish_reason").Exists() || !bytes.Contains(
		cleaned, []byte("retained"),
	) {
		t.Fatalf("placeholder cleanup changed content or retained a pseudo-terminal: %s", cleaned)
	}
}

func TestGoogleRuntimeAggregateAliasPrecedence(t *testing.T) {
	payload := []byte(`{"response":{"candidates":null,"metadata":"retained"},` +
		`"candidates":[{"content":{"parts":[{"text":"hello"}]},"finish_reason":"MAX_TOKENS",` +
		`"grounding_metadata":{"grounding_chunks":[{"web":{"uri":"https://synthetic.invalid"}}]}}],` +
		`"usageMetadata":null,"usage_metadata":{"prompt_token_count":2,` +
		`"candidates_token_count":1,"total_token_count":3}}`)
	got, err := (&AntigravityExecutor{}).convertStreamToNonStream(payload)
	if err != nil || gjson.GetBytes(got, "response.candidates.0.content.parts.0.text").Str != "hello" ||
		gjson.GetBytes(got, "response.candidates.0.finishReason").Str != "MAX_TOKENS" ||
		gjson.GetBytes(got, "response.usageMetadata.candidatesTokenCount").Int() != 1 ||
		gjson.GetBytes(got, "response.metadata").Str != "retained" {
		t.Fatalf("aggregate lost authoritative aliases: %s, %v", got, err)
	}
	got, err = (&AntigravityExecutor{}).convertStreamToNonStream(
		[]byte(`{"response":{"candidates":[]},` +
			`"candidates":[{"content":{"parts":[{"text":"hidden"}]},"finishReason":"STOP"}]}`),
	)
	if err != nil || bytes.Contains(got, []byte("hidden")) {
		t.Fatalf("explicit empty array lost priority: %s, %v", got, err)
	}
}

func TestGoogleRuntimeThinkingWireBeforeFinalRules(t *testing.T) {
	for _, route := range []string{"generate", "aggregate", "stream", "count"} {
		for _, value := range []string{`"high"`, `" 100 "`, `"1e2"`, `100`} {
			for _, override := range []bool{false, true} {
				t.Run(
					fmt.Sprintf("%s/%s/override=%t", route, value, override), func(t *testing.T) {
						cfg := &config.Config{}
						model := "gemini-runtime-wire"
						if route == "aggregate" {
							model = "gemini-3-pro-runtime-wire"
						}
						registry.GetGlobalRegistry().RegisterClient(
							t.Name(), "antigravity", []*registry.ModelInfo{
								{
									ID: model, Thinking: &registry.ThinkingSupport{
										Levels: []string{
											"low", "medium", "high", "xhigh", "max",
										},
									},
								},
							},
						)
						t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(t.Name()) })
						if override {
							cfg.Payload.Override = []config.PayloadRule{
								{
									Models: []config.PayloadModelRule{{Name: "*", Protocol: "antigravity"}},
									Params: map[string]any{"generationConfig.thinkingConfig.thinkingLevel": "high"},
								},
							}
						}
						body := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hello"}]}],` +
							`"generationConfig":{"thinkingConfig":{"thinkingLevel":` + value + `}}}}`)
						got := googlePayloadCall(
							t, "antigravity", route, model, cfg, body, core.Options{
								SourceFormat:   translator.FormatAntigravity,
								ResponseFormat: translator.FormatAntigravity,
							},
						)
						level := gjson.GetBytes(got, "request.generationConfig.thinkingConfig.thinkingLevel")
						if override {
							if level.Str != "high" {
								t.Fatalf("final override changed: %s", got)
							}
						} else if !(level.Type == gjson.String && (level.Str == "HIGH" || level.Str == "XHIGH") ||
							level.Type == gjson.Number && level.Int() == 100) {
							t.Fatalf("wire level not normalized: %s", got)
						}
					},
				)
			}
		}
	}
	for _, configField := range []string{"generationConfig", "generation_config"} {
		for _, thinkingField := range []string{"thinkingConfig", "thinking_config"} {
			for _, levelField := range []string{"thinkingLevel", "thinking_level"} {
				body := []byte(fmt.Sprintf(
					`{"request":{"%s":{"%s":{"%s":"3"}}}}`, configField, thinkingField, levelField,
				))
				got, err := normalizeAntigravityThinkingLevel(body)
				path := "request." + configField + "." + thinkingField + "." + levelField
				if err != nil || gjson.GetBytes(got, path).Type != gjson.Number || gjson.GetBytes(
					got, path,
				).Int() != 3 {
					t.Fatalf("wire alias %s: %s, %v", path, got, err)
				}
			}
		}
	}
}

func TestGoogleRuntimeCatalogThinkingLevel(t *testing.T) {
	for _, tc := range []struct{ value, want string }{
		{`100`, "xhigh"}, {`1e2`, "xhigh"}, {`"100"`, "xhigh"}, {`"THINKING_LEVEL_HIGH"`, "high"},
		{`1`, "low"}, {`2`, "medium"}, {`3`, "high"}, {`0`, ""}, {`1.01`, ""}, {`"unknown"`, ""},
	} {
		for _, field := range []string{"thinkingLevel", "thinking_level"} {
			t.Run(
				field+"/"+tc.value, func(t *testing.T) {
					transport := antigravityRoundTripFunc(
						func(req *http.Request) (*http.Response, error) {
							if req.URL.Path != antigravityModelsPath {
								return nil, fmt.Errorf("unexpected synthetic path: %s", req.URL.Path)
							}
							return googlePayloadResponse(
								req, `{"models":{"synthetic-catalog-level":{"`+field+`":`+tc.value+`}}}`,
							), nil
						},
					)
					result := FetchAntigravityModels(
						util.WithRoundTripper(t.Context(), transport),
						antigravityModelDiscoveryAuth("https://synthetic.invalid"), &config.Config{},
					)
					if result.Err != nil || len(result.Models) != 1 {
						t.Fatalf("catalog result=%+v", result)
					}
					if tc.want == "" {
						if result.Models[0].Thinking != nil {
							t.Fatalf("unknown level created capability: %+v", result.Models[0].Thinking)
						}
					} else if result.Models[0].Thinking == nil || strings.Join(
						result.Models[0].Thinking.Levels, ",",
					) != tc.want {
						t.Fatalf("catalog level=%+v, want %s", result.Models[0].Thinking, tc.want)
					}
				},
			)
		}
	}
}

func TestGoogleRuntimeCreditsKeepCallerTypesAndFinalRules(t *testing.T) {
	for _, tc := range []struct{ body, want string }{
		{`{"enabledCreditTypes":[2,3]}`, `[2,3,"GOOGLE_ONE_AI"]`},
		{`{"enabledCreditTypes":[2,1,3,"GOOGLE_ONE_AI"]}`, `[2,1,3]`},
		{`{"enabled_credit_types":[2,"GOOGLE_ONE_HELIUM",3,4]}`, `[2,3,"GOOGLE_ONE_AI"]`},
		{`{"request":{"enabled_credit_types":[2,3]}}`, `[2,3,"GOOGLE_ONE_AI"]`},
	} {
		got := injectEnabledCreditTypes([]byte(tc.body))
		if gjson.GetBytes(got, "enabledCreditTypes").Raw != tc.want {
			t.Fatalf("injected %s, want %s", got, tc.want)
		}
	}
	for _, rule := range []string{"none", "filter", "indexed filter", "override", "invalid upgrade"} {
		t.Run(
			rule, func(t *testing.T) {
				cfg := &config.Config{QuotaExceeded: config.QuotaExceeded{AntigravityCredits: true}}
				models := []config.PayloadModelRule{{Name: "*", Protocol: "antigravity"}}
				switch rule {
				case "filter":
					cfg.Payload.Filter = []config.PayloadFilterRule{
						{
							Models: models, Params: []string{"enabledCreditTypes"},
						},
					}
				case "indexed filter":
					cfg.Payload.Filter = []config.PayloadFilterRule{
						{
							Models: models, Params: []string{"enabledCreditTypes.1"},
						},
					}
				case "override":
					cfg.Payload.Override = []config.PayloadRule{
						{
							Models: models, Params: map[string]any{
								"enabledCreditTypes": []int{
									2, 3,
								},
							},
						},
					}
				case "invalid upgrade":
					cfg.Payload.Override = []config.PayloadRule{
						{
							Models: models, Params: map[string]any{"enabledCreditTypes": []int{4}},
						},
					}
				}
				body := injectEnabledCreditTypes(
					[]byte(`{"enabledCreditTypes":[2],` +
						`"request":{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}}`),
				)
				request := core.Request{Model: "gemini-2.5-flash", Payload: body}
				ginContext := &gin.Context{}
				ctx := coreauth.WithAntigravityCredits(util.WithGinContext(t.Context(), ginContext))
				got, _, err := NewAntigravityExecutor(cfg).prepareAntigravityRequestPayload(
					ctx, antigravityCountTokensAuth("https://synthetic.invalid", t.Name()), request,
					core.Options{SourceFormat: translator.FormatAntigravity}, body, body,
				)
				if rule == "invalid upgrade" {
					if testExecutorStatusCode(err) != 400 {
						t.Fatalf("upgrade enum error=%v", err)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				credits := gjson.GetBytes(got, "enabledCreditTypes")
				want := `[2,"GOOGLE_ONE_AI"]`
				switch rule {
				case "filter":
					want = ""
				case "indexed filter":
					want = `[2]`
				case "override":
					want = `[2,3]`
				}
				if marked, _ := ginContext.Get("__antigravity_credits_used__"); (marked == true) != (rule == "none") {
					t.Fatalf("final credits trace=%v for rule %q", marked, rule)
				}
				if credits.Raw != want || gjson.GetBytes(got, "request.enabledCreditTypes").Exists() {
					t.Fatalf("final credits=%s, want %s; body=%s", credits.Raw, want, got)
				}
			},
		)
	}
}

func TestGoogleRuntimeRefreshCancellationAndTerminalMarker(t *testing.T) {
	for _, expired := range []bool{false, true} {
		var ctx context.Context
		var cancel context.CancelFunc
		wantErr := context.Canceled
		if expired {
			ctx, cancel = context.WithDeadline(t.Context(), time.Unix(0, 0))
			wantErr = context.DeadlineExceeded
		} else {
			ctx, cancel = context.WithCancel(t.Context())
		}
		cancel()
		calls := 0
		ctx = util.WithRoundTripper(
			ctx, antigravityRoundTripFunc(
				func(*http.Request) (*http.Response, error) {
					calls++
					return nil, errors.New("pre-cancelled request reached transport")
				},
			),
		)
		auth := antigravityCountTokensAuth("", t.Name())
		auth.Metadata["refresh_token"] = "synthetic-refresh"
		auth.Metadata["expired"] = time.Unix(0, 0).Format(time.RFC3339)
		exec := NewAntigravityExecutor(&config.Config{})
		if _, err := exec.Refresh(ctx, auth); !errors.Is(err, wantErr) {
			t.Fatalf("Refresh error=%v, want %v", err, wantErr)
		}
		if _, _, err := exec.ensureAccessToken(ctx, auth); !errors.Is(err, wantErr) || calls != 0 {
			t.Fatalf("ensureAccessToken error=%v calls=%d", err, calls)
		}
	}
	for _, tc := range []struct {
		name, body, finalURL, code string
		status                     int
	}{
		{"invalid grant", `{"error":"invalid_grant"}`, "", "invalid_grant", 400},
		{"expired grant", `{"error":"refresh_token_expired"}`, "", "refresh_token_expired", 401},
		{"description only", `{"error_description":"invalid_grant"}`, "", "", 400},
		{"plain text", `invalid_grant`, "", "", 400},
		{"wrong status", `{"error":"invalid_grant"}`, "", "", 500},
		{"wrong origin", `{"error":"invalid_grant"}`, "https://other.synthetic.invalid/token", "", 400},
		{"wrong path", `{"error":"invalid_grant"}`, "https://oauth2.googleapis.com/other", "", 400},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				transport := antigravityRoundTripFunc(
					func(req *http.Request) (*http.Response, error) {
						final := req
						if tc.finalURL != "" {
							final = req.Clone(req.Context())
							final.URL, _ = url.Parse(tc.finalURL)
						}
						return &http.Response{
							StatusCode: tc.status, Header: http.Header{"Retry-After": {"7"}},
							Body: io.NopCloser(strings.NewReader(tc.body)), Request: final,
						}, nil
					},
				)
				ctx := util.WithRoundTripper(t.Context(), transport)
				_, err := (&AntigravityExecutor{}).refreshTokenSingleFlight(
					ctx, antigravityCountTokensAuth("", t.Name()), "synthetic-refresh",
				)
				marker, marked := errors.AsType[interface {
					error
					OAuthRefreshTerminalCode() string
				}](err)
				if marked != (tc.code != "") || marked && marker.OAuthRefreshTerminalCode() != tc.code ||
					testExecutorStatusCode(err) != tc.status || err.Error() != tc.body {
					t.Fatalf("OAuth error=%v (%T), terminal marker=%t", err, err, marked)
				}
				disposition := err.(core.ExecutionDispositionError).ExecutionDisposition()
				if disposition.DispatchPhase != core.DispatchPhaseResponseStarted {
					t.Fatalf("OAuth send phase=%v", disposition)
				}
			},
		)
	}
}

func TestGoogleRuntimeStartedRefreshKeepsRotatedScope(t *testing.T) {
	synctest.Test(
		t, func(t *testing.T) {
			started, release := make(chan struct{}), make(chan struct{})
			oauthCalls := 0
			transport := antigravityRoundTripFunc(
				func(req *http.Request) (*http.Response, error) {
					if req.URL.Host == "oauth2.googleapis.com" {
						oauthCalls++
						close(started)
						<-release
						if _, bounded := req.Context().Deadline(); !bounded {
							t.Error("started refresh lost its internal deadline")
						}
						return googlePayloadResponse(
							req,
							`{"access_token":"rotated-access","refresh_token":"rotated-refresh",`+
								`"expires_in":3600,"scope":"scope-a scope-b"}`,
						), nil
					}
					return googlePayloadResponse(req, `{"paidTier":{"availableCredits":[]}}`), nil
				},
			)
			ctx, cancel := context.WithCancel(util.WithRoundTripper(t.Context(), transport))
			defer cancel()
			auth := antigravityCountTokensAuth("", t.Name())
			auth.Metadata["refresh_token"] = t.Name()
			result := make(chan *coreauth.Auth, 1)
			errorsCh := make(chan error, 1)
			go func() {
				updated, err := NewAntigravityExecutor(&config.Config{}).Refresh(ctx, auth)
				result <- updated
				errorsCh <- err
			}()
			<-started
			cancel()
			close(release)
			updated, err := <-result, <-errorsCh
			if err != nil || oauthCalls != 1 || updated.Metadata["refresh_token"] != "rotated-refresh" ||
				updated.Metadata["scope"] != "scope-a scope-b" {
				t.Fatalf("started refresh lost rotated metadata: %v, %v", updated, err)
			}
			synctest.Wait()
		},
	)
}

func TestGoogleRuntimeInBand401ManagerRecovery(t *testing.T) {
	for _, route := range []string{
		"generate", "aggregate", "count", "stream", "metadata stream", "output stream", "output usage stream",
		"repeat count",
	} {
		t.Run(
			route, func(t *testing.T) {
				cfg := &config.Config{}
				manager, _, credential := registerAntigravityTOSFixture(t, "", cfg)
				oauthCalls, inferenceCalls := 0, 0
				transport := antigravityRoundTripFunc(
					func(req *http.Request) (*http.Response, error) {
						switch req.URL.Path {
						case "/token":
							oauthCalls++
							return googlePayloadResponse(
								req,
								`{"access_token":"renewed-access","refresh_token":"renewed-refresh",`+
									`"scope":"scope-a scope-b","expires_in":3600}`,
							), nil
						case antigravityLoadCodeAssistPath:
							return googlePayloadResponse(req, `{"paidTier":{"availableCredits":[]}}`), nil
						}
						inferenceCalls++
						body := `{"error":{"code":16,"status":"UNAUTHENTICATED","message":"token expired"}}`
						if route != "repeat count" && inferenceCalls > 1 {
							body = `{"response":{"candidates":[{"content":{"parts":[{"text":"ok"}]},` +
								`"finish_reason":"STOP"}]}}`
							if route == "count" {
								body = `{"totalTokens":3}`
							}
						}
						if strings.Contains(req.URL.Path, "streamGenerateContent") {
							body = "data: " + body + "\n\n"
							if inferenceCalls == 1 && route == "metadata stream" {
								body = `data: {"response":{"candidates":[],"response_id":"metadata-only"}}` +
									"\n\n" + body
							}
							if route == "output usage stream" {
								body = `data: {"response":{"usage_metadata":{"candidates_token_count":1}}}` +
									"\n\n" + body
							}
							if route == "output stream" {
								body = `data: {"response":{"candidates":[{"content":{"parts":[` +
									`{"text":"already processed"}]}}]}}` + "\n\n" + body
							}
						}
						return googlePayloadResponse(req, body), nil
					},
				)
				ctx := util.WithRoundTripper(t.Context(), transport)
				req := core.Request{
					Model:   "gemini-2.5-flash",
					Payload: []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}}`),
				}
				opts := core.Options{
					SourceFormat: translator.FormatAntigravity, ResponseFormat: translator.FormatAntigravity,
				}
				var err error
				switch route {
				case "count", "repeat count":
					_, err = manager.ExecuteCount(ctx, []string{"antigravity"}, req, opts)
				case "stream", "metadata stream", "output stream", "output usage stream":
					var stream *core.StreamResult
					stream, err = manager.ExecuteStream(ctx, []string{"antigravity"}, req, opts)
					if err == nil {
						for chunk := range stream.Chunks {
							if chunk.Err != nil {
								err = chunk.Err
							}
						}
					}
				default:
					if route == "aggregate" {
						req.Model = "gemini-3-pro-preview"
						registry.GetGlobalRegistry().RegisterClient(
							credential.ID, "antigravity", []*registry.ModelInfo{{ID: req.Model}},
						)
					}
					_, err = manager.Execute(ctx, []string{"antigravity"}, req, opts)
				}
				wantOAuth, wantInference := 1, 2
				if strings.HasPrefix(route, "output ") {
					wantOAuth, wantInference = 0, 1
				}
				if oauthCalls != wantOAuth || inferenceCalls != wantInference {
					t.Fatalf(
						"OAuth=%d inference=%d error=%v, want %d/%d", oauthCalls, inferenceCalls, err, wantOAuth,
						wantInference,
					)
				}
				if route == "repeat count" || strings.HasPrefix(route, "output ") {
					if testExecutorStatusCode(err) != 401 {
						t.Fatalf("denial lost original 401: %v", err)
					}
				} else if err != nil {
					t.Fatal(err)
				}
				if wantOAuth > 0 {
					current, _ := manager.GetByID(credential.ID)
					if current.Metadata["scope"] != "scope-a scope-b" ||
						current.Metadata["refresh_token"] != "renewed-refresh" {
						t.Fatalf("Manager lost refreshed metadata: %v", current.Metadata["scope"])
					}
				}
			},
		)
	}
}

func TestGoogleRuntimeTOSHintTrustAndPriority(t *testing.T) {
	for _, typed := range []bool{false, true} {
		for _, reason := range []string{"TOS_VIOLATION_CONTACT_SUPPORT", "WORKSPACE_TOS_VIOLATION_CONTACT_SUPPORT"} {
			t.Run(
				fmt.Sprintf("%s/typed=%t", reason, typed), func(t *testing.T) {
					detail := map[string]any{
						"reason":   reason,
						"metadata": map[string]string{"appeal_url": "https://synthetic.invalid/?secret=private"},
					}
					if typed {
						detail["@type"] = "type.googleapis.com/google.rpc.ErrorInfo"
					}
					body, _ := json.Marshal(
						map[string]any{
							"response": map[string]any{
								"error": map[string]any{
									"code":    403,
									"details": []any{map[string]any{"reason": "VALIDATION_REQUIRED"}, detail},
								},
							},
						},
					)
					err := buildStatusError(403, body, make(http.Header))
					disposition := err.(core.ExecutionDispositionError).ExecutionDisposition()
					if disposition.RetryDirective != core.RetryDirectiveNoRetry || strings.Contains(
						err.Error(), "private",
					) ||
						typed && disposition.EffectScope != core.StateEffectScopeCredential ||
						!typed && disposition.EffectScope != core.StateEffectScopeRequest {
						t.Fatalf("TOS trust/state boundary changed: %v, %v", err, disposition)
					}
				},
			)
		}
	}
}

func TestGoogleRuntimeIncompleteTOSDoesNotExposeAppeal(t *testing.T) {
	body := []byte(fixtureAntigravityTOSDenied[:len(fixtureAntigravityTOSDenied)-1])
	visible := antigravityVisibleErrorBody(http.StatusForbidden, body)
	if bytes.Contains(visible, []byte("private")) || bytes.Contains(
		visible, []byte("appeal"),
	) || bytes.Contains(visible, []byte("TOS_VIOLATION")) {
		t.Fatalf("incomplete denial exposed account material or a terminal claim: %s", visible)
	}
	err := buildStatusError(http.StatusForbidden, body)
	disposition := err.(core.ExecutionDispositionError).ExecutionDisposition()
	if testExecutorStatusCode(err) != http.StatusForbidden || strings.Contains(
		err.Error(), "private",
	) || disposition.Outcome != core.ExecutionOutcomeUnknown ||
		disposition.RetryDirective != core.RetryDirectiveNoRetry || antigravityAccountDenial(body) != "" {
		t.Fatalf("incomplete denial changed trust or exposed material: %v, %v", err, disposition)
	}
}

func TestGoogleRuntimeContactSupportNativeState(t *testing.T) {
	for _, reason := range []string{"TOS_VIOLATION_CONTACT_SUPPORT", "WORKSPACE_TOS_VIOLATION_CONTACT_SUPPORT"} {
		for _, typed := range []bool{false, true} {
			t.Run(
				fmt.Sprintf("%s/typed=%t", reason, typed), func(t *testing.T) {
					manager, _, credential := registerAntigravityTOSFixture(t, "", &config.Config{})
					detailType := ""
					if typed {
						detailType = `"@type":"type.googleapis.com/google.rpc.ErrorInfo",`
					}
					body := `[{"error":null},{"response":{"error":{"code":403,"details":[{` +
						detailType + `"reason":` + fmt.Sprintf(
						"%q", reason,
					) + `,"metadata":{"appeal_url":"https://synthetic.invalid/?private=proof"}}]}}}]`
					calls := 0
					transport := antigravityRoundTripFunc(
						func(req *http.Request) (*http.Response, error) {
							calls++
							return &http.Response{
								StatusCode: 403, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)),
								Request: req,
							}, nil
						},
					)
					_, err := manager.ExecuteCount(
						util.WithRoundTripper(t.Context(), transport), []string{"antigravity"}, core.Request{
							Model:   "gemini-2.5-flash",
							Payload: []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}}`),
						}, core.Options{SourceFormat: translator.FormatAntigravity},
					)
					current, _ := manager.GetByID(credential.ID)
					if testExecutorStatusCode(err) != 403 || calls != 1 ||
						coreauth.HasAntigravityTOSViolation(current) != typed ||
						strings.Contains(err.Error(), "private") || !typed && current.Status != coreauth.StatusActive {
						t.Fatalf(
							"native TOS marker=%t status=%s calls=%d error=%v",
							coreauth.HasAntigravityTOSViolation(current), current.Status, calls, err,
						)
					}
				},
			)
		}
	}
}
