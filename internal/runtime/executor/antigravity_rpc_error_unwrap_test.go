package executor

import (
	"errors"
	"net/http"
	"testing"
	"time"
)

func TestAntigravityRPCErrorArraySurvivesSSEAssembly(t *testing.T) {
	var assembler antigravityStreamPayloadAssembler
	payload, err := assembler.appendLine(
		[]byte(`data: [{"response":{"error":{"code":8,"message":"synthetic limit"}}}]`),
	)
	if err != nil || len(payload) == 0 {
		t.Fatalf("failed to assemble error frame: %q, %v", payload, err)
	}
	err, failed := antigravityStreamPayloadError(nil, payload, http.Header{"Retry-After": {"3"}})
	var status interface {
		StatusCode() int
		RetryAfter() *time.Duration
	}
	if !failed || !errors.As(err, &status) || status.StatusCode() != http.StatusTooManyRequests ||
		status.RetryAfter() == nil || *status.RetryAfter() != 3*time.Second {
		t.Fatalf("lost RPC code or retry detail: %v", err)
	}
	if err, failed := antigravityStreamPayloadError(
		nil, []byte(`{"error":{},"response":`+
			`{"candidates":[{"finishReason":"STOP"}]}}`), nil,
	); failed ||
		err != nil {
		t.Fatalf("empty error object masked a response: %v", err)
	}
}
