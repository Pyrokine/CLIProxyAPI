package executor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/auth/copilot"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	_ "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/openai/openai/chat-completions"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executionregistry"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/usage"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

const copilotFixtureOrigin = "https://api.business.githubcopilot.com"

type copilotTestTransport func(*http.Request) (*http.Response, error)

func (f copilotTestTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func copilotTestResponse(req *http.Request, body string) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: req,
	}
}

func copilotTestAuth(t *testing.T) *cliproxyauth.Auth {
	t.Helper()
	return &cliproxyauth.Auth{
		ID: t.Name(), Provider: copilot.Provider, Status: cliproxyauth.StatusActive, Generation: 1,
		Metadata: map[string]any{
			"type": copilot.Provider, "auth_kind": "oauth", "account_id": "42", "refresh_token": "fixture-github-grant",
			"access_token": "fixture-inference-secret", "base_url": copilotFixtureOrigin,
			"expired": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
		},
	}
}

func registerCopilotTestModels(t *testing.T, auth *cliproxyauth.Auth, models ...*registry.ModelInfo) {
	t.Helper()
	r := registry.GetGlobalRegistry()
	r.RegisterClient(auth.ID, copilot.Provider, models)
	t.Cleanup(func() { r.UnregisterClient(auth.ID) })
}

func TestCopilotAccountCatalogIsolationAndExpiry(t *testing.T) {
	a := copilotTestAuth(t)
	ctx := util.WithRoundTripper(
		t.Context(), copilotTestTransport(
			func(req *http.Request) (*http.Response, error) {
				if req.URL.String() != copilotFixtureOrigin+"/models" ||
					req.Header.Get("Authorization") != "Bearer fixture-inference-secret" {
					t.Fatal("model discovery sent wrong binding")
				}
				return copilotTestResponse(
					req, `{"data":[
			{"id":"gpt-6.2-sol","supported_endpoints":["/chat/completions"],"capabilities":{`+
						`"type":"chat","supports":{"vision":false,"tool_calls":false}}},
			{"id":"gpt-6-luna","supported_endpoints":[]},{"id":"grok-4.7","policy":{"state":"disabled"}},
			{"id":"GPT-6.2-sol","supported_endpoints":["/responses"]} ]}`,
				), nil
			},
		),
	)
	models, err := DiscoverCopilotModels(ctx, nil, a)
	if err != nil || len(models) != 1 || models[0].ID != "gpt-6.2-sol" ||
		models[0].CopilotRoute.Endpoint != copilot.ChatEndpoint ||
		!models[0].CopilotRoute.NoTools ||
		!models[0].ExplicitInputModalities {
		t.Fatalf("unexpected model route: %#v %v", models, err)
	}
	registerCopilotTestModels(t, a, models...)
	exec := NewCopilotExecutor(nil)
	req := cliproxyexecutor.Request{Model: "copilot/gpt-6.2-sol"}
	if got := exec.RequestToFormatForAuth(a, req, cliproxyexecutor.Options{}); got != translator.FormatOpenAI {
		t.Fatalf("advertised account protocol not selected: %s", got)
	}
	for _, mutate := range []func(*cliproxyauth.Auth){
		func(b *cliproxyauth.Auth) { b.Metadata["refresh_token"] = "fixture-other-grant" },
		func(b *cliproxyauth.Auth) { b.Metadata["base_url"] = "https://api.enterprise.githubcopilot.com" },
		func(b *cliproxyauth.Auth) { b.Disabled = true },
	} {
		b := a.Clone()
		mutate(b)
		if exec.RequestToFormatForAuth(b, req, cliproxyexecutor.Options{}) != "" {
			t.Fatal("replaced, disabled, or moved account inherited the old model route")
		}
	}
	models[0].CopilotRoute.ExpiresAt = time.Now().Add(-time.Second)
	registry.GetGlobalRegistry().RegisterClient(a.ID, copilot.Provider, models)
	if exec.RequestToFormatForAuth(a, req, cliproxyexecutor.Options{}) != "" {
		t.Fatal("expired model catalog was still selectable")
	}
}

func TestCopilotDirectoryExactVariantRoute(t *testing.T) {
	const base, exact = "gpt-6.2-sol", "gpt-6.2-sol(high)"
	a := copilotTestAuth(t)
	baseOnly := a.Clone()
	baseOnly.ID += "-base-only"
	baseOnly.Attributes = map[string]string{"priority": "10"}
	baseOnly.Metadata["access_token"] = "fixture-base-only"
	baseOnly.Metadata["refresh_token"] = "fixture-base-grant"
	activeToken := "fixture-inference-secret"
	var exactCalls, baseCalls int
	var failExact bool
	ctx := util.WithRoundTripper(
		t.Context(), copilotTestTransport(
			func(req *http.Request) (*http.Response, error) {
				if req.URL.Host != "api.business.githubcopilot.com" {
					t.Fatal("Copilot left the account's trusted origin")
				}
				token := strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ")
				if req.Method == http.MethodGet && req.URL.Path == "/models" {
					const baseEntry = ((`{"id":"gpt-6.2-sol","supported_endpoints":["/chat/` +
						`completions"],"capabilities":{`) +
						`"supports":{"reasoning_effort":["low","medium","high"]}}}`)
					if token == "fixture-base-only" {
						return copilotTestResponse(req, `{"data":[`+baseEntry+`]}`), nil
					}
					if token != activeToken {
						t.Fatal("directory queried with a different credential")
					}
					return copilotTestResponse(
						req, `{"data":[`+baseEntry+`,
				{"id":"gpt-6.2-sol(high)","supported_endpoints":["/responses"],"default_reasoning_effort":"medium",
				"capabilities":{"supports":{"reasoning_effort":["medium"]}}},
				{"id":"gpt-6.2-sol(max)"},{"id":"unknown(high)","supported_endpoints":["/responses"]}]}`,
					), nil
				}
				if req.Method != http.MethodPost || token != activeToken {
					t.Fatal("inference used a different credential")
				}
				body, err := io.ReadAll(req.Body)
				if err != nil {
					return nil, err
				}
				switch req.URL.Path {
				case copilot.ResponsesEndpoint:
					exactCalls++
					if gjson.GetBytes(body, "model").String() != exact || gjson.GetBytes(
						body, "reasoning.effort",
					).String() != "medium" {
						t.Fatalf("literal variant or account effort lost: %s", body)
					}
					if failExact {
						resp := copilotTestResponse(
							req, `{"error":{"code":"model_not_found","message":"The requested model does not exist"}}`,
						)
						resp.StatusCode = http.StatusNotFound
						return resp, nil
					}
					return copilotTestResponse(
						req,
						(`{"id":"resp_exact","status":"completed","output":[{"type":"message","role":"assistant",` +
							`"content":[{"type":"output_text","text":"exact"}]}]}`),
					), nil
				case copilot.ChatEndpoint:
					baseCalls++
					if gjson.GetBytes(body, "model").String() != base || gjson.GetBytes(
						body, "reasoning_effort",
					).String() != "low" {
						t.Fatalf("ordinary thinking suffix changed routing: %s", body)
					}
					return copilotTestResponse(
						req, `{"choices":[{"message":{"role":"assistant","content":"base"}}]}`,
					), nil
				default:
					return nil, fmt.Errorf("unexpected inference path: %s", req.URL.Path)
				}
			},
		),
	)
	manager := cliproxyauth.NewManager(nil, &cliproxyauth.WeightedRoundRobinSelector{}, nil)
	exec := NewCopilotExecutor(nil)
	manager.RegisterExecutor(exec)
	publish := func(auth *cliproxyauth.Auth, want int) {
		t.Helper()
		models, err := DiscoverCopilotModels(ctx, nil, auth)
		if err != nil || len(models) != want {
			t.Fatalf("directory published %d models, want %d: %v", len(models), want, err)
		}
		registerCopilotTestModels(t, auth, models...)
		manager.RefreshSchedulerEntry(auth.ID)
	}
	for _, auth := range []*cliproxyauth.Auth{a, baseOnly} {
		if _, err := manager.Register(ctx, auth); err != nil {
			t.Fatal(err)
		}
	}
	publish(a, 2)
	publish(baseOnly, 1)
	request := cliproxyexecutor.Request{
		Model: exact, Payload: []byte(`{"messages":[{"role":"user","content":"synthetic"}]}`),
	}
	opts := cliproxyexecutor.Options{SourceFormat: translator.FormatOpenAI}
	if exec.RequestToFormatForAuth(baseOnly, request, opts) != "" {
		t.Fatal("a base-only credential borrowed the registered variant")
	}
	providers := []string{copilot.Provider}
	if _, err := manager.Execute(ctx, providers, request, opts); err != nil || exactCalls != 1 {
		t.Fatalf("exact account did not execute: calls=%d err=%v", exactCalls, err)
	}
	failExact = true
	if _, err := manager.Execute(ctx, providers, request, opts); err == nil || exactCalls != 2 {
		t.Fatalf("exact-model rejection not observed: calls=%d err=%v", exactCalls, err)
	}
	stale, _ := manager.GetByID(a.ID)
	if state := stale.ModelStates[exact]; state == nil || state.EffectKey != exact || stale.ModelStates[base] != nil {
		t.Fatal("the exact-model failure did not keep its separate cooldown")
	}
	if _, err := manager.Execute(ctx, providers, request, opts); err == nil || exactCalls != 2 {
		t.Fatal("cooling exact variant executed again")
	}
	ordinary := request
	ordinary.Model = base + "(low)"
	pinned := opts
	pinned.Metadata = map[string]any{cliproxyexecutor.PinnedAuthMetadataKey: a.ID}
	if _, err := manager.Execute(ctx, providers, ordinary, pinned); err != nil || baseCalls != 1 {
		t.Fatalf("ordinary model inherited the exact-model cooldown: calls=%d err=%v", baseCalls, err)
	}
	replacement := a.Clone()
	activeToken = "fixture-replacement"
	replacement.Metadata["account_id"] = "43"
	replacement.Metadata["refresh_token"] = "fixture-replacement-grant"
	replacement.Metadata["access_token"] = activeToken
	updated, err := manager.Update(ctx, replacement)
	if err != nil || updated == nil || updated.Generation == stale.Generation {
		t.Fatalf("fixture credential was not replaced: %v", err)
	}
	if exec.RequestToFormatForAuth(updated, request, opts) != "" {
		t.Fatal("replacement credential inherited the old account's exact route")
	}
	publish(updated, 2)
	manager.MarkResult(
		ctx, cliproxyauth.Result{
			AuthID: stale.ID, AuthGeneration: stale.Generation, Provider: copilot.Provider,
			Model: exact, Error: &cliproxyauth.Error{HTTPStatus: http.StatusNotFound, Message: "model does not exist"},
		},
	)
	failExact = false
	if _, err := manager.Execute(ctx, providers, request, opts); err != nil || exactCalls != 3 {
		t.Fatalf("old result affected the replacement credential: calls=%d err=%v", exactCalls, err)
	}
}

func TestCopilotRefreshVerifiesAccountAndLeavesOldRouteUnusable(t *testing.T) {
	a := copilotTestAuth(t)
	registerCopilotTestModels(t, a, CopilotPresetModels(a)...)
	exec := NewCopilotExecutor(nil)
	calls := 0
	ctx := util.WithRoundTripper(
		t.Context(), copilotTestTransport(
			func(req *http.Request) (*http.Response, error) {
				calls++
				if req.URL.Host != "api.github.com" ||
					req.Header.Get("Authorization") != "Bearer fixture-github-grant" {
					t.Fatal("refresh used wrong credential or origin")
				}
				switch req.URL.Path {
				case "/user":
					return copilotTestResponse(req, `{"id":42,"login":"fixture"}`), nil
				case "/copilot_internal/v2/token":
					return copilotTestResponse(
						req, fmt.Sprintf(
							(`{"token":"new-inference","expires_at":%d,"endpoints":{"api":"https://`+
								`api.enterprise.githubcopilot.com"}}`),
							time.Now().Add(time.Hour).Unix(),
						),
					), nil
				default:
					return nil, errors.New("unexpected refresh request")
				}
			},
		),
	)
	b, err := exec.Refresh(ctx, a)
	if err != nil || b.Metadata["access_token"] != "new-inference" ||
		b.Metadata["refresh_token"] != "fixture-github-grant" ||
		a.Metadata["access_token"] != "fixture-inference-secret" ||
		calls != 2 {
		t.Fatalf("refresh did not preserve grant or snapshot: calls=%d err=%v", calls, err)
	}
	if exec.RequestToFormatForAuth(
		b, cliproxyexecutor.Request{Model: "gpt-6.2-sol"}, cliproxyexecutor.Options{},
	) != "" {
		t.Fatal("refresh moved origin but retained the old route")
	}
	a.Metadata["account_id"] = "99"
	if _, err := exec.Refresh(ctx, a); err == nil || calls != 3 {
		t.Fatalf("refresh exchanged a grant for a different account: calls=%d err=%v", calls, err)
	}
}

func TestCopilotExecutesOnlySelectedProviderRoutes(t *testing.T) {
	for _, tc := range []struct {
		name, model, endpoint string
		from                  translator.Format
		input, upstream, want string
	}{
		{
			"chat", "gemini-4-argon", copilot.ChatEndpoint, translator.FormatOpenAI,
			`{"messages":[{"role":"user","content":"hello"}]}`,
			(`{"choices":[{"message":{"role":"assistant","content":"hello-chat"}}],"usage":{"prompt_tokens":3,` +
				`"completion_tokens":4}}`),
			"hello-chat",
		},
		{
			"messages", "claude-sonnet-5.5", copilot.MessagesEndpoint, translator.FormatClaude,
			`{"messages":[{"role":"user","content":"hello"}],"max_tokens":500}`,
			(`{"type":"message","content":[{"type":"text","text":"hello-messages"}],"usage":{"input_tokens":3,` +
				`"output_tokens":4}}`),
			"hello-messages",
		},
		{
			"responses-to-chat", "gpt-6.2-sol", copilot.ResponsesEndpoint, translator.FormatOpenAI,
			`{"messages":[{"role":"user","content":"hello"}]}`,
			(`{"id":"resp_1","status":"completed","object":"response","output":[{"type":"message",` +
				`"role":"assistant","content":[{"type":"output_text","text":"hello-responses"}]}],"usage":{` +
				`"input_tokens":3,"output_tokens":4}}`),
			"hello-responses",
		},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				a := copilotTestAuth(t)
				registerCopilotTestModels(t, a, CopilotPresetModels(a)...)
				calls := 0
				ctx := util.WithRoundTripper(
					t.Context(), copilotTestTransport(
						func(req *http.Request) (*http.Response, error) {
							calls++
							if req.URL.String() != copilotFixtureOrigin+tc.endpoint ||
								req.Header.Get("Authorization") != "Bearer fixture-inference-secret" ||
								req.Header.Get("Cookie") != "" ||
								req.Header.Get("User-Agent") != "CLIProxyAPI" {
								t.Fatal("inference did not use the fixed account-specific path and credential")
							}
							body, err := io.ReadAll(req.Body)
							if err != nil || gjson.GetBytes(
								body, "model",
							).String() != tc.model || !strings.Contains(string(body), "hello") {
								t.Fatalf("incorrect request translation: %s %v", body, err)
							}
							return copilotTestResponse(req, tc.upstream), nil
						},
					),
				)
				exec := NewCopilotExecutor(nil)
				req := cliproxyexecutor.Request{Model: tc.model, Payload: []byte(tc.input)}
				opts := cliproxyexecutor.Options{
					SourceFormat: tc.from,
					Headers: http.Header{
						"Authorization": {"Bearer caller-key"}, "Cookie": {"caller-cookie"},
						"User-Agent": {"caller-client"},
					},
				}
				result, err := exec.Execute(ctx, a, req, opts)
				if err != nil || calls != 1 || !strings.Contains(string(result.Payload), tc.want) {
					t.Fatalf("unexpected result: %s calls=%d err=%v", result.Payload, calls, err)
				}
				count, err := exec.CountTokens(ctx, a, req, opts)
				if err != nil || calls != 1 || count.Headers.Get("X-Cpa-Token-Count") != "estimated" ||
					len(count.Payload) == 0 {
					t.Fatalf("count did not stay local and marked estimated: calls=%d err=%v", calls, err)
				}
			},
		)
	}
}

func TestCopilotHomeCannotBorrowLocalCatalog(t *testing.T) {
	a := copilotTestAuth(t)
	registerCopilotTestModels(t, a, CopilotPresetModels(a)...)
	cfg := &config.Config{}
	cfg.Home.Enabled = true
	e := NewCopilotExecutor(cfg)
	req := cliproxyexecutor.Request{Model: "gpt-6.2-sol"}
	if e.RequestToFormatForAuth(a, req, cliproxyexecutor.Options{}) != "" {
		t.Fatal("Home execution used a local account catalog without dispatch")
	}
	manager := cliproxyauth.NewManager(nil, nil, nil)
	manager.SetConfig(cfg)
	manager.PublishHomeDispatch(copilotTestHomeDispatch{auth: a}, executionregistry.New(), 1)
	manager.RegisterExecutor(e)
	selection, err := manager.SelectHomeAuthByKind(
		t.Context(), copilot.Provider, req.Model, cliproxyauth.AuthKindOAuth, cliproxyexecutor.Options{},
	)
	if err != nil {
		t.Fatal(err)
	}
	defer selection.End("test_complete")
	selected := selection.CloneAuth()
	opts := cliproxyexecutor.Options{ExecutionLifecycle: selection}
	if got := e.RequestToFormatForAuth(selected, req, opts); got != translator.FormatOpenAIResponse {
		t.Fatalf("Home dispatch did not use its selected model's protocol: %s", got)
	}
	moved := selected.Clone()
	moved.Metadata["base_url"] = "https://api.enterprise.githubcopilot.com"
	if e.RequestToFormatForAuth(moved, req, opts) != "" {
		t.Fatal("Home dispatch was replayed against an unassigned origin")
	}
	req.Model = "Gpt-6.2-sol"
	if e.RequestToFormatForAuth(selected, req, opts) != "" {
		t.Fatal("unknown Home model matched a different known ID")
	}
}

type copilotTestHomeDispatch struct{ auth *cliproxyauth.Auth }

func (copilotTestHomeDispatch) HeartbeatOK() bool       { return true }
func (copilotTestHomeDispatch) AbortAmbiguousDispatch() {}
func (d copilotTestHomeDispatch) RPopAuth(_ context.Context, model string, _ string, _ http.Header, _ int) (
	[]byte,
	error,
) {
	return json.Marshal(map[string]any{"auth": d.auth, "model": model})
}

func TestCopilotStreamCommitsContinuationOnlyAfterDelivery(t *testing.T) {
	a := copilotTestAuth(t)
	registerCopilotTestModels(t, a, CopilotPresetModels(a)...)
	exec := NewCopilotExecutor(nil)
	contextWithIdentity := usage.WithAPIKeyIdentity(t.Context(), "test-caller-identity")
	ctx := cliproxyexecutor.WithStreamDeliveryAcknowledgement(contextWithIdentity)
	ctx = util.WithRoundTripper(
		ctx, copilotTestTransport(
			func(req *http.Request) (*http.Response, error) {
				return copilotTestResponse(
					req,
					("data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_fixture\"," +
						"\"status\":\"completed\",\"output\":[],\"usage\":{\"input_tokens\":3,\"output_tokens\":4}}}" +
						"\n\n"),
				), nil
			},
		),
	)
	opts := cliproxyexecutor.Options{
		SourceFormat: translator.FormatOpenAIResponse,
		Metadata:     map[string]any{cliproxyexecutor.ExecutionSessionMetadataKey: "fixture-session"},
	}
	req := cliproxyexecutor.Request{
		Model: "gpt-6.2-sol", Payload: []byte(`{"store":true,"input":[{"role":"user","content":"hello"}]}`),
	}
	next := cliproxyexecutor.Request{
		Model:   req.Model,
		Payload: []byte(`{"previous_response_id":"resp_fixture","input":[{"role":"user","content":"follow-up"}]}`),
	}
	for _, deliveryErr := range []error{errors.New("client disconnected"), nil} {
		result, err := exec.ExecuteStream(ctx, a, req, opts)
		if err != nil {
			t.Fatal(err)
		}
		var ack func(error)
		for chunk := range result.Chunks {
			if chunk.Err != nil {
				t.Fatal(chunk.Err)
			}
			if chunk.Terminal {
				ack = chunk.Acknowledge
			}
		}
		if ack == nil {
			t.Fatal("stream did not offer a terminal delivery acknowledgement")
		}
		if _, err = exec.prepare(ctx, a, next, opts, false, false); err == nil {
			t.Fatal("unacknowledged response was eligible for continuation")
		}
		ack(deliveryErr)
		ack(nil)
		if _, err = exec.prepare(ctx, a, next, opts, false, false); (err != nil) != (deliveryErr != nil) {
			t.Fatalf("unexpected result after delivery: %v", err)
		}
	}
	other := usage.WithAPIKeyIdentity(ctx, "different-test-caller")
	if _, err := exec.prepare(other, a, next, opts, false, false); err == nil {
		t.Fatal("another caller reused the first caller's upstream response")
	}
}

func TestCopilotReplaysOnlyMatchedPrivateBatch(t *testing.T) {
	a := copilotTestAuth(t)
	registerCopilotTestModels(t, a, CopilotPresetModels(a)...)
	exec := NewCopilotExecutor(nil)
	ctx := usage.WithAPIKeyIdentity(t.Context(), "fixture-caller")
	opts := cliproxyexecutor.Options{
		SourceFormat: translator.FormatOpenAI,
		Metadata:     map[string]any{cliproxyexecutor.ExecutionSessionMetadataKey: "session-one"},
	}
	req := cliproxyexecutor.Request{
		Model: "gemini-4-argon", Payload: []byte(`{"messages":[{"role":"user","content":"read file"}]}`),
	}
	p, err := exec.prepare(ctx, a, req, opts, false, false)
	if err != nil {
		t.Fatal(err)
	}
	response := []byte(
		(`{"choices":[{"message":{"role":"assistant","content":"read","reasoning_content":"approved private ` +
			`replay","tool_calls":[{"id":"call-a","type":"function","function":{"name":"read","arguments":"{}"}}]}}]` +
			`}`),
	)
	exec.replay.save(p.replayKey, buildCopilotReplayTurn(p, response))
	req.Payload = []byte(
		(`{"messages":[{"role":"user","content":"read file"},{"role":"assistant","content":"read",` +
			`"reasoning_content":"foreign private replay","tool_calls":[{"id":"call-a","type":"function",` +
			`"function":{"name":"read","arguments":"{}"}}]},{"role":"tool","tool_call_id":"call-a","content":"ok"}]}`),
	)
	p, err = exec.prepare(ctx, a, req, opts, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if gjson.GetBytes(p.body, "messages.1.reasoning_content").String() != "approved private replay" {
		t.Fatalf("matched continuation not restored: %s", p.body)
	}
	req.Payload = []byte(strings.ReplaceAll(string(req.Payload), "call-a", "call-b"))
	p, err = exec.prepare(ctx, a, req, opts, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if gjson.GetBytes(p.body, "messages.1.reasoning_content").Exists() {
		t.Fatalf("mismatched or foreign replay material survived: %s", p.body)
	}
}

func TestCopilotToolImagesRemainWithTheMatchedTurn(t *testing.T) {
	a := copilotTestAuth(t)
	registerCopilotTestModels(t, a, CopilotPresetModels(a)...)
	exec := NewCopilotExecutor(nil)
	req := cliproxyexecutor.Request{
		Model: "gemini-4-argon", Payload: []byte(`{"messages":[
		{"role":"assistant","tool_calls":[{"id":"tool-01","type":"function","function":{` +
			`"name":"capture","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"tool-01","content":[{"type":"text","text":"from tool"},{` +
			`"type":"image_url","image_url":{"url":"data:image/png;base64,cG5n"}}]},
		{"role":"user","content":"separate user turn"}]}`),
	}
	p, err := exec.prepare(
		t.Context(), a, req, cliproxyexecutor.Options{SourceFormat: translator.FormatOpenAI}, false, false,
	)
	if err != nil {
		t.Fatal(err)
	}
	if gjson.GetBytes(p.body, "messages.1.content").String() != "from tool" ||
		gjson.GetBytes(p.body, "messages.2.content.0.image_url.url").String() != "data:image/png;base64,cG5n" ||
		gjson.GetBytes(p.body, "messages.3.content").String() != "separate user turn" {
		t.Fatalf("paired media changed ownership: %s", p.body)
	}
	req.Payload = []byte(strings.Replace(string(req.Payload), `"tool_call_id":"tool-01"`, `"tool_call_id":"orphan"`, 1))
	if _, err := exec.prepare(
		t.Context(), a, req, cliproxyexecutor.Options{SourceFormat: translator.FormatOpenAI}, false, false,
	); err == nil {
		t.Fatal("unpaired tool image was accepted")
	}
}

func TestCopilotPartialResponseLogsPreserveReadFailureAndRedactCredential(t *testing.T) {
	for _, upstreamStatus := range []int{http.StatusOK, http.StatusTooManyRequests} {
		t.Run(
			http.StatusText(upstreamStatus), func(t *testing.T) {
				a := copilotTestAuth(t)
				registerCopilotTestModels(t, a, CopilotPresetModels(a)...)
				ginCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
				ctx, records := xaiOutcomeContext(t)
				ctx = util.WithGinContext(ctx, ginCtx)
				token := a.Metadata["access_token"].(string)
				const marker = "synthetic partial response"
				wire := fmt.Appendf(
					nil, `{"error":{"message":%q},"usage":{"input_tokens":11,"output_tokens":7,"total_tokens":18}}`,
					marker+" "+token,
				)
				ctx = util.WithRoundTripper(
					ctx, copilotTestTransport(
						func(r *http.Request) (*http.Response, error) {
							return &http.Response{
								Request: r, StatusCode: upstreamStatus, Header: http.Header{"Retry-After": {"7"}},
								Body: io.NopCloser(&terminalErrorReader{data: wire, err: io.ErrUnexpectedEOF}),
							}, nil
						},
					),
				)
				exec := NewCopilotExecutor(&config.Config{RequestLog: true})
				_, err := exec.Execute(
					ctx, a, cliproxyexecutor.Request{Model: "gpt-6.2-sol", Payload: []byte(`{"input":"hi"}`)},
					cliproxyexecutor.Options{SourceFormat: translator.FormatOpenAIResponse},
				)
				if !errors.Is(
					err, io.ErrUnexpectedEOF,
				) || (upstreamStatus != http.StatusOK &&
					testExecutorStatusCode(err) != upstreamStatus) || strings.Contains(
					err.Error(), token,
				) {
					t.Fatalf("unexpected partial-response error: %v", err)
				}
				logged := requestLogFallbackBuffer(ginCtx, apiResponseKey).String()
				if !strings.Contains(logged, marker) || !strings.Contains(
					logged, io.ErrUnexpectedEOF.Error(),
				) || strings.Contains(logged, token) {
					t.Fatalf("unexpected request evidence: %s", logged)
				}
				if upstreamStatus == http.StatusOK {
					observed := records()
					if len(observed) != 1 || !observed[0].Failed || observed[0].Detail.TotalTokens != 18 {
						t.Fatalf("lost observed usage on read failure: %+v", observed)
					}
				}
			},
		)
	}
}

func TestCopilotStreamRetainsObservedUsageOnFailure(t *testing.T) {
	for _, tc := range []struct {
		name, event string
		failed      bool
	}{
		{
			"truncated",
			(`{"type":"response.in_progress","response":{"model":"gpt-6.2-sol","usage":{"input_tokens":7,` +
				`"output_tokens":5,"total_tokens":12}}}`),
			true,
		},
		{
			"failed",
			(`{"type":"response.failed","response":{"model":"gpt-6.2-sol","error":{"code":"rate_limit_exceeded"},` +
				`"usage":{"input_tokens":7,"output_tokens":5,"total_tokens":12}}}`),
			true,
		},
		{
			"incomplete",
			(`{"type":"response.incomplete","response":{"model":"gpt-6.2-sol","status":"incomplete","output":[],` +
				`"usage":{"input_tokens":7,"output_tokens":5,"total_tokens":12}}}`),
			false,
		},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				a := copilotTestAuth(t)
				registerCopilotTestModels(t, a, CopilotPresetModels(a)...)
				plugin := &captureUsagePlugin{records: make(chan usage.Record, 2)}
				registerTestUsagePlugin(t, plugin)
				ctx := util.WithRoundTripper(
					t.Context(), copilotTestTransport(
						func(req *http.Request) (*http.Response, error) {
							return copilotTestResponse(req, "data: "+tc.event+"\n\n"), nil
						},
					),
				)
				exec := NewCopilotExecutor(nil)
				req := cliproxyexecutor.Request{Model: "gpt-6.2-sol", Payload: []byte(`{"input":"hello"}`)}
				stream, err := exec.ExecuteStream(
					ctx, a, req, cliproxyexecutor.Options{SourceFormat: translator.FormatOpenAIResponse},
				)
				if err != nil {
					t.Fatal(err)
				}
				var streamErr error
				for chunk := range stream.Chunks {
					if chunk.Err != nil {
						streamErr = chunk.Err
					}
				}
				if (streamErr != nil) != tc.failed {
					t.Fatalf("unexpected stream completion: %v", streamErr)
				}
				record := testWaitForDevinUsageRecord(t, plugin.records)
				if record.Failed != tc.failed || record.Detail.InputTokens != 7 || record.Detail.OutputTokens != 5 ||
					record.Detail.TotalTokens != 12 || record.ResponseModel != "gpt-6.2-sol" {
					t.Fatalf("stream usage was lost or attributed to the wrong model: %+v", record)
				}
			},
		)
	}
}

func TestCopilotCrossProtocolResponseDoesNotExposePrivateSignature(t *testing.T) {
	for _, tc := range []struct{ status, details, stopReason string }{
		{"completed", "", "end_turn"},
		{"incomplete", `,"incomplete_details":{"reason":"max_output_tokens"}`, "max_tokens"},
	} {
		t.Run(
			tc.status, func(t *testing.T) {
				a := copilotTestAuth(t)
				registerCopilotTestModels(t, a, CopilotPresetModels(a)...)
				body := fmt.Sprintf(
					`{"id":"resp_fixture","status":%q,"object":"response","output":[
				{"type":"reasoning","summary":[{"type":"summary_text","text":"visible summary"}`+
						`],"encrypted_content":"private-signature-fixture"},
				{"type":"message","role":"assistant","content":[{"type":"output_text","text":"answer"}]}],
				"usage":{"input_tokens":3,"output_tokens":4}%s}`, tc.status, tc.details,
				)
				ctx := util.WithRoundTripper(
					t.Context(), copilotTestTransport(
						func(req *http.Request) (*http.Response, error) {
							return copilotTestResponse(req, body), nil
						},
					),
				)
				exec := NewCopilotExecutor(nil)
				req := cliproxyexecutor.Request{
					Model: "gpt-6.2-sol", Payload: []byte(`{"messages":[{"role":"user","content":"hello"}]}`),
				}
				result, err := exec.Execute(
					ctx, a, req, cliproxyexecutor.Options{SourceFormat: translator.FormatClaude},
				)
				if err != nil || !strings.Contains(
					string(result.Payload), "answer",
				) || strings.Contains(string(result.Payload), "private-signature-fixture") {
					t.Fatalf("translation returned an unexpected response: %s %v", result.Payload, err)
				}
				if root := gjson.ParseBytes(result.Payload); root.Get("stop_reason").String() != tc.stopReason ||
					root.Get("usage.output_tokens").Int() != 4 {
					t.Fatalf("translation lost the terminal status or usage: %s", result.Payload)
				}
			},
		)
	}
}

func TestCopilotReplayRejectsLateDeliveryFromAnOlderAttempt(t *testing.T) {
	var cache copilotReplayCache
	key := [32]byte{1}
	newer := time.Now()
	cache.save(key, copilotReplayTurn{responseID: "new-response", started: newer})
	cache.save(key, copilotReplayTurn{responseID: "previous-response", started: newer.Add(-time.Second)})
	if got := cache.load(key).responseID; got != "new-response" {
		t.Fatalf("late delivery replaced the newer response: %s", got)
	}
}
