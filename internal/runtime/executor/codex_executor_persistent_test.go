package executor

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	codexauth "github.com/Pyrokine/CLIProxyAPI/v6/internal/auth/codex"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/home"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor/helps"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	core "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
)

const persistentModel = "gpt-6.3-astra"
const persistentSDK = `"reasoning":{"experimental":{"persistent":{"deadline":"24h"}}},"tools":[{"type":"clock"}]`

func persistentAuth() *auth.Auth {
	return &auth.Auth{
		ID: "codex-slot", Provider: "codex", Attributes: map[string]string{
			auth.AttributeAuthKind: auth.AuthKindOAuth, "plan_type": "pro", "base_url": "http://127.0.0.1:1",
		},
	}
}

func TestCodexPersistentSDKTransports(t *testing.T) {
	const request = `{"model":"gpt-6.3-astra","service_tier":"priority","instructions":"keep","input":[` +
		`{"role":"user","content":"text"},{"type":"reasoning_deadline","deadline":"2025-05-04T10:00:00Z"},` +
		`{"type":"clock_call","call_id":"t"},{"type":"clock_call_output","call_id":"t","output":"ok"},` +
		`{"type":"reasoning_deadline","deadline":"2025-05-04T11:12:13.234Z"},` +
		`{"type":"function_call","name":"clock","arguments":"{}","call_id":"user_call"},` +
		`{"type":"function_call_output","call_id":"user_call","output":"kept"}],` +
		`"reasoning":{"effort":null,"summary":"auto","experimental":{"other":true,"persistent":{"deadline":"24h"}}},` +
		`"tools":[{"type":"clock"},{"type":"function","name":"clock","parameters":{"type":"object"}}],` +
		`"tool_choice":{"type":"allowed_tools","tools":[{"type":"clock"},{"type":"function","name":"clock"}]}}`
	cfg := &config.Config{DisableImageGeneration: config.DisableImageGenerationAll}
	credential := persistentAuth()
	req := core.Request{Model: persistentModel, Payload: []byte(request)}
	opts := core.Options{
		SourceFormat: translator.FormatOpenAIResponse, OriginalRequest: req.Payload,
		Headers: http.Header{"X-Session-Id": {"test"}}, Metadata: map[string]any{core.CallerScopeMetadataKey: "caller"},
	}
	for _, mode := range []string{"http", "stream", "websocket", "compact"} {
		t.Run(
			mode, func(t *testing.T) {
				localOpts, localReq := opts, req
				var wire []byte
				calls := 0
				ctx := util.WithRoundTripper(
					home.WithClientScope(t.Context(), home.ClientScope{ID: t.Name()}),
					protectedUtlsRoundTripFunc(
						func(r *http.Request) (*http.Response, error) {
							calls++
							var err error
							wire, err = io.ReadAll(r.Body)
							if err != nil {
								return nil, err
							}
							contentType, data := "text/event-stream", "data: "+runtimeCodexCompleted+"\n\n"
							if r.URL.Path == "/responses/compact" {
								contentType = "application/json"
								data = `{"id":"compact","object":"response.compaction","output":[]}`
							}
							return &http.Response{
								StatusCode: http.StatusOK,
								Request:    r,
								Header:     http.Header{"Content-Type": {contentType}},
								Body:       io.NopCloser(strings.NewReader(data)),
							}, nil
						},
					),
				)
				exec := newCodexExecutor(cfg)
				switch mode {
				case "websocket":
					ctx = core.WithDownstreamWebsocket(ctx)
					prepared, err := codexResponsesBody(
						ctx,
						cfg,
						credential,
						req.Model,
						req.Model,
						"codex",
						opts.SourceFormat,
						localOpts,
						localReq,
						true,
						true,
					)
					if err != nil {
						t.Fatal(err)
					}
					body, err := codexPayloadFinalizer(
						ctx, cfg, &prepared, &localReq, localOpts, "codex",
					)(prepared.Body)
					if err != nil {
						t.Fatal(err)
					}
					body, _, _, _ = newCodexWebsocketsExecutor(
						cfg,
					).websocketRequestData(ctx, credential, "", localReq, localOpts, req.Payload, body, prepared.Native)
					wire = buildCodexWebsocketRequestBody(body)
				case "stream":
					result, err := exec.ExecuteStream(ctx, credential, localReq, localOpts)
					if err != nil {
						t.Fatal(err)
					}
					for chunk := range result.Chunks {
						if chunk.Err != nil {
							t.Fatal(chunk.Err)
						}
					}
				default:
					if mode == "compact" {
						localOpts.Alt = "responses/compact"
					}
					if _, err := exec.Execute(ctx, credential, localReq, localOpts); err != nil {
						t.Fatal(err)
					}
				}
				if mode != "websocket" && calls != 1 {
					t.Fatalf("unexpected dispatch count: %d", calls)
				}
				if string(req.Payload) != request || req.Metadata != nil || len(opts.Metadata) != 1 {
					t.Fatal("mutated request reused for retries")
				}
				body := gjson.ParseBytes(wire)
				for _, name := range []string{
					"reasoning_deadline", "clock_call", "refreshes every 12 hours", "update_up_next",
					"clock.curr_time", "send_message_to_user_async",
				} {
					if strings.Contains(body.Raw, name) {
						t.Errorf("unexpected %q on wire", name)
					}
				}
				if body.Get("reasoning.experimental.persistent").Exists() ||
					body.Get(`tools.#(type=="clock")`).Exists() {
					t.Fatal("SDK fields reached Codex")
				}
				for path, want := range map[string]string{
					"service_tier": "priority", "instructions": "keep", "reasoning.experimental.other": "true",
					"reasoning.summary": "auto", "tools.0.name": "clock",
					"tool_choice.tools.0.name": "clock", "tools.#": "1",
				} {
					if got := body.Get(path).String(); got != want {
						t.Errorf("%s=%q, want %q", path, got, want)
					}
				}
				if mode == "compact" {
					if strings.Contains(body.Raw, "persistent_mode") ||
						strings.Contains(body.Raw, "The task deadline is ") ||
						body.Get("input.#").Int() != 3 {
						t.Fatal("compaction opened another turn")
					}
					return
				}
				if body.Get("reasoning.effort").Str != "disabled" || body.Get("input.#").Int() != 6 ||
					body.Get("input.2.content").Str != "text" ||
					body.Get("input.4.output").Str != "kept" ||
					!strings.HasPrefix(body.Get("input.0.content.0.text").Str, "<persistent_mode>") ||
					!strings.HasSuffix(
						body.Get("input.1.content.0.text").Str,
						"The task deadline is 2025-05-04 11:12:13 UTC.",
					) ||
					!strings.HasPrefix(body.Get("input.5.content.0.text").Str, "<current_time_reminder>") {
					t.Fatal("wrong deadline, tool order or reminder")
				}
			},
		)
	}
}

func TestCodexPersistentUpdateAndRouting(t *testing.T) {
	const update = `{"type":"\u0063onfiguration_update","text":{"format":{"type":"text"}},` +
		`"reasoning":{"experimental":{"persistent":{"deadline":"24h"}}}}`
	const normal = `{"type":"configuration_update","reasoning":{"effort":"high"}}`
	cfg := &config.Config{DisableImageGeneration: config.DisableImageGenerationAll}
	for _, updates := range []bool{true, false} {
		for _, active := range []bool{true, false} {
			items := normal + "," + update
			if !active {
				items = update + "," + normal
			}
			info := &registry.ModelInfo{
				ID: "alias", CatalogName: persistentModel, SupportConfigurationUpdate: updates,
				Thinking: &registry.ThinkingSupport{Modes: []string{"persistent"}, Levels: []string{"low", "high"}},
			}
			req := core.Request{
				Model:    "alias",
				Metadata: map[string]any{"cliproxy.resolved_codex_oauth_model_info": info},
				Payload: []byte(
					`{"tools":[{"type":"clock"}],"input":[` + items + `,{"role":"user","content":"hello"}]}`,
				),
			}
			prepared, err := codexResponsesBody(
				t.Context(),
				cfg,
				persistentAuth(),
				req.Model,
				req.Model,
				"codex",
				translator.FormatOpenAIResponse,
				core.Options{},
				req,
				false,
				false,
			)
			if err != nil {
				t.Fatal(err)
			}
			body := gjson.ParseBytes(prepared.Body)
			effort := body.Get("reasoning.effort").Str
			if updates {
				effort = body.Get(`input.@reverse.#(type=="configuration_update").reasoning.effort`).Str
				if body.Get(`input.#(text.format.type=="text").text.format.type`).Str != "text" {
					t.Error("lost sibling configuration")
				}
			}
			want := "high"
			if active {
				want = "disabled"
			}
			if effort != want ||
				strings.HasPrefix(body.Get("input.0.content.0.text").Str, "<persistent_mode>") != active ||
				strings.Contains(body.Raw, "experimental") ||
				body.Get(`input.#(type=="configuration_update")`).Exists() != updates {
				t.Errorf(
					"updates=%v active=%v: effective effort=%q, got mode=%v",
					updates,
					active,
					effort,
					strings.HasPrefix(body.Get("input.0.content.0.text").Str, "<persistent_mode>"),
				)
			}
		}
	}
	for _, name := range []string{
		"api key", "native", "siwc", "other provider",
		"warm-up", "suffix", "ordinary", "local summary",
	} {
		t.Run(
			name, func(t *testing.T) {
				ctx := t.Context()
				credential := persistentAuth()
				req := core.Request{Model: persistentModel, Payload: []byte(`{"input":"hello",` + persistentSDK + `}`)}
				format := translator.FormatOpenAIResponse
				switch name {
				case "api key":
					credential.Attributes[auth.AttributeAuthKind] = auth.AuthKindAPIKey
					credential.Attributes["base_url"] = codexDefaultBaseURL
				case "native":
					format = translator.FormatCodex
				case "siwc":
					credential.Attributes["base_url"] = codexauth.SIWCResource
				case "other provider":
					credential.Provider = "other"
				case "warm-up":
					req.Payload = []byte(`{"generate":false,"input":[],` + persistentSDK + `}`)
				case "suffix":
					req.Model += "(persistent)"
					req.Payload = []byte(`{"input":"hi"}`)
				case "ordinary":
					req.Payload = []byte(`{"input":"hi","tools":[{"type":"clock"}],"reasoning":{"effort":"disabled"}}`)
				case "local summary":
					ctx = context.WithValue(
						ctx,
						codexCompactionKey{},
						&codexCompaction{
							summary: true, scope: helps.AntigravityCompactionScope{Model: persistentModel},
						},
					)
					req.Payload = []byte(
						`{"input":[{"role":"user","content":"summary"},{"type":"clock_call"}],` +
							`"reasoning":{"experimental":{"persistent":{"deadline":"24h"}}}}`,
					)
				}
				prepared, err := codexResponsesBody(
					ctx,
					cfg,
					credential,
					persistentModel,
					req.Model,
					"codex",
					format,
					core.Options{SourceFormat: format},
					req,
					true,
					false,
				)
				if err != nil {
					t.Fatal(err)
				}
				body := gjson.ParseBytes(prepared.Body)
				if prepared.persistent != nil ||
					strings.HasPrefix(body.Get("input.0.content.0.text").Str, "<persistent_mode>") ||
					strings.Contains(body.Raw, "<current_time_reminder>") {
					t.Fatal("opened a turn on an ineligible request")
				}
				switch name {
				case "api key", "siwc", "native", "other provider":
					if body.Get("reasoning.experimental.persistent.deadline").Str != "24h" ||
						body.Get("tools.0.type").Str != "clock" {
						t.Fatal("rewrote unrelated SDK fields")
					}
				case "local summary":
					if body.Get("tools").Exists() || strings.Contains(body.Raw, "clock_call") ||
						body.Get("reasoning.experimental").Exists() {
						t.Fatal("summary retained SDK controls")
					}
				case "ordinary":
					if body.Get("tools.0.type").Str != "clock" {
						t.Fatal("removed an unrelated clock")
					}
				}
			},
		)
	}
}

func TestCodexPersistentRejectedBeforeDispatch(t *testing.T) {
	cfg := &config.Config{DisableImageGeneration: config.DisableImageGenerationAll}
	const valid = `{"input":"hello",` + persistentSDK + `}`
	for _, test := range []struct{ name, raw, reason string }{
		{"budget", strings.Replace(valid, "24h", "1h", 1), "24h"},
		{"clock", strings.Replace(valid, `"type":"clock"`, `"type":"function","name":"clock"`, 1), "clock"},
		{"conflict", strings.Replace(valid, `"experimental":`, `"effort":"low","experimental":`, 1), "effort"},
		{
			"invalid timestamp",
			`{"input":[{"type":"reasoning_deadline","deadline":"not a timestamp"}],` + persistentSDK + `}`,
			"UTC",
		},
		{
			"offset",
			`{"input":[{"type":"reasoning_deadline","deadline":"2026-06-10T21:30:00+02:00"}],` + persistentSDK + `}`,
			"UTC",
		},
		{"unsupported", valid, "support"}, {"no template", valid, "template"}, {"plan", valid, "support"},
		{"account catalog", valid, "support"},
		{"previous", `{"previous_response_id":"parent","input":[],` + persistentSDK + `}`, "previous_response_id"},
	} {
		t.Run(
			test.name, func(t *testing.T) {
				credential := persistentAuth()
				req := core.Request{Model: persistentModel, Payload: []byte(test.raw)}
				switch test.name {
				case "unsupported":
					req.Metadata = map[string]any{
						"cliproxy.resolved_codex_oauth_model_info": &registry.ModelInfo{ID: persistentModel},
					}
				case "no template":
					req.Metadata = map[string]any{
						"cliproxy.resolved_codex_oauth_model_info": &registry.ModelInfo{
							ID:          persistentModel,
							CatalogName: "other",
							Thinking:    &registry.ThinkingSupport{Modes: []string{"persistent"}},
						},
					}
				case "plan":
					credential.Attributes["plan_type"] = "free"
				case "account catalog":
					credential.ID = t.Name()
					reg := registry.GetGlobalRegistry()
					reg.RegisterClient(credential.ID, "codex", []*registry.ModelInfo{{ID: "other"}})
					t.Cleanup(func() { reg.UnregisterClient(credential.ID) })
				}
				opts := core.Options{SourceFormat: translator.FormatOpenAIResponse}
				_, err := newCodexExecutor(cfg).CountTokens(t.Context(), credential, req, opts)
				if err == nil || statusErrCode(err) != http.StatusBadRequest ||
					!strings.Contains(err.Error(), test.reason) {
					t.Fatalf("want local rejection for %q, got %v", test.reason, err)
				}
				if test.name == "previous" {
					_, err = codexResponsesBody(
						core.WithDownstreamWebsocket(t.Context()),
						cfg,
						credential,
						req.Model,
						req.Model,
						"codex",
						opts.SourceFormat,
						opts,
						req,
						true,
						false,
					)
					if !core.IsUpstreamWebsocketReplayRequired(err) {
						t.Fatalf("missing full-context signal: %v", err)
					}
				}
			},
		)
	}
}

func TestCodexPersistentStatelessToolContinuation(t *testing.T) {
	const call = `{"type":"function_call","call_id":"c1","name":"inspect","arguments":"{}"}`
	const response = `{"type":"response.completed","response":{"id":"r1","status":"completed","output":[` + call + `]}}`
	const user = `{"role":"user","content":"inspect"}`
	const initial = user + `,{"type":"reasoning_deadline","deadline":"2025-03-22T19:03:00Z"}`
	const follow = user + `,` + call + `,{"type":"function_call_output","call_id":"c1","output":"ok"}`
	const cutoff = "The task deadline is 2025-03-22 19:03:00 UTC."
	cfg := &config.Config{DisableImageGeneration: config.DisableImageGenerationAll}
	exec := newCodexExecutor(cfg)
	var deadline string
	ctx := util.WithRoundTripper(
		home.WithClientScope(t.Context(), home.ClientScope{ID: t.Name()}),
		protectedUtlsRoundTripFunc(
			func(r *http.Request) (*http.Response, error) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					return nil, err
				}
				deadline = gjson.GetBytes(body, "input.1.content.0.text").Str
				return &http.Response{
					StatusCode: http.StatusOK, Request: r, Header: http.Header{"Content-Type": {"text/event-stream"}},
					Body: io.NopCloser(strings.NewReader("data: " + response + "\n\n")),
				}, nil
			},
		),
	)
	for _, test := range []struct {
		input, caller, account string
		original               bool
	}{
		{initial, "caller", "account", true}, {follow, "caller", "account", true},
		{follow, "other", "account", false}, {follow, "caller", "other", false},
	} {
		credential := persistentAuth()
		credential.ID = test.account
		opts := core.Options{
			SourceFormat: translator.FormatOpenAIResponse,
			Metadata:     map[string]any{core.CallerScopeMetadataKey: test.caller},
		}
		req := core.Request{
			Model:   persistentModel,
			Payload: []byte(`{"input":[` + test.input + `],` + persistentSDK + `}`),
		}
		if _, err := exec.Execute(ctx, credential, req, opts); err != nil {
			t.Fatal(err)
		}
		if deadline == "" || strings.HasSuffix(deadline, cutoff) != test.original {
			t.Fatalf("replay scope mismatch for %s/%s", test.caller, test.account)
		}
	}
}

func TestCodexPersistentSessionAliases(t *testing.T) {
	for _, header := range []string{"Session-Id", "session_id", "X-Session-Id"} {
		if id := codexPersistentSession(
			t.Context(),
			core.Request{}, http.Header{header: {"same"}},
		); id != "session:same" {
			t.Fatalf("%s has a different owner: %q", header, id)
		}
	}
	headers := http.Header{"Session-Id": {"one"}, "X-Session-Id": {"two"}}
	if id := codexPersistentSession(t.Context(), core.Request{}, headers); id != "" {
		t.Fatalf("ambiguous headers selected %q", id)
	}
}

func TestCodexPromptCacheCallerAccountSession(t *testing.T) {
	const source = `{"metadata":{"user_id":"same-user"},"messages":[{"role":"user","content":"constant input"}]}`
	const body = `{"model":"gpt-6.3-astra","input":"constant input"}`
	for _, from := range []translator.Format{translator.FormatClaude, translator.FormatOpenAI} {
		for _, header := range []string{"X-Session-Id", "X-Session-Affinity"} {
			t.Run(
				from.String()+"/"+header, func(t *testing.T) {
					cache := func(caller, account, session string) string {
						t.Helper()
						ctx := t.Context()
						req := core.Request{
							Model:    persistentModel,
							Payload:  []byte(source),
							Metadata: map[string]any{core.CallerScopeMetadataKey: caller},
						}
						headers := http.Header{header: {session}}
						a := persistentAuth()
						a.Metadata = map[string]any{"account_id": account}
						httpReq, wire, _, err := newCodexExecutor(
							nil,
						).cacheHelper(
							ctx, from, "http://127.0.0.1:1/responses", a, req,
							req.Payload, []byte(body), nil, headers,
						)
						if err != nil {
							t.Fatal(err)
						}
						_ = httpReq.Body.Close()
						wsBody, wsHeaders := applyCodexPromptCacheHeadersWithContext(
							ctx,
							from,
							req,
							[]byte(body),
							headers,
							a,
						)
						id := gjson.GetBytes(wire, "prompt_cache_key").Str
						if id == "" || id == session || gjson.GetBytes(wsBody, "prompt_cache_key").Str != id ||
							httpReq.Header.Get("Session-Id") != id ||
							wsHeaders.Get("Session-Id") != id ||
							wsHeaders.Get("Conversation_id") != id {
							t.Fatal("HTTP and WebSocket cache keys diverged")
						}
						return id
					}
					key := cache("caller-a", "account-a", "session-a")
					if key != cache("caller-a", "account-a", "session-a") ||
						key == cache("caller-b", "account-a", "session-a") ||
						key == cache("caller-a", "account-b", "session-a") ||
						key == cache("caller-a", "account-a", "session-b") {
						t.Fatal("cache is not stable and isolated per owner and session")
					}
				},
			)
		}
	}
	meta := map[string]any{core.CanonicalSessionIDMetadataKey: "header:from-metadata"}
	if id := codexHeaderSession(t.Context(), meta, nil); id != "header:from-metadata" {
		t.Fatalf("missing canonical metadata: %s", id)
	}
	for _, value := range []string{"", "lcp:inferred", "clientreq:one"} {
		if id := codexHeaderSession(
			util.WithSessionID(t.Context(), value),
			meta, http.Header{"X-Session-Id": {"stale"}},
		); id != "" {
			t.Fatalf("overridden session resurfaced: %s", id)
		}
	}
}

func TestCodexPersistentCountUsesFinalPayload(t *testing.T) {
	cfg := &config.Config{DisableImageGeneration: config.DisableImageGenerationAll}
	exec := newCodexExecutor(cfg)
	count := func(payload string) int64 {
		t.Helper()
		resp, err := exec.CountTokens(
			t.Context(),
			persistentAuth(),
			core.Request{Model: persistentModel, Payload: []byte(payload)},
			core.Options{SourceFormat: translator.FormatOpenAIResponse},
		)
		if err != nil {
			t.Fatal(err)
		}
		return gjson.GetBytes(resp.Payload, "response.usage.input_tokens").Int()
	}
	const sdk = `{"input":"hello",` + persistentSDK + `}`
	base := count(`{"input":"hello"}`)
	if got := count(sdk); base <= 0 || got <= base {
		t.Fatalf("baseline=%d persistent=%d", base, got)
	}
	cfg.Payload.Filter = []config.PayloadFilterRule{
		{
			Models: []config.PayloadModelRule{{Name: persistentModel, Protocol: "codex"}},
			Params: []string{"input.3", "input.1", "input.0"},
		},
	}
	if got := count(sdk); got != base {
		t.Fatalf("filtered=%d baseline=%d", got, base)
	}
}
