package executor

import (
	"errors"
	"net/http"
	"testing"
	"time"
)

func TestGoogleStreamDoneIsNotJSON(t *testing.T) {
	for _, line := range []string{"data: [DONE]", "[DONE]"} {
		var assembler antigravityStreamPayloadAssembler
		payload, err := assembler.appendLine([]byte(line))
		if err != nil || payload != nil || assembler.finish() != nil {
			t.Fatalf("unexpected payload or pending data for %q: %q, %v", line, payload, err)
		}
		if _, err := assembler.appendLine([]byte(`data: {"candidates":`)); err != nil {
			t.Fatal(err)
		}
		if _, err := assembler.appendLine([]byte(line)); err == nil {
			t.Fatalf("%q masked an incomplete JSON frame", line)
		}
	}
}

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
