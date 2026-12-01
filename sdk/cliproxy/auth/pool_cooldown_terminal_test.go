package auth

import (
	"errors"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	coreexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
)

type poolCooldownTestUpstreamError struct {
	error
	wait time.Duration
}

func (e *poolCooldownTestUpstreamError) Unwrap() error              { return e.error }
func (e *poolCooldownTestUpstreamError) RetryAfter() *time.Duration { return &e.wait }

func TestTerminalPoolCooldownKeepsUpstreamError(t *testing.T) {
	for _, entry := range []string{"execute", "count", "stream"} {
		for _, available := range []bool{false, true} {
			name := entry + "/all-cooling"
			if available {
				name = entry + "/eligible-untried"
			}
			t.Run(
				name, func(t *testing.T) {
					synctest.Test(
						t, func(t *testing.T) {
							const body = `{"error":{"code":"rate_limit","message":"synthetic upstream refusal"}}`
							manager := NewManager(nil, &FillFirstSelector{}, nil)
							manager.SetRetryConfig(0, 0, 2)
							disposition := errorState{
								DispatchPhase:  coreexecutor.DispatchPhaseResponseStarted,
								Outcome:        coreexecutor.ExecutionOutcomeRejectedBeforeProcessing,
								RetryDirective: coreexecutor.RetryDirectiveNextAuth,
								EffectScope:    coreexecutor.StateEffectScopeQuotaFamily,
							}
							last := &poolCooldownTestUpstreamError{
								error: errorWithState(
									&Error{HTTPStatus: http.StatusTooManyRequests, Message: body}, disposition,
								),
								wait: 27 * time.Second,
							}
							provider := &roundExecutor{}
							provider.onCall = func() {
								provider.failure = last
								if len(provider.calls) == 1 {
									first := *last
									first.wait = 13 * time.Second
									provider.failure = &first
								}
							}
							manager.RegisterExecutor(provider)
							ids := []string{"pool-a", "pool-b"}
							if available {
								ids = append(ids, "pool-c")
							}
							for _, id := range ids {
								if _, err := manager.Register(
									WithSkipPersist(t.Context()), &Auth{
										ID: id, Provider: "test", Status: StatusActive,
									},
								); err != nil {
									t.Fatal(err)
								}
							}
							registerReservationContextModels(t, "test", "round-model", ids...)
							err := invokeRetryRound(
								manager, entry, apiKeyReservationTestContext(), coreexecutor.Options{},
							)
							if !errors.Is(err, last) || statusCodeFromError(err) != http.StatusTooManyRequests ||
								err.Error() != body || len(provider.calls) != 2 {
								t.Fatalf(
									"status/error/attempt = %d / %v / %v", statusCodeFromError(err), err,
									provider.calls,
								)
							}
							cooldown, marked := errors.AsType[*poolCooldownTerminalError](err)
							if available {
								if marked || SafeResponseHeaders(err).Get("Retry-After") != "" {
									t.Fatalf("eligible credential was excluded from pool: %v", err)
								}
								return
							}
							if !marked || !cooldown.IsModelCooldown() ||
								SafeResponseHeaders(err).Get("Retry-After") != "13" {
								t.Fatalf("terminal pool cooldown = %v / %v", cooldown, SafeResponseHeaders(err))
							}
							got := executionDispositionForError(err, coreexecutor.DispatchPhaseMaybeSent)
							if got.RetryDirective != disposition.RetryDirective || got.Outcome != disposition.Outcome {
								t.Fatalf("altered disposition: %+v", got)
							}
						},
					)
				},
			)
		}
	}
}
