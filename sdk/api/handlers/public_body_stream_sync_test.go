package handlers

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/clienterror"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	coreexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	sdkconfig "github.com/Pyrokine/CLIProxyAPI/v6/sdk/config"
	"github.com/gin-gonic/gin"
)

func TestPublicRequestBodyLimitAndCancellation(t *testing.T) {
	for _, test := range []struct {
		name, encoding string
		body           []byte
		limit          int64
		configured     int64
		cancel         bool
		wantStatus     int
		wantLimit      int64
	}{
		{
			name: "raw shorter configured limit", body: []byte("12345"), limit: 8, configured: 4, wantStatus: 413,
			wantLimit: 4,
		},
		{
			name: "configuration cannot raise limit", body: []byte("12345"), limit: 4, configured: 8, wantStatus: 413,
			wantLimit: 4,
		},
		{
			name: "gzip decoded body", encoding: "gzip", body: gzipBytes(t, bytes.Repeat([]byte{'x'}, 128)), limit: 64,
			wantStatus: 413, wantLimit: 64,
		},
		{
			name: "zstd decoded body", encoding: "zstd", body: zstdBytes(t, bytes.Repeat([]byte{'x'}, 2048)), limit: 64,
			wantStatus: 413, wantLimit: 64,
		},
		{name: "valid tiny zstd", encoding: "zstd", body: zstdBytes(t, []byte("valid")), limit: 64, wantStatus: 200},
		{name: "unsupported encoding", encoding: "unsupported", body: []byte("body"), limit: 64, wantStatus: 400},
		{
			name: "canceled", encoding: "gzip", body: []byte("unused"), limit: 64, cancel: true,
			wantStatus: clienterror.StatusClientClosedRequest,
		},
	} {
		t.Run(
			test.name, func(t *testing.T) {
				c, _ := gin.CreateTestContext(httptest.NewRecorder())
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if test.cancel {
					cancel()
				}
				c.Request = httptest.NewRequestWithContext(
					ctx, http.MethodPost, "/v1/responses", bytes.NewReader(test.body),
				)
				c.Request.Header.Set("Content-Encoding", test.encoding)
				c.Set(MaxRequestBodyBytesContextKey, test.configured)
				body, err := ReadRequestBodyWithLimit(c, test.limit)
				if test.wantStatus == http.StatusOK {
					if err != nil || string(body) != "valid" || c.Request.Header.Get("Content-Encoding") != "" ||
						c.Request.ContentLength != 5 {
						t.Fatalf("decoded body = %q, length = %d, error = %v", body, c.Request.ContentLength, err)
					}
					return
				}
				if err == nil || RequestBodyErrorStatus(err) != test.wantStatus || len(body) != 0 ||
					c.Request.Header.Get("Content-Encoding") != test.encoding {
					t.Fatalf(
						"decoded body = %q, encoding = %q, status = %d, error = %v", body,
						c.Request.Header.Get("Content-Encoding"), RequestBodyErrorStatus(err), err,
					)
				}
				var maxBytes *http.MaxBytesError
				if test.wantLimit != 0 && (!errors.As(err, &maxBytes) || maxBytes.Limit != test.wantLimit) {
					t.Fatalf("error = %v, want MaxBytesError with limit %d", err, test.wantLimit)
				}
			},
		)
	}
}

func TestPublicErrorTrustedRetryAfterWinsWithPassthrough(t *testing.T) {
	h := NewBaseAPIHandlers(&sdkconfig.SDKConfig{PassthroughHeaders: true}, nil)
	for _, direct := range []bool{false, true} {
		t.Run(
			fmt.Sprintf("direct=%t", direct), func(t *testing.T) {
				rec := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(rec)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
				upstream := fmt.Errorf(
					"wrapped: %w", coreauth.NewHomeConcurrencyBusyError("synthetic busy", 1500*time.Millisecond),
				)
				msg := &ErrorMessage{
					StatusCode: http.StatusTooManyRequests, Error: upstream, DirectResponse: direct,
					Body: []byte(`{"error":"synthetic busy"}`), Headers: http.Header{"Retry-After": {"999"}},
					Addon: http.Header{
						"Retry-After": {"999"}, "Retry-After-Ms": {"999000"}, "X-Request-Id": {"synthetic-id"},
						"Set-Cookie": {"fixture=private"},
					},
				}
				if err := h.WriteErrorResponseWithError(c, msg); err != nil {
					t.Fatal(err)
				}
				if got := rec.Header().Values("Retry-After"); len(got) != 1 || got[0] != "2" ||
					rec.Header().
						Get("X-Request-Id") !=
						"synthetic-id" || rec.Header().Get("Retry-After-Ms") != "" || rec.Header().Get("Set-Cookie") != "" || rec.Code != 429 {
					t.Fatalf("status = %d, headers = %v", rec.Code, rec.Header())
				}
			},
		)
	}
}

func TestPublicStreamCancellationAcknowledgesBufferedFailure(t *testing.T) {
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	ctx, cancelRequest := context.WithCancelCause(t.Context())
	c.Request = httptest.NewRequestWithContext(ctx, http.MethodGet, "/", nil)
	upstream := errors.New("synthetic upstream rejection")
	gone := errors.New("synthetic client disconnect")
	var acknowledged, canceledWith error
	acks := 0
	errs := make(chan *ErrorMessage, 2)
	errs <- nil
	errs <- &ErrorMessage{Error: upstream, Acknowledge: func(err error) { acks++; acknowledged = err }}
	close(errs)
	cancelRequest(gone)
	NewBaseAPIHandlers(nil, nil).ForwardStreamChunks(
		c, rec, func(err error) { canceledWith = err },
		make(chan coreexecutor.StreamChunk), errs, StreamChunkForwardOptions{
			WriteTerminalError: func(*ErrorMessage) error { t.Fatal("wrote to disconnected client"); return nil },
		},
	)
	if acks != 1 || !errors.Is(acknowledged, gone) || !errors.Is(canceledWith, upstream) || !errors.Is(
		canceledWith, gone,
	) {
		t.Fatalf("acks = %d, ack = %v, cancel = %v", acks, acknowledged, canceledWith)
	}
}

func TestPublicStreamChunkFailureKeepsStatusAndAck(t *testing.T) {
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
	upstream := &coreauth.Error{HTTPStatus: http.StatusConflict, Message: "synthetic conflict"}
	var delivered bool
	var canceledWith error
	NewBaseAPIHandlers(nil, nil).ForwardStreamChunks(
		c, rec, func(err error) { canceledWith = err }, nil, nil,
		StreamChunkForwardOptions{
			WriteTerminalError: func(msg *ErrorMessage) error {
				if msg.StatusCode != http.StatusConflict || !errors.Is(msg.Error, upstream) {
					t.Errorf("actual error replaced: %v", msg)
				}
				_, err := c.Writer.Write([]byte(msg.Error.Error()))
				return err
			},
		},
		coreexecutor.StreamChunk{Err: upstream, Acknowledge: func(err error) { delivered = err == nil && rec.Flushed }},
	)
	if rec.Code != http.StatusConflict || !strings.Contains(
		rec.Body.String(), "synthetic conflict",
	) || !delivered || !errors.Is(canceledWith, upstream) {
		t.Fatalf("status=%d body=%q delivered=%t cancel=%v", rec.Code, rec.Body.String(), delivered, canceledWith)
	}

	writeErr := errors.New("synthetic downstream write failure")
	var ackErr error
	NewBaseAPIHandlers(nil, nil).ForwardStreamChunks(
		c, rec, func(err error) { canceledWith = err }, nil, nil,
		StreamChunkForwardOptions{WriteTerminalError: func(*ErrorMessage) error { return writeErr }},
		coreexecutor.StreamChunk{Err: upstream, Acknowledge: func(err error) { ackErr = err }},
	)
	if !errors.Is(ackErr, writeErr) || !errors.Is(canceledWith, upstream) || !errors.Is(canceledWith, writeErr) {
		t.Fatalf("ack = %v, cancellation outcome = %v", ackErr, canceledWith)
	}
}
