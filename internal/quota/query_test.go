package quota

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestQuotaQueryRetriesOnlyWhenDue(t *testing.T) {
	synctest.Test(
		t, func(t *testing.T) {
			const key = "claude::account.json"
			var calls atomic.Int32
			cfg := Config{Enabled: true, Interval: 60, MaxInterval: 300}
			s := NewScheduler(
				cfg, func(*Entry) ([]byte, error) {
					switch calls.Add(1) {
					case 2:
						response := APICallResponse{StatusCode: 429, Header: http.Header{"retry-after": {"421"}}}
						return nil, response.Failure("claude usage", time.Now())
					case 4:
						return nil, (&APICallResponse{StatusCode: 403}).Failure("claude usage", time.Now())
					default:
						return []byte(`{"usage":{"five_hour":{"utilization":40}}}`), nil
					}
				},
			)
			s.Register("account.json", TypeClaude, "first")
			s.Start()
			defer s.Stop()
			synctest.Wait()
			initial := s.GetStatus().Credentials[key]
			time.Sleep(time.Minute)
			synctest.Wait()
			limited := s.GetStatus().Credentials[key]
			if limited.Status != StatusError || limited.QueryIssue != QueryRateLimited ||
				limited.Freshness != freshnessStale ||
				!limited.LastSuccessAt.Equal(*initial.LastSuccessAt) || !limited.LastRefresh.Equal(time.Now()) ||
				!limited.NextRefresh.Equal(time.Now().Add(421*time.Second)) ||
				!limited.RetryAt.Equal(*limited.NextRefresh) ||
				string(limited.Data) != string(initial.Data) || len(limited.History) != 1 {
				t.Fatalf("limited snapshot: %+v", limited)
			}
			got := s.SchedulingSnapshotsWithReserve(TypeClaude, []string{"first"}, "model", time.Now(), 0)["first"]
			if got.Status != SchedulingStatusStale {
				t.Fatalf("failed query scored: %+v", got)
			}
			s.RefreshNow(nil)
			s.RefreshNow([]string{key})
			time.Sleep(420 * time.Second)
			synctest.Wait()
			if calls.Load() != 2 {
				t.Fatalf("requests during Retry-After: %d", calls.Load())
			}
			time.Sleep(time.Second)
			synctest.Wait()
			recovered := s.GetStatus().Credentials[key]
			if calls.Load() != 3 || recovered.Status != StatusSuccess || recovered.QueryIssue != "" ||
				recovered.RetryAt != nil ||
				len(recovered.History) != 2 || !recovered.History[1].Break {
				t.Fatalf("recovery: %+v", recovered)
			}
			time.Sleep(time.Minute)
			synctest.Wait()
			s.RefreshNow(nil)
			time.Sleep(time.Hour)
			synctest.Wait()
			denied := s.GetStatus().Credentials[key]
			if calls.Load() != 4 || denied.Status != StatusError || denied.QueryIssue != QueryAccessDenied ||
				denied.NextRefresh != nil {
				t.Fatalf("access denied: calls=%d, %+v", calls.Load(), denied)
			}
			s.RefreshNow([]string{key})
			if calls.Load() != 5 || s.GetStatus().Credentials[key].Status != StatusSuccess {
				t.Fatal("single recovery was not allowed")
			}
		},
	)
}

func TestQuotaRetryAfterDateAndInvalidValues(t *testing.T) {
	now := time.Date(2026, 12, 22, 1, 2, 3, 0, time.UTC)
	for _, value := range []string{
		"", "-1", "0", "18446744073709551615", "tomorrow",
		now.Add(-time.Hour).Format(http.TimeFormat), now.Add(90 * time.Second).Format(http.TimeFormat),
	} {
		response := &APICallResponse{StatusCode: 429, Header: http.Header{"Retry-After": {value}}}
		entry := &Entry{}
		applyRefreshFailureLocked(entry, response.Failure("quota", now), now, Config{Interval: 60, MaxInterval: 300})
		want := 120 * time.Second
		if value == now.Add(90*time.Second).Format(http.TimeFormat) {
			want = 90 * time.Second
		}
		if !entry.RetryAt.Equal(now.Add(want)) {
			t.Errorf("retry for %q = %s, want delay %s", value, entry.RetryAt, want)
		}
	}
}

func TestQuotaRestrictionSurvivesFailedRecoveryAndRestart(t *testing.T) {
	entry := &Entry{Status: StatusBanned, FileName: "a", Type: TypeClaude, AuthIndex: "auth"}
	failure := &FetchError{HTTPStatus: 429, Operation: "claude usage"}
	applyRefreshFailureLocked(entry, failure, time.Now(), DefaultConfig())
	state := normalizeRestoredEntryState(entry.snapshot())
	if state.Status != StatusBanned || !state.VerifiedRestriction || state.QueryIssue != QueryRateLimited {
		t.Fatalf("existing restriction lost: %+v", state)
	}
	state.QueryState = QueryState{}
	legacy := normalizeRestoredEntryState(state)
	if legacy.Status != StatusError || legacy.QueryIssue != QueryRateLimited {
		t.Fatalf("legacy 429: %+v", legacy)
	}
	state.Error = "unverified response status 403"
	if normalizeRestoredEntryState(state).Status != StatusBanned {
		t.Fatal("unrelated restriction erased")
	}
	if status, _, _ := classifyError(errors.New("nested API error: status 403")); status != StatusError {
		t.Fatal("guessed restriction from arbitrary text")
	}
}

func TestQuotaRefreshRechecksEligibilityAfterLoadingWrite(t *testing.T) {
	calls := 0
	s := NewScheduler(
		DefaultConfig(), func(*Entry) ([]byte, error) {
			calls++
			return []byte(`{}`), nil
		},
	)
	s.Register("a", TypeClaude, "index")
	targets, _ := s.ResolveRefreshTargets(nil)
	target := targets[0]
	target.Bulk = true
	s.SetPersistence(
		func(entry EntryState) {
			if entry.Status == statusLoading && !entry.Disabled {
				s.SetDisabled("a", TypeClaude, true)
			}
		}, nil,
	)
	result := s.RefreshTarget(context.Background(), target)
	entry := s.GetStatus().Credentials[target.EntryKey]
	if result.Outcome != RefreshOutcomeSkipped || result.Error != "disabled" || calls != 0 ||
		!entry.Disabled || entry.LastRefresh != nil || entry.Status != StatusIdle {
		t.Fatalf("request after disable: calls=%d result=%+v entry=%+v", calls, result, entry)
	}
}

func TestQuotaHistoryBoundedAndScoped(t *testing.T) {
	at := time.Now().UTC()
	data := []byte(`{"plan_type":"a","rate_limit":{"primary_window":{"used_percent":96,"reset_after_seconds":3600}},
		"additional_rate_limits":[{"limit_name":"model-a","rate_limit":{"allowed":false}}]}`)
	s := NewSchedulerWithResult(
		DefaultConfig(), func(context.Context, *Entry) (FetchResult, error) {
			return FetchResult{
				Data: data, ObservedAt: at, Enrich: func(context.Context) (FetchResult, error) {
					return FetchResult{Data: data, ObservedAt: at}, nil
				},
			}, nil
		},
	)
	s.RegisterBinding("a", TypeCodex, "index", "rev1")
	for range historyLimit + 1 {
		s.RefreshNow(nil)
		at = at.Add(time.Minute)
	}
	key := EntryKey(TypeCodex, "a")
	entry := s.GetStatus().Credentials[key]
	if entry.Status != StatusSuccess || len(entry.History) != historyLimit ||
		len(entry.History[0].Windows) != 1 || entry.History[0].Windows["main-primary"].Remaining != 4 ||
		entry.History[0].Break {
		t.Fatalf("model-only restriction or duplicate history: %+v", entry)
	}
	delete(entry.History[0].Windows, "main-primary")
	if len(s.GetStatus().Credentials[key].History[0].Windows) != 1 {
		t.Fatal("returned history was mutable")
	}
	data = []byte(`{"plan_type":"b","rate_limit":{"secondary_window":{"used_percent":100}}}`)
	s.RefreshNow(nil)
	entry = s.GetStatus().Credentials[key]
	snapshot := s.SchedulingSnapshotsWithReserve(TypeCodex, []string{"index"}, "model", time.Now(), 0)["index"]
	if snapshot.Status != SchedulingStatusFresh || snapshot.Headroom != 0 {
		t.Fatalf("fresh zero usage was hidden from routing: %+v", snapshot)
	}
	if !entry.History[historyLimit-1].Break || entry.Status != StatusQuotaExceeded {
		t.Fatalf("plan boundary missing: %+v", entry)
	}
	at = at.Add(time.Minute)
	s.RefreshNow(nil)
	if s.GetStatus().Credentials[key].StateRevision != entry.StateRevision {
		t.Fatal("automatic query bypassed confirmed exhaustion")
	}
	s.RegisterBinding("a", TypeCodex, "index", "rev2")
	if len(s.GetStatus().Credentials[key].History) != 0 {
		t.Fatal("history crossed a credential revision")
	}
}

func TestQuotaUnifiedXAIRequiresWeeklyObservation(t *testing.T) {
	for _, body := range []string{
		`{"normalized":{"unified_billing":true,"remaining":0,"monthly_limit":599,"usage_percent":100}}`,
		`{"billing":{"config":{"isUnifiedBillingUser":true}},"normalized":{"weekly":{"period_type":"weekly"},
			"product_usage":[{"product":"grok","usage_percent":19}]}}`,
	} {
		if _, err := parseSchedulingWindow(TypeXAI, []byte(body), "grok", time.Now()); err == nil {
			t.Fatalf("unexpected scoring of %s", body)
		}
	}
}
