package executor

import (
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
)

type executionErrorTestCause struct {
	retryAfter time.Duration
	headers    http.Header
}

func (e *executionErrorTestCause) Error() string {
	return "response read failed"
}

func (e *executionErrorTestCause) StatusCode() int {
	return http.StatusTooManyRequests
}

func (e *executionErrorTestCause) RetryAfter() *time.Duration {
	retryAfter := e.retryAfter
	return &retryAfter
}

func (e *executionErrorTestCause) Headers() http.Header {
	return e.headers
}

func (e *executionErrorTestCause) ExecutionDisposition() cliproxyexecutor.ExecutionDisposition {
	return cliproxyexecutor.ExecutionDisposition{
		DispatchPhase:  cliproxyexecutor.DispatchPhaseMaybeSent,
		Outcome:        cliproxyexecutor.ExecutionOutcomeRejectedBeforeProcessing,
		RetryDirective: cliproxyexecutor.RetryDirectiveRetryAfter,
		EffectScope:    cliproxyexecutor.StateEffectScopeQuotaFamily,
		EffectKey:      "shared-family",
	}
}

func TestParseRetryAfterHeader(t *testing.T) {
	now := time.Date(2026, time.September, 7, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name    string
		value   string
		want    time.Duration
		wantNil bool
	}{
		{name: "delta seconds", value: "120", want: 2 * time.Minute},
		{name: "http date", value: now.Add(90 * time.Second).Format(http.TimeFormat), want: 90 * time.Second},
		{name: "negative", value: "-1", wantNil: true},
		{name: "zero delay", value: "0"},
		{name: "current date", value: now.Format(http.TimeFormat)},
		{name: "past date", value: now.Add(-time.Second).Format(http.TimeFormat)},
		{name: "invalid", value: "tomorrow", wantNil: true},
		{name: "empty", value: "", wantNil: true},
	}

	for _, tc := range cases {
		t.Run(
			tc.name, func(t *testing.T) {
				headers := http.Header{}
				if tc.value != "" {
					headers.Set("Retry-After", tc.value)
				}
				got := parseRetryAfterHeader(headers, now)
				if tc.wantNil {
					if got != nil {
						t.Fatalf("parseRetryAfterHeader() = %v, want nil", *got)
					}
					return
				}
				if got == nil || *got != tc.want {
					t.Fatalf("parseRetryAfterHeader() = %v, want %v", got, tc.want)
				}
			},
		)
	}
}

func TestParseRetryAfterHeaderOriginalCompatibleValues(t *testing.T) {
	now := time.Date(2026, time.September, 3, 12, 0, 0, 0, time.UTC)
	for _, test := range []struct {
		name, value string
		want        time.Duration
	}{
		{"delta seconds header", "17", 17 * time.Second},
		{"http date header", now.Add(23 * time.Second).Format(http.TimeFormat), 23 * time.Second},
	} {
		t.Run(
			test.name, func(t *testing.T) {
				got := parseRetryAfterHeader(http.Header{"Retry-After": {test.value}}, now)
				if got == nil || *got != test.want {
					t.Fatalf("retry-after = %v, want %s", got, test.want)
				}
			},
		)
	}
}

func TestResponseStartedErrorPreservesTypedSemantics(t *testing.T) {
	cause := &executionErrorTestCause{
		retryAfter: 3 * time.Second,
		headers:    http.Header{"Retry-After": []string{"3"}},
	}
	wrapped := markResponseStarted(cause)
	if !errors.Is(wrapped, cause) {
		t.Fatalf("wrapped error does not preserve cause: %v", wrapped)
	}

	statusProvider, ok := wrapped.(interface{ StatusCode() int })
	if !ok || statusProvider.StatusCode() != http.StatusTooManyRequests {
		t.Fatalf("status provider = %#v", statusProvider)
	}
	retryProvider, ok := wrapped.(interface{ RetryAfter() *time.Duration })
	if !ok || retryProvider.RetryAfter() == nil || *retryProvider.RetryAfter() != 3*time.Second {
		t.Fatalf("retry provider = %#v", retryProvider)
	}
	headerProvider, ok := wrapped.(interface{ Headers() http.Header })
	if !ok {
		t.Fatalf("wrapped error has no headers: %T", wrapped)
	}
	headers := headerProvider.Headers()
	headers.Set("Retry-After", "changed")
	if got := headerProvider.Headers().Get("Retry-After"); got != "3" {
		t.Fatalf("headers were not cloned, got %q", got)
	}

	// The wrapper itself must expose the protocol; errors.As would also match an unwrapped cause.
	// noinspection GoTypeAssertionOnErrors
	dispositionProvider, ok := wrapped.(cliproxyexecutor.ExecutionDispositionError)
	if !ok {
		t.Fatalf("wrapped error has no execution disposition: %T", wrapped)
	}
	disposition := dispositionProvider.ExecutionDisposition()
	if disposition.DispatchPhase != cliproxyexecutor.DispatchPhaseResponseStarted ||
		disposition.Outcome != cliproxyexecutor.ExecutionOutcomeRejectedBeforeProcessing ||
		disposition.RetryDirective != cliproxyexecutor.RetryDirectiveRetryAfter ||
		disposition.EffectScope != cliproxyexecutor.StateEffectScopeQuotaFamily ||
		disposition.EffectKey != "shared-family" {
		t.Fatalf("execution disposition = %+v", disposition)
	}
}

func TestCodexCapacityErrorPreservesCauseAfterOutput(t *testing.T) {
	capacity := codexCapacityError{
		code:    http.StatusTooManyRequests,
		msg:     "model capacity",
		headers: http.Header{"X-Request-Id": {"fixture"}},
	}
	original := fmt.Errorf("reading upstream stream: %w", capacity)
	if err := codexStreamErrorAfterOutput(original, false); err != original {
		t.Fatalf("before output error = %v", err)
	}
	late := codexStreamErrorAfterOutput(original, true)
	if !errors.Is(late, original) || late.Error() != original.Error() {
		t.Fatalf("wrapped capacity error lost its cause: %v", late)
	}
	var marker interface{ IsModelCapacityError() bool }
	if !errors.As(late, &marker) || !marker.IsModelCapacityError() {
		t.Fatal("capacity marker missing after output")
	}
	result, ok := errors.AsType[codexAcceptedOutputError](late)
	if !ok || result.StatusCode() != http.StatusTooManyRequests || result.Headers().Get("X-Request-Id") != "fixture" {
		t.Fatalf("upstream response evidence lost: %v", late)
	}
	disposition := result.ExecutionDisposition()
	if disposition.RetryDirective != cliproxyexecutor.RetryDirectiveNoRetry ||
		disposition.Outcome != cliproxyexecutor.ExecutionOutcomeFailed ||
		disposition.EffectScope != cliproxyexecutor.StateEffectScopeExactModel {
		t.Fatalf("capacity error after output disposition = %+v", disposition)
	}
}

func TestStructuredContentPolicyErrorsRemainRequestScoped(t *testing.T) {
	body := []byte(`{"type":"error","error":{"code":"content_policy_violation","message":"request refused"}}`)
	headers := http.Header{"Retry-After": {"10"}}
	codexErr, ok := parseCodexEventError(body, headers)
	if !ok {
		t.Fatal("Codex error envelope was not recognized")
	}
	for _, err := range []error{newUpstreamStatusErr(http.StatusTooManyRequests, body, headers), codexErr} {
		var typed cliproxyexecutor.ExecutionDispositionError
		if !errors.As(err, &typed) {
			t.Fatalf("no disposition for %T", err)
		}
		if got := typed.ExecutionDisposition(); got.RetryDirective != cliproxyexecutor.RetryDirectiveNoRetry ||
			got.EffectScope != cliproxyexecutor.StateEffectScopeRequest {
			t.Fatalf("policy refusal disposition = %+v", got)
		}
	}
	late := codexStreamErrorAfterOutput(
		codexErr, true,
	).(cliproxyexecutor.ExecutionDispositionError).ExecutionDisposition()
	if late.Outcome != cliproxyexecutor.ExecutionOutcomeFailed ||
		late.RetryDirective != cliproxyexecutor.RetryDirectiveNoRetry {
		t.Fatalf("late policy refusal disposition = %+v", late)
	}
	for _, payload := range []string{
		`{"type":"response.metadata","error":{"code":"content_policy_violation"}}`,
		`{"type":"response.output_text.delta","delta":"content_policy_violation"}`,
		`{"response":{"error":false},"status":403}`,
	} {
		if _, ok := parseCodexEventError([]byte(payload), headers); ok {
			t.Fatalf("classified non-error frame: %s", payload)
		}
	}
}

func TestUpstreamStatusErrorUsesResponseHeaders(t *testing.T) {
	errStatus := newUpstreamStatusErr(
		http.StatusTooManyRequests,
		[]byte("rate limited"),
		http.Header{"Retry-After": []string{"2"}},
	)
	if errStatus.RetryAfter() == nil || *errStatus.RetryAfter() != 2*time.Second {
		t.Fatalf("retry after = %v", errStatus.RetryAfter())
	}
	disposition := errStatus.ExecutionDisposition()
	if disposition.DispatchPhase != cliproxyexecutor.DispatchPhaseResponseStarted ||
		disposition.Outcome != cliproxyexecutor.ExecutionOutcomeRejectedBeforeProcessing ||
		disposition.RetryDirective != cliproxyexecutor.RetryDirectiveRetryAfter ||
		disposition.EffectScope != cliproxyexecutor.StateEffectScopeQuotaFamily {
		t.Fatalf("execution disposition = %+v", disposition)
	}

	if markResponseStarted(nil) != nil {
		t.Fatal("markResponseStarted(nil) must return nil")
	}
}
