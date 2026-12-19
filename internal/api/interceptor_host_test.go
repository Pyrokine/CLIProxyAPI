package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/pluginhost"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/api/handlers"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	coreexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	coreusage "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/usage"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/pluginapi"
)

const interceptorFixtureModel = "synthetic-embedded-host-model"

const interceptorFixtureBody = `{"model":"` +
	interceptorFixtureModel + `","messages":[{"role":"user","content":"hello"}]}`

type interceptorFixtureHost struct {
	mu          sync.Mutex
	calls       []string
	disabled    bool
	omitPayload bool
}

func (h *interceptorFixtureHost) record(stage string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls = append(h.calls, stage)
}

func (h *interceptorFixtureHost) take() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	calls := h.calls
	h.calls = nil
	return calls
}

func (h *interceptorFixtureHost) HasRequestInterceptors() bool { return !h.disabled }
func (h *interceptorFixtureHost) HasStreamInterceptors() bool  { return !h.disabled }
func (h *interceptorFixtureHost) StreamChunkPayloadIncludesRequestBody() bool {
	return !h.omitPayload
}
func (h *interceptorFixtureHost) StreamChunkPayloadIncludesHistory() bool { return !h.omitPayload }

func (h *interceptorFixtureHost) InterceptRequestBeforeAuth(
	ctx context.Context,
	req pluginapi.RequestInterceptRequest,
) pluginapi.RequestInterceptResponse {
	return h.InterceptRequestBeforeAuthExcept(ctx, req, "")
}

func (h *interceptorFixtureHost) InterceptRequestBeforeAuthExcept(
	_ context.Context,
	_ pluginapi.RequestInterceptRequest,
	skip string,
) pluginapi.RequestInterceptResponse {
	h.record("before:" + skip)
	return pluginapi.RequestInterceptResponse{}
}

func (h *interceptorFixtureHost) InterceptRequestAfterAuth(
	ctx context.Context,
	req pluginapi.RequestInterceptRequest,
) pluginapi.RequestInterceptResponse {
	return h.InterceptRequestAfterAuthExcept(ctx, req, "")
}

func (h *interceptorFixtureHost) InterceptRequestAfterAuthExcept(
	_ context.Context,
	_ pluginapi.RequestInterceptRequest,
	skip string,
) pluginapi.RequestInterceptResponse {
	h.record("after:" + skip)
	return pluginapi.RequestInterceptResponse{}
}

func (h *interceptorFixtureHost) InterceptResponse(
	ctx context.Context,
	req pluginapi.ResponseInterceptRequest,
) pluginapi.ResponseInterceptResponse {
	return h.InterceptResponseExcept(ctx, req, "")
}

func (h *interceptorFixtureHost) InterceptResponseExcept(
	_ context.Context,
	req pluginapi.ResponseInterceptRequest,
	skip string,
) pluginapi.ResponseInterceptResponse {
	h.record("response:" + skip)
	if req.Kind == pluginapi.ResponseInterceptKindCountTokens {
		return pluginapi.ResponseInterceptResponse{Body: []byte(`{"input_tokens":8}`)}
	}
	return pluginapi.ResponseInterceptResponse{Headers: http.Header{"X-Embedder-Fixture": {"response"}}}
}

func (h *interceptorFixtureHost) InterceptStreamChunk(
	ctx context.Context,
	req pluginapi.StreamChunkInterceptRequest,
) pluginapi.StreamChunkInterceptResponse {
	return h.InterceptStreamChunkExcept(ctx, req, "")
}

func (h *interceptorFixtureHost) InterceptStreamChunkExcept(
	_ context.Context,
	req pluginapi.StreamChunkInterceptRequest,
	skip string,
) pluginapi.StreamChunkInterceptResponse {
	if req.ChunkIndex == pluginapi.StreamChunkHeaderInitIndex {
		h.record("stream-headers:" + skip)
	} else {
		if h.omitPayload &&
			(len(req.OriginalRequest) != 0 || len(req.RequestBody) != 0 || len(req.HistoryChunks) != 0) {
			h.record("unexpected-stream-payload")
		}
		h.record("stream:" + skip)
	}
	return pluginapi.StreamChunkInterceptResponse{}
}

func (h *interceptorFixtureHost) CompleteRequest(context.Context, pluginapi.RequestCompletion) {
	h.record("embedder-completion")
}

type interceptorFixtureUsage chan coreusage.Record

func (sink interceptorFixtureUsage) HandleUsage(_ context.Context, record coreusage.Record) {
	sink <- record
}

type interceptorFixtureExecutor struct {
	coreauth.ProviderExecutor
	usage *coreusage.Manager
}

func (*interceptorFixtureExecutor) Identifier() string { return "interceptor-fixture" }

func (e *interceptorFixtureExecutor) Execute(
	ctx context.Context,
	_ *coreauth.Auth,
	_ coreexecutor.Request,
	_ coreexecutor.Options,
) (coreexecutor.Response, error) {
	if coreusage.ManagerFromContext(ctx) != e.usage {
		return coreexecutor.Response{}, &coreauth.Error{
			Code: "missing_publisher", Message: "usage publisher did not reach executor",
		}
	}
	if err := coreusage.PublishRecord(
		ctx, coreusage.Record{Provider: e.Identifier(), Model: interceptorFixtureModel},
	); err != nil {
		return coreexecutor.Response{}, err
	}
	return coreexecutor.Response{
		Payload: []byte(`{"choices":[{"message":{"role":"assistant","content":"fixture"}}]}`),
	}, nil
}

func (*interceptorFixtureExecutor) ExecuteStream(
	context.Context,
	*coreauth.Auth,
	coreexecutor.Request,
	coreexecutor.Options,
) (*coreexecutor.StreamResult, error) {
	chunks := make(chan coreexecutor.StreamChunk, 2)
	for _, content := range []string{"fixture", "stream"} {
		chunks <- coreexecutor.StreamChunk{
			Payload: []byte(`{"id":"embedding","choices":[{"index":0,"delta":{"content":"` + content + `"}}]}`),
		}
	}
	close(chunks)
	return &coreexecutor.StreamResult{Chunks: chunks}, nil
}

func (*interceptorFixtureExecutor) CountTokens(
	context.Context,
	*coreauth.Auth,
	coreexecutor.Request,
	coreexecutor.Options,
) (coreexecutor.Response, error) {
	return coreexecutor.Response{Payload: []byte(`{"input_tokens":7}`)}, nil
}

func TestEmbeddedInterceptorServerKeepsAuthUsageAndReload(t *testing.T) {
	builtin := pluginhost.New()
	primary := &interceptorFixtureHost{omitPayload: true}
	usage := coreusage.NewManager(8)
	records := make(interceptorFixtureUsage, 8)
	usage.RegisterNamed("interceptor-fixture", records)
	t.Cleanup(usage.Stop)
	server := newTestServerWithOptions(
		t, WithPluginHost(builtin), WithPluginInterceptorHost(primary), WithUsageManager(usage),
	)
	t.Cleanup(server.quotaScheduler.Stop)
	binding, ok := server.handlers.PluginHost.(*embeddedInterceptorHost)
	if !ok || binding.Host != builtin || server.pluginHost != builtin || server.handlers.UsageManager != usage ||
		server.handlers.TranslatorPluginHooks != builtin {
		t.Fatal("the interceptor replaced another server-owned plugin facility")
	}
	fixture := &interceptorFixtureExecutor{usage: usage}
	manager := server.handlers.AuthManager
	manager.RegisterExecutor(fixture)
	credential, err := manager.Register(
		coreauth.WithSkipPersist(t.Context()),
		&coreauth.Auth{ID: "interceptor-fixture-auth", Provider: fixture.Identifier()},
	)
	if err != nil {
		t.Fatal(err)
	}
	modelRegistry := registry.GetGlobalRegistry()
	modelRegistry.RegisterClient(
		credential.ID, fixture.Identifier(), []*registry.ModelInfo{{ID: interceptorFixtureModel}},
	)
	t.Cleanup(func() { modelRegistry.UnregisterClient(credential.ID) })
	manager.RefreshSchedulerEntry(credential.ID)

	request := func(path, key, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		recorder := httptest.NewRecorder()
		server.engine.ServeHTTP(recorder, req)
		return recorder
	}
	checkCalls := func(want ...string) {
		t.Helper()
		if got := primary.take(); !reflect.DeepEqual(got, want) {
			t.Fatalf("interceptor calls = %v, want %v", got, want)
		}
	}

	if got := request("/v1/chat/completions", "", interceptorFixtureBody); got.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status = %d", got.Code)
	}
	checkCalls()
	if got := request(
		"/v1/chat/completions", "test-key", interceptorFixtureBody,
	); got.Code != http.StatusOK || got.Header().Get("X-Embedder-Fixture") != "response" {
		t.Fatalf("ordinary response = %d %s", got.Code, got.Body.String())
	}
	checkCalls("before:", "after:", "response:")
	select {
	case record := <-records:
		if record.Provider != fixture.Identifier() || record.Model != interceptorFixtureModel ||
			record.ExecutionID == "" {
			t.Fatalf(
				"inference usage lost its identity: provider=%q model=%q execution ID set=%t", record.Provider,
				record.Model, record.ExecutionID != "",
			)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("inference usage did not reach the service publisher")
	}
	if got := request(
		"/v1/messages/count_tokens", "test-key", interceptorFixtureBody,
	); got.Code != http.StatusOK || !strings.Contains(got.Body.String(), `"input_tokens":8`) {
		t.Fatalf("count response = %d %s", got.Code, got.Body.String())
	}
	checkCalls("before:", "after:", "response:")
	if got := request(
		"/v1/chat/completions", "test-key", `{"stream":true,`+interceptorFixtureBody[1:],
	); got.Code != http.StatusOK || !strings.Contains(got.Body.String(), "fixture") {
		t.Fatalf("stream response = %d %s", got.Code, got.Body.String())
	}
	checkCalls("before:", "after:", "stream-headers:", "stream:", "stream:")

	result, execErr := server.handlers.ExecuteModel(
		coreusage.WithManager(t.Context(), usage), handlers.ModelExecutionRequest{
			EntryProtocol: "openai", Model: interceptorFixtureModel, Body: []byte(interceptorFixtureBody),
			SkipInterceptorPluginID: "origin-plugin",
		},
	)
	if execErr != nil || result.StatusCode != http.StatusOK {
		t.Fatalf("nested model status=%d err=%+v", result.StatusCode, execErr)
	}
	checkCalls("before:origin-plugin", "after:origin-plugin", "response:origin-plugin")
	stream, streamErr := server.handlers.ExecuteModelStream(
		coreusage.WithManager(t.Context(), usage), handlers.ModelExecutionRequest{
			EntryProtocol: "openai", Model: interceptorFixtureModel, Stream: true, Body: []byte(interceptorFixtureBody),
			SkipInterceptorPluginID: "origin-plugin",
		},
	)
	if streamErr != nil {
		t.Fatalf("nested stream error=%+v", streamErr)
	}
	for chunk := range stream.Chunks {
		if chunk.Err != nil {
			t.Fatal(chunk.Err)
		}
	}
	checkCalls(
		"before:origin-plugin", "after:origin-plugin", "stream-headers:origin-plugin", "stream:origin-plugin",
		"stream:origin-plugin",
	)

	updated := *server.configSnapshot()
	updated.APIKeys = []string{"fixture-new-key"}
	server.UpdateClientsForConfigCommit(t.Context(), &updated, 1)
	if got := request(
		"/v1/chat/completions", "test-key", interceptorFixtureBody,
	); got.Code != http.StatusUnauthorized && got.Code != http.StatusForbidden {
		t.Fatalf("old credential after reload returned %d", got.Code)
	}
	checkCalls()
	if got := request(
		"/v1/chat/completions", "fixture-new-key", interceptorFixtureBody,
	); got.Code != http.StatusOK || server.handlers.PluginHost != binding {
		t.Fatalf("reload replaced handler binding or rejected the new key: %d %s", got.Code, got.Body.String())
	}
	checkCalls("before:", "after:", "response:")
	primary.disabled = true
	if got := request(
		"/v1/chat/completions", "fixture-new-key", `{"stream":true,`+interceptorFixtureBody[1:],
	); got.Code != http.StatusOK {
		t.Fatalf("disabled interceptor blocked the stream: %d %s", got.Code, got.Body.String())
	}
	checkCalls()
}

type scopedInterceptorFixture struct{ interceptorFixtureHost }

func (*scopedInterceptorFixture) HasResponseInterceptorsExcept(skip string) bool {
	return skip != "only"
}
func (*scopedInterceptorFixture) HasStreamInterceptorsExcept(skip string) bool   { return skip != "only" }
func (*scopedInterceptorFixture) ResponseInterceptorIncludesRequestBody() bool   { return false }
func (*scopedInterceptorFixture) StreamChunkHeaderInitIncludesRequestBody() bool { return false }
func (*scopedInterceptorFixture) StreamChunkPayloadIncludesRequestBodyExcept(skip string) bool {
	return skip != "legacy"
}

func TestEmbeddedInterceptorBodyPoliciesUsePrimary(t *testing.T) {
	h := resolveInterceptorHost(pluginhost.New(), &scopedInterceptorFixture{}).(*embeddedInterceptorHost)
	if h.IsolatesInterceptorRequestBodies() || !h.HasResponseInterceptors() || !h.HasStreamInterceptors() ||
		h.HasResponseInterceptorsExcept("only") || h.HasStreamInterceptorsExcept("only") ||
		h.ResponseInterceptorIncludesRequestBodyExcept("legacy") || h.StreamChunkHeaderInitIncludesRequestBody() ||
		h.StreamChunkPayloadIncludesRequestBodyExcept("legacy") || !h.StreamChunkPayloadIncludesRequestBody() {
		t.Fatal("embedded host used the built-in policy instead of the delegated interceptor policy")
	}
}

func TestEmbeddedInterceptorTypedNilAndCapabilityFlags(t *testing.T) {
	builtin := pluginhost.New()
	var typedNil *interceptorFixtureHost
	server := newTestServerWithOptions(
		t, WithPluginInterceptorHost(&interceptorFixtureHost{}), WithPluginHost(builtin),
		WithPluginInterceptorHost(typedNil),
	)
	t.Cleanup(server.quotaScheduler.Stop)
	if got := server.handlers.PluginHost; got != builtin {
		t.Fatalf("typed nil installed %T instead of the built-in host", got)
	}
	embedded := resolveInterceptorHost(nil, &interceptorFixtureHost{disabled: true}).(*embeddedInterceptorHost)
	if embedded.HasRequestInterceptors() || embedded.HasStreamInterceptors() ||
		embedded.HasWebSocketResponseObservers() {
		t.Fatal("disabled capabilities reported as available")
	}
	if callback, closeCallback := embedded.OpenWebSocketResponseCallback(t.Context(), ""); callback != nil {
		t.Fatal("missing built-in host returned a WebSocket callback")
	} else {
		closeCallback()
	}
}
