package auth

import (
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/home"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
)

func newTOSAuth(id string) *Auth {
	return &Auth{
		ID: id, Provider: "antigravity", Status: StatusActive, Metadata: map[string]any{
			"access_token": "synthetic-access-" + id, "refresh_token": "synthetic-grant-" + id,
		},
	}
}

func terminalTOSResult(a *Auth, pauseGeneration uint64) Result {
	err := NewAntigravityTOSViolation(
		&Error{HTTPStatus: http.StatusForbidden, Message: "TOS_VIOLATION"}, pauseGeneration,
	)
	return executionResult(a, a.Provider, "model-a", err, cliproxyexecutor.DispatchPhaseResponseStarted)
}

func TestAntigravityTOSCredentialLifecycle(t *testing.T) {
	manager, original := newExecutionOutcomeTestManager(t, newTOSAuth("lifecycle"))
	ctx := t.Context()
	denied := terminalTOSResult(original, 0)
	success := executionResult(
		original, original.Provider, "model-a", nil, cliproxyexecutor.DispatchPhaseResponseStarted,
	)
	manager.MarkResult(ctx, denied)
	manager.MarkResult(ctx, success)
	if _, _, err := manager.ResetQuota(ctx, original.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := manager.ResetCooldown(ctx, original.ID); err != nil {
		t.Fatal(err)
	}
	manager.SetConfig(&config.Config{DisableCooling: true})
	stopped := getExecutionOutcomeTestAuth(t, manager, original.ID)
	if !HasAntigravityTOSViolation(
		stopped,
	) || stopped.Status != StatusDisabled || stopped.Disabled || stopped.Success != 0 ||
		stopped.LastError == nil ||
		stopped.LastError.Code != antigravityTOSCode ||
		!stopped.NextRetryAfter.IsZero() {
		t.Fatalf("terminal state was reset or conflated with the administrator's setting: %+v", stopped)
	}
	if _, err := manager.Update(WithSkipPersist(ctx), original.Clone()); err != nil {
		t.Fatal(err)
	}
	stopped = getExecutionOutcomeTestAuth(t, manager, original.ID)
	if !HasAntigravityTOSViolation(stopped) {
		t.Fatal("an old credential file observation cleared the stop")
	}

	update := stopped.Clone()
	update.Disabled = true
	update.Status = StatusDisabled
	administrativelyDisabled, err := manager.Update(ctx, update)
	if err != nil || administrativelyDisabled == nil || !administrativelyDisabled.Disabled {
		t.Fatalf("administrator disable after TOS: %v", err)
	}
	replacement := administrativelyDisabled.Clone()
	replacement.Metadata["access_token"] = "replacement-access"
	replacement.Metadata["refresh_token"] = "replacement-grant"
	newGrant, err := manager.Update(ctx, replacement)
	if err != nil || newGrant == nil || !newGrant.Disabled || HasAntigravityTOSViolation(newGrant) {
		t.Fatalf("replacement inherited old terminal state or lost the administrator disable: %+v, %v", newGrant, err)
	}
}

func TestAntigravityTOSAuthorizedEnableRejectsInFlightOldEvidence(t *testing.T) {
	for _, conditional := range []bool{false, true} {
		name := "expected generation"
		if conditional {
			name = "conditional inspection status"
		}
		t.Run(
			name, func(t *testing.T) {
				manager, original := newExecutionOutcomeTestManager(t, newTOSAuth("explicit-enable"))
				ctx := t.Context()
				denied := terminalTOSResult(original, 0)
				manager.MarkResult(ctx, denied)
				stopped := getExecutionOutcomeTestAuth(t, manager, original.ID)
				update := stopped.Clone()
				update.Status = StatusActive
				update.StatusMessage = ""
				publication := WithAntigravityTOSReenable(WithDurableAuthPublication(ctx))
				var recovered *Auth
				var err error
				if conditional {
					recovered, err = manager.MergePersistentUpdateConditional(
						publication, stopped, update, func(reserve func() bool) bool { return reserve() },
					)
				} else {
					recovered, err = manager.Update(WithExpectedAuthGeneration(publication, stopped.Generation), update)
				}
				if err != nil || recovered == nil || recovered.Status != StatusActive ||
					HasAntigravityTOSViolation(recovered) ||
					recovered.LastError != nil {
					t.Fatalf("authorized enable did not clear the terminal state: %+v, %v", recovered, err)
				}
				manager.MarkResult(ctx, denied)
				manager.MarkResult(ctx, terminalTOSResult(stopped, 0))
				if current := getExecutionOutcomeTestAuth(
					t, manager, original.ID,
				); HasAntigravityTOSViolation(current) || current.Status != StatusActive {
					t.Fatal("old evidence stopped an explicitly re-enabled credential")
				}
			},
		)
	}
}

func TestAntigravityTOSRequiresTypedEvidenceAndExactCredential(t *testing.T) {
	for _, tc := range []struct {
		name        string
		changeAuth  func(*Auth)
		change      func(*Result)
		replace     bool
		homeEnabled bool
	}{
		{
			name:   "plain 403",
			change: func(r *Result) { r.Error = &Error{HTTPStatus: http.StatusForbidden, Message: "TOS_VIOLATION"} },
		},
		{
			name:   "persisted code alone",
			change: func(r *Result) { r.Error = &Error{HTTPStatus: http.StatusForbidden, Code: antigravityTOSCode} },
		},
		{
			name:   "unknown result",
			change: func(r *Result) { r.Disposition.Outcome = cliproxyexecutor.ExecutionOutcomeUnknown },
		},
		{
			name:   "downstream committed",
			change: func(r *Result) { r.Disposition.DispatchPhase = cliproxyexecutor.DispatchPhaseDownstreamCommitted },
		},
		{name: "another provider result", change: func(r *Result) { r.Provider = "openai" }},
		{
			name:       "explicit API key",
			changeAuth: func(a *Auth) { a.Attributes = map[string]string{AttributeAuthKind: AuthKindAPIKey} },
		},
		{
			name:       "compatibility route",
			changeAuth: func(a *Auth) { a.Attributes = map[string]string{"compat_name": "synthetic"} },
		},
		{
			name: "OAuth label without token", changeAuth: func(a *Auth) {
				a.Metadata = map[string]any{AttributeAuthKind: AuthKindOAuth, "email": "synthetic@invalid"}
			},
		},
		{
			name: "administrator disabled",
			changeAuth: func(
				a *Auth,
			) {
				a.Disabled = true
				a.Status = StatusDisabled
				a.StatusMessage = "administrator"
			},
		},
		{name: "replaced credential", replace: true},
		{name: "Home owns credential", homeEnabled: true},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				credential := newTOSAuth("eligibility")
				if tc.changeAuth != nil {
					tc.changeAuth(credential)
				}
				manager, original := newExecutionOutcomeTestManager(t, credential)
				ctx := t.Context()
				if tc.homeEnabled {
					manager.SetConfig(
						&config.Config{
							Home:        config.HomeConfig{Enabled: true},
							Antigravity: config.AntigravityConfig{TOSPauseWindow: "1m"},
						},
					)
					ctx = home.WithClientScope(ctx, home.ClientScope{Enabled: true})
				}
				denied := terminalTOSResult(original, 0)
				if tc.change != nil {
					tc.change(&denied)
				}
				if tc.replace {
					updated := original.Clone()
					updated.Metadata["refresh_token"] = "updated-grant"
					if _, err := manager.Update(ctx, updated); err != nil {
						t.Fatal(err)
					}
				}
				manager.MarkResult(ctx, denied)
				current := getExecutionOutcomeTestAuth(t, manager, original.ID)
				if HasAntigravityTOSViolation(current) ||
					credential.Disabled && (!current.Disabled || current.StatusMessage != "administrator") {
					t.Fatalf("ineligible result changed terminal/admin state: %+v", current)
				}
			},
		)
	}
}

func TestAntigravityTOSPauseIsOptInAndScopedToPolicyGeneration(t *testing.T) {
	manager, first := newExecutionOutcomeTestManager(t, newTOSAuth("first"))
	ctx := t.Context()
	second, err := manager.Register(ctx, newTOSAuth("second"))
	if err != nil {
		t.Fatal(err)
	}
	third, err := manager.Register(ctx, newTOSAuth("third"))
	if err != nil {
		t.Fatal(err)
	}
	manager.MarkResult(ctx, terminalTOSResult(first, 0))
	if _, err = second.CheckAntigravityTOS(ctx); err != nil {
		t.Fatalf("the default armed a pause: %v", err)
	}
	enabled := &config.Config{Antigravity: config.AntigravityConfig{TOSPauseWindow: "1m"}}
	manager.SetConfig(enabled)
	generation, err := second.CheckAntigravityTOS(ctx)
	if err != nil || generation == 0 {
		t.Fatalf("pause generation = %d, %v", generation, err)
	}
	manager.MarkResult(ctx, terminalTOSResult(second, generation))
	_, blocked := third.CheckAntigravityTOS(ctx)
	if statusCodeFromError(blocked) != http.StatusServiceUnavailable {
		t.Fatalf("healthy credential should be temporarily paused: %v", blocked)
	}
	manager.MarkResult(
		ctx, executionResult(third, third.Provider, "model-a", blocked, cliproxyexecutor.DispatchPhaseNotSent),
	)
	other := third.Clone()
	other.Provider = "gemini-cli"
	if _, err = other.CheckAntigravityTOS(ctx); err != nil {
		t.Fatalf("Antigravity paused an unrelated provider: %v", err)
	}
	if current := getExecutionOutcomeTestAuth(
		t, manager, third.ID,
	); current.Status != StatusActive || current.LastError != nil || current.Unavailable || current.Failed != 0 {
		t.Fatalf("pool pause modified an otherwise healthy credential: %+v", current)
	}
	manager.SetConfig(&config.Config{Antigravity: config.AntigravityConfig{TOSPauseWindow: "0s"}})
	if _, err = third.CheckAntigravityTOS(ctx); err != nil {
		t.Fatalf("disabling the setting did not clear the old pause: %v", err)
	}
	if _, err = second.CheckAntigravityTOS(ctx); statusCodeFromError(err) != http.StatusForbidden {
		t.Fatalf("turning off the pool pause restored a terminal credential: %v", err)
	}
	manager.SetConfig(enabled)
	fourth, err := manager.Register(ctx, newTOSAuth("fourth"))
	if err != nil {
		t.Fatal(err)
	}
	manager.MarkResult(ctx, terminalTOSResult(third, generation))
	if current := getExecutionOutcomeTestAuth(t, manager, third.ID); !HasAntigravityTOSViolation(current) {
		t.Fatal("the policy epoch incorrectly discarded current credential evidence")
	}
	if _, err = fourth.CheckAntigravityTOS(ctx); err != nil {
		t.Fatalf("a response from the previous policy recreated the pause: %v", err)
	}
	newGeneration, err := fourth.CheckAntigravityTOS(ctx)
	if err != nil || newGeneration == generation {
		t.Fatalf("re-enabling reused the pause policy = %d, %v", newGeneration, err)
	}
	manager.MarkResult(ctx, terminalTOSResult(fourth, newGeneration))
	manager.mu.Lock()
	manager.antigravityPause.until = time.Now().Add(-time.Nanosecond)
	manager.mu.Unlock()
	fifth, err := manager.Register(ctx, newTOSAuth("fifth"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = fifth.CheckAntigravityTOS(ctx); err != nil {
		t.Fatalf("expired pause still blocks healthy credentials: %v", err)
	}
	if _, err = fourth.CheckAntigravityTOS(ctx); !errors.As(
		err, new(*Error),
	) || statusCodeFromError(err) != http.StatusForbidden {
		t.Fatalf("expired pause restored the violating credential: %v", err)
	}
}
