package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	core "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
)

type upstreamRefreshExecutor struct {
	roundExecutor
	refreshFn func(context.Context, *Auth) (*Auth, error)
	refreshes int
	due       bool
}

func (e *upstreamRefreshExecutor) Refresh(ctx context.Context, a *Auth) (*Auth, error) {
	e.refreshes++
	return e.refreshFn(ctx, a)
}

func (e *upstreamRefreshExecutor) ShouldRefresh(time.Time, *Auth) bool { return e.due }

func registerUpstreamRefreshAuth(t *testing.T, m *Manager, e *upstreamRefreshExecutor, valid bool) *Auth {
	t.Helper()
	m.SetHomeClientProvider(func() HomeClient { return nil })
	m.RegisterExecutor(e)
	expires := time.Now().Add(-time.Hour)
	if valid {
		expires = time.Now().Add(time.Hour)
	}
	a, err := m.Register(
		WithSkipPersist(t.Context()), &Auth{
			ID: t.Name(), Provider: e.Identifier(), Status: StatusActive,
			Metadata: map[string]any{
				"access_token": "synthetic-old-access", "refresh_token": "synthetic-grant",
				"expires_at": expires.Format(time.RFC3339Nano),
			},
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestUpstreamRefreshFailureBackoffAndExplicitForce(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusForbidden} {
		for _, valid := range []bool{false, true} {
			t.Run(
				fmt.Sprintf("%d/valid=%t", status, valid), func(t *testing.T) {
					failure := &Error{HTTPStatus: status, Message: "synthetic refresh rejection"}
					e := &upstreamRefreshExecutor{
						refreshFn: func(context.Context, *Auth) (
							*Auth,
							error,
						) {
							return nil, failure
						},
					}
					m := NewManager(nil, nil, nil)
					a := registerUpstreamRefreshAuth(t, m, e, valid)
					for range 2 {
						if _, err := m.refreshAuthForRequest(t.Context(), a.ID, ""); !errors.Is(err, failure) {
							t.Fatalf("refresh error=%v", err)
						}
					}
					if e.refreshes != 1 {
						t.Fatalf("refresh requests=%d, want one during backoff", e.refreshes)
					}
					if _, err := m.ForceRefreshAuth(t.Context(), a.ID); !errors.Is(err, failure) || e.refreshes != 2 {
						t.Fatalf("force refresh requests=%d error=%v", e.refreshes, err)
					}
					current, _ := m.GetByID(a.ID)
					if current.Unavailable == valid || current.refreshError == nil {
						t.Fatalf("refresh failure availability=%t cached=%v", current.Unavailable, current.refreshError)
					}
				},
			)
		}
	}
}

type upstreamRejectedGrant struct{ error }

func (e upstreamRejectedGrant) Unwrap() error                  { return e.error }
func (upstreamRejectedGrant) OAuthRefreshTerminalCode() string { return "invalid_grant" }

func TestUpstreamRejectedGrantStopsUntilCredentialChanges(t *testing.T) {
	for _, valid := range []bool{false, true} {
		t.Run(
			fmt.Sprint(valid), func(t *testing.T) {
				failure := upstreamRejectedGrant{&Error{HTTPStatus: 400, Message: `{"error":"invalid_grant"}`}}
				e := &upstreamRefreshExecutor{
					refreshFn: func(context.Context, *Auth) (
						*Auth,
						error,
					) {
						return nil, failure
					},
				}
				m := NewManager(nil, nil, nil)
				a := registerUpstreamRefreshAuth(t, m, e, valid)
				for range 2 {
					if _, err := m.ForceRefreshAuth(t.Context(), a.ID); !errors.Is(err, failure) {
						t.Fatalf("rejected grant error=%v", err)
					}
				}
				current, _ := m.GetByID(a.ID)
				if e.refreshes != 1 || !current.hasRejectedRefreshGrant() ||
					!current.NextRefreshAfter.IsZero() || current.Unavailable == valid {
					t.Fatalf(
						"grant state requests=%d unavailable=%t stopped=%t", e.refreshes, current.Unavailable,
						current.hasRejectedRefreshGrant(),
					)
				}
				current.Metadata["refresh_token"] = "synthetic-replacement-grant"
				if _, err := m.Update(WithSkipPersist(t.Context()), current); err != nil {
					t.Fatal(err)
				}
				if _, err := m.ForceRefreshAuth(t.Context(), a.ID); !errors.Is(err, failure) || e.refreshes != 2 {
					t.Fatalf("replacement grant requests=%d error=%v", e.refreshes, err)
				}
			},
		)
	}
}

func TestUpstreamRefreshCancelledBeforeDispatch(t *testing.T) {
	e := &upstreamRefreshExecutor{
		refreshFn: func(context.Context, *Auth) (*Auth, error) {
			t.Fatal("cancelled refresh reached executor")
			return nil, nil
		},
	}
	m := NewManager(nil, nil, nil)
	a := registerUpstreamRefreshAuth(t, m, e, false)
	for _, deadline := range []bool{false, true} {
		ctx, cancel := context.WithCancel(t.Context())
		if deadline {
			cancel()
			ctx, cancel = context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
		} else {
			cancel()
		}
		_, err := m.refreshAuthForRequest(ctx, a.ID, "")
		cancel()
		if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("cancelled refresh error=%v", err)
		}
	}
}

func TestUpstreamRefreshKeepsConcurrentRoutingAndRejectedNewToken(t *testing.T) {
	for _, mutation := range []string{"quota", "force", "rejected-token", "relogin"} {
		t.Run(
			mutation, func(t *testing.T) {
				m := NewManager(nil, nil, nil)
				e := &upstreamRefreshExecutor{}
				a := registerUpstreamRefreshAuth(t, m, e, false)
				e.refreshFn = func(_ context.Context, base *Auth) (*Auth, error) {
					next := base.Clone()
					next.Metadata["access_token"] = "synthetic-new-access"
					next.Metadata["expires_at"] = time.Now().Add(time.Hour).Format(time.RFC3339Nano)
					switch mutation {
					case "quota", "force":
						failure := &Error{HTTPStatus: 429, Message: "quota exhausted"}
						if mutation == "force" {
							failure.Code = ErrorCodeForceCooldown
						}
						m.MarkResult(
							t.Context(),
							executionResult(base, e.Identifier(), "target", failure, core.DispatchPhaseResponseStarted),
						)
					case "rejected-token":
						m.mu.Lock()
						m.auths[a.ID].rejectedAccessTokenSHA256 = AccessTokenSHA256(next)
						m.mu.Unlock()
					case "relogin":
						if err := m.Remove(WithSkipPersist(t.Context()), a.ID); err != nil {
							t.Fatal(err)
						}
						replacement := base.Clone()
						replacement.Metadata["access_token"] = "synthetic-login-access"
						replacement.Metadata["refresh_token"] = "synthetic-login-grant"
						if _, err := m.Register(WithAllowAuthRecreate(t.Context()), replacement); err != nil {
							t.Fatal(err)
						}
					}
					return next, nil
				}
				_, err := m.refreshAuthForRequest(t.Context(), a.ID, "")
				current, _ := m.GetByID(a.ID)
				if mutation == "relogin" {
					if err == nil || current.Metadata["access_token"] != "synthetic-login-access" {
						t.Fatalf("stale refresh error=%v token=%v", err, current.Metadata["access_token"])
					}
					return
				}
				if err != nil || current.Metadata["access_token"] != "synthetic-new-access" {
					t.Fatalf("refresh publication error=%v", err)
				}
				if mutation == "rejected-token" {
					if !current.hasRejectedAccessToken() {
						t.Fatal("refresh removed a rejection of its new access token")
					}
				} else if state, _ := findModelState(
					current, "target",
				); state == nil || !state.Unavailable || state.LastError == nil {
					t.Fatalf("concurrent %s state=%+v", mutation, state)
				}
			},
		)
	}
}

func TestUpstreamRefreshSaveCannotReplaceRuntimeState(t *testing.T) {
	store := &callbackAuthStore{}
	m := NewManager(store, nil, nil)
	e := &upstreamRefreshExecutor{
		refreshFn: func(_ context.Context, a *Auth) (*Auth, error) {
			a.Metadata["access_token"] = "synthetic-refreshed"
			return a, nil
		},
	}
	a := registerUpstreamRefreshAuth(t, m, e, false)
	store.save = func(saved *Auth) error {
		saved.Success = 900
		saved.Unavailable = true
		saved.Quota = QuotaState{Exceeded: true}
		saved.ModelStates = map[string]*ModelState{"injected": {Unavailable: true}}
		saved.rejectedAccessTokenSHA256 = AccessTokenSHA256(saved)
		saved.Metadata["saved"] = true
		saved.Label = "saved-label"
		return nil
	}
	if _, err := m.refreshAuthForRequest(t.Context(), a.ID, ""); err != nil {
		t.Fatal(err)
	}
	current, _ := m.GetByID(a.ID)
	if current.Success != 0 || current.Unavailable || current.Quota.Exceeded ||
		len(current.ModelStates) != 0 || current.hasRejectedAccessToken() ||
		current.Metadata["saved"] != true || current.Label != "saved-label" {
		t.Fatalf("store changed runtime or lost persistent fields: %+v", current)
	}
}

type upstreamRefreshTOS struct{ error }

func (e upstreamRefreshTOS) Unwrap() error                { return e.error }
func (upstreamRefreshTOS) OAuthRefreshTOSViolation() bool { return true }

func TestUpstreamRefreshRotatedTokenAndTOSPublication(t *testing.T) {
	for _, mode := range []string{
		"success", "cancelled", "store-failure", "guard-failure", "relogin", "ordinary-error",
	} {
		t.Run(
			mode, func(t *testing.T) {
				store := &callbackAuthStore{}
				m := NewManager(store, nil, nil)
				e := &upstreamRefreshExecutor{provider: "antigravity"}
				a := registerUpstreamRefreshAuth(t, m, e, false)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				failure := upstreamRefreshTOS{
					NewAntigravityTOSViolation(
						&Error{
							HTTPStatus: 403, Message: "synthetic native TOS refusal",
						}, 0,
					),
				}
				var savedTokens []string
				store.save = func(saved *Auth) error {
					savedTokens = append(savedTokens, authAccessToken(saved))
					if mode == "store-failure" {
						return errors.New("synthetic save failed")
					}
					return nil
				}
				e.refreshFn = func(_ context.Context, next *Auth) (*Auth, error) {
					next.Metadata["access_token"] = "synthetic-rotated-access"
					next.Metadata["expires_at"] = time.Now().Add(time.Hour).Format(time.RFC3339Nano)
					if mode == "cancelled" {
						cancel()
					}
					if mode == "guard-failure" {
						next.RefreshCommit = &rejectingRefreshGuard{}
					}
					if mode == "relogin" {
						replacement := a.Clone()
						replacement.Metadata["refresh_token"] = "synthetic-relogin-grant"
						if _, err := m.Update(WithSkipPersist(t.Context()), replacement); err != nil {
							t.Fatal(err)
						}
					}
					if mode == "ordinary-error" {
						return next, &Error{HTTPStatus: 403, Message: "ordinary project failure"}
					}
					return next, failure
				}
				_, err := m.refreshAuthForRequest(ctx, a.ID, "")
				current, _ := m.GetByID(a.ID)
				if err == nil {
					t.Fatal("refresh terminal error was discarded")
				}
				switch mode {
				case "success", "cancelled", "store-failure":
					if authAccessToken(current) != "synthetic-rotated-access" || !HasAntigravityTOSViolation(current) ||
						current.Metadata["refresh_token"] != "synthetic-grant" || !errors.Is(err, failure) {
						t.Fatalf(
							"rotation/TOS publication err=%v token=%q tos=%t", err, authAccessToken(current),
							HasAntigravityTOSViolation(current),
						)
					}
					if len(savedTokens) == 0 || savedTokens[0] != "synthetic-rotated-access" {
						t.Fatalf("save order=%v", savedTokens)
					}
					if mode == "store-failure" && !errors.Is(err, errAuthDurableStateUncertain) {
						t.Fatalf("lost save failure: %v", err)
					}
				default:
					if authAccessToken(current) != "synthetic-old-access" || HasAntigravityTOSViolation(current) {
						t.Fatalf(
							"rejected publication changed token/TOS: %q %t", authAccessToken(current),
							HasAntigravityTOSViolation(current),
						)
					}
				}
				if mode == "store-failure" {
					m.cancelPendingRefreshPersistence(a.ID)
				}
			},
		)
	}
}

func TestUpstreamFailedRefreshPreservesIndependentRoutingState(t *testing.T) {
	for _, hold := range []string{"quota", "force", "forbidden"} {
		for _, revoked := range []bool{false, true} {
			t.Run(
				fmt.Sprintf("%s/revoked=%t", hold, revoked), func(t *testing.T) {
					m := NewManager(nil, nil, nil)
					e := &upstreamRefreshExecutor{}
					a := registerUpstreamRefreshAuth(t, m, e, false)
					var before *Auth
					e.refreshFn = func(_ context.Context, base *Auth) (*Auth, error) {
						failure := &Error{HTTPStatus: 429, Message: "independent quota"}
						if hold == "force" {
							failure.Code = ErrorCodeForceCooldown
						}
						if hold == "forbidden" {
							failure.HTTPStatus, failure.Message = 403, "independent account refusal"
						}
						failure = failure.WithExecutionDisposition(
							core.ExecutionDisposition{
								DispatchPhase:  core.DispatchPhaseResponseStarted,
								Outcome:        core.ExecutionOutcomeRejectedBeforeProcessing,
								RetryDirective: core.RetryDirectiveNextAuth,
								EffectScope:    core.StateEffectScopeCredential,
							}, 0,
						)
						m.MarkResult(
							t.Context(),
							executionResult(base, e.Identifier(), "target", failure, core.DispatchPhaseResponseStarted),
						)
						before, _ = m.GetByID(a.ID)
						if revoked {
							return nil, upstreamRejectedGrant{&Error{HTTPStatus: 400, Message: "invalid_grant"}}
						}
						return nil, &Error{HTTPStatus: 503, Message: "refresh endpoint unavailable"}
					}
					if _, err := m.refreshAuthForRequest(t.Context(), a.ID, ""); err == nil {
						t.Fatal("refresh failure was not returned")
					}
					current, _ := m.GetByID(a.ID)
					if before == nil || current == nil || before.LastError == nil || current.LastError == nil ||
						current.Status != before.Status || current.StatusMessage != before.StatusMessage ||
						current.Unavailable != before.Unavailable ||
						!current.NextRetryAfter.Equal(before.NextRetryAfter) ||
						current.Quota.Exceeded != before.Quota.Exceeded ||
						current.ResetAuthority != before.ResetAuthority ||
						current.LastError.Message != before.LastError.Message || current.refreshError == nil {
						t.Fatalf("failed refresh replaced independent %s: before=%+v after=%+v", hold, before, current)
					}
				},
			)
		}
	}
}

func TestUpstreamInvalidGrantTextKeepsExplicitReplayBoundary(t *testing.T) {
	for _, err := range []error{
		errors.New("invalid_grant"),
		(&Error{HTTPStatus: 400, Message: "invalid_grant"}).WithExecutionDisposition(
			core.ExecutionDisposition{
				DispatchPhase: core.DispatchPhaseMaybeSent, Outcome: core.ExecutionOutcomeUnknown,
				RetryDirective: core.RetryDirectiveNoRetry, EffectScope: core.StateEffectScopeRequest,
			}, 0,
		),
	} {
		got := executionDispositionForError(err, core.DispatchPhaseMaybeSent)
		if retryDirectiveAllowsRedispatch(got) || got.Outcome != core.ExecutionOutcomeUnknown ||
			got.RetryDirective != core.RetryDirectiveNoRetry {
			t.Fatalf("plain grant text expanded retry: %+v (%s)", got, strings.TrimSpace(err.Error()))
		}
	}
}
