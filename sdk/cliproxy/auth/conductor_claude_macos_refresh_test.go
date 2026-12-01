package auth

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"runtime"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	authfile "github.com/Pyrokine/CLIProxyAPI/v6/internal/auth"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
)

func TestNativeOAuthAutoRefreshDeferralPreservesStateAndRetriesOnSchedule(t *testing.T) {
	for _, tc := range []struct {
		provider string
		ttl      time.Duration
	}{
		{provider: "claude", ttl: time.Hour},
		{provider: "claude", ttl: -time.Hour},
		{provider: "codex", ttl: time.Hour},
		{provider: "codex", ttl: -time.Hour},
	} {
		t.Run(
			tc.provider+"/"+tc.ttl.String(), func(t *testing.T) {
				synctest.Test(
					t, func(t *testing.T) {
						store := &countingStore{}
						manager := NewManager(store, nil, nil)
						var calls atomic.Int32
						exec := &wakeRefreshExecutor{
							provider: tc.provider, refresh: func(ctx context.Context, credential *Auth) (*Auth, error) {
								reason, _ := ctx.Value(authRefreshReasonKey{}).(authRefreshReason)
								if reason == authRefreshAfterUnauthorized {
									if authfile.MacOSRefreshReadiness(ctx) != nil {
										t.Error("request-triggered refresh inherited the background guard")
									}
									return nil, context.Canceled
								}
								if (authfile.MacOSRefreshReadiness(ctx) != nil) != (runtime.GOOS == "darwin") {
									t.Error("automatic refresh did not select the platform guard")
								}
								if calls.Add(1) == 1 {
									return nil, fmt.Errorf("synthetic pmset state: %w", authfile.ErrRefreshDeferred)
								}
								credential.Metadata["access_token"] = "synthetic-new-access"
								credential.Metadata["refresh_token"] = "synthetic-new-refresh"
								credential.Metadata["expired"] = time.Now().Add(time.Hour).Format(time.RFC3339)
								return credential, nil
							},
						}
						manager.RegisterExecutor(exec)
						start := time.Now()
						registered, err := manager.Register(
							t.Context(), &Auth{
								ID:              "synthetic-" + tc.provider + "-wake.json",
								Provider:        tc.provider,
								Status:          StatusActive,
								LastRefreshedAt: start.Add(-time.Hour),
								LastError:       &Error{Code: "synthetic-existing-state", HTTPStatus: 503},
								RefreshFailures: 2,
								Metadata: map[string]any{
									"type": tc.provider, "access_token": "synthetic-old-access",
									"refresh_token":            "synthetic-old-refresh",
									"expired":                  start.Add(tc.ttl).Format(time.RFC3339),
									"refresh_interval_seconds": 60,
								},
							},
						)
						if err != nil {
							t.Fatal(err)
						}
						before, _ := manager.GetByID(registered.ID)
						saves := store.saveCount.Load()
						manager.StartAutoRefresh(t.Context(), refreshCheckInterval)
						defer func() {
							if err := manager.StopAutoRefresh(context.Background()); err != nil {
								t.Error(err)
							}
						}()
						synctest.Wait()
						current, ok := manager.GetByID(registered.ID)
						if !ok || !current.NextRefreshAfter.Equal(start.Add(refreshCheckInterval)) {
							t.Fatal("deferred job did not leave one refresh interval of backoff")
						}
						manager.mu.RLock()
						pending := len(manager.autoRefreshJobs)
						manager.mu.RUnlock()
						current.NextRefreshAfter = before.NextRefreshAfter
						if pending != 0 || calls.Load() != 1 || store.saveCount.Load() != saves || !reflect.DeepEqual(
							before, current,
						) {
							t.Fatal("deferral retained a job slot, wrote credentials, or changed runtime state")
						}
						requestCtx := context.WithValue(
							t.Context(), authRefreshReasonKey{}, authRefreshAfterUnauthorized,
						)
						_, err = manager.refreshAuthForRequest(requestCtx, registered.ID, "synthetic-old-access")
						if !errors.Is(err, context.Canceled) {
							t.Fatalf("request-triggered renewal was not attempted during the scheduled wait: %v", err)
						}
						if tc.ttl > 0 {
							model := tc.provider + "-synthetic-wake-model"
							models := registry.GetGlobalRegistry()
							models.RegisterClient(registered.ID, tc.provider, []*registry.ModelInfo{{ID: model}})
							defer models.UnregisterClient(registered.ID)
							response, err := manager.Execute(
								t.Context(), []string{tc.provider}, executor.Request{Model: model}, executor.Options{},
							)
							if err != nil || string(response.Payload) != "synthetic-old-access" || calls.Load() != 1 {
								t.Fatalf("ordinary request could not use the current credential: %v", err)
							}
							saves = store.saveCount.Load()
						}
						time.Sleep(refreshCheckInterval - time.Nanosecond)
						manager.checkRefreshes(t.Context())
						synctest.Wait()
						if calls.Load() != 1 {
							t.Fatal("deferred refresh ran before its scheduled time")
						}
						time.Sleep(time.Nanosecond)
						synctest.Wait()
						current, ok = manager.GetByID(registered.ID)
						if !ok || calls.Load() != 2 || store.saveCount.Load() != saves+1 {
							t.Fatal("scheduler did not resume refresh and save rotated credentials")
						}
						if authAccessToken(current) != "synthetic-new-access" ||
							authMetadataString(current, "refresh_token") != "synthetic-new-refresh" {
							t.Fatal("resumed refresh did not publish both rotated credentials")
						}
					},
				)
			},
		)
	}
}

type wakeRefreshExecutor struct {
	schedulerTestExecutor
	provider string
	refresh  func(context.Context, *Auth) (*Auth, error)
}

func (e *wakeRefreshExecutor) Identifier() string { return e.provider }

func (*wakeRefreshExecutor) Execute(
	ctx context.Context, credential *Auth, _ executor.Request, _ executor.Options,
) (executor.Response, error) {
	if authfile.MacOSRefreshReadiness(ctx) != nil {
		return executor.Response{}, fmt.Errorf("ordinary request inherited the background guard")
	}
	return executor.Response{Payload: []byte(authAccessToken(credential))}, nil
}

func (e *wakeRefreshExecutor) Refresh(ctx context.Context, credential *Auth) (*Auth, error) {
	return e.refresh(ctx, credential)
}
