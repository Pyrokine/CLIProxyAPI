package auth

import (
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	internalconfig "github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
)

type codexAutoRefreshFixture struct {
	schedulerTestExecutor
	siwcDue bool
	calls   []authRefreshReason
	err     error
}

func (*codexAutoRefreshFixture) Identifier() string { return "codex" }

func (e *codexAutoRefreshFixture) ShouldRefreshSIWC(time.Time, *Auth) bool { return e.siwcDue }

func (e *codexAutoRefreshFixture) Refresh(ctx context.Context, auth *Auth) (*Auth, error) {
	reason, _ := ctx.Value(authRefreshReasonKey{}).(authRefreshReason)
	e.calls = append(e.calls, reason)
	if e.err != nil {
		return nil, e.err
	}
	return auth, nil
}

func TestCodexAutoRefreshRequiresWork(t *testing.T) {
	for _, test := range []struct {
		name    string
		token   any
		siwcDue bool
		home    bool
		runtime RefreshEvaluator
		backoff bool
		want    []authRefreshReason
	}{
		{name: "missing"},
		{name: "empty", token: ""},
		{name: "whitespace", token: " \t"},
		{name: "number", token: 42},
		{name: "bytes", token: []byte("synthetic-rt")},
		{name: "ordinary", token: "synthetic-rt", want: []authRefreshReason{0}},
		{name: "SIWC due", siwcDue: true, want: []authRefreshReason{authRefreshSupplemental}},
		{name: "SIWC under backoff", siwcDue: true, backoff: true},
		{name: "Home", home: true, want: []authRefreshReason{0}},
		{name: "runtime evaluator", runtime: alwaysDueRefresh{}, want: []authRefreshReason{0}},
	} {
		t.Run(
			test.name, func(t *testing.T) {
				synctest.Test(
					t, func(t *testing.T) {
						manager := NewManager(nil, nil, nil)
						cfg := &internalconfig.Config{}
						cfg.Home.Enabled = test.home
						manager.SetConfig(cfg)
						fixture := &codexAutoRefreshFixture{siwcDue: test.siwcDue}
						manager.RegisterExecutor(fixture)
						credential := &Auth{
							ID: "synthetic-codex", Provider: "codex", Runtime: test.runtime,
							Metadata: map[string]any{
								"access_token": "synthetic-access", "refreshToken": "synthetic-legacy-rt",
								"expired":                  time.Now().Add(-time.Hour).Format(time.RFC3339),
								"refresh_interval_seconds": 60,
							},
						}
						if test.token != nil {
							credential.Metadata["refresh_token"] = test.token
						}
						if test.backoff {
							credential.NextRefreshAfter = time.Now().Add(time.Hour)
						}
						if _, err := manager.Register(t.Context(), credential); err != nil {
							t.Fatal(err)
						}
						manager.checkRefreshes(t.Context())
						synctest.Wait()
						if !slices.Equal(fixture.calls, test.want) {
							t.Fatalf("queued refresh reasons = %v, want %v", fixture.calls, test.want)
						}
					},
				)
			},
		)
	}
}

func TestCodexAutoRefreshResumesAfterCredentialUpdate(t *testing.T) {
	synctest.Test(
		t, func(t *testing.T) {
			manager := NewManager(nil, nil, nil)
			fixture := &codexAutoRefreshFixture{}
			manager.RegisterExecutor(fixture)
			credential, err := manager.Register(
				t.Context(), &Auth{
					ID: "synthetic-codex", Provider: "codex",
					Metadata: map[string]any{
						"access_token": "synthetic-access", "expired": time.Now().Add(-time.Hour).Format(time.RFC3339),
						"refresh_interval_seconds": 60,
					},
				},
			)
			if err != nil {
				t.Fatal(err)
			}
			manager.checkRefreshes(t.Context())
			synctest.Wait()
			time.Sleep(refreshIneffectiveBackoff)
			manager.checkRefreshes(t.Context())
			synctest.Wait()
			current, _ := manager.GetByID(credential.ID)
			if len(fixture.calls) != 0 || !current.LastRefreshedAt.IsZero() || !current.NextRefreshAfter.IsZero() {
				t.Fatal("automatic checks queued a no-op refresh or changed credential state")
			}

			if _, err := manager.ForceRefreshAuth(t.Context(), credential.ID); err == nil ||
				err.Error() != "credential refresh returned unchanged credentials" {
				t.Fatalf("manual refresh returned %v, want unchanged-credential error", err)
			}
			if !slices.Equal(fixture.calls, []authRefreshReason{authRefreshManual}) {
				t.Fatalf("manual refresh reasons = %v", fixture.calls)
			}

			current, _ = manager.GetByID(credential.ID)
			current.Metadata["refresh_token"] = "synthetic-restored-rt"
			if _, err := manager.Update(t.Context(), current); err != nil {
				t.Fatal(err)
			}
			fixture.err = errors.New("synthetic renewal failure")
			manager.checkRefreshes(t.Context())
			synctest.Wait()
			current, _ = manager.GetByID(credential.ID)
			if !slices.Equal(fixture.calls, []authRefreshReason{authRefreshManual, 0}) ||
				!current.NextRefreshAfter.Equal(time.Now().Add(refreshFailureBackoff)) {
				t.Fatalf(
					"restored credential did not retry with normal failure backoff: reasons=%v next=%v",
					fixture.calls, current.NextRefreshAfter,
				)
			}
			manager.checkRefreshes(t.Context())
			synctest.Wait()
			if len(fixture.calls) != 2 {
				t.Fatal("automatic check retried before the failure backoff elapsed")
			}
		},
	)
}
