package api

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/quota"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
)

func TestAuthQuotaSchedulingProviderProjectsSchedulerSnapshots(t *testing.T) {
	scheduler := quota.NewSchedulerWithContext(
		quota.DefaultConfig(),
		func(context.Context, *quota.Entry) ([]byte, error) {
			return []byte(`{"usage":{"five_hour":{"utilization":25,"resets_at":"2026-09-08T13:00:00Z"}}}`), nil
		},
	)
	scheduler.Register("claude.json", quota.TypeClaude, "claude-index")
	targets, unresolved := scheduler.ResolveRefreshTargets(nil)
	if len(unresolved) != 0 || len(targets) != 1 {
		t.Fatalf("ResolveRefreshTargets() = (%#v, %#v), want one target", targets, unresolved)
	}
	result := scheduler.RefreshTarget(context.Background(), targets[0])
	if result.Outcome != quota.RefreshOutcomeSucceeded {
		t.Fatalf("RefreshTarget() outcome = %q, error = %q", result.Outcome, result.Error)
	}

	now := time.Date(2026, 9, 8, 12, 0, 0, 0, time.UTC)
	provider := authQuotaSchedulingProvider{
		scheduler: scheduler,
		now:       func() time.Time { return now },
	}
	snapshots := provider.Snapshots("claude", "claude-sonnet-4-5", []string{"claude-index", "missing-index"})
	fresh := snapshots["claude-index"]
	if fresh.Status != coreauth.QuotaSchedulingStatusFresh || math.Abs(fresh.Headroom-0.75) > 1e-9 {
		t.Fatalf("fresh snapshot = %+v", fresh)
	}
	wantReset := time.Date(2026, 9, 8, 13, 0, 0, 0, time.UTC)
	if fresh.ResetAt == nil || !fresh.ResetAt.Equal(wantReset) {
		t.Fatalf("fresh reset = %v, want %v", fresh.ResetAt, wantReset)
	}
	if missing := snapshots["missing-index"]; missing.Status != coreauth.QuotaSchedulingStatusUnknown {
		t.Fatalf("missing snapshot = %+v, want unknown", missing)
	}
}

func TestAuthQuotaReserveUsesLiveWindowsAndLatestBinding(t *testing.T) {
	now := time.Now().UTC()
	observed := now.Add(-time.Minute)
	next := now.Add(time.Hour)
	const index = "quota-reserve-index"
	for _, tc := range []struct {
		name, data string
		headroom   float64
		reset      time.Duration
	}{
		{
			"expired primary", `{"rate_limit":{
			"primary_window":{"used_percent":100,"reset_after_seconds":30},
			"secondary_window":{"used_percent":96,"reset_after_seconds":180}}}`, .04, 3 * time.Minute,
		},
		{
			"invalid primary", `{"rate_limit":{
			"primary_window":{"used_percent":101},
			"secondary_window":{"used_percent":96,"reset_after_seconds":180}}}`, .04, 3 * time.Minute,
		},
		{
			"overlapping windows", `{"rate_limit":{
			"primary_window":{"used_percent":98,"reset_after_seconds":120},
			"secondary_window":{"used_percent":95,"reset_after_seconds":240}}}`, .02, 4 * time.Minute,
		},
		{
			"known reset on exhaustion", `{"rate_limit":{"limit_reached":true,
			"primary_window":{"used_percent":100,"reset_after_seconds":180}}}`, 0, 3 * time.Minute,
		},
		{
			"different model", `{"rate_limit":{"primary_window":{"used_percent":60,"reset_after_seconds":120}},
			"additional_rate_limits":[{"limit_name":"other","rate_limit":{"primary_window":{"used_percent":98}}}]}`,
			.4, 2 * time.Minute,
		},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				scheduler := quota.NewScheduler(quota.DefaultConfig(), nil)
				add := func(name, revision, data string, at time.Time) {
					key := quota.BindingEntryKey(quota.TypeCodex, name, index)
					scheduler.Restore(
						map[string]quota.EntryState{
							key: {
								Type: quota.TypeCodex, FileName: name, AuthIndex: index, CredentialRevision: revision,
								Status: quota.StatusSuccess, Freshness: quota.FreshnessFresh, Data: []byte(data),
								ObservedAt: &at, LastSuccessAt: &at, NextRefresh: &next,
							},
						},
					)
					scheduler.RegisterBinding(name, quota.TypeCodex, index, revision)
				}
				add(
					"older.json",
					"old",
					`{"rate_limit":{"primary_window":{"used_percent":100}}}`,
					observed.Add(-time.Minute),
				)
				add("current.json", "current", tc.data, observed)
				provider := authQuotaSchedulingProvider{scheduler: scheduler}
				snapshots, revisions := provider.ReserveSnapshots(
					"codex",
					"wanted",
					[]string{index},
					1-float64(95)/100,
					now,
				)
				signal := snapshots[index]
				if revisions[index] != "current" || signal.Status != coreauth.QuotaSchedulingStatusFresh ||
					math.Abs(
						signal.Headroom-tc.headroom,
					) > 1e-9 || signal.ResetAt == nil || !signal.ResetAt.Equal(observed.Add(tc.reset)) {
					t.Fatalf("quota signal %+v for revision %s", signal, revisions[index])
				}
			},
		)
	}
}

func TestAuthQuotaSchedulingProviderRejectsUnsupportedProvider(t *testing.T) {
	provider := authQuotaSchedulingProvider{scheduler: quota.NewScheduler(quota.DefaultConfig(), nil)}
	if snapshots := provider.Snapshots("unsupported", "model", []string{"auth-index"}); snapshots != nil {
		t.Fatalf("unsupported provider snapshots = %#v, want nil", snapshots)
	}
}
