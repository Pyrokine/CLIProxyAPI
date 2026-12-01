package logging

import (
	"bytes"
	"errors"
	"net/http"
	"strings"
	"testing"
)

func TestResponseLogCaptureKeepsDeferredResponsesInTheirAttempts(t *testing.T) {
	ctx := StartResponseLogCapture(t.Context(), true)
	capture := ResponseLogCaptureFromContext(ctx)
	first := WithResponseLogAttempt(ctx)
	second := WithResponseLogAttempt(ctx)
	capture.BeginDeferredAttempt(first, 1)
	capture.RecordDeferredResponse(first, http.StatusTooManyRequests, "X-Case: first\n")
	capture.BeginDeferredAttempt(second, 2)
	capture.RecordDeferredResponse(second, http.StatusOK, "X-Case: second\n")
	capture.AppendDeferredResponse(second, []byte("second body"))
	capture.AppendDeferredResponse(first, []byte("first delayed body"))
	capture.RecordDiagnostic(errors.New("fixture read failure"))

	otherCtx := StartResponseLogCapture(first, true)
	other := ResponseLogCaptureFromContext(otherCtx)
	other.RecordDeferredResponse(otherCtx, http.StatusCreated, "")
	other.AppendDeferredResponse(otherCtx, []byte("independent body"))
	if output := other.Seal().DeferredResponses(); !bytes.Contains(output, []byte("independent body")) ||
		bytes.Contains(output, []byte("first delayed body")) {
		t.Fatalf("new request inherited old attempt: %s", output)
	}

	evidence := capture.Seal()
	capture.AppendDeferredResponse(first, []byte("bytes after seal"))
	capture.RecordDiagnostic(errors.New("diagnostic after seal"))
	before, after, found := strings.Cut(string(evidence.DeferredResponses()), "=== API RESPONSE 2 ===")
	if !found || !strings.Contains(before, "Status: 429") || !strings.Contains(before, "first delayed body") ||
		strings.Contains(before, "second body") || !strings.Contains(after, "Status: 200") ||
		!strings.Contains(after, "second body") || strings.Contains(after, "first delayed body") ||
		strings.Contains(before, "bytes after seal") || len(evidence.Diagnostics) != 1 {
		t.Fatalf("attempt evidence crossed a boundary: %s", evidence.DeferredResponses())
	}
	if abandoned := capture.Seal(); abandoned.HasDeferredResponses() || len(abandoned.Diagnostics) != 0 {
		t.Fatal("sealed capture retained evidence or accepted a late writer")
	}
}

func TestResponseLogCaptureBoundsDeferredEvidence(t *testing.T) {
	ctx := StartResponseLogCapture(t.Context(), true)
	capture := ResponseLogCaptureFromContext(ctx)
	oversized := bytes.Repeat([]byte("x"), maxDeferredResponseBody+1)
	capture.BeginDeferredAttempt(ctx, 1)
	capture.RecordDeferredResponse(ctx, http.StatusBadGateway, strings.Repeat("h", maxDeferredResponseHeaders+1))
	capture.AppendDeferredResponse(ctx, []byte("discarded partial body"))
	capture.AppendDeferredResponse(ctx, oversized)
	for index := 2; index <= maxDeferredResponseAttempts+1; index++ {
		capture.BeginDeferredAttempt(ctx, index)
		capture.RecordDeferredResponse(ctx, http.StatusBadGateway, "")
		capture.AppendDeferredResponse(ctx, oversized[:maxDeferredResponseBody])
	}
	output := capture.Seal().DeferredResponses()
	if len(output) > maxDeferredResponseTotal+4096 || bytes.Contains(output, []byte("discarded partial body")) ||
		!bytes.Contains(output, []byte("response headers omitted")) || !bytes.Contains(
		output, []byte("response body omitted"),
	) ||
		!bytes.Contains(output, []byte("additional upstream responses omitted")) {
		t.Fatalf("invalid bounded capture: %d bytes", len(output))
	}
}
