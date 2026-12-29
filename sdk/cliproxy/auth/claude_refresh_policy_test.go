package auth

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	internalconfig "github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
)

func TestClaudeRefreshRequiresLocalGrant(t *testing.T) {
	for _, test := range []struct {
		name     string
		grant    any
		legacy   string
		home     bool
		runtime  RefreshEvaluator
		eligible bool
	}{
		{name: "missing"},
		{name: "spaces", grant: " \t", legacy: " "},
		{name: "non-string", grant: []byte("synthetic")},
		{name: "primary", grant: "synthetic", eligible: true},
		{name: "legacy", grant: "  ", legacy: "synthetic", eligible: true},
		{name: "home", home: true, eligible: true},
		{name: "evaluator", runtime: alwaysDueRefresh{}, eligible: true},
	} {
		t.Run(
			test.name, func(t *testing.T) {
				mgr := NewManager(nil, nil, nil)
				cfg := &internalconfig.Config{}
				cfg.Home.Enabled = test.home
				mgr.SetConfig(cfg)
				external := test.home || test.runtime != nil
				exec := &upstreamRefreshExecutor{
					provider: "claude",
					refreshFn: func(_ context.Context, a *Auth) (*Auth, error) {
						if !external {
							a.Metadata["access_token"] = "renewed"
						}
						return a, nil
					},
				}
				mgr.RegisterExecutor(exec)
				old := time.Now().Add(-time.Hour)
				a, err := mgr.Register(
					WithSkipPersist(t.Context()),
					&Auth{
						ID: t.Name(), Provider: "claude", Runtime: test.runtime,
						LastRefreshedAt: old, Status: StatusActive, Metadata: map[string]any{
							"refresh_token": test.grant, "refreshToken": test.legacy, "access_token": "test",
							"refresh_interval_seconds": 60, "expired": old.Format(time.RFC3339),
						},
					},
				)
				if err != nil {
					t.Fatal(err)
				}
				mgr.checkRefreshes(t.Context())
				mgr.refreshWorkers.Wait()
				if test.eligible {
					if exec.refreshes != 1 {
						t.Fatalf("eligible refresh calls = %d", exec.refreshes)
					}
					current := getExecutionOutcomeTestAuth(t, mgr, a.ID)
					if external && (!current.NextRefreshAfter.IsZero() || !current.LastRefreshedAt.Equal(old)) {
						t.Fatal("no-op external evaluation changed the refresh schedule")
					}
					return
				}
				if mgr.markRefreshPending(a.ID, a.Generation, time.Now()) != nil {
					t.Fatal("unavailable refresh entered queue")
				}
				mgr.MarkResult(
					t.Context(),
					Result{
						AuthID:   a.ID,
						Provider: a.Provider,
						Error:    &Error{HTTPStatus: http.StatusUnauthorized, Message: "rejected"},
					},
				)
				before, _ := mgr.GetByID(a.ID)
				result, err := mgr.ForceRefreshAuth(t.Context(), a.ID)
				after, _ := mgr.GetByID(a.ID)
				if !errors.Is(err, ErrCredentialRefreshUnavailable) || exec.refreshes != 0 ||
					!result.RefreshedAt.Equal(old) || !after.LastRefreshedAt.Equal(old) ||
					after.Generation != before.Generation || !after.Unavailable ||
					after.LastError == nil || after.LastError.HTTPStatus != http.StatusUnauthorized ||
					!after.NextRefreshAfter.IsZero() {
					t.Fatalf(
						"empty refresh changed rejected credential: err=%v, calls=%d, status=%s, last=%v",
						err,
						exec.refreshes,
						after.Status,
						after.LastRefreshedAt,
					)
				}
			},
		)
	}
}

func TestRefreshInsideLeadUsesRemainingLifetime(t *testing.T) {
	mgr := NewManager(nil, nil, nil)
	last := time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)
	for _, test := range []struct {
		name                 string
		life, interval, wait time.Duration
	}{
		{"capped", 6 * time.Hour, 24 * time.Hour, 3 * time.Hour},
		{"near expiry", 45 * time.Second, time.Hour, 30 * time.Second},
		{"expires before floor", 5 * time.Second, time.Hour, 5 * time.Second},
		{"outside window", 3 * time.Hour, 2 * time.Hour, time.Hour},
		{"preferred interval first", 6 * time.Hour, time.Hour, time.Hour},
	} {
		t.Run(
			test.name, func(t *testing.T) {
				a := &Auth{
					Provider: "codex", LastRefreshedAt: last.Add(-time.Hour), Metadata: map[string]any{
						"access_token": "test", "refresh_token": "synthetic", "refresh_interval": test.interval,
						"last_refresh": last.Format(time.RFC3339), "expired": last.Add(test.life).Format(time.RFC3339),
					},
				}
				if mgr.shouldRefresh(a, last.Add(test.wait-time.Nanosecond)) || !mgr.shouldRefresh(
					a, last.Add(test.wait),
				) {
					t.Fatalf("expected refresh after %v", test.wait)
				}
				delete(a.Metadata, "access_token")
				if !mgr.shouldRefresh(a, last) {
					t.Fatal("a missing access token was deferred")
				}
			},
		)
	}
}

func TestCappedOuterRefreshStillChecksSIWC(t *testing.T) {
	mgr := NewManager(nil, nil, nil)
	exec := &codexAutoRefreshFixture{siwcDue: true}
	mgr.RegisterExecutor(exec)
	now := time.Now()
	a, err := mgr.Register(
		WithSkipPersist(t.Context()), &Auth{
			ID: t.Name(), Provider: "codex", Status: StatusActive, LastRefreshedAt: now,
			Metadata: map[string]any{
				"access_token": "synthetic", "refresh_token": "synthetic", "refresh_interval_seconds": 86400,
				"last_refresh": now.Add(-time.Hour).
					Format(time.RFC3339),
				"expired": now.Add(8 * time.Hour).Format(time.RFC3339),
				"siwc":    map[string]any{"last_refresh": now.Format(time.RFC3339)},
			},
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	mgr.checkRefreshes(t.Context())
	mgr.refreshWorkers.Wait()
	if len(exec.calls) != 1 || exec.calls[0] != authRefreshSupplemental {
		t.Fatalf("expected only supplemental renewal, got %v", exec.calls)
	}
	delete(a.Metadata, "last_refresh")
	if !mgr.shouldRefresh(a, now) {
		t.Fatal("supplemental timestamp delayed the first outer renewal")
	}
}

func TestAutoRefreshCappedAndUnchangedGrant(t *testing.T) {
	for _, change := range []string{"rotated", "unchanged"} {
		t.Run(
			change, func(t *testing.T) {
				mgr := NewManager(nil, nil, nil)
				exec := &upstreamRefreshExecutor{
					provider: "codex",
					refreshFn: func(_ context.Context, a *Auth) (*Auth, error) {
						if change == "rotated" {
							a.Metadata["access_token"] = "new"
						}
						return a, nil
					},
				}
				mgr.RegisterExecutor(exec)
				now := time.Now()
				a, err := mgr.Register(
					WithSkipPersist(t.Context()),
					&Auth{
						ID: t.Name(), Provider: "codex", Status: StatusActive,
						Metadata: map[string]any{
							"access_token":             "old",
							"refresh_token":            "synthetic",
							"refresh_interval_seconds": 86400,
							"expired":                  now.Add(4 * time.Hour).Format(time.RFC3339Nano),
						},
					},
				)
				if err != nil {
					t.Fatal(err)
				}
				for range 2 {
					mgr.checkRefreshes(t.Context())
					mgr.refreshWorkers.Wait()
				}
				current, _ := mgr.GetByID(a.ID)
				if exec.refreshes != 1 || current.LastRefreshedAt.IsZero() != (change == "unchanged") ||
					mgr.shouldRefresh(current, now.Add(time.Hour)) || !mgr.shouldRefresh(
					current, now.Add(3*time.Hour),
				) {
					t.Fatalf(
						"unexpected refresh timing: calls=%d, last=%v, next=%v",
						exec.refreshes,
						current.LastRefreshedAt,
						current.NextRefreshAfter,
					)
				}
			},
		)
	}
}
