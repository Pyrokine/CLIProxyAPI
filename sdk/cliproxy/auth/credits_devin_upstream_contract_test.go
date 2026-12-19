package auth

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	core "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
)

type upstreamQuotaError struct {
	error
	exhausted bool
}

func (e upstreamQuotaError) Unwrap() error                     { return e.error }
func (e upstreamQuotaError) IsAntigravityQuotaExhausted() bool { return e.exhausted }

type upstreamCreditsExecutor struct {
	roundExecutor
	attempts []string
	mode     string
}

func (e *upstreamCreditsExecutor) Execute(ctx context.Context, a *Auth, _ core.Request, _ core.Options) (
	core.Response,
	error,
) {
	paid := AntigravityCreditsRequested(ctx)
	e.attempts = append(e.attempts, fmt.Sprintf("%s/paid=%t", a.ID, paid))
	if paid || e.mode == "free-first" && a.ID == "b" {
		return core.Response{Payload: []byte("synthetic success")}, nil
	}
	if e.mode == "ordinary-rate" {
		return core.Response{}, upstreamQuotaError{error: &Error{HTTPStatus: 429, Message: "RATE_LIMIT_EXCEEDED"}}
	}
	if e.mode == "unknown" {
		return core.Response{}, (&Error{HTTPStatus: 429, Message: "quota exhausted"}).WithExecutionDisposition(
			core.ExecutionDisposition{
				DispatchPhase: core.DispatchPhaseResponseStarted, Outcome: core.ExecutionOutcomeUnknown,
				RetryDirective: core.RetryDirectiveNoRetry, EffectScope: core.StateEffectScopeRequest,
			}, 0,
		)
	}
	if e.mode == "payment-then-quota" && a.ID == "a" || e.mode == "budget" {
		return core.Response{}, &Error{HTTPStatus: 402, Message: "payment required"}
	}
	return core.Response{}, upstreamQuotaError{
		error: &Error{HTTPStatus: 429, Message: "quota exhausted"}, exhausted: true,
	}
}

func TestUpstreamCreditsRespectFreeFirstPaymentBudgetAndReplay(t *testing.T) {
	for _, test := range []struct {
		mode        string
		optIn       bool
		budget      int
		want        []string
		wantSuccess bool
	}{
		{"free-first", true, 2, []string{"a/paid=false", "b/paid=false"}, true},
		{"payment-then-quota", true, 2, []string{"a/paid=false", "b/paid=false", "b/paid=true"}, true},
		{"payment-then-quota", false, 2, []string{"a/paid=false", "b/paid=false"}, false},
		{"budget", true, 1, []string{"a/paid=false"}, false},
		{"ordinary-rate", true, 2, []string{"a/paid=false", "b/paid=false"}, false},
		{"unknown", true, 2, []string{"a/paid=false"}, false},
	} {
		t.Run(
			fmt.Sprintf("%s/opt-in=%t", test.mode, test.optIn), func(t *testing.T) {
				m := NewManager(nil, &FillFirstSelector{}, nil)
				m.SetHomeClientProvider(func() HomeClient { return nil })
				m.SetConfig(&config.Config{QuotaExceeded: config.QuotaExceeded{AntigravityCredits: test.optIn}})
				m.SetRetryConfig(0, 0, test.budget)
				e := &upstreamCreditsExecutor{provider: "antigravity", mode: test.mode}
				m.RegisterExecutor(e)
				for _, id := range []string{"a", "b"} {
					if _, err := m.Register(
						WithSkipPersist(t.Context()), &Auth{ID: id, Provider: "antigravity", Status: StatusActive},
					); err != nil {
						t.Fatal(err)
					}
				}
				registerReservationContextModels(t, "antigravity", "claude-sonnet-synthetic", "a", "b")
				_, err := m.Execute(
					t.Context(), []string{"antigravity"}, core.Request{Model: "claude-sonnet-synthetic"},
					core.Options{},
				)
				if (err == nil) != test.wantSuccess || !reflect.DeepEqual(e.attempts, test.want) {
					t.Fatalf("attempts=%v want=%v error=%v", e.attempts, test.want, err)
				}
			},
		)
	}
}

func TestUpstreamCreditsCandidatesNeedTargetQuotaAndHonorExclusions(t *testing.T) {
	m := NewManager(nil, &FillFirstSelector{}, nil)
	m.SetHomeClientProvider(func() HomeClient { return nil })
	m.RegisterExecutor(&roundExecutor{provider: "antigravity"})
	const model = "claude-credits-target"
	now := time.Now()
	for _, test := range []struct {
		id     string
		mutate func(*Auth)
		want   bool
	}{
		{"target", func(*Auth) {}, true},
		{"healthy", func(a *Auth) { a.ModelStates = nil }, false},
		{
			"other-model",
			func(a *Auth) { a.ModelStates["other"] = a.ModelStates[model]; delete(a.ModelStates, model) }, false,
		},
		{
			"credential-quota", func(a *Auth) {
				a.StateEffectScope = core.StateEffectScopeCredential
				a.Unavailable = true
				a.Quota.Exceeded = true
			}, false,
		},
		{
			"legacy-credential-quota",
			func(a *Auth) { a.ModelStates = nil; a.Unavailable = true; a.Quota.Exceeded = true }, false,
		},
		{"operator", func(a *Auth) { a.ResetAuthority = StateResetAuthorityOperator }, false},
		{"payment", func(a *Auth) { a.LastError = &Error{HTTPStatus: 402} }, false},
		{"rejected", func(a *Auth) { a.rejectedAccessTokenSHA256 = AccessTokenSHA256(a) }, false},
		{
			"rate", func(a *Auth) {
				a.ModelStates[model].LastError = errorForResult(
					upstreamQuotaError{
						error: &Error{
							HTTPStatus: 429, Message: "rate limited",
						},
					},
				)
			}, false,
		},
		{
			"force",
			func(a *Auth) { a.ModelStates[model].LastError = &Error{Code: ErrorCodeForceCooldown, HTTPStatus: 429} },
			false,
		},
	} {
		t.Run(
			test.id, func(t *testing.T) {
				a := &Auth{
					ID: test.id, Provider: "antigravity", Status: StatusActive,
					Metadata: map[string]any{"access_token": "synthetic-" + test.id},
					ModelStates: map[string]*ModelState{
						model: {
							Unavailable: true, NextRetryAfter: now.Add(time.Hour),
							Quota: QuotaState{Exceeded: true, NextRecoverAt: now.Add(time.Hour)},
						},
					},
				}
				test.mutate(a)
				registered, err := m.Register(WithSkipPersist(t.Context()), a)
				if err != nil {
					t.Fatal(err)
				}
				defer func() {
					if err := m.Remove(WithSkipPersist(t.Context()), registered.ID); err != nil {
						t.Errorf("remove test credential: %v", err)
					}
				}()
				registerReservationContextModels(t, "antigravity", model, a.ID)
				round := &retryRoundState{attempted: map[string]struct{}{}, maxCredentials: 1}
				ctx := context.WithValue(t.Context(), retryRoundContextKey{}, round)
				got := m.findAllAntigravityCreditsCandidateAuths(ctx, model, core.Options{})
				if (len(got) == 1) != test.want {
					t.Fatalf("candidate count=%d want=%t", len(got), test.want)
				}
				if test.want {
					opts := core.Options{Metadata: map[string]any{ExcludedAuthIDsMetadataKey: []string{a.ID}}}
					if len(m.findAllAntigravityCreditsCandidateAuths(ctx, model, opts)) != 0 {
						t.Fatal("excluded credential became paid candidate")
					}
					round.attempted["different"] = struct{}{}
					if len(m.findAllAntigravityCreditsCandidateAuths(ctx, model, core.Options{})) != 0 {
						t.Fatal("paid candidate exceeded actual attempt budget")
					}
				}
			},
		)
	}
}

func TestUpstreamCreditsPreferAffinityAcrossHintBuckets(t *testing.T) {
	s := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{Fallback: &FillFirstSelector{}})
	defer s.Stop()
	m := NewManager(nil, s, nil)
	m.SetHomeClientProvider(func() HomeClient { return nil })
	m.RegisterExecutor(&roundExecutor{provider: "antigravity"})
	const model = "claude-affinity-credits"
	var auths []*Auth
	for _, id := range []string{"a-known", "b-bound-unknown"} {
		a, err := m.Register(
			WithSkipPersist(t.Context()), &Auth{
				ID: id, Provider: "antigravity", ModelStates: map[string]*ModelState{
					model: {
						Unavailable: true, NextRetryAfter: time.Now().Add(time.Hour),
						Quota: QuotaState{Exceeded: true},
					},
				},
			},
		)
		if err != nil {
			t.Fatal(err)
		}
		auths = append(auths, a)
	}
	registerReservationContextModels(t, "antigravity", model, "a-known", "b-bound-unknown")
	SetAntigravityCreditsHint("a-known", AntigravityCreditsHint{Known: true, Available: true, UpdatedAt: time.Now()})
	defer antigravityCreditsHintByAuth.Delete("a-known")
	opts := core.Options{Headers: map[string][]string{"X-Session-Id": {"paid-affinity"}}, Metadata: map[string]any{}}
	bound := auths[1].Clone()
	bound.ModelStates = nil
	if _, err := s.Pick(t.Context(), "antigravity", model, opts, []*Auth{bound}); err != nil {
		t.Fatal(err)
	}
	ctx := context.WithValue(t.Context(), retryRoundContextKey{}, &retryRoundState{attempted: map[string]struct{}{}})
	candidates := m.findAllAntigravityCreditsCandidateAuths(ctx, model, opts)
	if len(candidates) != 2 || candidates[0].auth.ID != "b-bound-unknown" {
		t.Fatalf("affinity candidates=%+v", candidates)
	}
	s.SetRebindOn("never")
	if got := m.findAllAntigravityCreditsCandidateAuths(
		ctx, model, opts,
	); len(got) != 1 || got[0].auth.ID != "b-bound-unknown" {
		t.Fatalf("never affinity candidates=%+v", got)
	}
}

type upstreamDevinQuota struct{ error }

func (e upstreamDevinQuota) Unwrap() error             { return e.error }
func (upstreamDevinQuota) IsDevinQuotaExhausted() bool { return true }

func TestUpstreamDevinModelCoolingDefaultAndInFlightHotUpdate(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(
			fmt.Sprint(enabled), func(t *testing.T) {
				m := NewManager(nil, nil, nil)
				a, err := m.Register(
					WithSkipPersist(t.Context()), &Auth{ID: t.Name(), Provider: "devin", Status: StatusActive},
				)
				if err != nil {
					t.Fatal(err)
				}
				failure := upstreamDevinQuota{
					(&Error{HTTPStatus: 429, Message: "daily quota exhausted"}).WithExecutionDisposition(
						core.ExecutionDisposition{
							DispatchPhase:  core.DispatchPhaseResponseStarted,
							Outcome:        core.ExecutionOutcomeRejectedBeforeProcessing,
							RetryDirective: core.RetryDirectiveNextAuth, EffectScope: core.StateEffectScopeCredential,
						}, 0,
					),
				}
				result := executionResult(a, "devin", "paid", failure, core.DispatchPhaseResponseStarted)
				m.SetConfig(&config.Config{Devin: config.DevinConfig{ModelLevelCooling: enabled}})
				m.MarkResult(t.Context(), result)
				current, _ := m.GetByID(a.ID)
				paid, _, _ := isAuthBlockedForModel(current, "paid", time.Now())
				free, _, _ := isAuthBlockedForModel(current, "free", time.Now())
				if !paid || free == enabled {
					t.Fatalf("enabled=%t paid blocked=%t free blocked=%t", enabled, paid, free)
				}
				got := normalizeResultDisposition(result)
				if got.RetryDirective != core.RetryDirectiveNextAuth ||
					got.Outcome != core.ExecutionOutcomeRejectedBeforeProcessing {
					t.Fatalf("replay semantics changed: %+v", got)
				}
			},
		)
	}
}

func TestUpstreamDevinObservationFreshnessAndIndependentFailures(t *testing.T) {
	now := time.Now()
	for _, mode := range []string{"fresh", "stale", "future", "missing", "exhausted", "independent-error", "operator"} {
		t.Run(
			mode, func(t *testing.T) {
				state := &ModelState{
					Unavailable: true, Status: StatusError, NextRetryAfter: now.Add(time.Hour),
					UpdatedAt: now.Add(-time.Minute), Quota: QuotaState{Exceeded: true},
					LastError: &Error{HTTPStatus: 429},
				}
				a := &Auth{
					ID: "devin-observation", Provider: "devin", Status: StatusError, Unavailable: true,
					UpdatedAt: now.Add(time.Second), ModelStates: map[string]*ModelState{"paid": state},
					Quota: QuotaState{Exceeded: true, ObservedAt: now.Add(-time.Minute)},
				}
				observation := QuotaState{
					ObservedAt: now, Signals: map[string]string{
						"daily_quota_present": "true", "daily_quota_remaining_percent": "30",
						"weekly_quota_present": "true", "weekly_quota_remaining_percent": "10",
					},
				}
				switch mode {
				case "stale":
					observation.ObservedAt = now.Add(-2 * time.Minute)
				case "future":
					observation.ObservedAt = now.Add(time.Second)
				case "missing":
					observation.Signals = nil
				case "exhausted":
					observation.Signals["weekly_quota_remaining_percent"] = "0"
				case "independent-error":
					state.LastError = &Error{HTTPStatus: 503}
				case "operator":
					state.ResetAuthority = StateResetAuthorityOperator
				}
				changed := applyDevinQuotaObservation(a, observation, now)
				if changed != (mode == "fresh") || state.Unavailable == (mode == "fresh") {
					t.Fatalf("mode=%s changed=%t state=%+v", mode, changed, state)
				}
			},
		)
	}
}

func TestUpstreamDevinLegacyQuotaNeedsObservationOrExplicitRecovery(t *testing.T) {
	m := NewManager(nil, nil, nil)
	m.SetHomeClientProvider(func() HomeClient { return nil })
	now := time.Now()
	a, err := m.Register(
		WithSkipPersist(t.Context()), &Auth{
			ID: t.Name(), Provider: "devin", Status: StatusError, Unavailable: true, UpdatedAt: now.Add(-time.Minute),
			StateEffectScope: core.StateEffectScopeCredential, NextRetryAfter: now.Add(time.Hour),
			Quota: QuotaState{Exceeded: true, NextRecoverAt: now.Add(time.Hour)}, LastError: &Error{HTTPStatus: 429},
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	m.SetConfig(&config.Config{Devin: config.DevinConfig{ModelLevelCooling: true}})
	current, _ := m.GetByID(a.ID)
	if !current.Unavailable || !m.shouldRefresh(current, now) {
		t.Fatal("legacy cooldown was cleared or blocked its status refresh")
	}
	withoutObservation, err := m.RecoverQuotaAfterRefresh(WithSkipPersist(t.Context()), a.ID, now, nil)
	if err != nil || !withoutObservation.Unavailable {
		t.Fatalf("unobserved legacy recovery=%+v error=%v", withoutObservation, err)
	}
	if _, _, err := m.ResetCooldown(WithSkipPersist(t.Context()), a.ID); err != nil {
		t.Fatal(err)
	}
	current, _ = m.GetByID(a.ID)
	if current.Unavailable || current.Quota.Exceeded {
		t.Fatal("explicit local recovery did not release legacy cooldown")
	}
}

func TestUpstreamDevinLateModelResultUsesCurrentCredentialPolicy(t *testing.T) {
	m := NewManager(nil, nil, nil)
	a, err := m.Register(WithSkipPersist(t.Context()), &Auth{ID: t.Name(), Provider: "devin", Status: StatusActive})
	if err != nil {
		t.Fatal(err)
	}
	failure := upstreamDevinQuota{
		(&Error{HTTPStatus: 429, Message: "daily quota exhausted"}).WithExecutionDisposition(
			core.ExecutionDisposition{
				DispatchPhase:  core.DispatchPhaseResponseStarted,
				Outcome:        core.ExecutionOutcomeRejectedBeforeProcessing,
				RetryDirective: core.RetryDirectiveNextAuth, EffectScope: core.StateEffectScopeExactModel,
			}, 0,
		),
	}
	result := executionResult(a, "devin", "paid", failure, core.DispatchPhaseResponseStarted)
	m.SetConfig(&config.Config{})
	m.MarkResult(t.Context(), result)
	current, _ := m.GetByID(a.ID)
	if blocked, _, _ := isAuthBlockedForModel(
		current, "free", time.Now(),
	); !blocked || current.StateEffectScope != core.StateEffectScopeCredential {
		t.Fatalf("current credential policy did not apply: %+v", current)
	}
}

func TestUpstreamDevinLegacyCDSRestoresCredentialAuthority(t *testing.T) {
	now := time.Now()
	store := &recordingCooldownStateStore{
		load: []CooldownStateRecord{
			{
				Provider: "devin", AuthID: t.Name(), Status: "cooling", EffectScope: core.StateEffectScopeCredential,
				NextRetryAfter: now.Add(time.Hour), UpdatedAt: now.Add(-time.Minute),
				Quota:     QuotaState{Exceeded: true, Reason: "quota", NextRecoverAt: now.Add(time.Hour)},
				LastError: &Error{HTTPStatus: 429, Message: "legacy quota without reporting model"},
			},
		},
	}
	m := NewManager(nil, nil, nil)
	m.SetConfig(&config.Config{Devin: config.DevinConfig{ModelLevelCooling: true}})
	m.SetCooldownStateStore(store)
	if _, err := m.Register(WithSkipPersist(t.Context()), &Auth{ID: t.Name(), Provider: "devin"}); err != nil {
		t.Fatal(err)
	}
	if err := m.RestoreCooldownStates(t.Context()); err != nil {
		t.Fatal(err)
	}
	current, _ := m.GetByID(t.Name())
	if !current.Unavailable || !current.Quota.Exceeded ||
		current.StateEffectScope != core.StateEffectScopeCredential || len(current.ModelStates) != 0 {
		t.Fatalf("legacy CDS was reclassified: %+v", current)
	}
}

func TestUpstreamDevinStatusRefreshPublishesQuotaRecovery(t *testing.T) {
	store := &recordingCooldownStateStore{}
	m := NewManager(nil, &FillFirstSelector{}, nil)
	m.SetConfig(&config.Config{Devin: config.DevinConfig{ModelLevelCooling: true}})
	m.SetCooldownStateStore(store)
	e := &upstreamRefreshExecutor{provider: "devin"}
	a := registerUpstreamRefreshAuth(t, m, e, true)
	reg := registerProjectionTestClient(
		t, a.ID, "devin", &registry.ModelInfo{ID: "paid"}, &registry.ModelInfo{ID: "free"},
	)
	failure := upstreamDevinQuota{
		(&Error{HTTPStatus: 429, Message: "daily quota exhausted"}).WithExecutionDisposition(
			core.ExecutionDisposition{
				DispatchPhase:  core.DispatchPhaseResponseStarted,
				Outcome:        core.ExecutionOutcomeRejectedBeforeProcessing,
				RetryDirective: core.RetryDirectiveNextAuth, EffectScope: core.StateEffectScopeCredential,
			}, 0,
		),
	}
	m.MarkResult(t.Context(), executionResult(a, "devin", "paid", failure, core.DispatchPhaseResponseStarted))
	if !reg.IsModelSuspendedForClient(a.ID, "paid") || reg.IsModelSuspendedForClient(a.ID, "free") {
		t.Fatal("initial quota projection did not isolate the paid model")
	}
	e.refreshFn = func(_ context.Context, next *Auth) (*Auth, error) {
		next.Quota.ObservedAt = time.Now()
		next.Quota.Signals = map[string]string{"daily_quota_present": "true", "daily_quota_remaining_percent": "50"}
		return next, nil
	}
	if _, err := m.ForceRefreshAuth(t.Context(), a.ID); err != nil {
		t.Fatal(err)
	}
	current, _ := m.GetByID(a.ID)
	if current.Unavailable || current.Quota.Exceeded || current.ModelStates["paid"].Unavailable ||
		reg.IsModelSuspendedForClient(a.ID, "paid") {
		t.Fatalf("quota recovery did not publish: %+v", current)
	}
	if _, err := m.SelectAuth(t.Context(), "devin", "paid", core.Options{}); err != nil {
		t.Fatalf("scheduler did not consume recovery: %v", err)
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	for _, record := range store.records {
		if record.AuthID == a.ID && (record.Quota.Exceeded || !record.NextRetryAfter.IsZero()) {
			t.Fatalf("CDS retained recovered quota: %+v", record)
		}
	}
}

func TestUpstreamDevinAcceptedQuotaKeepsNoRetry(t *testing.T) {
	err := upstreamDevinQuota{
		(&Error{HTTPStatus: 429, Message: "accepted request quota rejection"}).WithExecutionDisposition(
			core.ExecutionDisposition{
				DispatchPhase: core.DispatchPhaseResponseStarted, Outcome: core.ExecutionOutcomeUnknown,
				RetryDirective: core.RetryDirectiveNoRetry, EffectScope: core.StateEffectScopeCredential,
			}, 0,
		),
	}
	m := NewManager(nil, nil, nil)
	m.SetConfig(&config.Config{Devin: config.DevinConfig{ModelLevelCooling: true}})
	a, registerErr := m.Register(WithSkipPersist(t.Context()), &Auth{ID: t.Name(), Provider: "devin"})
	if registerErr != nil {
		t.Fatal(registerErr)
	}
	result := executionResult(a, "devin", "paid", err, core.DispatchPhaseResponseStarted)
	m.MarkResult(t.Context(), result)
	if got := executionDispositionForError(
		err, core.DispatchPhaseResponseStarted,
	); got.Outcome != core.ExecutionOutcomeUnknown ||
		got.RetryDirective != core.RetryDirectiveNoRetry || retryDirectiveAllowsRedispatch(got) || !errors.Is(
		err, err.error,
	) {
		t.Fatalf("accepted quota changed replay=%+v", got)
	}
}
