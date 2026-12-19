package executor

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	core "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
)

func TestGoogleRuntimeStructuredRetryAliases(t *testing.T) {
	for _, tc := range []struct {
		name, details string
		want          time.Duration
		found         bool
	}{
		{
			"canonical", `{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"0.2s","retry_delay":"1s"}`,
			200 * time.Millisecond, true,
		},
		{
			"empty canonical",
			`{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"","retry_delay":"0.2s"}`,
			200 * time.Millisecond, true,
		},
		{
			"invalid canonical",
			`{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"invalid","retry_delay":"0.2s"}`,
			200 * time.Millisecond, true,
		},
		{
			"null canonical",
			`{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":null,"retry_delay":"0s"}`, 0, true,
		},
		{
			"zero canonical",
			`{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"0s","retry_delay":"3s"}`, 0, true,
		},
		{
			"quota alias",
			`{"@type":"type.googleapis.com/google.rpc.ErrorInfo",` +
				`"metadata":{"quotaResetDelay":false,"quota_reset_delay":"4s"}}`,
			4 * time.Second, true,
		},
		{"negative", `{"@type":"type.googleapis.com/google.rpc.RetryInfo","retry_delay":"-1s"}`, 0, false},
		{
			"overflow", `{"@type":"type.googleapis.com/google.rpc.RetryInfo","retry_delay":"9223372036854775807s"}`, 0,
			false,
		},
		{"wrong type", `{"@type":"other.RetryInfo","retry_delay":"1s"}`, 0, false},
		{"numeric duration", `{"@type":"type.googleapis.com/google.rpc.RetryInfo","retry_delay":1}`, 0, false},
	} {
		for _, envelope := range []string{"error", "response", "flat", "array"} {
			t.Run(
				tc.name+"/"+envelope, func(t *testing.T) {
					rpc := `{"code":429,"status":"RESOURCE_EXHAUSTED","details":[` + tc.details + `]}`
					body := `{"error":` + rpc + `}`
					switch envelope {
					case "response":
						body = `{"response":` + body + `}`
					case "flat":
						body = rpc
					case "array":
						body = `[null,{"error":{"code":0}},{"response":` + body + `}]`
					}
					got := parseGeminiStructuredRetryDelay([]byte(body))
					if (got != nil) != tc.found || got != nil && *got != tc.want {
						t.Fatalf("delay=%v, want found=%t duration=%v", got, tc.found, tc.want)
					}
				},
			)
		}
	}
}

func TestGoogleRuntimeRetryPreservesOriginalTailAndHardQuota(t *testing.T) {
	const transient = `{"error":{"status":"RESOURCE_EXHAUSTED","details":[` +
		`{"@type":"type.googleapis.com/google.rpc.RetryInfo","retry_delay":"0.1s"}]}}`
	for _, tc := range []struct {
		name, body string
		header     string
		retry      bool
	}{
		{"snake delay", transient, "", true},
		{"header wait wins", transient, "3", false},
		{"truncated following element", `[` + transient + `,{"error":{"details":[{"retry_delay":"`, "", false},
		{"truncated long delay", `[` + transient + `,{"error":{"details":[{"quota_reset_delay":"300s"`, "", false},
		{
			"typed hard quota", strings.Replace(
				transient, `"details":[`,
				`"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED"},`, 1,
			), "", false,
		},
		{
			"flat daily metric",
			`{"status":"RESOURCE_EXHAUSTED","details":[` +
				`{"@type":"type.googleapis.com/google.rpc.ErrorInfo","metadata":{"quotaMetric":"RequestsPerDay"}},` +
				`{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"0.1s"}]}`,
			"", false,
		},
		{
			"per minute capacity",
			`{"status":"RESOURCE_EXHAUSTED","details":[` +
				`{"@type":"type.googleapis.com/google.rpc.ErrorInfo",` +
				`"metadata":{"quota_limit":"RequestsPerMinute","domain":"daily-cloudcode-pa.googleapis.com"}},` +
				`{"@type":"type.googleapis.com/google.rpc.RetryInfo","retry_delay":"0.1s"}]}`,
			"", true,
		},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				synctest.Test(
					t, func(t *testing.T) {
						headers := make(http.Header)
						if tc.header != "" {
							headers.Set("Retry-After", tc.header)
						}
						start := time.Now()
						got := (&AntigravityExecutor{}).classifyErrorForRetry(
							context.Background(), 429, []byte(tc.body), false, 2, 0, "synthetic-model",
							"https://synthetic.invalid", []string{"https://synthetic.invalid"}, 0, headers,
						)
						if (got == antigravityRetryNextAttempt) != tc.retry {
							t.Fatalf("retry outcome=%d, want retry=%t", got, tc.retry)
						}
						wantWait := time.Duration(0)
						if tc.retry {
							wantWait = 100 * time.Millisecond
						}
						if time.Since(start) != wantWait {
							t.Fatalf("wait=%v, want %v", time.Since(start), wantWait)
						}
						if incompleteGoogleRPC([]byte(tc.body)) {
							failure := buildStatusError(429, []byte(tc.body), headers)
							disposition := failure.(core.ExecutionDispositionError).ExecutionDisposition()
							if disposition.RetryDirective != core.RetryDirectiveNoRetry ||
								disposition.Outcome != core.ExecutionOutcomeUnknown || failure.Error() != tc.body {
								t.Fatalf(
									"incomplete tail granted a retry or lost the original error: %v, %v", failure,
									disposition,
								)
							}
						}
					},
				)
			},
		)
	}
}

func TestGoogleRuntimeHardQuotaMarkerKeepsHTTPContract(t *testing.T) {
	for _, tc := range []struct {
		name, detail string
		status       int
		quota        bool
	}{
		{"quota reason", `{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED"}`, 429, true},
		{
			"daily metric",
			`{"@type":"type.googleapis.com/google.rpc.ErrorInfo","metadata":{"quotaMetric":"RequestsPerDay"}}`, 429,
			true,
		},
		{
			"rate limit", `{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"RATE_LIMIT_EXCEEDED"}`, 429,
			false,
		},
		{
			"minute metric",
			`{"@type":"type.googleapis.com/google.rpc.ErrorInfo","metadata":{"quota_limit":"RequestsPerMinute"}}`, 429,
			false,
		},
		{"wrong status", `{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED"}`, 503, false},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				body := []byte(`{"error":{"status":"RESOURCE_EXHAUSTED","details":[` + tc.detail +
					`,{"@type":"type.googleapis.com/google.rpc.RetryInfo","retry_delay":"2s"}]}}`)
				err := buildStatusError(tc.status, body, http.Header{"Retry-After": {"7"}})
				marker, marked := errors.AsType[interface {
					error
					IsAntigravityQuotaExhausted() bool
				}](err)
				if marked != (tc.status == http.StatusTooManyRequests) ||
					marked && marker.IsAntigravityQuotaExhausted() != tc.quota ||
					testExecutorStatusCode(err) != tc.status || err.Error() != string(body) {
					t.Fatalf("quota=%t status=%d error=%v", marked, testExecutorStatusCode(err), err)
				}
				timed, ok := errors.AsType[interface {
					error
					RetryAfter() *time.Duration
				}](err)
				if !ok || timed.RetryAfter() == nil || *timed.RetryAfter() != 7*time.Second {
					t.Fatalf("quota classification lost Retry-After: %v", err)
				}
				disposition := err.(core.ExecutionDispositionError).ExecutionDisposition()
				if disposition.DispatchPhase != core.DispatchPhaseResponseStarted {
					t.Fatalf("quota classification changed the response phase: %v", disposition)
				}
			},
		)
	}
}

func TestGoogleRuntimeCapacityEnvelopeKeepsRequestScope(t *testing.T) {
	body := []byte(`[{"error":null},{"response":{"error":{"code":429,"details":[` +
		`{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"MODEL_CAPACITY_EXHAUSTED"},` +
		`{"@type":"type.googleapis.com/google.rpc.RetryInfo","retry_delay":"2s"}]}}}]`)
	err := newGeminiStatusErr(http.StatusTooManyRequests, body)
	if !err.requestScoped || err.RetryAfter() == nil ||
		*err.RetryAfter() != 2*time.Second || err.Error() != string(body) {
		t.Fatalf("capacity scope/body/delay changed: %#v", err)
	}
}
