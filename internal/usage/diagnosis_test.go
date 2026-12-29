package usage

import (
	"database/sql"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/logging"
	coreusage "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/usage"
)

func TestDiagnosisLegacyAndNewMetadata(t *testing.T) {
	detail := FlatDetail{Diagnosis: &coreusage.RequestDiagnosis{NotDispatched: true}}
	legacy := sql.NullString{String: `{"completed":true}`, Valid: true}
	if err := decodeEventMetadata(&detail, legacy); err != nil || detail.Diagnosis != nil {
		t.Fatalf("old metadata retained an unrelated diagnosis: %+v (%v)", detail.Diagnosis, err)
	}
	plugin := NewLoggerPlugin(nil, nil, func() bool { return true }).(*loggerPlugin)
	plugin.HandleUsage(
		t.Context(), coreusage.Record{
			Failed: true, Model: "m",
			Fail: coreusage.Failure{StatusCode: 429, Body: "private", RetryAfter: new(2 * time.Second)},
		},
	)
	data, err := json.Marshal(plugin.stats.snapshot())
	if err != nil || strings.Contains(string(data), "private") ||
		!strings.Contains(string(data), `"category":"rate_limited"`) ||
		!strings.Contains(string(data), `"retry_after_ms":2000`) {
		t.Fatalf("unexpected in-memory summary: %s (%v)", data, err)
	}
}

func TestDiagnosisRetrySettlement(t *testing.T) {
	for _, tc := range []struct {
		name        string
		firstTokens int64
		events      int
	}{{"限流后成功", 0, 1}, {"两次均有用量", 3, 2}} {
		t.Run(
			tc.name, func(t *testing.T) {
				p := NewPersister(t.TempDir(), config.UsageRetention{Days: -1})
				p.Start(t.Context())
				defer p.Stop()
				manager := coreusage.NewManager(4)
				manager.Register(NewLoggerPlugin(p, nil, func() bool { return true }))
				defer manager.Stop()
				ctx := coreusage.WithRequestTracker(coreusage.WithManager(t.Context(), manager), "m", false)
				at := time.Now().UTC()
				limit := coreusage.APIKeyPolicyLimit{Window: time.Hour, Requests: 1, Tokens: 100}
				request := apiKeyReservationRequest(at, "retry", limit)
				reservation, err := p.ReserveAPIKey(ctx, request)
				if err != nil {
					t.Fatal(err)
				}
				for i, provider := range []string{"openai", "anthropic"} {
					attempt := coreusage.RequestAttempt{Provider: provider, Outcome: "completed"}
					tokens := int64(7)
					if i == 0 {
						tokens = tc.firstTokens
						attempt.Outcome, attempt.StatusCode = "failed", 429
					}
					err = coreusage.PublishRecord(
						ctx, coreusage.Record{
							APIKey: request.KeyIdentity, ReservationID: reservation.ID, Provider: provider,
							Model: request.CanonicalModel, RequestedAt: at.Add(time.Duration(i) * time.Millisecond),
							Failed: i == 0, Completed: i == 1,
							Detail:    coreusage.Detail{InputTokens: tokens, TotalTokens: tokens},
							Diagnosis: &coreusage.RequestDiagnosis{Attempts: []coreusage.RequestAttempt{attempt}},
						},
					)
					if err != nil {
						t.Fatal(err)
					}
				}
				coreusage.RequestTrackerFromContext(ctx).Finish(ctx, coreusage.FailureSummary{})
				deadline := at.Add(5 * time.Second)
				for {
					rows, total, err := p.QueryEventsContext(
						ctx, at.Add(-time.Second), deadline, EventFilters{}, 1, 5, "timestamp", true,
					)
					if err != nil {
						t.Fatal(err)
					}
					if total < tc.events && time.Now().Before(deadline) {
						time.Sleep(20 * time.Millisecond)
						continue
					}
					if total != tc.events || len(rows) != total {
						t.Fatalf("收到 %d 条事件，预期 %d 条", total, tc.events)
					}
					last := rows[0]
					if last.Provider != "anthropic" || last.Failed || !last.Completed || last.Tokens.TotalTokens != 7 ||
						last.Diagnosis == nil || len(last.Diagnosis.Attempts) != 2 ||
						last.Diagnosis.Attempts[0].StatusCode != 429 {
						t.Fatalf("重试后的结果不完整：%+v", last.Diagnosis)
					}
					if total == 2 && (rows[1].Provider != "openai" || !rows[1].Failed ||
						rows[1].Tokens.TotalTokens != tc.firstTokens) {
						t.Fatal("首笔用量未按实际供应商保留")
					}
					store := p.apiKeyReservationStore()
					_, _, _, requests, tokens, _ := readAPIKeyReservationWindow(t, store, reservation.ID)
					if requests != 1 || tokens != tc.firstTokens+7 {
						t.Fatalf("请求数 %d，预算计入 %d Token", requests, tokens)
					}
					break
				}
			},
		)
	}
}

func TestDiagnosisUndispatchedRequestSQLiteViews(t *testing.T) {
	p := NewPersister(t.TempDir(), config.UsageRetention{Days: -1})
	p.Start(t.Context())
	defer p.Stop()
	if !p.IsReady() {
		t.Fatal("usage persister did not start")
	}
	manager := coreusage.NewManager(4)
	manager.Register(NewLoggerPlugin(p, nil, func() bool { return true }))
	start := time.Now().UTC()
	ctx := coreusage.WithManager(logging.WithRequestID(t.Context(), "0123456789abcdef0123456789abcdef"), manager)
	ctx = coreusage.WithRequestTracker(ctx, "missing-model", false)
	summary := coreusage.FailureSummary{StatusCode: 429, Category: "cooldown"}
	summary.SetRetryAfter(new(1500*time.Millisecond), time.Now())
	coreusage.RequestTrackerFromContext(ctx).Finish(ctx, summary)
	manager.Stop()
	deadline := time.Now().Add(5 * time.Second)
	filters := EventFilters{RequestID: logging.GetRequestID(ctx)}
	from := start.Add(-time.Second)
	for _, query := range []func() ([]FlatDetail, int, error){
		func() ([]FlatDetail, int, error) {
			return p.QueryEventsContext(ctx, from, deadline, filters, 1, 5, "timestamp", true)
		},
		func() ([]FlatDetail, int, error) {
			return p.QueryCompactEventsContext(ctx, from, deadline, filters, 1, 5, "timestamp", true)
		},
	} {
		for {
			rows, total, err := query()
			if err != nil {
				t.Fatal(err)
			}
			if len(rows) == 0 && time.Now().Before(deadline) {
				time.Sleep(20 * time.Millisecond)
				continue
			}
			if total != 1 || len(rows) != 1 {
				t.Fatalf("request count=%d, rows=%d", total, len(rows))
			}
			d := rows[0]
			if !d.Failed || d.Completed || d.Cost != 0 || d.Provider != "" || d.Tokens.TotalTokens != 0 ||
				d.Diagnosis == nil || !d.Diagnosis.NotDispatched || len(d.Diagnosis.Attempts) > 0 ||
				d.Diagnosis.Stage != "routing" || d.Diagnosis.Category != "cooldown" ||
				d.Diagnosis.RetryAfterMs == nil || *d.Diagnosis.RetryAfterMs != 1500 {
				t.Fatalf("unexpected local failure: %+v, diagnosis=%+v", d, d.Diagnosis)
			}
			break
		}
	}
}
