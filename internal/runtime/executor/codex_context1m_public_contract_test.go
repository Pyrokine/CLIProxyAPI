package executor_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	runtimeexecutor "github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/api/handlers"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/api/handlers/claude"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/api/handlers/openai"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

type codexContextHintTransport struct {
	mu       sync.Mutex
	requests [][]byte
	failure  bool
}

func (s *codexContextHintTransport) RoundTripperFor(*coreauth.Auth) http.RoundTripper { return s }

func (s *codexContextHintTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	body, err := io.ReadAll(request.Body)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.requests = append(s.requests, body)
	s.mu.Unlock()
	model := gjson.GetBytes(body, "model").String()
	response := fmt.Sprintf(
		`{"type":"response.completed","response":{"id":"synthetic-context-hint","model":%q,`+
			`"status":"completed","output":[{"type":"message","role":"assistant",`+
			`"content":[{"type":"output_text","text":"synthetic context hint"}]}],`+
			`"usage":{"input_tokens":3,"output_tokens":2,"total_tokens":5}}}`,
		model,
	)
	status := http.StatusOK
	if s.failure {
		status = http.StatusBadRequest
		response = `{"error":{"code":"context_length_exceeded","type":"invalid_request_error",` +
			`"message":"synthetic upstream context limit"}}`
	} else {
		response = `data: {"type":"response.output_text.delta","output_index":0,"content_index":0,` +
			`"delta":"synthetic context hint"}` + "\n\n" +
			"data: " + response + "\n\n"
	}
	return &http.Response{
		StatusCode: status, Header: http.Header{"Content-Type": {"text/event-stream"}},
		Body: io.NopCloser(strings.NewReader(response)), Request: request,
	}, nil
}

func TestCodexContext1MHintPublicRoutes(t *testing.T) {
	for _, endpoint := range []string{"messages", "stream", "count", "responses"} {
		for _, selection := range []struct {
			name   string
			alias  bool
			prefix string
			limit  int
		}{
			{name: "native"},
			{name: "alias", alias: true},
			{name: "prefixed explicit alias", alias: true, prefix: "tenant", limit: 1_000_000},
		} {
			t.Run(
				endpoint+"/"+selection.name, func(t *testing.T) {
					const upstream = "gpt-6.2-sol"
					requested := upstream + "[1m]"
					modelID := upstream
					if selection.alias {
						modelID = "public-sol"
						if selection.prefix != "" {
							modelID = selection.prefix + "/" + modelID
						}
						requested = modelID + "[1m](high)"
					}
					cfg := &config.Config{DisableImageGeneration: config.DisableImageGenerationAll}
					manager := coreauth.NewManager(nil, nil, nil)
					manager.SetHomeClientProvider(func() coreauth.HomeClient { return nil })
					manager.SetConfig(cfg)
					if selection.alias {
						manager.SetOAuthModelAlias(
							map[string][]config.OAuthModelAlias{
								"codex": {{Name: upstream, Alias: "public-sol"}},
							},
						)
					}
					transport := &codexContextHintTransport{}
					manager.SetRoundTripperProvider(transport)
					manager.RegisterExecutor(runtimeexecutor.NewCodexAutoExecutor(cfg))
					auth, err := manager.Register(
						coreauth.WithSkipPersist(t.Context()), &coreauth.Auth{
							ID: t.Name(), Provider: "codex", Prefix: selection.prefix, Status: coreauth.StatusActive,
							Attributes: map[string]string{"auth_kind": "oauth", "plan_type": "promax"},
							Metadata:   map[string]any{"access_token": "synthetic-context-token"},
						},
					)
					if err != nil {
						t.Fatal(err)
					}
					var models []*registry.ModelInfo
					for _, info := range registry.GetCodexModelsForPlan("promax", false) {
						if info.ID == upstream {
							info.ID, info.CatalogName = modelID, upstream
							if selection.limit > 0 {
								info.ContextLength, info.MaxContextLength = selection.limit, selection.limit
							}
							models = append(models, info)
						}
					}
					wantContext := 500_000
					if selection.limit > 0 {
						wantContext = selection.limit
					}
					if len(models) != 1 || models[0].ContextLength != wantContext ||
						coreauth.ModelSupportsContext1M(models[0]) != (selection.limit >= 1_000_000) {
						t.Fatalf("native model catalog changed: %+v", models)
					}
					if selection.limit > 0 {
						models = append(
							models,
							&registry.ModelInfo{ID: upstream, ContextLength: 128_000, MaxContextLength: 128_000},
						)
					}
					reg := registry.GetGlobalRegistry()
					reg.RegisterClient(auth.ID, auth.Provider, models)
					manager.RefreshSchedulerEntry(auth.ID)
					t.Cleanup(
						func() {
							reg.UnregisterClient(auth.ID)
							_ = manager.StopDeferredAuthRecreates(context.Background())
						},
					)
					base := handlers.NewBaseAPIHandlers(nil, manager)
					claudeAPI := claude.NewCodeAPIHandler(base)
					router := gin.New()
					router.POST("/v1/messages", claudeAPI.ClaudeMessages)
					router.POST("/v1/messages/count_tokens", claudeAPI.ClaudeCountTokens)
					router.POST("/v1/responses", openai.NewResponsesAPIHandler(base).Responses)
					path := "/v1/messages"
					body := fmt.Sprintf(
						`{"model":%q,"max_tokens":1,`+
							`"messages":[{"role":"user","content":"synthetic hello"}],"stream":%t}`,
						requested, endpoint == "stream",
					)
					if endpoint == "count" {
						path += "/count_tokens"
					}
					if endpoint == "responses" {
						path = "/v1/responses"
						body = fmt.Sprintf(`{"model":%q,"input":"synthetic hello","max_output_tokens":16}`, requested)
					}
					recorder := httptest.NewRecorder()
					request := httptest.NewRequest(
						http.MethodPost, path, strings.NewReader(body),
					).WithContext(t.Context())
					request.Header.Set("Content-Type", "application/json")
					router.ServeHTTP(recorder, request)
					if recorder.Code != http.StatusOK {
						t.Fatalf("public %s status=%d body=%s", path, recorder.Code, recorder.Body)
					}
					if endpoint == "count" {
						if gjson.GetBytes(
							recorder.Body.Bytes(), "input_tokens",
						).Int() <= 0 || len(transport.requests) != 0 {
							t.Fatalf("local count=%s upstream calls=%d", recorder.Body, len(transport.requests))
						}
					} else {
						if !strings.Contains(
							recorder.Body.String(), "synthetic context hint",
						) || len(transport.requests) != 1 {
							t.Fatalf("public output=%s upstream calls=%d", recorder.Body, len(transport.requests))
						}
						wire := transport.requests[0]
						if gjson.GetBytes(wire, "model").String() != upstream || gjson.GetBytes(
							wire, "max_output_tokens",
						).Int() != 16 {
							t.Fatalf("provider request=%s", wire)
						}
						if selection.alias && gjson.GetBytes(wire, "reasoning.effort").String() != "high" {
							t.Fatalf("thinking decoration lost: %s", wire)
						}
					}
					if info := reg.GetModelInfoForClient(
						auth.ID, modelID,
					); info == nil || info.ContextLength != wantContext || info.MaxContextLength != selection.limit {
						t.Fatalf("client hint changed advertised context: %+v", info)
					}
				},
			)
		}
	}
}

func TestCodexContext1MHintSDKFinalPayloadRules(t *testing.T) {
	for _, scenario := range []struct {
		name, target string
		budget       int
		targetLimit  int
		untagged     bool
		failure      bool
		wantError    string
		wantCalls    int
	}{
		{name: "native model", target: "gpt-6.2-sol", budget: 16, wantCalls: 1},
		{name: "known final model", target: "gpt-6.1-sol", budget: 32, wantCalls: 1},
		{
			name: "explicit low final limit", target: "gpt-6.1-sol", targetLimit: 128_000, budget: 32,
			wantError: "requires a 1,000,000-token context window",
		},
		{name: "explicit million final limit", target: "gpt-6.1-sol", targetLimit: 1_000_000, budget: 32, wantCalls: 1},
		{
			name: "untagged low final limit", target: "gpt-6.1-sol", targetLimit: 128_000, budget: 32, untagged: true,
			wantCalls: 1,
		},
		{
			name: "unknown final model", target: "unknown-context-target", budget: 32,
			wantError: "requires a 1,000,000-token context window",
		},
		{name: "explicit small budget", target: "gpt-6.2-sol", budget: 1, wantError: "at least 16"},
		{
			name: "upstream context failure", target: "gpt-6.2-sol", budget: 16, failure: true,
			wantError: "synthetic upstream context limit", wantCalls: 1,
		},
	} {
		t.Run(
			scenario.name, func(t *testing.T) {
				requested := "gpt-6.2-sol[1m]"
				if scenario.untagged {
					requested = "gpt-6.2-sol"
				}
				cfg := &config.Config{DisableImageGeneration: config.DisableImageGenerationAll}
				if scenario.targetLimit > 0 {
					cfg.OAuthSettings = map[string][]config.OAuthModelSetting{
						"codex": {{Name: scenario.target, MaxContextLength: scenario.targetLimit}},
					}
				}
				cfg.Payload.Override = []config.PayloadRule{
					{
						Models: []config.PayloadModelRule{{Name: requested, Protocol: "codex"}},
						Params: map[string]any{"model": scenario.target, "max_output_tokens": scenario.budget},
					},
				}
				manager := coreauth.NewManager(nil, nil, nil)
				manager.SetHomeClientProvider(func() coreauth.HomeClient { return nil })
				manager.SetConfig(cfg)
				manager.SetRetryConfig(0, 0, 1)
				transport := &codexContextHintTransport{failure: scenario.failure}
				manager.SetRoundTripperProvider(transport)
				manager.RegisterExecutor(runtimeexecutor.NewCodexAutoExecutor(cfg))
				auth, err := manager.Register(
					coreauth.WithSkipPersist(t.Context()), &coreauth.Auth{
						ID: t.Name(), Provider: "codex", Status: coreauth.StatusActive,
						Attributes: map[string]string{"auth_kind": "oauth", "plan_type": "promax"},
						Metadata:   map[string]any{"access_token": "synthetic-context-token"},
					},
				)
				if err != nil {
					t.Fatal(err)
				}
				models := registry.GetCodexModelsForPlan("promax", false)
				for _, info := range models {
					if info.ID == scenario.target && scenario.targetLimit > 0 {
						info.ContextLength, info.MaxContextLength = scenario.targetLimit, scenario.targetLimit
					}
				}
				reg := registry.GetGlobalRegistry()
				reg.RegisterClient(auth.ID, auth.Provider, models)
				manager.RefreshSchedulerEntry(auth.ID)
				t.Cleanup(
					func() {
						reg.UnregisterClient(auth.ID)
						_ = manager.StopDeferredAuthRecreates(context.Background())
					},
				)
				base := handlers.NewBaseAPIHandlers(nil, manager)
				payload := []byte(fmt.Sprintf(
					`{"model":%q,"max_tokens":1,"messages":[{"role":"user","content":"synthetic"}]}`, requested,
				))
				response, _, msg := base.ExecuteWithAuthManager(t.Context(), "claude", requested, payload, "")
				if scenario.wantError != "" {
					if msg == nil || msg.StatusCode != http.StatusBadRequest || !strings.Contains(
						msg.Error.Error(), scenario.wantError,
					) {
						t.Fatalf("error=%+v want=%q", msg, scenario.wantError)
					}
				} else if msg != nil || !strings.Contains(string(response), "synthetic context hint") {
					t.Fatalf("SDK response=%s error=%+v", response, msg)
				}
				if len(transport.requests) != scenario.wantCalls {
					t.Fatalf("upstream calls=%d want=%d", len(transport.requests), scenario.wantCalls)
				}
				if scenario.wantCalls == 1 {
					wire := transport.requests[0]
					if gjson.GetBytes(wire, "model").String() != scenario.target || gjson.GetBytes(
						wire, "max_output_tokens",
					).Int() != int64(scenario.budget) {
						t.Fatalf("explicit payload rules changed: %s", wire)
					}
				}
				if gjson.GetBytes(payload, "model").String() != requested || gjson.GetBytes(
					payload, "max_tokens",
				).Int() != 1 {
					t.Fatalf("caller request changed: %s", payload)
				}
			},
		)
	}
}

var _ coreauth.RoundTripperProvider = (*codexContextHintTransport)(nil)
