package auth

import (
	"net/http"
	"testing"
	"time"

	core "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
)

func TestRecoveryIgnoresLateFailureAfterSuccess(t *testing.T) {
	const model = "previously-unavailable"
	mgr, a := newExecutionOutcomeTestManager(
		t, &Auth{
			ID: t.Name(), Provider: "codex", Status: StatusActive,
			ModelStates: map[string]*ModelState{
				model: {
					Status: StatusError, Unavailable: true, Generation: 3,
					NextRetryAfter: time.Now().Add(-time.Minute), LastError: &Error{HTTPStatus: http.StatusNotFound},
				},
			},
		},
	)
	old := executionResult(
		a,
		a.Provider,
		model,
		executionOutcomeStatusError{status: 404},
		core.DispatchPhaseResponseStarted,
	)
	newer := executionResult(a, a.Provider, model, nil, core.DispatchPhaseResponseStarted)
	mgr.MarkResult(t.Context(), newer)
	mgr.MarkResult(t.Context(), old)
	current := getExecutionOutcomeTestAuth(t, mgr, a.ID)
	if state := current.ModelStates[model]; state == nil || state.Unavailable || state.LastError != nil ||
		current.Failed != 0 {
		t.Fatalf("late failure overrode recovery: %+v", state)
	}
	mgr.MarkResult(
		t.Context(),
		executionResult(current, a.Provider, model, old.Error, core.DispatchPhaseResponseStarted),
	)
	if state := getExecutionOutcomeTestAuth(t, mgr, a.ID).ModelStates[model]; !state.Unavailable {
		t.Fatal("a failure from the current generation was ignored")
	}
}

func TestQuotaObservationReplacementFromSnapshot(t *testing.T) {
	const signal = "X-Codex-Primary-Used-Percent"
	mgr, a := newExecutionOutcomeTestManager(
		t, &Auth{
			ID: t.Name(), Provider: "codex", Status: StatusActive,
			Metadata: map[string]any{"account_id": "one", "access_token": "first"},
			Quota:    QuotaState{ObservedAt: time.Now(), Signals: map[string]string{signal: "42"}},
			ModelStates: map[string]*ModelState{
				"model-a": {
					Quota: QuotaState{ObservedAt: time.Now(), Signals: map[string]string{signal: "31"}},
				},
			},
		},
	)
	current := getExecutionOutcomeTestAuth(t, mgr, a.ID)
	current.Metadata["account_id"] = "two"
	current.Metadata["access_token"] = "second"
	updated, err := mgr.Update(WithSkipPersist(t.Context()), current)
	if err != nil {
		t.Fatal(err)
	}
	if !updated.Quota.ObservedAt.IsZero() || len(updated.Quota.Signals) != 0 {
		t.Fatal("replacing an account from an SDK snapshot copied its previous quota")
	}
	if state := updated.ModelStates["model-a"]; state != nil &&
		(!state.Quota.ObservedAt.IsZero() || len(state.Quota.Signals) != 0) {
		t.Fatal("replacement retained the previous account's model quota")
	}
}

func TestQuotaObservationAcrossDisableAndReEnable(t *testing.T) {
	for _, mode := range []string{"update", "reload"} {
		t.Run(
			mode, func(t *testing.T) {
				const signal = "X-Codex-Primary-Used-Percent"
				observed := time.Now().Add(-time.Minute)
				entry := &Auth{
					ID: t.Name(), Provider: "codex", Status: StatusActive, FileName: "sample.json",
					Metadata: map[string]any{"account_id": "a", "access_token": "test"},
				}
				store := &countingStore{list: []*Auth{entry}}
				mgr := NewManager(store, nil, nil)
				loaded := entry.Clone()
				loaded.Quota = QuotaState{ObservedAt: observed, Signals: map[string]string{signal: "42"}}
				registered, err := mgr.Register(WithSkipPersist(t.Context()), loaded)
				if err != nil {
					t.Fatal(err)
				}
				late := executionResult(
					registered,
					registered.Provider,
					"model-a",
					executionOutcomeStatusError{status: http.StatusTooManyRequests},
					core.DispatchPhaseResponseStarted,
				)
				apply := func() *Auth {
					t.Helper()
					if mode == "reload" {
						err = mgr.Load(t.Context())
					} else {
						_, err = mgr.Update(WithSkipPersist(t.Context()), entry.Clone())
					}
					if err != nil {
						t.Fatal(err)
					}
					return getExecutionOutcomeTestAuth(t, mgr, entry.ID)
				}
				for _, disabled := range []bool{true, false} {
					entry.Disabled = disabled
					entry.Status = StatusActive
					if disabled {
						entry.Status = StatusDisabled
					}
					current := apply()
					if current.Disabled != disabled || !current.Quota.ObservedAt.Equal(observed) ||
						current.Quota.Signals[signal] != "42" {
						t.Fatalf("disabled=%v lost same-account quota: %+v", disabled, current.Quota)
					}
				}
				mgr.MarkResult(t.Context(), late)
				current := getExecutionOutcomeTestAuth(t, mgr, entry.ID)
				if current.Quota.Exceeded || current.Unavailable || current.Failed != 0 {
					t.Fatal("pre-disable failure marked the re-enabled credential unavailable")
				}
				entry.Metadata["account_id"] = "b"
				entry.Metadata["access_token"] = "other"
				replacement := apply()
				if !replacement.Quota.ObservedAt.IsZero() || len(replacement.Quota.Signals) != 0 {
					t.Fatal("replacement inherited a different account's quota")
				}
			},
		)
	}
}
