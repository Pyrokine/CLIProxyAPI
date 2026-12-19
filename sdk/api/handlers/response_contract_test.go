package handlers

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/logging"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	coreexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/pluginapi"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

func TestCooldownStatusUsesOnlySelectorDecisions(t *testing.T) {
	h := NewBaseAPIHandlers(nil, nil)
	cause := coreauth.NewModelCooldownError("fixture", "codex", 1500*time.Millisecond)
	msg := executionErrorMessage(cause)
	for _, tc := range []struct{ code, want int }{
		{0, 429}, {399, 429}, {400, 400}, {529, 529}, {599, 599}, {600, 429},
	} {
		h.UpdateClients(&config.SDKConfig{CooldownStatusCode: tc.code, PassthroughHeaders: true})
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		h.WriteErrorResponse(c, msg)
		if rec.Code != tc.want || rec.Header().Get("Retry-After") != "2" ||
			msg.StatusCode != 429 || msg.Error != cause {
			t.Fatalf("config=%d status=%d headers=%v message=%+v", tc.code, rec.Code, rec.Header(), msg)
		}
		if tc.want >= 500 && gjson.GetBytes(rec.Body.Bytes(), "error.type").String() != "server_error" {
			t.Fatalf("HTTP %d: %s", rec.Code, rec.Body)
		}
	}
	h.UpdateClients(&config.SDKConfig{CooldownStatusCode: 529, PassthroughHeaders: true})
	for _, tc := range []struct {
		err  error
		want int
	}{
		{fmt.Errorf("home: %w", &coreauth.Error{Code: "model_cooldown", HTTPStatus: 429}), 529},
		{coreauth.NewHomeConcurrencyBusyError("busy", time.Second), 429},
		{&coreauth.Error{Code: "auth_unavailable", HTTPStatus: 429}, 429},
		{errors.New(`{"error":{"code":"model_cooldown"}}`), 429},
	} {
		if got, _ := h.ResolveCooldownStatusCode(429, tc.err); got != tc.want {
			t.Errorf("%v: got %d want %d", tc.err, got, tc.want)
		}
	}
	msg.DirectResponse = true
	msg.Body = []byte(`{"error":{"type":"rate_limit_error","message":"quota exhausted"}}`)
	msg.Headers = http.Header{
		"Retry-After-Ms": {"9800"}, "X-Request-Id": {"fixture"}, "Authorization": {"private"},
		"Content-Type": {"text/plain"},
	}
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	h.WriteErrorResponse(c, msg)
	if rec.Code != 529 || rec.Header().Get("Retry-After") != "2" || rec.Header().Get("Retry-After-Ms") != "" ||
		rec.Header().Get("X-Request-Id") != "fixture" || rec.Header().Get("Authorization") != "" ||
		rec.Header().Get("Content-Type") != "application/json" ||
		gjson.GetBytes(rec.Body.Bytes(), "error.message").Str != "quota exhausted" ||
		gjson.GetBytes(rec.Body.Bytes(), "error.code").Str != "internal_server_error" {
		t.Fatalf("mapped direct status=%d headers=%v body=%s", rec.Code, rec.Header(), rec.Body)
	}
}

func TestForbiddenClientRefusalAcrossErrorFormats(t *testing.T) {
	for _, text := range []string{
		"error code: 1010",
		"devin upstream error (permission_denied): Your request was blocked by our content policy.",
		`{"error":{"code":"permission_denied","message":"Your request was blocked by our content policy."}}`,
	} {
		for _, body := range [][]byte{
			BuildErrorResponseBody(403, text), BuildOpenAIResponsesStreamErrorChunk(403, text, 7),
			BuildOpenAIResponsesStreamFailedChunk(403, text, 7),
		} {
			if !strings.Contains(string(body), `"code":"unauthorized_client"`) {
				t.Errorf("client refusal misclassified: %s", body)
			}
		}
	}
	body := BuildErrorResponseBodyWithError(
		503, "try later", &coreauth.Error{Code: "session_auth_unavailable", Retryable: true},
	)
	if gjson.GetBytes(body, "error.code").Str != "session_auth_unavailable" ||
		!gjson.GetBytes(body, "error.retryable").Bool() {
		t.Fatalf("session rejection = %s", body)
	}
}

func TestAlreadyCanceledRequestStopsBeforeDispatch(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx, stop := context.WithCancelCause(t.Context())
	c.Request = httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/responses", nil)
	cause := errors.New("client disconnected before dispatch")
	stop(cause)
	h := NewBaseAPIHandlers(nil, nil)
	request, cancel := h.GetContextWithCancel(nil, c, context.Background())
	defer cancel()
	if !errors.Is(context.Cause(request), cause) {
		t.Fatalf("initial request cause: %v", context.Cause(request))
	}
}

func TestTerminalTOSDiagnosticsKeepExecutionCausePrivate(t *testing.T) {
	state := logging.NewRequestOutcomeState()
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx := logging.WithRequestOutcomeState(t.Context(), state)
	c.Request = httptest.NewRequestWithContext(ctx, http.MethodGet, "/v1/responses", nil)
	h := NewBaseAPIHandlers(&config.SDKConfig{RequestLog: true}, nil)
	request, cancel := h.GetContextWithCancel(nil, c, ctx)
	failure := &coreauth.Error{
		Code: "antigravity_tos_violation", HTTPStatus: 403, Message: "fixture-private",
	}
	msg := executionErrorMessage(failure)
	h.LoggingAPIResponseError(request, msg)
	MarkStreamRequestFailure(c, failure)
	cancel(failure)
	if !errors.Is(context.Cause(request), failure) || msg.Error != failure {
		t.Fatal("diagnostics replaced the original execution failure")
	}
	entries, _ := c.MustGet("API_RESPONSE_ERROR").([]*ErrorMessage)
	if len(entries) != 1 || entries[0].StatusCode != 403 {
		t.Fatalf("request diagnostics: %+v", entries)
	}
	for _, text := range []string{
		entries[0].Error.Error(), state.Snapshot().Reason, string(requestLogContextBytes(c, "API_RESPONSE")),
	} {
		if strings.Contains(text, "fixture-private") || gjson.Get(text, "error.code").Str != "tos_violation" ||
			gjson.Get(text, "error.retryable").Type != gjson.False {
			t.Fatalf("terminal diagnostic: %s", text)
		}
	}
}

func TestImageEligibilityMetadataIsScopedToEndpoint(t *testing.T) {
	ctx := t.Context()
	for _, disabled := range []bool{false, true} {
		meta := requestExecutionMetadata(WithImageGenerationEligibility(ctx, disabled))
		if meta[coreexecutor.RequireImageGenerationMetadataKey] != true ||
			(meta[coreexecutor.GlobalDisableImageGenerationAllMetadataKey] == true) != disabled {
			t.Fatalf("disabled=%t metadata=%v", disabled, meta)
		}
	}
	if _, found := requestExecutionMetadata(ctx)[coreexecutor.RequireImageGenerationMetadataKey]; found {
		t.Fatal("image selection leaked into the parent request")
	}
}

type bodyPolicyHost struct {
	*lifecycleTestHost
	response, payload bool
}

func (*bodyPolicyHost) HasRequestInterceptors() bool                   { return false }
func (h *bodyPolicyHost) HasResponseInterceptors() bool                { return h.response }
func (*bodyPolicyHost) ResponseInterceptorIncludesRequestBody() bool   { return false }
func (*bodyPolicyHost) StreamChunkHeaderInitIncludesRequestBody() bool { return false }
func (h *bodyPolicyHost) StreamChunkPayloadIncludesRequestBody() bool  { return h.payload }
func (*bodyPolicyHost) StreamChunkPayloadIncludesHistory() bool        { return false }

func TestInterceptorBodiesAreScopedToActivePhase(t *testing.T) {
	model := "fixture-interceptor-policy"
	h := newLifecycleHandler(
		t, model, &lifecycleCaptureExecutor{
			stream: func(
				context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options,
			) (*coreexecutor.StreamResult, error) {
				chunks := make(chan coreexecutor.StreamChunk, 2)
				chunks <- coreexecutor.StreamChunk{Payload: []byte("one")}
				chunks <- coreexecutor.StreamChunk{Payload: []byte("two")}
				close(chunks)
				return &coreexecutor.StreamResult{Chunks: chunks}, nil
			},
		},
	)
	host := &bodyPolicyHost{lifecycleTestHost: &lifecycleTestHost{}}
	h.SetPluginHost(host)
	const raw = `{"model":"fixture-interceptor-policy"}`
	calls := 0
	host.interceptResponse = func(
		_ context.Context, req pluginapi.ResponseInterceptRequest,
	) pluginapi.ResponseInterceptResponse {
		calls++
		if req.OriginalRequest != nil || req.RequestBody != nil || string(req.Body) != "ok" {
			t.Errorf("response body policy ignored: %+v", req)
		}
		return pluginapi.ResponseInterceptResponse{}
	}
	for _, enabled := range []bool{false, true} {
		host.response = enabled
		if _, _, msg := h.ExecuteWithAuthManager(t.Context(), "openai", model, []byte(raw), ""); msg != nil {
			t.Fatal(msg)
		}
	}
	if calls != 1 {
		t.Fatalf("response callbacks = %d", calls)
	}
	for _, late := range []bool{false, true} {
		host.payload = false
		observed := 0
		host.interceptStreamChunk = func(
			ctx context.Context, req pluginapi.StreamChunkInterceptRequest,
		) pluginapi.StreamChunkInterceptResponse {
			if req.ChunkIndex == pluginapi.StreamChunkHeaderInitIndex {
				if req.OriginalRequest != nil || req.RequestBody != nil {
					t.Error("header-init request bodies were not omitted")
				}
				host.payload = !late
				return pluginapi.StreamChunkInterceptResponse{}
			}
			observed++
			if len(req.HistoryChunks) > 0 || StreamChunkPayloadRequestBodiesUnavailable(ctx) != late {
				t.Errorf("chunk %d: wrong history or snapshot availability", req.ChunkIndex)
			}
			if late {
				host.payload = true
				if req.OriginalRequest != nil || req.RequestBody != nil {
					t.Error("late reload used caller buffers")
				}
			} else if string(req.OriginalRequest) != raw || string(req.RequestBody) != raw {
				t.Errorf("chunk %d lost the snapshot", req.ChunkIndex)
			} else {
				req.OriginalRequest[0], req.RequestBody[0] = 'x', 'y'
			}
			return pluginapi.StreamChunkInterceptResponse{}
		}
		input := []byte(raw)
		data, _, errs := h.ExecuteStreamWithAuthManager(t.Context(), "openai", model, input, "")
		for range data {
		}
		for msg := range errs {
			t.Fatal(msg)
		}
		if observed != 2 || string(input) != raw {
			t.Fatalf("chunks=%d input=%s", observed, input)
		}
	}
}
