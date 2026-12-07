package claude

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/api/handlers"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	coreexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/config"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

func TestPublicClaudeCooldownRetryUsesTrustedTiming(t *testing.T) {
	h := NewCodeAPIHandler(handlers.NewBaseAPIHandlers(&config.SDKConfig{PassthroughHeaders: true}, nil))
	for _, tc := range []struct {
		name       string
		cause      error
		status     int
		wantRetry  string
		wantSuffix string
		wantText   string
	}{
		{
			name: "typed model cooldown", cause: coreauth.NewModelCooldownError("synthetic", "claude", 2*time.Second),
			wantRetry: "2", wantSuffix: " (retry after 2s)",
		},
		{
			name:      "fractional cooldown",
			cause:     coreauth.NewModelCooldownError("synthetic", "claude", 1500*time.Millisecond),
			wantRetry: "2", wantSuffix: " (retry after 2s)",
		},
		{
			name: "subsecond cooldown", cause: coreauth.NewModelCooldownError("synthetic", "claude", time.Millisecond),
			wantRetry: "1", wantSuffix: " (retry after 1s)",
		},
		{
			name: "1024 seconds", cause: coreauth.NewModelCooldownError("synthetic", "claude", 1024*time.Second),
			wantRetry: "1024", wantSuffix: " (retry after 17m4s)",
		},
		{
			name:      "maximum duration",
			cause:     coreauth.NewModelCooldownError("synthetic", "claude", time.Duration(1<<63-1)),
			wantRetry: "9223372037", wantSuffix: " (retry after 9223372037s)",
		},
		{
			name: "zero cooldown", cause: coreauth.NewModelCooldownError("synthetic", "claude", 0),
			wantRetry: "999",
		},
		{
			name: "negative cooldown", cause: coreauth.NewModelCooldownError("synthetic", "claude", -time.Second),
			wantRetry: "999",
		},
		{
			name: "other status", cause: coreauth.NewModelCooldownError("synthetic", "claude", 2*time.Second),
			status: http.StatusServiceUnavailable, wantRetry: "2",
		},
		{
			name: "upstream quota reset with local cooldown",
			cause: errors.Join(
				claudeResponseBodyError{body: []byte(`{"error":{"type":"rate_limit_error","message":"quota will reset after 2h","provider_detail":"synthetic"}}`)},
				coreauth.NewModelCooldownError("synthetic", "claude", 2*time.Second),
			),
			wantRetry: "2", wantSuffix: " (retry after 2s)", wantText: "quota will reset after 2h",
		},
		{
			name: "plain upstream 429",
			cause: errors.New(
				`{"error":{"type":"rate_limit_error","message":"test 429","provider_detail":"synthetic"}}`,
			),
			wantRetry: "999", wantText: "test 429",
		},
		{
			name:      "upstream quota reset without local cooldown",
			cause:     claudeResponseBodyError{body: []byte(`{"error":{"type":"rate_limit_error","message":"quota will reset after 2h","provider_detail":"synthetic"}}`)},
			wantRetry: "999", wantText: "quota will reset after 2h",
		},
		{
			name:  "trusted concurrency without model cooldown",
			cause: coreauth.NewHomeConcurrencyBusyError("synthetic busy", 3*time.Second), wantRetry: "3",
		},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				status := tc.status
				if status == 0 {
					status = http.StatusTooManyRequests
				}
				msg := &handlers.ErrorMessage{
					StatusCode: status, Error: tc.cause,
					Addon: http.Header{
						"Retry-After": {"999"}, "X-Request-Id": {"fixture-id"}, "Set-Cookie": {"fixture-cookie"},
					},
				}
				for _, stream := range []bool{false, true} {
					rec := httptest.NewRecorder()
					ctx, _ := gin.CreateTestContext(rec)
					ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
					if stream {
						errs := make(chan *handlers.ErrorMessage, 1)
						errs <- msg
						close(errs)
						h.forwardClaudeStreamChunksWithLifecycle(
							ctx,
							rec,
							func(error) {},
							nil,
							errs,
							newClaudeStreamLifecycle(),
							nil,
							0,
							coreexecutor.StreamChunk{
								Payload: []byte("event: message_start\ndata: {\"type\":\"message_start\"}\n\n"),
							},
						)
						if rec.Code != http.StatusOK || strings.Count(rec.Body.String(), "event: error") != 1 {
							t.Fatalf("committed stream status=%d body=%q", rec.Code, rec.Body)
						}
					} else {
						h.WriteErrorResponse(ctx, msg)
						if rec.Code != status || rec.Header().Get("Retry-After") != tc.wantRetry ||
							rec.Header().Get("X-Request-Id") != "fixture-id" || rec.Header().Get("Set-Cookie") != "" {
							t.Fatalf("status=%d headers=%v", rec.Code, rec.Header())
						}
						if tc.wantText != "" && gjson.Get(
							rec.Body.String(), "error.provider_detail",
						).String() != "synthetic" {
							t.Fatalf("upstream error fields changed: %s", rec.Body)
						}
					}
					body := rec.Body.String()
					if got := strings.Contains(body, " (retry after "); got != (tc.wantSuffix != "") ||
						(tc.wantSuffix != "" && !strings.Contains(body, tc.wantSuffix)) ||
						strings.Contains(body, " (reset after ") ||
						(tc.wantText != "" && !strings.Contains(body, tc.wantText)) {
						t.Fatalf(
							"stream=%t retry suffix=%q preserved text=%q body=%q", stream, tc.wantSuffix, tc.wantText,
							body,
						)
					}
				}
			},
		)
	}
}

func TestPublicClaudeUsageOnlyDeltaAndWireErrorNeverSucceed(t *testing.T) {
	h := NewCodeAPIHandler(handlers.NewBaseAPIHandlers(&config.SDKConfig{}, nil))
	for _, tc := range []struct{ name, frame, wantError string }{
		{
			"usage delta",
			"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":null}," +
				"\"usage\":{\"output_tokens\":3}}\n\n",
			"before message_stop",
		},
		{
			"wire error",
			"event: error\ndata: {\"type\":\"error\",\"error\":{\"message\":\"synthetic upstream refusal\"}}\n\n",
			"synthetic upstream refusal",
		},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				rec := httptest.NewRecorder()
				ctx, _ := gin.CreateTestContext(rec)
				ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
				data := make(chan coreexecutor.StreamChunk, 1)
				var termAck, canceled error
				data <- coreexecutor.StreamChunk{Terminal: true, Acknowledge: func(err error) { termAck = err }}
				close(data)
				h.forwardClaudeStreamChunksWithLifecycle(
					ctx, rec, func(err error) { canceled = err }, data, nil, newClaudeStreamLifecycle(), nil, 0,
					coreexecutor.StreamChunk{Payload: []byte(tc.frame)},
				)
				if termAck == nil || canceled == nil || !strings.Contains(
					termAck.Error(), tc.wantError,
				) || !strings.Contains(canceled.Error(), tc.wantError) ||
					strings.Count(rec.Body.String(), "event: error") != 1 || strings.Contains(
					rec.Body.String(), "event: message_stop",
				) {
					t.Fatalf("terminal ack=%v cancel=%v output=%s", termAck, canceled, rec.Body)
				}
			},
		)
	}
}

func TestPublicClaudeBodyLimitReturns413(t *testing.T) {
	h := NewCodeAPIHandler(handlers.NewBaseAPIHandlers(&config.SDKConfig{}, nil))
	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(rec)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"fixture"}`))
	ctx.Set(handlers.MaxRequestBodyBytesContextKey, int64(8))
	h.ClaudeMessages(ctx)
	if rec.Code != http.StatusRequestEntityTooLarge || gjson.Get(
		rec.Body.String(), "error.type",
	).String() != "request_too_large" {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body)
	}
}
