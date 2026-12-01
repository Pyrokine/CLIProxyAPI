package executor

import (
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	cliproxysession "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/session"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
)

const antigravityWireFixturePrompt = `{"request":{"contents":[{"role":"user","parts":[{"text":"offline prompt"}]}]}}`

func antigravityWireFixtureResponse(req *http.Request) *http.Response {
	body := (`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}],` +
		`"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":1,"totalTokenCount":2}}}`)
	if req.URL.Path == antigravityStreamPath {
		body = "data: " + body + "\n\n"
	}
	return googlePayloadResponse(req, body)
}

func executeAntigravityWireFixture(
	t *testing.T,
	auth *cliproxyauth.Auth,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
	stream bool,
) []byte {
	t.Helper()

	expectedToken := auth.Metadata["access_token"].(string)
	var body []byte
	var generates int
	ctx := util.WithRoundTripper(
		t.Context(), googlePayloadTransport(
			func(httpReq *http.Request) (*http.Response, error) {
				switch httpReq.URL.Path {
				case "/token":
					expectedToken = "fixture-oauth-renewed"
					return googlePayloadResponse(
						httpReq, `{"access_token":"fixture-oauth-renewed","expires_in":3600,"token_type":"Bearer"}`,
					), nil
				case antigravityGeneratePath, antigravityStreamPath:
					if httpReq.Header.Get("Authorization") != "Bearer "+expectedToken {
						return nil, fmt.Errorf("generation did not use the prepared credential")
					}
					generates++
					var err error
					body, err = io.ReadAll(httpReq.Body)
					return antigravityWireFixtureResponse(httpReq), err
				default:
					return nil, fmt.Errorf("unexpected test destination: %s", httpReq.URL)
				}
			},
		),
	)
	executor := NewAntigravityExecutor(&config.Config{})
	if !stream {
		if _, err := executor.Execute(ctx, auth, req, opts); err != nil {
			t.Fatal(err)
		}
	} else {
		result, err := executor.ExecuteStream(ctx, auth, req, opts)
		if err != nil {
			t.Fatal(err)
		}
		for chunk := range result.Chunks {
			if chunk.Err != nil {
				t.Fatal(chunk.Err)
			}
		}
	}
	if generates != 1 {
		t.Fatalf("generation calls = %d, want one", generates)
	}
	return body
}

func requireAntigravityWireSessionID(t *testing.T, body []byte) string {
	t.Helper()
	value := gjson.GetBytes(body, antigravitySessionIDPath)
	if id, err := strconv.ParseInt(value.Str, 10, 64); value.Type != gjson.String || err != nil || id >= 0 {
		t.Fatalf("sessionId = %s, want a negative decimal string", value.Raw)
	}
	return value.Str
}

func TestAntigravityWireSessionScopesActualRequest(t *testing.T) {
	const model = "gemini-2.5-flash"
	auth := googlePayloadAuth("antigravity")
	auth.Metadata["refresh_token"] = "fixture-refresh"
	auth.CreatedAt = time.Unix(120, 0)
	payload := []byte(strings.Replace(
		antigravityWireFixturePrompt, `"request":{`, `"request":{"sessionId":"shared-native-id",`, 1,
	))
	call := func(auth *cliproxyauth.Auth, model, agent string, stream bool) string {
		req, opts := cliproxysession.Enrich(
			cliproxyexecutor.Request{Model: model, Payload: payload}, cliproxyexecutor.Options{
				SourceFormat: sdktranslator.FormatAntigravity,
				Headers:      http.Header{"X-Claude-Code-Session-Id": {"parent"}, "X-Claude-Code-Agent-Id": {agent}},
			},
		)
		return requireAntigravityWireSessionID(t, executeAntigravityWireFixture(t, auth, req, opts, stream))
	}
	first := call(auth, model, "main", false)
	if first != call(auth, model, "main", true) {
		t.Fatal("ordinary and streaming requests changed session under the same authorization")
	}
	for _, tc := range []struct {
		name   string
		mutate func(*cliproxyauth.Auth)
	}{
		{"other credential", func(a *cliproxyauth.Auth) { a.ID += "-other" }},
		{
			"replacement in same slot",
			func(a *cliproxyauth.Auth) { a.Metadata["refresh_token"] = "fixture-replacement" },
		},
		{"recreated slot", func(a *cliproxyauth.Auth) { a.CreatedAt = a.CreatedAt.Add(time.Second) }},
		{"other project", func(a *cliproxyauth.Auth) { a.Metadata["project_id"] = "fixture-other-project" }},
		{
			"other endpoint",
			func(a *cliproxyauth.Auth) { a.Attributes["base_url"] = "https://other-wire-target.invalid" },
		},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				other := auth.Clone()
				tc.mutate(other)
				if got := call(other, model, "main", false); got == first {
					t.Fatalf("%s reused the original wire session", tc.name)
				}
			},
		)
	}
	if first == call(auth, model, "child", false) || first == call(auth, "gemini-2.5-pro", "main", false) {
		t.Fatal("child or another final model reused the parent session")
	}
	renewed := auth.Clone()
	renewed.Generation++
	renewed.Metadata["access_token"] = "fixture-access-rotated"
	if first != call(renewed, model, "main", false) {
		t.Fatal("access-token rotation with the same refresh grant changed session")
	}
	// An executor-only credential avoids the managed background quota probe during the synthetic refresh.
	renewed.ID = ""
	beforeRefresh := call(renewed, model, "main", false)
	renewed.Metadata["expired"] = time.Now().Add(-time.Hour).Format(time.RFC3339)
	if beforeRefresh != call(renewed, model, "main", false) {
		t.Fatal("OAuth refresh changed the wire session for the same refresh grant")
	}
	withoutRefresh := auth.Clone()
	delete(withoutRefresh.Metadata, "refresh_token")
	beforeReplacement := call(withoutRefresh, model, "main", false)
	withoutRefresh.Metadata["access_token"] = "fixture-access-replacement"
	if beforeReplacement == call(withoutRefresh, model, "main", false) {
		t.Fatal("access-only credential replacement reused the previous wire session")
	}
}

func TestAntigravityWireSessionKeepsProvisionalReplayID(t *testing.T) {
	const rawSession = "fixture-native"
	const configuredSession = "fixture-configured"
	auth := googlePayloadAuth("antigravity")
	req := cliproxyexecutor.Request{Model: "gemini-2.5-flash"}
	cfg := &config.Config{}
	cfg.Payload.Override = []config.PayloadRule{
		{
			Models: []config.PayloadModelRule{{Name: req.Model}},
			Params: map[string]any{"sessionId": configuredSession},
		},
	}
	call := func(executor *AntigravityExecutor, payload, provisional string, auth *cliproxyauth.Auth) string {
		t.Helper()
		raw := []byte(payload)
		body, wireSession, err := executor.prepareAntigravityRequestPayload(
			t.Context(), auth, req, cliproxyexecutor.Options{}, raw, raw,
		)
		if err != nil {
			t.Fatal(err)
		}
		httpReq, err := executor.buildRequest(t.Context(), auth, "synthetic-token", body, wireSession, false, "", "")
		if err != nil {
			t.Fatal(err)
		}
		wire, err := io.ReadAll(httpReq.Body)
		if err != nil {
			t.Fatal(err)
		}
		if got := antigravityReasoningReplayScopeFromPayload(
			req.Model, body,
		).sessionKey; got != "session:"+provisional {
			t.Fatalf("outbound serialization changed the provisional replay key: %q", got)
		}
		return requireAntigravityWireSessionID(t, wire)
	}
	explicit := strings.Replace(
		antigravityWireFixturePrompt, `"request":{`, `"request":{"sessionId":"`+rawSession+`",`, 1,
	)
	plain := NewAntigravityExecutor(nil)
	first := call(plain, explicit, rawSession, auth)
	other := auth.Clone()
	other.ID += "-other"
	if first != call(plain, explicit, rawSession, auth) || first == call(plain, explicit, rawSession, other) {
		t.Fatal(
			"the explicit wire fallback must be stable under the same credential and isolate a different credential",
		)
	}
	withOverride := NewAntigravityExecutor(cfg)
	id := call(withOverride, antigravityWireFixturePrompt, configuredSession, auth)
	if id == first || id != call(
		withOverride, strings.Replace(antigravityWireFixturePrompt, "offline prompt", "another prompt", 1),
		configuredSession, auth,
	) {
		t.Fatal("final configured sessionId was not used as the explicit wire fallback")
	}
}

func TestAntigravityWireSessionUsesFirstUsableUserPart(t *testing.T) {
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatAntigravity}
	auth := googlePayloadAuth("antigravity")
	call := func(model, payload string) string {
		body := executeAntigravityWireFixture(
			t, auth, cliproxyexecutor.Request{Model: model, Payload: []byte(payload)}, opts, false,
		)
		return requireAntigravityWireSessionID(t, body)
	}
	withMedia := (`{"request":{"contents":[{"role":"user","parts":[{"inlineData":{` +
		`"mimeType":"image/png","data":"AA=="}},`) +
		`{"text":""},{"text":"offline prompt"},{"text":"later fragment"}]}]}}`
	first := call("gemini-2.5-flash", withMedia)
	if first != call("GEMINI-2.5-FLASH", antigravityWireFixturePrompt) ||
		first == call("gemini-2.5-flash", strings.Replace(withMedia, "offline prompt", "different prompt", 1)) {
		t.Fatal("session did not use the first text after a non-text part, independent of model casing")
	}
}

func TestAntigravityWireSessionPreservesImageAndWebSearch(t *testing.T) {
	for _, tc := range []struct{ model, requestType, sessionJSON string }{
		{"GEMINI-3.1-FLASH-IMAGE", "image_gen", `-1234`},
		{"GEMINI-NANO-BANANA-FIXTURE", "image_gen", `"fixture-image"`},
		{"gemini-2.5-flash", "web_search", `"  fixture-search  "`},
	} {
		t.Run(
			tc.model+"/"+tc.requestType, func(t *testing.T) {
				payload := `{"requestType":"` + tc.requestType + `","request":{"sessionId":` + tc.sessionJSON +
					`,"contents":[{"role":"user","parts":[{"text":"offline prompt"}]}]}}`
				body := executeAntigravityWireFixture(
					t, googlePayloadAuth("antigravity"),
					cliproxyexecutor.Request{Model: tc.model, Payload: []byte(payload)}, cliproxyexecutor.Options{
						SourceFormat: sdktranslator.FormatAntigravity,
						Metadata:     map[string]any{cliproxyexecutor.CanonicalSessionIDMetadataKey: "fixture-session"},
					}, false,
				)
				if id := gjson.GetBytes(body, antigravitySessionIDPath).Raw; id != tc.sessionJSON {
					t.Fatalf("%s sessionId = %s, want %s", tc.requestType, id, tc.sessionJSON)
				}
				if tc.requestType == "image_gen" && !strings.HasPrefix(
					gjson.GetBytes(body, "requestId").Str, "image_gen/",
				) {
					t.Fatalf("image request ID was not generated: %s", body)
				}
			},
		)
	}
}

func TestAntigravityWireSessionCreditsFallback(t *testing.T) {
	const model = "claude-sonnet-4-6"
	for _, stream := range []bool{false, true} {
		t.Run(
			fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
				attempt := func(label, grant, agent string) string {
					t.Helper()
					cfg := &config.Config{QuotaExceeded: config.QuotaExceeded{AntigravityCredits: true}}
					manager := cliproxyauth.NewManager(nil, nil, nil)
					manager.SetConfig(cfg)
					manager.SetHomeClientProvider(func() cliproxyauth.HomeClient { return nil })
					manager.SetRetryConfig(0, 0, 1)
					manager.RegisterExecutor(NewAntigravityExecutor(cfg))
					auth := googlePayloadAuth("antigravity")
					auth.ID = t.Name() + "/" + label
					auth.Metadata["refresh_token"] = grant
					if _, err := manager.Register(cliproxyauth.WithSkipPersist(t.Context()), auth); err != nil {
						t.Fatal(err)
					}
					reg := registry.GetGlobalRegistry()
					reg.RegisterClient(auth.ID, "antigravity", []*registry.ModelInfo{{ID: model}})
					defer reg.UnregisterClient(auth.ID)
					defer func() { _ = manager.Remove(cliproxyauth.WithSkipPersist(t.Context()), auth.ID) }()
					manager.RefreshSchedulerEntry(auth.ID)
					snapshot, _ := manager.GetByID(auth.ID)
					if !snapshot.PublishAntigravityCreditsHint(
						cliproxyauth.AntigravityCreditsHint{
							Known: true, Available: true, CreditAmount: 100, MinCreditAmount: 1,
						},
					) {
						t.Fatal("fixture credit hint was not installed")
					}
					var free, credits []byte
					ctx := util.WithRoundTripper(
						t.Context(), googlePayloadTransport(
							func(httpReq *http.Request) (*http.Response, error) {
								if httpReq.URL.Path != antigravityStreamPath {
									return nil, fmt.Errorf("unexpected credits request: %s", httpReq.URL)
								}
								body, err := io.ReadAll(httpReq.Body)
								if err != nil {
									return nil, err
								}
								if gjson.GetBytes(body, "enabledCreditTypes.0").Str == "GOOGLE_ONE_AI" {
									credits = body
									return antigravityWireFixtureResponse(httpReq), nil
								}
								free = body
								resp := googlePayloadResponse(
									httpReq,
									(`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Quota ` +
										`exhausted","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo",` +
										`"reason":"QUOTA_EXHAUSTED"}]}}`),
								)
								resp.StatusCode = http.StatusTooManyRequests
								return resp, nil
							},
						),
					)
					req := cliproxyexecutor.Request{
						Model: model, Payload: []byte(strings.Replace(
							antigravityWireFixturePrompt, `"request":{`, `"request":{"sessionId":"shared-native-id",`,
							1,
						)),
					}
					opts := cliproxyexecutor.Options{
						SourceFormat: sdktranslator.FormatAntigravity, Headers: http.Header{
							"X-Claude-Code-Session-Id": {"credits-parent"}, "X-Claude-Code-Agent-Id": {agent},
						},
					}
					if !stream {
						if _, err := manager.Execute(ctx, []string{"antigravity"}, req, opts); err != nil {
							t.Fatal(err)
						}
					} else {
						result, err := manager.ExecuteStream(ctx, []string{"antigravity"}, req, opts)
						if err != nil {
							t.Fatal(err)
						}
						for chunk := range result.Chunks {
							if chunk.Err != nil {
								t.Fatal(chunk.Err)
							}
						}
					}
					id := requireAntigravityWireSessionID(t, credits)
					if id != requireAntigravityWireSessionID(t, free) {
						t.Fatal("credits retry lost the canonical session of the free attempt")
					}
					return id
				}
				first := attempt("slot", "fixture-grant", "main")
				if first != attempt("slot", "fixture-grant", "main") {
					t.Fatal("credits dispatch changed the wire session for the same credential and canonical session")
				}
				if first == attempt("slot", "fixture-grant", "child") || first == attempt(
					"slot", "fixture-replacement", "main",
				) {
					t.Fatal("credits dispatch reused the parent or previous credential session")
				}
			},
		)
	}
}

func TestAntigravityFinalClaudeThinkingBudget(t *testing.T) {
	const (
		claudeModel = "claude-wire-budget-fixture"
		geminiModel = "gemini-wire-budget-fixture"
		alias       = "fixture-public-alias"
	)
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(
		t.Name(), "antigravity", []*registry.ModelInfo{
			{ID: claudeModel, MaxCompletionTokens: 4096, Thinking: &registry.ThinkingSupport{Min: 1024}},
			{ID: geminiModel, MaxCompletionTokens: 4096},
		},
	)
	t.Cleanup(func() { reg.UnregisterClient(t.Name()) })
	for _, tc := range []struct {
		name, model, route, key string
		limit, budget           int64
		wantLimit, wantBudget   int64
		include                 bool
	}{
		{"catalog cap, higher budget", claudeModel, "aggregate", "thinkingBudget", 9000, 5000, 4096, 4095, true},
		{"catalog cap, equal budget", claudeModel, "stream", "thinkingBudget", 9000, 4096, 4096, 4095, false},
		{
			"smaller caller cap with budget alias", claudeModel, "aggregate", "thinking_budget", 2048, 3000, 2048, 2047,
			true,
		},
		{"preserve lower budget", claudeModel, "aggregate", "thinkingBudget", 9000, 2048, 4096, 2048, false},
		{"disable below minimum", claudeModel, "aggregate", "thinkingBudget", 500, 4096, 500, -1, false},
		{"preserve explicit off", claudeModel, "aggregate", "thinkingBudget", 9000, 0, 4096, 0, false},
		{"preserve level mode", claudeModel, "stream", "thinkingLevel", 9000, 0, 4096, 0, true},
		{"exclude Gemini target", geminiModel, "generate", "thinkingBudget", 9000, 5000, 4096, 5000, true},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				const generation = "request.generationConfig."
				const think = generation + "thinkingConfig"
				var value any = tc.budget
				if tc.key == "thinkingLevel" {
					value = "HIGH"
				}
				cfg := &config.Config{}
				cfg.Payload.Override = []config.PayloadRule{
					{
						Models: []config.PayloadModelRule{{Name: alias, Protocol: "antigravity"}},
						Params: map[string]any{
							"generationConfig.maxOutputTokens": tc.limit,
							"generationConfig.thinkingConfig": map[string]any{
								tc.key: value, "includeThoughts": tc.include,
							},
						},
					},
				}
				body := googlePayloadCall(
					t, "antigravity", tc.route, tc.model, cfg, []byte(antigravityWireFixturePrompt),
					cliproxyexecutor.Options{
						SourceFormat: sdktranslator.FormatAntigravity,
						Metadata:     map[string]any{cliproxyexecutor.RequestedModelMetadataKey: alias},
					},
				)
				if got := gjson.GetBytes(body, generation+"maxOutputTokens").Int(); got != tc.wantLimit {
					t.Fatalf("maxOutputTokens = %d, want %d: %s", got, tc.wantLimit, body)
				}
				if tc.wantBudget < 0 {
					if gjson.GetBytes(body, think).Exists() {
						t.Fatalf("thinkingConfig below model minimum was sent: %s", body)
					}
					return
				}
				thinking := gjson.GetBytes(body, think)
				if display := thinking.Get("includeThoughts"); !display.IsBool() || display.Bool() != tc.include {
					t.Fatalf("thinking display changed: %s", thinking.Raw)
				}
				got := thinking.Get(tc.key)
				if tc.key == "thinkingLevel" {
					if got.Str != "HIGH" || thinking.Get("thinkingBudget").Exists() {
						t.Fatalf("level mode changed: %s", thinking.Raw)
					}
				} else if got.Type != gjson.Number || got.Int() != tc.wantBudget {
					t.Fatalf("%s = %s, want %d: %s", tc.key, got.Raw, tc.wantBudget, body)
				}
			},
		)
	}
}
