package usage

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/logging"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	"github.com/gin-gonic/gin"
)

type logicalCapture struct{ usagePluginFunc }

func (logicalCapture) LogicalRequestUsage() {}

func TestDiagnosisWebsocketTurnExcludesConnectionAge(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	timeline := logging.NewRequestTimeline()
	opened := time.Now().Add(-time.Hour).UTC()
	timeline.Add("request.received", "captured_at="+opened.Format(time.RFC3339Nano))
	c.Set(logging.RequestTimelineGinKey, timeline)
	ctx := util.WithGinContext(t.Context(), c)
	http := RequestTrackerFromContext(WithRequestTracker(ctx, "m", true))
	if !http.start.Equal(opened) || !http.diagnosis.ReceivedAt.Equal(opened) {
		t.Fatalf("request time=%v, want %v", http.start, opened)
	}
	turn := RequestTrackerFromContext(WithRequestTracker(executor.WithDownstreamWebsocket(ctx), "m", true))
	if !turn.diagnosis.ReceivedAt.IsZero() || !turn.start.After(opened) {
		t.Fatalf("new turn reused the upgrade request timestamp: %v", turn.start)
	}
}

func TestDiagnosisRetryDoesNotCountTwice(t *testing.T) {
	var requests, attempts []Record
	manager := NewManager(8)
	manager.Register(logicalCapture{func(_ context.Context, r Record) { requests = append(requests, r) }})
	manager.Register(usagePluginFunc(func(_ context.Context, r Record) { attempts = append(attempts, r) }))
	outcome := logging.NewRequestOutcomeState()
	ctx := WithRequestTracker(logging.WithRequestOutcomeState(WithManager(t.Context(), manager), outcome), "m", true)
	tracker := RequestTrackerFromContext(ctx)
	tracker.ObserveRoute(executor.RouteTraceEvent{Action: "attempt.execute_started"})
	wait := 2 * time.Second
	failure := FailureSummary{Category: "rate_limited", StatusCode: 429, Stage: "response"}
	failure.SetRetryAfter(&wait, time.Now())
	first := &RequestDiagnosis{FailureSummary: failure}
	first.AppendAttempt(RequestAttempt{Provider: "alpha", Outcome: "failed", FailureSummary: failure})
	failed := Record{Model: "m", Failed: true, Fail: Failure{Body: "sensitive"}, Diagnosis: first}
	if err := PublishRecord(ctx, failed); err != nil {
		t.Fatal(err)
	}
	*first.Attempts[0].RetryAfterMs = 7
	tracker.ObserveRoute(executor.RouteTraceEvent{Action: "attempt.execute_started"})
	last := &RequestDiagnosis{Attempts: []RequestAttempt{{Provider: "beta", Outcome: "completed"}}}
	success := Record{Model: "m", Completed: true, Detail: Detail{TotalTokens: 3}, Diagnosis: last}
	if err := PublishRecord(ctx, success); err != nil {
		t.Fatal(err)
	}
	tracker.Finish(ctx, FailureSummary{})
	tracker.Finish(ctx, FailureSummary{Category: "unknown"})
	manager.Stop()
	if len(attempts) != 2 || !attempts[0].Failed || attempts[1].Failed ||
		len(requests) != 1 || outcome.Snapshot().Failed {
		t.Fatalf("attempts=%d logical=%d outcome=%+v", len(attempts), len(requests), outcome.Snapshot())
	}
	got := requests[0]
	if got.Failed || !got.Completed || got.Detail.TotalTokens != 3 ||
		got.Diagnosis.Category != "" || len(got.Diagnosis.Attempts) != 2 {
		t.Fatalf("result=%+v", got.Diagnosis)
	}
	parts := got.Diagnosis.Attempts
	if parts[0].Provider != "alpha" || parts[0].RetryAfterMs == nil ||
		*parts[0].RetryAfterMs != 2000 || parts[1].Provider != "beta" {
		t.Fatalf("attempt order or values changed: %+v", parts)
	}
}

func TestDiagnosisDeferredRetry(t *testing.T) {
	for _, delivery := range []error{nil, context.Canceled, errors.New("sensitive delivery message")} {
		var requests, attempts []Record
		manager := NewManager(8)
		manager.Register(logicalCapture{func(_ context.Context, r Record) { requests = append(requests, r) }})
		manager.Register(usagePluginFunc(func(_ context.Context, r Record) { attempts = append(attempts, r) }))
		deferred := NewDeferredRecord()
		ctx := WithRequestTracker(WithDeferredRecord(WithManager(t.Context(), manager), deferred), "m", false)
		tracker := RequestTrackerFromContext(ctx)
		tracker.ObserveRoute(executor.RouteTraceEvent{Action: "attempt.execute_started"})
		first := &RequestDiagnosis{Attempts: []RequestAttempt{{Provider: "alpha", Outcome: "failed"}}}
		first.Attempts[0].StatusCode = 429
		if err := PublishRecord(ctx, Record{Model: "m", Failed: true, Diagnosis: first}); err != nil {
			t.Fatal(err)
		}
		tracker.ObserveRoute(executor.RouteTraceEvent{Action: "attempt.execute_retried"})
		last := &RequestDiagnosis{Attempts: []RequestAttempt{{Provider: "beta", Outcome: "completed"}}}
		record := Record{Model: "m", Completed: true, Diagnosis: last, Detail: Detail{TotalTokens: 7}}
		if !DeferRecord(ctx, record) {
			t.Fatal("missing pending delivery")
		}
		tracker.Finish(ctx, FailureSummary{})
		deferred.Complete(ctx, delivery)
		deferred.Complete(ctx, nil)
		manager.Stop()
		if len(requests) != 1 || len(attempts) != 2 || len(attempts[1].Diagnosis.Attempts) != 1 {
			t.Fatalf("attempts=%+v, logical=%+v", attempts, requests)
		}
		got := requests[0]
		if got.Failed != (delivery != nil) || got.Completed != (delivery == nil) || got.Fail.Body != "" ||
			got.Detail.TotalTokens != 7 || len(got.Diagnosis.Attempts) != 2 ||
			got.Diagnosis.Attempts[0].StatusCode != 429 || got.Diagnosis.Attempts[1].Provider != "beta" ||
			delivery != nil && got.Diagnosis.Stage != "delivery" {
			t.Fatalf("unexpected record after delivery: %+v", got)
		}
	}
}

func TestDiagnosisNestedExecutionAndIndependentMetering(t *testing.T) {
	var records []Record
	manager := NewManager(4)
	manager.Register(logicalCapture{func(_ context.Context, r Record) { records = append(records, r) }})
	outcome := logging.NewRequestOutcomeState()
	ctx := logging.WithRequestOutcomeState(WithManager(t.Context(), manager), outcome)
	ctx = WithRequestTracker(WithExecutionID(ctx, "parent"), "m", false)
	tracker := RequestTrackerFromContext(ctx)
	if RequestTrackerFromContext(WithExecutionID(ctx, "child")) != nil ||
		RequestTrackerFromContext(WithoutDeferredRecord(ctx)) != nil ||
		RequestTrackerFromContext(WithExecutionID(ctx, "parent")) != tracker {
		t.Fatal("execution isolation changed the parent tracker")
	}
	for _, provider := range []string{"alpha", "beta"} {
		tracker.ObserveRoute(executor.RouteTraceEvent{Action: "attempt.execute_started", Provider: provider})
		failed := provider == "alpha"
		d := &RequestDiagnosis{Attempts: []RequestAttempt{{Provider: provider}}}
		record := Record{
			Provider: provider, Failed: failed, Completed: !failed, Diagnosis: d,
			ReservationID: provider, Detail: Detail{TotalTokens: 3},
		}
		if err := PublishRecord(ctx, record); err != nil {
			t.Fatal(err)
		}
	}
	tracker.Finish(ctx, FailureSummary{})
	manager.Stop()
	if len(records) != 2 || records[0].Provider != "alpha" || records[0].Detail.TotalTokens != 3 ||
		records[0].ReservationID != "alpha" || records[1].Provider != "beta" || records[1].Detail.TotalTokens != 3 ||
		records[1].ReservationID != "beta" || outcome.Snapshot().Failed {
		t.Fatalf("accounting records=%+v, final outcome=%+v", records, outcome.Snapshot())
	}
}

func TestDiagnosisDoesNotStoreArbitraryFailureData(t *testing.T) {
	d := &RequestDiagnosis{Stage: "private", Category: "private", StatusCode: 999, NotDispatched: true}
	for i := range maxDiagnosisAttempts + 2 {
		d.AppendAttempt(
			RequestAttempt{
				Provider: "Bearer private", Model: "secret/private", Transport: "private", Outcome: "private",
				UpstreamURL:       "https://user:private@host.example/path?foo=private#private",
				ResponseURL:       "file:///private",
				ResponseURLSource: "private",
				StatusCode:        100 + i, RetryAfterMs: new(int64(-1)),
			},
		)
	}
	d.Attempts[0].Provider = "sk-privateabcdefghijkl"
	d.Attempts[0].ResponseURL = "https://service.invalid/api-keys/private"
	d.Attempts[0].ResponseURLSource = "http_response_request_url"
	d.Attempts[1].UpstreamURL = "https://service.invalid/%74oken/private"
	d.Attempts[2].ResponseURL = "wss://service.invalid/chat?query=private"
	d.Attempts[2].ResponseURLSource = "ws_connection_handshake_url"
	got := CloneDiagnosis(d)
	if got.Attempts[0].ResponseURLSource != "" || got.Attempts[2].ResponseURLSource != "ws_connection_handshake_url" {
		t.Fatalf("unexpected response source: %+v", got.Attempts[:3])
	}
	data, err := json.Marshal(got)
	if err != nil || strings.Contains(string(data), "private") || got.NotDispatched || got.StatusCode != 0 ||
		got.Omitted != 2 || len(got.Attempts) != maxDiagnosisAttempts ||
		got.Attempts[0].StatusCode != 102 || got.Attempts[0].RetryAfterMs != nil {
		t.Fatalf("unexpected projection: %s (%v)", data, err)
	}
	for _, item := range []struct {
		err      error
		category string
	}{
		{context.Canceled, "canceled"}, {context.DeadlineExceeded, "timeout"}, {io.ErrUnexpectedEOF, "read_error"},
		{io.EOF, "missing_terminal"}, {errors.New("fake 429; Retry-After: 30"), "unknown"},
	} {
		if category := FailureCategory(item.err, 0); category != item.category {
			t.Fatalf("category=%q, want %q", category, item.category)
		}
	}
}
