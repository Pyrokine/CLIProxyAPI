package auth

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	coreusage "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/usage"
)

type diagnosisSink struct{ records []coreusage.Record }

func (*diagnosisSink) LogicalRequestUsage() {}
func (s *diagnosisSink) HandleUsage(_ context.Context, record coreusage.Record) {
	s.records = append(s.records, record)
}

func TestDiagnosisUnroutableAndStoppedWithoutRequestLog(t *testing.T) {
	for _, item := range []struct {
		name     string
		err      error
		status   int
		wait     int64
		category string
	}{
		{"no candidate", errors.New("message 429 private"), 0, -1, "no_route"},
		{"cooldown", NewModelCooldownError("m", "compat", 3*time.Second), 429, 3000, "cooldown"},
		{"blocked", context.Canceled, 0, -1, "canceled"},
	} {
		t.Run(
			item.name, func(t *testing.T) {
				manager := coreusage.NewManager(4)
				sink := &diagnosisSink{}
				manager.Register(sink)
				ctx := coreusage.WithRequestTracker(coreusage.WithManager(t.Context(), manager), "m", false)
				meta := map[string]any{}
				BindRequestTracker(ctx, meta)
				if len(externalRouteTraceMetadata(meta)) != 0 {
					t.Fatal("tracker leaked to external options")
				}
				publishRouteTraceEvent(meta, cliproxyexecutor.RouteTraceEvent{Action: "route.selection_failed"})
				FinishRequestUsage(ctx, item.err, 0, nil)
				manager.Stop()
				if len(sink.records) != 1 {
					t.Fatalf("got %d usage records", len(sink.records))
				}
				r := sink.records[0]
				d := r.Diagnosis
				if !r.Failed || r.Completed || r.Fail.Body != "" || r.ReservationID != "" ||
					r.Detail.TotalTokens != 0 || d == nil || d.StatusCode != item.status ||
					d.Category != item.category ||
					!d.NotDispatched || len(d.Attempts) != 0 {
					t.Fatalf("unexpected selection diagnosis: %+v", d)
				}
				if item.wait >= 0 && (d.RetryAfterMs == nil || *d.RetryAfterMs != item.wait || d.RetryAt.IsZero()) ||
					item.wait < 0 && d.RetryAfterMs != nil {
					t.Fatalf("unexpected wait: %+v", d)
				}
			},
		)
	}
}

func TestDiagnosisFailedExecutorWithoutUsageReport(t *testing.T) {
	manager := coreusage.NewManager(4)
	sink := &diagnosisSink{}
	manager.Register(sink)
	ctx := coreusage.WithRequestTracker(coreusage.WithManager(t.Context(), manager), "m", false)
	opts := cliproxyexecutor.Options{Metadata: map[string]any{}}
	BindRequestTracker(ctx, opts.Metadata)
	for _, status := range []int{429, 503} {
		event := cliproxyexecutor.RouteTraceEvent{
			Action: "attempt.execute_started", Provider: "custom", TargetModel: "upstream-m",
		}
		publishAuthRouteTraceEvent(opts, nil, event)
		event.Action = "attempt.failed"
		event.DispatchPhase = cliproxyexecutor.DispatchPhaseResponseStarted
		failure := &Error{HTTPStatus: status, Message: "private"}
		_, event.HTTPStatus, event.RetryAfterMS = routeTraceError(opts.Metadata, failure, "upstream_failure")
		publishAuthRouteTraceEvent(opts, nil, event)
	}
	FinishRequestUsage(ctx, errors.New("private"), 0, nil)
	manager.Stop()
	if len(sink.records) != 1 {
		t.Fatalf("got %d records", len(sink.records))
	}
	r := sink.records[0]
	d := r.Diagnosis
	if d == nil || d.NotDispatched || len(d.Attempts) != 2 || d.Attempts[0].StatusCode != 429 ||
		d.Attempts[1].StatusCode != 503 || d.Category != "upstream_error" || d.Stage != "response" ||
		r.Provider != "custom" || !r.Failed || r.Detail.TotalTokens != 0 || r.Fail.Body != "" {
		t.Fatalf("incorrect executor result: %+v (%+v)", r, d)
	}
}

func TestDiagnosisRealDispatchRetryWithoutTraceCallback(t *testing.T) {
	const provider, model = "diagnosis-test", "diagnosis-model"
	manager := NewManager(nil, &RoundRobinSelector{}, nil)
	manager.SetRetryConfig(0, 0, 0)
	manager.RegisterExecutor(
		&routeTraceTestExecutor{
			provider: provider,
			executeFn: func(auth *Auth) (cliproxyexecutor.Response, error) {
				if auth.ID == "diagnosis-a" {
					return cliproxyexecutor.Response{}, routeTraceTestError{
						status: http.StatusTooManyRequests, retryAfter: 1500 * time.Millisecond, message: "private",
					}
				}
				return cliproxyexecutor.Response{Payload: []byte("ok")}, nil
			},
		},
	)
	registerRouteTraceTestAuths(
		t, manager, provider, model,
		&Auth{ID: "diagnosis-a", Provider: provider}, &Auth{ID: "diagnosis-b", Provider: provider},
	)
	sink := &diagnosisSink{}
	usage := coreusage.NewManager(4)
	usage.Register(sink)
	ctx := coreusage.WithRequestTracker(coreusage.WithManager(t.Context(), usage), model, false)
	opts := cliproxyexecutor.Options{Metadata: map[string]any{}}
	BindRequestTracker(ctx, opts.Metadata)
	_, err := manager.Execute(ctx, []string{provider}, cliproxyexecutor.Request{Model: model}, opts)
	FinishRequestUsage(ctx, err, 0, nil)
	usage.Stop()
	if err != nil || len(sink.records) != 1 {
		t.Fatalf("retry result: %v, records=%d", err, len(sink.records))
	}
	r := sink.records[0]
	d := r.Diagnosis
	if r.Failed || !r.Completed || d == nil || d.Category != "" || len(d.Attempts) != 2 ||
		d.Attempts[0].StatusCode != 429 || d.Attempts[0].RetryAfterMs == nil || *d.Attempts[0].RetryAfterMs != 1500 ||
		d.Attempts[1].Outcome != "completed" || d.Attempts[1].StatusCode != 0 {
		t.Fatalf("incorrect retry history: %+v", d)
	}
}

func TestDiagnosisCancellationDuringRetryWait(t *testing.T) {
	manager := coreusage.NewManager(4)
	sink := &diagnosisSink{}
	manager.Register(sink)
	ctx := coreusage.WithRequestTracker(coreusage.WithManager(t.Context(), manager), "m", true)
	opts := cliproxyexecutor.Options{Metadata: map[string]any{}}
	BindRequestTracker(ctx, opts.Metadata)
	publishAuthRouteTraceEvent(opts, nil, cliproxyexecutor.RouteTraceEvent{Action: "attempt.execute_started"})
	failure := coreusage.FailureSummary{Category: "rate_limited", Stage: "response", StatusCode: 429}
	d := &coreusage.RequestDiagnosis{FailureSummary: failure}
	d.AppendAttempt(coreusage.RequestAttempt{FailureSummary: failure, Outcome: "failed"})
	if err := coreusage.PublishRecord(ctx, coreusage.Record{Diagnosis: d, Failed: true}); err != nil {
		t.Fatal(err)
	}
	publishRouteTraceEvent(opts.Metadata, cliproxyexecutor.RouteTraceEvent{Action: "cooldown.wait"})
	publishRouteTraceEvent(opts.Metadata, cliproxyexecutor.RouteTraceEvent{Action: "cooldown.failed"})
	FinishRequestUsage(ctx, context.Canceled, 0, nil)
	manager.Stop()
	if len(sink.records) != 1 {
		t.Fatalf("got %d logical requests", len(sink.records))
	}
	got := sink.records[0].Diagnosis
	if got.Category != "canceled" || got.Stage != "routing" || got.StatusCode != 0 ||
		len(got.Attempts) != 1 || got.Attempts[0].StatusCode != 429 {
		t.Fatalf("lost final cancellation or previous rejection: %+v", got)
	}
}

func TestDiagnosisPreservesServerWaitAndHTTPResponse(t *testing.T) {
	manager := coreusage.NewManager(4)
	sink := &diagnosisSink{}
	manager.Register(sink)
	ctx := coreusage.WithRequestTracker(coreusage.WithManager(t.Context(), manager), "m", true)
	opts := cliproxyexecutor.Options{Metadata: map[string]any{}}
	BindRequestTracker(ctx, opts.Metadata)
	publishAuthRouteTraceEvent(opts, nil, cliproxyexecutor.RouteTraceEvent{Action: "attempt.execute_started"})
	failure := coreusage.FailureSummary{Category: "missing_terminal", Stage: "stream", StatusCode: 200}
	record := coreusage.Record{
		Model: "m", Failed: true, Detail: coreusage.Detail{TotalTokens: 9},
		Diagnosis: &coreusage.RequestDiagnosis{
			FailureSummary: failure,
			Attempts:       []coreusage.RequestAttempt{{Outcome: "failed", FailureSummary: failure}},
		},
	}
	if err := coreusage.PublishRecord(ctx, record); err != nil {
		t.Fatal(err)
	}
	FinishRequestUsage(ctx, errors.New("private"), 0, http.Header{"Retry-After-Ms": {"250"}})
	manager.Stop()
	if len(sink.records) != 1 {
		t.Fatalf("got %d usage records", len(sink.records))
	}
	got := sink.records[0]
	if got.Detail.TotalTokens != 9 || got.Diagnosis.RoutingMs == nil || got.Diagnosis.Stage != "stream" ||
		got.Diagnosis.StatusCode != 200 || got.Diagnosis.RetryAfterMs == nil || *got.Diagnosis.RetryAfterMs != 250 {
		t.Fatalf("unexpected delivered failure %+v", got.Diagnosis)
	}
}
