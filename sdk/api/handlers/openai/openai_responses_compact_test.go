package openai

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/api/handlers"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	coreexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	sdkconfig "github.com/Pyrokine/CLIProxyAPI/v6/sdk/config"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

type compactCaptureExecutor struct {
	alt          string
	sourceFormat string
	body         string
	calls        int
	compactErr   error
	normalResp   []byte
}

func (e *compactCaptureExecutor) Identifier() string { return "test-provider" }

func (e *compactCaptureExecutor) Execute(
	_ context.Context,
	_ *coreauth.Auth,
	req coreexecutor.Request,
	opts coreexecutor.Options,
) (coreexecutor.Response, error) {
	e.calls++
	e.alt = opts.Alt
	e.sourceFormat = opts.SourceFormat.String()
	e.body = string(req.Payload)
	if opts.Alt == "responses/compact" && e.compactErr != nil {
		return coreexecutor.Response{}, e.compactErr
	}
	payload := e.normalResp
	if len(payload) == 0 {
		payload = []byte(`{"ok":true}`)
	}
	return coreexecutor.Response{Payload: payload}, nil
}

func (e *compactCaptureExecutor) ExecuteStream(
	context.Context,
	*coreauth.Auth,
	coreexecutor.Request,
	coreexecutor.Options,
) (*coreexecutor.StreamResult, error) {
	return nil, errors.New("not implemented")
}

func (e *compactCaptureExecutor) Refresh(_ context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
	return auth, nil
}

func (e *compactCaptureExecutor) CountTokens(
	context.Context,
	*coreauth.Auth,
	coreexecutor.Request,
	coreexecutor.Options,
) (coreexecutor.Response, error) {
	return coreexecutor.Response{}, errors.New("not implemented")
}

func (e *compactCaptureExecutor) HttpRequest(context.Context, *coreauth.Auth, *http.Request) (*http.Response, error) {
	return nil, errors.New("not implemented")
}

func TestOpenAIResponsesCompactRejectsStream(t *testing.T) {
	gin.SetMode(gin.TestMode)
	executor := &compactCaptureExecutor{}
	manager := coreauth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(executor)

	auth := &coreauth.Auth{ID: "auth1", Provider: executor.Identifier(), Status: coreauth.StatusActive}
	if _, err := manager.Register(context.Background(), auth); err != nil {
		t.Fatalf("Register auth: %v", err)
	}
	registry.GetGlobalRegistry().RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: "test-model"}})
	t.Cleanup(
		func() {
			registry.GetGlobalRegistry().UnregisterClient(auth.ID)
		},
	)

	base := handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager)
	h := NewResponsesAPIHandler(base)
	router := gin.New()
	router.POST("/v1/responses/compact", h.Compact)

	req := httptest.NewRequest(
		http.MethodPost, "/v1/responses/compact", strings.NewReader(`{"model":"test-model","stream":true}`),
	)
	req.Header.Set("Content-Type", "application/json")
	resp := httptest.NewRecorder()
	router.ServeHTTP(resp, req)

	if resp.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d", resp.Code, http.StatusBadRequest)
	}
	if executor.calls != 0 {
		t.Fatalf("executor calls = %d, want 0", executor.calls)
	}
}

func TestOpenAIResponsesCompactExecute(t *testing.T) {
	gin.SetMode(gin.TestMode)
	executor := &compactCaptureExecutor{}
	manager := coreauth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(executor)

	auth := &coreauth.Auth{ID: "auth2", Provider: executor.Identifier(), Status: coreauth.StatusActive}
	if _, err := manager.Register(context.Background(), auth); err != nil {
		t.Fatalf("Register auth: %v", err)
	}
	registry.GetGlobalRegistry().RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: "test-model"}})
	t.Cleanup(
		func() {
			registry.GetGlobalRegistry().UnregisterClient(auth.ID)
		},
	)

	base := handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager)
	h := NewResponsesAPIHandler(base)
	router := gin.New()
	router.POST("/v1/responses/compact", h.Compact)

	req := httptest.NewRequest(
		http.MethodPost, "/v1/responses/compact", strings.NewReader(`{"model":"test-model","input":"hello"}`),
	)
	req.Header.Set("Content-Type", "application/json")
	resp := httptest.NewRecorder()
	router.ServeHTTP(resp, req)

	if resp.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", resp.Code, http.StatusOK)
	}
	if executor.alt != "responses/compact" {
		t.Fatalf("alt = %q, want %q", executor.alt, "responses/compact")
	}
	if executor.sourceFormat != "openai-response" {
		t.Fatalf("source format = %q, want %q", executor.sourceFormat, "openai-response")
	}
	if strings.TrimSpace(resp.Body.String()) != `{"ok":true}` {
		t.Fatalf("body = %s", resp.Body.String())
	}
}

type compactHandlerStatusError struct {
	status  int
	message string
}

func (e *compactHandlerStatusError) Error() string   { return e.message }
func (e *compactHandlerStatusError) StatusCode() int { return e.status }

func TestOpenAIResponsesCompactFailurePreservesErrorAndAvailability(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for index, test := range []struct {
		name       string
		status     int
		message    string
		wantPhrase string
	}{
		{
			name:       "transient 500",
			status:     http.StatusInternalServerError,
			message:    `{"error":{"message":"compact upstream temporary error","type":"api_error"}}`,
			wantPhrase: "compact upstream temporary error",
		},
		{
			name:       "request fault 404",
			status:     http.StatusNotFound,
			message:    "compact endpoint not found",
			wantPhrase: "compact endpoint not found",
		},
	} {
		t.Run(
			test.name, func(t *testing.T) {
				executor := &compactCaptureExecutor{
					compactErr: &compactHandlerStatusError{status: test.status, message: test.message},
					normalResp: []byte(`{"id":"normal","status":"completed"}`),
				}
				manager := coreauth.NewManager(nil, &coreauth.RoundRobinSelector{}, nil)
				manager.SetRetryConfig(2, 0, 1)
				manager.RegisterExecutor(executor)
				authIDs := []string{
					fmt.Sprintf("compact-handler-auth-%d-a", index),
					fmt.Sprintf("compact-handler-auth-%d-b", index),
				}
				for authIndex, authID := range authIDs {
					auth := &coreauth.Auth{
						ID:       authID,
						Provider: executor.Identifier(),
						Status:   coreauth.StatusActive,
						Attributes: map[string]string{
							"priority": fmt.Sprintf("%d", 10-authIndex),
						},
					}
					if _, err := manager.Register(context.Background(), auth); err != nil {
						t.Fatalf("Register auth: %v", err)
					}
					registry.GetGlobalRegistry().RegisterClient(
						auth.ID,
						auth.Provider,
						[]*registry.ModelInfo{{ID: "test-model"}},
					)
					t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })
				}

				base := handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager)
				h := NewResponsesAPIHandler(base)
				router := gin.New()
				router.POST("/v1/responses/compact", h.Compact)
				router.POST("/v1/responses", h.Responses)

				compactReq := httptest.NewRequest(
					http.MethodPost,
					"/v1/responses/compact",
					strings.NewReader(`{"model":"test-model","input":"hello"}`),
				)
				compactReq.Header.Set("Content-Type", "application/json")
				compactResp := httptest.NewRecorder()
				router.ServeHTTP(compactResp, compactReq)
				if compactResp.Code != test.status || !strings.Contains(compactResp.Body.String(), test.wantPhrase) {
					t.Fatalf("compact response = %d/%s", compactResp.Code, compactResp.Body.String())
				}
				if executor.calls != 1 {
					t.Fatalf("compact executor calls = %d, want 1", executor.calls)
				}

				for _, authID := range authIDs {
					auth, ok := manager.GetByID(authID)
					if !ok || auth == nil {
						t.Fatalf("auth %s missing", authID)
					}
					if auth.Unavailable || !auth.NextRetryAfter.IsZero() {
						t.Fatalf("compact failure changed credential state: %#v", auth)
					}
					if state := auth.ModelStates["test-model"]; state != nil &&
						(state.Unavailable || !state.NextRetryAfter.IsZero()) {
						t.Fatalf("compact failure changed model state: %#v", state)
					}
				}

				normalReq := httptest.NewRequest(
					http.MethodPost,
					"/v1/responses",
					strings.NewReader(`{"model":"test-model","input":"hello"}`),
				)
				normalReq.Header.Set("Content-Type", "application/json")
				normalResp := httptest.NewRecorder()
				router.ServeHTTP(normalResp, normalReq)
				if normalResp.Code != http.StatusOK ||
					!strings.Contains(normalResp.Body.String(), `"id":"normal"`) {
					t.Fatalf("normal response = %d/%s", normalResp.Code, normalResp.Body.String())
				}
			},
		)
	}
}

func TestPublicResponsesAndCompactDeduplicateExactToolInputs(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const model = "synthetic-responses-dedupe-model"
	const tool = `{"type":"function_call_output","call_id":"call_fixture","output":"one"}`
	clientBody := `{"model":"` + model +
		`","input":[` + tool + `,` + tool + `,{"type":"function_call_output","call_id":"call_fixture","output":"two"}]}`
	executor := &compactCaptureExecutor{}
	manager := coreauth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(executor)
	auth := &coreauth.Auth{ID: t.Name(), Provider: executor.Identifier(), Status: coreauth.StatusActive}
	if _, err := manager.Register(t.Context(), auth); err != nil {
		t.Fatal(err)
	}
	models := registry.GetGlobalRegistry()
	models.RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: model}})
	t.Cleanup(func() { models.UnregisterClient(auth.ID) })
	h := NewResponsesAPIHandler(handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager))
	router := gin.New()
	router.POST("/v1/responses", h.Responses)
	router.POST("/v1/responses/compact", h.Compact)
	for _, path := range []string{"/v1/responses", "/v1/responses/compact"} {
		t.Run(
			path, func(t *testing.T) {
				rec := httptest.NewRecorder()
				router.ServeHTTP(
					rec,
					httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, strings.NewReader(clientBody)),
				)
				items := gjson.Get(executor.body, "input").Array()
				if rec.Code != http.StatusOK || len(items) != 2 || items[0].Get("output").String() != "one" ||
					items[1].Get("output").String() != "two" {
					t.Fatalf(
						"status=%d route=%s request=%s response=%s", rec.Code, executor.alt, executor.body, rec.Body,
					)
				}
				if path == "/v1/responses/compact" && executor.alt != "responses/compact" {
					t.Fatalf("compact route lost execution mode: %q", executor.alt)
				}
			},
		)
	}
}

type copilotPublicRouteFixture struct {
	compactCaptureExecutor
	selectedModel string
}

func (*copilotPublicRouteFixture) Identifier() string { return "copilot" }

func (e *copilotPublicRouteFixture) Execute(
	ctx context.Context,
	auth *coreauth.Auth,
	req coreexecutor.Request,
	opts coreexecutor.Options,
) (coreexecutor.Response, error) {
	e.selectedModel = req.Model
	return e.compactCaptureExecutor.Execute(ctx, auth, req, opts)
}

func TestPublicOpenAIExactCopilotAliasReachesSelectedExecutor(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const base = "synthetic-shared-public-model"
	const exact = base + "(high)"
	manager := coreauth.NewManager(nil, nil, nil)
	executor := &copilotPublicRouteFixture{}
	manager.RegisterExecutor(executor)
	models := registry.GetGlobalRegistry()
	for provider, model := range map[string]string{"gemini": base, "copilot": exact} {
		auth := &coreauth.Auth{ID: t.Name() + "/" + provider, Provider: provider, Status: coreauth.StatusActive}
		if _, err := manager.Register(t.Context(), auth); err != nil {
			t.Fatal(err)
		}
		info := &registry.ModelInfo{ID: model}
		if provider == "copilot" {
			info.CopilotRoute = &registry.CopilotRoute{ModelID: model}
		}
		models.RegisterClient(auth.ID, provider, []*registry.ModelInfo{info})
		t.Cleanup(func() { models.UnregisterClient(auth.ID) })
	}
	h := NewResponsesAPIHandler(handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager))
	router := gin.New()
	router.POST("/v1/responses", h.Responses)
	rec := httptest.NewRecorder()
	router.ServeHTTP(
		rec, httptest.NewRequestWithContext(
			t.Context(), http.MethodPost, "/v1/responses",
			strings.NewReader(`{"model":"`+exact+`","input":"synthetic"}`),
		),
	)
	if rec.Code != http.StatusOK || executor.calls != 1 || executor.selectedModel != exact {
		t.Fatalf(
			"status=%d, calls=%d, model=%q, response=%s", rec.Code, executor.calls, executor.selectedModel, rec.Body,
		)
	}
}
