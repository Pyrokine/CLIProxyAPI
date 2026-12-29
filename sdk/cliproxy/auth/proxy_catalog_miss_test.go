package auth

import (
	"net/http"
	"testing"
	"time"

	core "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
)

const catalogMissBody = `{"error":{"type":"invalid_request_error","code":"model_not_found",` +
	`"message":"unknown provider for model upstream-name"}}`

func TestProxyCatalogMissOnlyBacksOffExactRoute(t *testing.T) {
	mgr, a := newExecutionOutcomeTestManager(t, &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive})
	result := executionResult(
		a,
		a.Provider,
		"alias",
		&statusBearingError{status: http.StatusBadRequest, msg: catalogMissBody},
		core.DispatchPhaseResponseStarted,
	)
	mgr.MarkResult(t.Context(), result)
	current := getExecutionOutcomeTestAuth(t, mgr, a.ID)
	state := current.ModelStates["alias"]
	if state == nil || !state.Unavailable || state.NextRetryAfter.Sub(state.UpdatedAt) != time.Minute ||
		state.LastError == nil || state.LastError.HTTPStatus != http.StatusBadRequest ||
		state.LastError.Code != "model_not_found" || state.Quota.Exceeded {
		t.Fatalf("unexpected model state: %+v", state)
	}
	if blocked, _, _ := isAuthBlockedForModel(current, "sibling", time.Now()); blocked {
		t.Fatal("catalog miss blocked an unrelated model")
	}
	mgr.MarkResult(t.Context(), executionResult(current, a.Provider, "alias", nil, core.DispatchPhaseResponseStarted))
	current = getExecutionOutcomeTestAuth(t, mgr, a.ID)
	if state := current.ModelStates["alias"]; state.Unavailable || state.LastError != nil ||
		!state.NextRetryAfter.IsZero() {
		t.Fatal("successful retry did not clear the catalog miss")
	}
}

func TestProxyCatalogMissProgression(t *testing.T) {
	now := time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)
	result := Result{Error: &Error{HTTPStatus: http.StatusBadRequest, Message: catalogMissBody}}
	state := &ModelState{}
	for _, minutes := range []int{1, 2, 4, 8, 16, 32, 64, 128, 256, 512, 720, 720} {
		applyExactModelFailure(state, "model", result, now, false)
		applyExactModelFailure(state, "model", result, now.Add(20*time.Second), false)
		if wait := state.NextRetryAfter.Sub(now); wait != time.Duration(minutes)*time.Minute {
			t.Fatalf("wait = %s, want %d minutes", wait, minutes)
		}
		now = state.NextRetryAfter.Add(time.Second)
	}
	clearModelStateOnSuccess(state, now)
	applyExactModelFailure(state, "model", result, now, false)
	if state.NextRetryAfter.Sub(now) != time.Minute {
		t.Fatal("recovered route retained escalation history")
	}
}

func TestProxyCatalogMissRequiresStructuredBadRequest(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name, body    string
		status        int
		hint, current time.Duration
		disabled      bool
		want          time.Duration
	}{
		{
			name: "definitive", status: 400, want: 12 * time.Hour,
			body: `{"error":{"code":"model_not_found","message":"retired"}}`,
		},
		{name: "generic 404", body: catalogMissBody, status: 404, want: 12 * time.Hour},
		{
			name: "missing name", status: 400, want: 12 * time.Hour,
			body: `{"error":{"code":"model_not_found","message":"unknown provider for model "}}`,
		},
		{
			name: "missing code", status: 400, want: 12 * time.Hour,
			body: `{"error":{"type":"model_not_found","message":"unknown provider for model m"}}`,
		},
		{name: "server hint", body: catalogMissBody, status: 400, hint: 10 * time.Second, want: 10 * time.Second},
		{name: "existing wait", body: catalogMissBody, status: 400, current: time.Hour, want: time.Hour},
		{name: "disabled", body: catalogMissBody, status: 400, disabled: true},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				result := Result{Error: &Error{HTTPStatus: tc.status, Message: tc.body}}
				if tc.hint > 0 {
					result.RetryAfter = &tc.hint
				}
				state := &ModelState{}
				if tc.current > 0 {
					state.NextRetryAfter = now.Add(tc.current)
				}
				applyExactModelFailure(state, "model", result, now, tc.disabled)
				if tc.disabled {
					if state.Unavailable || !state.NextRetryAfter.IsZero() {
						t.Fatal("disabled cooling scheduled a retry")
					}
				} else if got := state.NextRetryAfter.Sub(now); got != tc.want {
					t.Fatalf("wait = %s, want %s", got, tc.want)
				}
			},
		)
	}
}
