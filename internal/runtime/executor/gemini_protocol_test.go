package executor

import (
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/cache"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	core "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	sdk "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
)

func scopedReplayTestSession(t *testing.T, a *auth.Auth, opts *core.Options, session string) string {
	t.Helper()
	a.Provider = "antigravity"
	opts.Metadata = map[string]any{core.CallerScopeMetadataKey: t.Name()}
	exec := NewAntigravityExecutor(&config.Config{})
	scope := exec.antigravitySignatureScope(t.Context(), a, core.Request{}, *opts)
	if scope == "" {
		t.Fatal("missing test signature scope")
	}
	return cache.AntigravityReplaySession(cache.WithSignatureCacheScope(t.Context(), scope, false), session)
}

func TestGeminiInBandErrorFrames(t *testing.T) {
	for _, provider := range []string{"gemini", "vertex"} {
		for _, format := range []sdk.Format{
			sdk.FormatGemini, sdk.FormatOpenAI, sdk.FormatClaude, sdk.FormatOpenAIResponse,
		} {
			for _, tc := range []struct {
				body   string
				status int
				delay  time.Duration
			}{
				{`{"error":{"code":503.0}}`, 502, 0},
				{`{"response":{"error":{"code":14}}}`, 503, 0},
				{`{"error":{"code":true,"status_code":"409"}}`, 409, 0},
				{
					`[{"error":{"code":429,"details":[{"@type":` +
						`"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"3s"}]}}]`, 429, 3 * time.Second,
				},
				{
					`{"candidates":[{"content":{"parts":[{"text":"yes"}]},"finishReason":"STOP"}],` +
						`"error":{"code":503}}`, 0, 0,
				},
			} {
				payload := "data: " + strings.Replace(tc.body, ":", ":\ndata: ", 1) + "\n\n"
				ctx := util.WithRoundTripper(
					t.Context(),
					vertexUsageRoundTripFunc(
						func(req *http.Request) (*http.Response, error) {
							return &http.Response{
								StatusCode: 200,
								Request:    req,
								Body:       io.NopCloser(strings.NewReader(payload)),
								Header:     http.Header{"Content-Type": {"text/event-stream"}, "Retry-After": {"29"}},
							}, nil
						},
					),
				)
				a := &auth.Auth{
					ID:         t.Name(),
					Provider:   provider,
					Attributes: map[string]string{"api_key": "fixture", "base_url": "https://fixture.invalid"},
				}
				request := core.Request{
					Model:   "gemini-2.5-pro",
					Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"test"}]}]}`),
				}
				opts := core.Options{SourceFormat: sdk.FormatGemini, ResponseFormat: format, Stream: true}
				execute := NewGeminiExecutor(&config.Config{}).ExecuteStream
				if provider == "vertex" {
					execute = NewGeminiVertexExecutor(&config.Config{}).ExecuteStream
				}
				stream, err := execute(ctx, a, request, opts)
				if err != nil {
					t.Fatal(err)
				}
				var failure error
				var text string
				for chunk := range stream.Chunks {
					if chunk.Err != nil {
						failure = chunk.Err
					}
					text += string(chunk.Payload)
				}
				if tc.status == 0 {
					if failure != nil || !strings.Contains(text, "yes") {
						t.Fatalf("%s/%s: %s %v", provider, format, text, failure)
					}
					continue
				}
				if testExecutorStatusCode(failure) != tc.status || text != "" {
					t.Fatalf("%s: expected %d, got %v, %q", provider, tc.status, failure, text)
				}
				var timed interface{ RetryAfter() *time.Duration }
				if !errors.As(failure, &timed) || tc.delay == 0 && timed.RetryAfter() != nil ||
					tc.delay != 0 && (timed.RetryAfter() == nil || *timed.RetryAfter() != tc.delay) {
					t.Fatalf("unexpected retry duration: %v", failure)
				}
			}
		}
	}
}

func TestVertexArgumentOptInAndGlobalRoute(t *testing.T) {
	const wire = `{"tools":[{"function_declarations":[{"name":"test"}]}],` +
		`"tool_config":{"function_calling_config":{"mode":"AUTO"}}}`
	for _, format := range []sdk.Format{
		sdk.FormatOpenAI, sdk.FormatClaude, sdk.FormatGemini, sdk.FormatOpenAIResponse,
	} {
		for _, enabled := range []bool{true, false} {
			out := vertexStreamArguments(
				[]byte(wire),
				&auth.Auth{Metadata: map[string]any{"stream_function_call_arguments": enabled}},
				format,
			)
			cfg := gjson.GetBytes(out, "tool_config.function_calling_config")
			want := enabled && (format == sdk.FormatGemini || format == sdk.FormatOpenAIResponse)
			if cfg.Get("mode").Str != "AUTO" || cfg.Get("stream_function_call_arguments").Bool() != want ||
				gjson.GetBytes(out, "toolConfig").Exists() {
				t.Fatal(string(out))
			}
		}
	}
	const model = "gemini-nano-banana-3"
	for _, action := range []string{"generateContent", "streamGenerateContent", "countTokens"} {
		if url := vertexServiceModelURL("project", "eu", model, action); !strings.Contains(url, "/locations/global/") ||
			!strings.HasPrefix(url, "https://aiplatform.googleapis.com/") {
			t.Fatal(url)
		}
		got, err := vertexAPIKeyModelsURL("https://relay.invalid/a%2Fb/projects/p/locations/us", model, action)
		if err != nil ||
			got != "https://relay.invalid/a%2Fb/projects/p/locations/global/"+
				"publishers/google/models/"+model+":"+action {
			t.Fatalf("%s %v", got, err)
		}
	}
}

func TestGeminiImageToolPolicyBeforeTranslation(t *testing.T) {
	body := []byte(`{"input":"example","tools":[{"type":" IMAGE_GENERATION ","size":"8K"}]}`)
	req := core.Request{Model: "gemini-nano-banana-3", Payload: body}
	for _, disabled := range []config.DisableImageGenerationMode{
		config.DisableImageGenerationAll, config.DisableImageGenerationOff,
	} {
		cfg := &config.Config{}
		cfg.DisableImageGeneration = disabled
		opts := core.Options{SourceFormat: sdk.FormatOpenAIResponse, OriginalRequest: body}
		prepared, err := NewGeminiExecutor(cfg).prepareGeminiRequest(t.Context(), &auth.Auth{}, req, opts, false)
		if err != nil {
			t.Fatal(err)
		}
		got := gjson.GetBytes(prepared.body, "generationConfig.imageConfig.imageSize")
		if got.Exists() != (disabled == config.DisableImageGenerationOff) {
			t.Fatalf("%s: %s", disabled, prepared.body)
		}
	}
}

func TestAntigravityBareFamilyUsesSelectedCatalog(t *testing.T) {
	const model = "gemini-4-fixture"
	a := &auth.Auth{ID: t.Name(), Provider: "antigravity"}
	members := []*registry.ModelInfo{
		{ID: model + "-high", Name: model + "-high"},
		{ID: model + "-low", Name: model + "-low"},
	}
	catalog := registry.GetGlobalRegistry()
	models := antigravityModelFamilies(members, a, nil)
	if len(models) != len(members)+1 {
		t.Fatalf("expected one family alias, got %d models", len(models))
	}
	alias := models[len(members)]
	if alias == nil || alias.ID != model || alias.CatalogName != model+"-high" || alias.Thinking == nil ||
		!slices.Equal(alias.Thinking.Levels, []string{"low", "high"}) || members[0].Thinking != nil {
		t.Fatalf("incorrect family alias or changed source: %+v", alias)
	}
	catalog.RegisterClient(a.ID, a.Provider, models)
	t.Cleanup(func() { catalog.UnregisterClient(a.ID) })
	for _, tc := range []struct{ payload, level string }{
		{`{}`, "high"}, {`{"generation_config":{"thinking_config":{"thinking_level":1}}}`, "low"},
	} {
		req := core.Request{Model: model, Payload: []byte(tc.payload)}
		if err := resolveAntigravityModel(a, &req, core.Options{SourceFormat: sdk.FormatGemini}); err != nil ||
			req.Model != model+"-"+tc.level {
			t.Fatalf("%s %v", req.Model, err)
		}
	}
}

func TestAntigravityQuotaAndAliases(t *testing.T) {
	for _, reason := range []string{"PREPAID_BALANCE_EXHAUSTED", "INSUFFICIENT_CREDITS", "CREDITS_EXHAUSTED"} {
		if !antigravityHasExplicitCreditsBalanceExhaustedReason(
			[]byte(`{"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"` + reason + `"}]}`),
		) {
			t.Fatal(reason)
		}
	}
	body := []byte(
		`{"error":{"status":"RESOURCE_EXHAUSTED",` +
			`"details":[{"@type":"type.googleapis.com/google.rpc.LocalizedMessage",` +
			`"message":"Resets in 1H20M."}]}}`,
	)
	var timed interface{ RetryAfter() *time.Duration }
	if err := buildStatusError(429, body, http.Header{"Retry-After": {"2"}}); !errors.As(err, &timed) ||
		timed.RetryAfter() == nil ||
		*timed.RetryAfter() != 80*time.Minute {
		t.Fatal(err)
	}
	exec := NewAntigravityExecutor(&config.Config{})
	payload := []byte(
		`{"request_type":"agent","request":{"session_id":"abc",` +
			`"tool_config":{"function_calling_config":{"mode":3}},` +
			`"contents":[{"role":"user","parts":[{"text":"hello"}]}]}}`,
	)
	out, _, err := exec.prepareAntigravityRequestPayload(
		t.Context(),
		&auth.Auth{Metadata: map[string]any{"project_id": "test"}},
		core.Request{Model: "claude-opus-4-6"},
		core.Options{},
		payload,
		payload,
	)
	if err != nil || gjson.GetBytes(out, "request.toolConfig.functionCallingConfig.mode").Str != "NONE" ||
		gjson.GetBytes(out, "request.sessionId").Str != "abc" ||
		gjson.GetBytes(out, "request_type").Exists() {
		t.Fatalf("%s %v", out, err)
	}
}

func TestAntigravityFamilyRoutingOnWire(t *testing.T) {
	const model = "gemini-4-routing-test"
	a := antigravityCountTokensAuth("https://antigravity.test", t.Name())
	members := []*registry.ModelInfo{
		{ID: model + "-low", Thinking: &registry.ThinkingSupport{Levels: []string{"low"}}},
		{ID: model + "-high", Thinking: &registry.ThinkingSupport{Levels: []string{"high"}}},
	}
	cfg := &config.Config{}
	cfg.OAuthExcludedModels = map[string][]string{"antigravity": {model + "-*"}}
	if len(antigravityModelFamilies(members, a, cfg)) != len(members) {
		t.Fatal("excluded family published")
	}
	cfg.OAuthExcludedModels = nil
	cfg.OAuthModelAlias = map[string][]config.OAuthModelAlias{"antigravity": {{Name: model + "-low", Alias: model}}}
	if len(antigravityModelFamilies(members, a, cfg)) != len(members) {
		t.Fatal("explicit alias replaced")
	}
	catalog := registry.GetGlobalRegistry()
	catalog.RegisterClient(a.ID, a.Provider, antigravityModelFamilies(members, a, nil))
	t.Cleanup(func() { catalog.UnregisterClient(a.ID) })
	payload := []byte(`{"contents":[{"role":"user","parts":[{"text":"hello"}]}],` +
		`"generation_config":{"thinking_config":{"thinking_level":"THINKING_LEVEL_LOW"}}}`)
	req := core.Request{Model: model, Payload: payload}
	opts := core.Options{SourceFormat: sdk.FormatGemini}
	for _, stream := range []bool{false, true} {
		body := executeAntigravityWireFixture(t, a, req, opts, stream)
		if gjson.GetBytes(body, "model").Str != model+"-low" ||
			gjson.GetBytes(body, "request.generationConfig.thinkingConfig.thinkingLevel").Str != "LOW" {
			t.Fatal(string(body))
		}
	}
	catalog.SuspendClientModel(a.ID, model+"-low", "unavailable")
	var counted []byte
	ctx := util.WithRoundTripper(
		t.Context(), vertexUsageRoundTripFunc(
			func(req *http.Request) (*http.Response, error) {
				var err error
				counted, err = io.ReadAll(req.Body)
				return &http.Response{
					Request:    req,
					StatusCode: 200,
					Body:       io.NopCloser(strings.NewReader(`{"totalTokens":3}`)),
				}, err
			},
		),
	)
	if _, err := NewAntigravityExecutor(&config.Config{}).CountTokens(ctx, a, req, opts); err != nil ||
		gjson.GetBytes(counted, "request.model").Str != "models/"+model+"-high" {
		t.Fatalf("%v %s", err, counted)
	}
	catalog.SetModelQuotaExceeded(a.ID, model+"-high")
	if err := resolveAntigravityModel(a, &req, opts); testExecutorStatusCode(err) != http.StatusServiceUnavailable {
		t.Fatalf("all variants unavailable: %v", err)
	}
}

func TestAntigravityClaudeOutputAndAliasPrecedence(t *testing.T) {
	for _, mode := range []string{`" VALIDATED "`, `" 4 "`, `2`, `3`} {
		payload := []byte(`{"request_id":"chosen","request":{"sessionId":"known","session_id":{},` +
			`"toolConfig":{"function_calling_config":{"mode":` + mode + `,"allowed_function_names":["f"]}},` +
			`"tool_config":"wrong","generation_config":{"response_schema":{"type":"object",` +
			`"properties":{"test":{"type":"integer"}}}},"systemInstruction":{"parts":[{"text":"first"}]}}}`)
		exec := NewAntigravityExecutor(&config.Config{})
		body, _, err := exec.prepareAntigravityRequestPayload(
			t.Context(), antigravityCountTokensAuth("", t.Name()),
			core.Request{Model: "claude-opus-5-5-high"}, core.Options{}, payload, payload,
		)
		root := gjson.ParseBytes(body)
		cfg := root.Get("request.toolConfig.functionCallingConfig")
		if err != nil || root.Get("requestId").Str != "chosen" || root.Get("request.sessionId").Str != "known" ||
			root.Get("request.systemInstruction.parts.0.text").Str != "first" ||
			!strings.Contains(root.Get("request.systemInstruction.parts.1.text").Str, `"test"`) ||
			mode == "3" && cfg.Get("mode").Str != "NONE" ||
			mode != "3" && (cfg.Get("mode").Str != "AUTO" || cfg.Get("allowed_function_names").Exists()) {
			t.Fatalf("%s: %s %v", mode, body, err)
		}
	}
}
