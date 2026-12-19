package auth

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	core "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/usage"
)

func TestRequestFaultKeepsNextCallerEligible(t *testing.T) {
	for _, failure := range []*requestScopedTestError{
		{status: http.StatusMethodNotAllowed, message: "wrong method"},
		{status: http.StatusForbidden, message: "forbidden", body: []byte("error code: 1010")},
	} {
		for _, path := range []string{"execute", "stream"} {
			t.Run(
				failure.message+"/"+path, func(t *testing.T) {
					m := NewManager(nil, &FillFirstSelector{}, nil)
					e := &roundExecutor{provider: "codex", failure: failure}
					m.RegisterExecutor(e)
					const model = "request-fault"
					for _, id := range []string{"request-a", "request-b"} {
						registerProjectionTestClient(t, id, e.provider, &registry.ModelInfo{ID: model})
						credential := &Auth{ID: id, Provider: e.provider}
						if _, err := m.Register(WithSkipPersist(t.Context()), credential); err != nil {
							t.Fatal(err)
						}
					}
					req := core.Request{Model: model}
					err := invokeUpstreamAuthEntry(m, path, t.Context(), []string{e.provider}, req, core.Options{})
					if !errors.Is(err, failure) || len(e.calls) != 1 {
						t.Fatalf("%v attempts: %v", err, e.calls)
					}
					e.failure = nil
					if _, err = m.Execute(t.Context(), []string{e.provider}, req, core.Options{}); err != nil {
						t.Fatal(err)
					}
					if len(e.calls) != 2 || e.calls[0] != e.calls[1] {
						t.Fatalf("request failure excluded a healthy credential: %v", e.calls)
					}
				},
			)
		}
	}
	if isRequestInvalidError(&Error{HTTPStatus: 403, Message: `{"message":"error code: 1010"}`}) {
		t.Fatal("a structured 403 was treated as a client signature rejection")
	}
}

func TestMixedBlockingSummaryAndHomeCooldown(t *testing.T) {
	now := time.Now()
	until := now.Add(time.Minute)
	models := []*Auth{
		{
			ID: "synthetic-a", Unavailable: true, NextRetryAfter: until,
			Quota:     QuotaState{Exceeded: true, NextRecoverAt: now.Add(-time.Minute)},
			LastError: &Error{HTTPStatus: 503, Code: "server_is_overloaded"},
		},
		{
			ID: "synthetic-b", Unavailable: true, NextRetryAfter: until,
			Quota: QuotaState{Exceeded: true, NextRecoverAt: until},
		},
	}
	const expected = "blocked: temporary overload (1), quota cooldown (1)"
	check := func(err error) {
		t.Helper()
		if statusCodeFromError(err) != 503 || !strings.Contains(err.Error(), expected) ||
			strings.Contains(err.Error(), "synthetic-") || SafeResponseHeaders(err).Get("Retry-After") == "" {
			t.Fatalf("missing aggregate, status or trusted delay: %v", err)
		}
	}
	_, err := getAvailableAuths(models, "mixed", "model", core.Options{}, now)
	check(err)
	m := NewManager(nil, nil, nil)
	for i, provider := range []string{"mock-a", "mock-b"} {
		models[i].Provider = provider
		registerProjectionTestClient(t, models[i].ID, provider, &registry.ModelInfo{ID: "model"})
		m.RegisterExecutor(&roundExecutor{provider: provider})
		if _, err = m.Register(WithSkipPersist(t.Context()), models[i]); err != nil {
			t.Fatal(err)
		}
	}
	_, _, _, err = m.pickNextMixed(t.Context(), []string{"mock-a", "mock-b"}, "model", core.Options{}, nil)
	check(err)
	home := decodeHomeDispatchError(
		[]byte(`{"error":{"type":"model_cooldown","message":"cooling",
		"retry_after_ms":1500,"blocking_reasons":{"temporary_overload":1,"quota_cooldown":1}}}`),
	)
	if home == nil {
		t.Fatal("Home model cooldown was accepted as a successful dispatch")
	}
	var cooldown interface{ IsModelCooldown() bool }
	if !errors.As(home, &cooldown) || !cooldown.IsModelCooldown() || statusCodeFromError(home) != 429 ||
		!strings.Contains(home.Error(), expected) || SafeResponseHeaders(home).Get("Retry-After") != "2" {
		t.Fatalf("Home cooldown = %v", home)
	}
}

func TestHomeAndLocalImageOverrideSelection(t *testing.T) {
	const model = "synthetic-image"
	for _, home := range []bool{false, true} {
		blocked := &Auth{
			ID: "image-a", Provider: "codex",
			Attributes: map[string]string{"disable_image_generation": "all"},
		}
		allowed := &Auth{ID: "image-b", Provider: "codex", Metadata: map[string]any{"disable_image_generation": false}}
		var selected string
		e := &requestScopedTestExecutor{
			provider: "codex", execute: func(a *Auth) (core.Response, error) {
				selected = a.ID
				return core.Response{}, nil
			},
		}
		m := NewManager(nil, &FillFirstSelector{}, nil)
		if home {
			d := &requestScopedHomeDispatcher{auths: []*Auth{blocked, allowed}}
			m, _ = newRequestScopedHomeManager(t, d, e, nil)
		} else {
			m.RegisterExecutor(e)
			for _, credential := range []*Auth{blocked, allowed} {
				registerProjectionTestClient(t, credential.ID, e.provider, &registry.ModelInfo{ID: model})
				if _, err := m.Register(WithSkipPersist(t.Context()), credential); err != nil {
					t.Fatal(err)
				}
			}
			if !m.HasImageGenerationEnabledOverride() {
				t.Fatal("active override missing")
			}
		}
		opts := core.Options{
			Metadata: map[string]any{
				core.RequestPathMetadataKey: "/v1/images/edits", core.GlobalDisableImageGenerationAllMetadataKey: true,
			},
		}
		_, err := m.Execute(t.Context(), []string{e.provider}, core.Request{Model: model}, opts)
		if err != nil || selected != allowed.ID || e.calls.Load() != 1 {
			t.Fatalf("home=%t selected=%s calls=%d err=%v", home, selected, e.calls.Load(), err)
		}
	}
}

func TestRestoredModelCooldownDoesNotExcludePeers(t *testing.T) {
	const model, sibling = "limited", "available"
	m, a := newExecutionOutcomeTestManager(t, &Auth{ID: t.Name(), Provider: "codex"})
	reg := registerProjectionTestClient(
		t, a.ID, a.Provider,
		&registry.ModelInfo{ID: model}, &registry.ModelInfo{ID: sibling},
	)
	m.RefreshSchedulerEntry(a.ID)
	m.MarkResult(
		t.Context(), Result{
			AuthID: a.ID, Provider: a.Provider, Model: model,
			Error: &Error{HTTPStatus: 429, Message: "model limit"}, RetryAfter: new(time.Hour),
		},
	)
	store := &recordingCooldownStateStore{load: m.cooldownStateRecordsSnapshot()}
	restarted, _ := newExecutionOutcomeTestManager(t, &Auth{ID: a.ID, Provider: a.Provider})
	restarted.SetCooldownStateStore(store)
	if err := restarted.RestoreCooldownStates(t.Context()); err != nil {
		t.Fatal(err)
	}
	current, _ := restarted.GetByID(a.ID)
	if blocked, _, _ := isAuthBlockedForModel(current, sibling, time.Now()); blocked ||
		!reg.IsModelSuspendedForClient(a.ID, model) || reg.IsModelSuspendedForClient(a.ID, sibling) {
		t.Fatalf("restored model limit escaped its scope: %v", current.StateEffectScope)
	}
	restarted.SetConfig(&config.Config{DisableCooling: true})
	if reg.IsModelSuspendedForClient(a.ID, model) || reg.IsModelQuotaExceededForClient(a.ID, model) {
		t.Fatal("registry kept disabled cooldown")
	}
}

func TestQuotaRecoveryKeepsConcurrentIndependentFailure(t *testing.T) {
	const model = "shared"
	for _, credential := range []bool{false, true} {
		until := time.Now().Add(5 * time.Minute)
		independent := &Error{HTTPStatus: 503, Message: "no capacity available"}
		a := &Auth{ID: t.Name(), Provider: "google-ultra", Status: StatusError}
		if credential {
			a.Unavailable, a.NextRetryAfter, a.LastError = true, until, independent
			a.StateEffectScope = core.StateEffectScopeCredential
		} else {
			a.ModelStates = map[string]*ModelState{
				model: {
					Status: StatusError, Unavailable: true,
					NextRetryAfter: until, LastError: independent, EffectScope: core.StateEffectScopeExactModel,
				},
			}
		}
		m, current := newExecutionOutcomeTestManager(t, a)
		failure := executionResult(
			current, a.Provider, model,
			&Error{HTTPStatus: 429}, core.DispatchPhaseResponseStarted,
		)
		failure.RetryAfter = new(time.Hour)
		if credential {
			failure.Disposition.EffectScope, failure.Disposition.EffectKey = core.StateEffectScopeCredential, a.ID
		}
		m.MarkResult(t.Context(), failure)
		current, _ = m.GetByID(a.ID)
		if blocked, _, next := isAuthBlockedForModel(current, model, time.Now()); !blocked || !next.After(until) {
			t.Fatalf("quota not applied: credential=%t next=%v", credential, next)
		}
		updated, _, err := m.ResetQuota(t.Context(), a.ID)
		if err != nil {
			t.Fatal(err)
		}
		if blocked, reason, next := isAuthBlockedForModel(updated, model, time.Now()); !blocked ||
			reason != blockReasonOther || !next.Equal(until) || updated.Quota.Exceeded {
			t.Fatalf("independent failure lost: credential=%t next=%v reason=%v", credential, next, reason)
		}
	}
}

func TestRefreshRejectionStopsOnlyTrustedClaudeAccount(t *testing.T) {
	store := &callbackAuthStore{}
	var saved *Auth
	m := NewManager(store, nil, nil)
	store.save = func(a *Auth) error { saved = a.Clone(); return nil }
	e := &upstreamRefreshExecutor{provider: "claude"}
	a := registerUpstreamRefreshAuth(t, m, e, true)
	e.refreshFn = func(context.Context, *Auth) (*Auth, error) {
		return nil, &Error{HTTPStatus: 400, Message: claudeAccountOnHold}
	}
	if _, err := m.ForceRefreshAuth(t.Context(), a.ID); err == nil {
		t.Fatal("synthetic transient rejection lost")
	}
	if current, _ := m.GetByID(a.ID); current.Disabled || !current.NextRefreshAfter.After(time.Now()) {
		t.Fatal("message text disabled an account")
	}
	e.refreshFn = func(context.Context, *Auth) (*Auth, error) { return nil, heldAccountError{} }
	if _, err := m.ForceRefreshAuth(t.Context(), a.ID); err == nil {
		t.Fatal("missing terminal rejection")
	}
	if !claudeAccountHeld(saved) || saved.Status != StatusDisabled || saved.Metadata["disabled"] != true {
		t.Fatal("hold not persisted")
	}
	m = NewManager(&countingStore{list: []*Auth{saved}}, nil, nil)
	m.RegisterExecutor(e)
	if err := m.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := m.ForceRefreshAuth(t.Context(), a.ID); err == nil || e.refreshes != 2 {
		t.Fatal("reloaded hold retried")
	}
	reg := registerProjectionTestClient(t, a.ID, a.Provider, &registry.ModelInfo{ID: "held"})
	m.RefreshSchedulerEntry(a.ID)
	if !reg.IsModelSuspendedForClient(a.ID, "held") {
		t.Fatal("disabled account was selectable")
	}
	next, _ := m.GetByID(a.ID)
	next.Status, next.Disabled = StatusActive, false
	next, err := m.Update(WithSkipPersist(t.Context()), next)
	if err != nil || next.Unavailable || next.LastError != nil || next.Metadata["disabled_reason"] != nil ||
		reg.IsModelSuspendedForClient(a.ID, "held") {
		t.Fatalf("re-enable did not release hold: %v", err)
	}
}

type heldAccountError struct{}

func (heldAccountError) Error() string                    { return "synthetic OAuth refusal" }
func (heldAccountError) StatusCode() int                  { return http.StatusBadRequest }
func (heldAccountError) OAuthRefreshTerminalCode() string { return claudeAccountOnHold }

func TestAPIKeyKindInvalidatesRefreshAndFileConfigLookup(t *testing.T) {
	e := &upstreamRefreshExecutor{provider: "codex"}
	m := NewManager(nil, nil, nil)
	a := registerUpstreamRefreshAuth(t, m, e, true)
	e.refreshFn = func(ctx context.Context, next *Auth) (*Auth, error) {
		next.Metadata["access_token"] = "rotated-access"
		a.Metadata[AttributeAuthKind] = AuthKindAPIKey
		a.Metadata[AttributeAPIKey] = "synthetic-static"
		if _, err := m.Update(WithSkipPersist(ctx), a); err != nil {
			t.Fatal(err)
		}
		return next, nil
	}
	if _, err := m.ForceRefreshAuth(t.Context(), a.ID); err == nil {
		t.Fatal("stale rotation accepted")
	}
	current, _ := m.GetByID(a.ID)
	if current.AuthKind() != AuthKindAPIKey || authAccessToken(current) == "rotated-access" {
		t.Fatal("API key overwritten")
	}
	if _, err := m.ForceRefreshAuth(t.Context(), a.ID); err == nil || e.refreshes != 1 {
		t.Fatal("static key refreshed")
	}
	current.Attributes = map[string]string{AttributeSource: AuthSourceFile, "base_url": "https://example.invalid"}
	cfg := &config.Config{CodexKey: []config.CodexKey{{BaseURL: "https://example.invalid"}}}
	if resolveCodexAPIKeyConfig(cfg, current) != nil {
		t.Fatal("file credential inherited unrelated API key settings")
	}
	login := &Auth{Provider: "google-ultra", Metadata: map[string]any{"access_token": "synthetic"}}
	old := map[string]any{AttributeAuthKind: AuthKindAPIKey, "dpop": "old", "refresh_expires_at": 1}
	if err := MergeExistingAuthMetadata(login, old); err != nil || login.AuthKind() != AuthKindOAuth ||
		login.Metadata["dpop"] != nil || login.Metadata["refresh_expires_at"] != nil {
		t.Fatalf("previous grant metadata leaked into new login: %v", err)
	}
}

func TestSchedulerExpiryFollowsEarlierAndLaterRenewals(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	shard := &modelScheduler{entries: map[string]*scheduledAuth{}}
	update := func(delay time.Duration) {
		a := &Auth{
			ID: "expiring", Provider: "mock", Metadata: map[string]any{
				"access_token": "opaque", "expires_at": now.Add(delay).Format(time.RFC3339),
			},
		}
		shard.upsertEntryLocked(buildScheduledAuthMetaWithModelSet(a, nil, 0), now)
	}
	update(time.Hour)
	update(4 * time.Hour)
	shard.promoteExpiredLocked(now.Add(time.Hour))
	if !shard.nextTokenExpiry.Equal(now.Add(4*time.Hour)) || shard.entries["expiring"].state != scheduledStateReady {
		t.Fatal("old timer expired the replacement")
	}
	update(2 * time.Hour)
	shard.promoteExpiredLocked(now.Add(2 * time.Hour))
	if shard.entries["expiring"].state != scheduledStateBlocked {
		t.Fatal("earlier expiry missed")
	}
}

func TestGeminiMessageKeysAndNonStringSignature(t *testing.T) {
	plain := []byte(`{"systemInstruction":{"parts":[{"text":"guide"}]},
		"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`)
	wrapped := []byte(`{"request":{"system_instruction":"guide",
		"contents":[{"parts":[{"thought":true,"text":"hidden"},{"text":"hi"}]}]}}`)
	first, _ := extractMessageHashIDs(plain)
	second, _ := extractMessageHashIDs(wrapped)
	if first == "" || first != second {
		t.Fatalf("equivalent inputs differ: %s %s", first, second)
	}
	if hasBoundRequestMaterial([]byte(`{"messages":[{"signature":{"type":"string"}}]}`)) ||
		!hasBoundRequestMaterial([]byte(`{"messages":[{"toolResponse":{"signature":"synthetic"}}]}`)) {
		t.Fatal("signature scan mistook a schema for bound material")
	}
}

type feedbackSink struct{ received chan usage.Record }

func (s feedbackSink) HandleUsage(context.Context, usage.Record)            { s.received <- usage.Record{} }
func (s feedbackSink) HandleHomeFeedback(_ context.Context, r usage.Record) { s.received <- r }

func TestHomeFeedbackOnlyAndCanceledCredentialLimit(t *testing.T) {
	e := &requestScopedDispositionError{
		requestScopedTestError: &requestScopedTestError{status: 429, message: "monthly quota"},
		disposition: core.ExecutionDisposition{
			DispatchPhase: core.DispatchPhaseResponseStarted,
			Outcome:       core.ExecutionOutcomeRejectedBeforeProcessing, EffectScope: core.StateEffectScopeCredential,
			RetryDirective: core.RetryDirectiveNoRetry,
		},
	}
	hook := newStreamDeliveryResultHook()
	m := NewManager(nil, nil, hook)
	a, err := m.Register(
		WithSkipPersist(t.Context()), &Auth{
			ID: t.Name(), Provider: "google-ultra", Metadata: map[string]any{"access_token": "synthetic"},
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	const model = "monthly-test-model"
	registerProjectionTestClient(t, a.ID, a.Provider, &registry.ModelInfo{ID: model})
	m.RefreshSchedulerEntry(a.ID)
	attempt, stop := context.WithCancel(t.Context())
	defer stop()
	m.RegisterExecutor(
		&requestScopedTestExecutor{
			provider: a.Provider, stream: func(*Auth) (*core.StreamResult, error) {
				stop()
				return nil, e
			},
		},
	)
	_, err = m.ExecuteStream(attempt, []string{a.Provider}, core.Request{Model: model}, core.Options{Stream: true})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("downstream result: %v", err)
	}
	current, _ := m.GetByID(a.ID)
	if !current.Quota.Exceeded || current.StateEffectScope != core.StateEffectScopeCredential || current.Failed != 1 {
		t.Fatal("monthly quota was not applied to the credential")
	}
	if m.recordCanceledFailure(ctx, a, a.Provider, "model", core.Options{}, context.Canceled, false) {
		t.Fatal("plain cancellation was counted")
	}
	sink := feedbackSink{received: make(chan usage.Record, 2)}
	bus := usage.NewManager(4)
	bus.Register(sink)
	bus.Start(t.Context())
	ctx = usage.WithManager(ctx, bus)
	m.reportHomeFeedback(ctx, a, a.Provider, "model", e)
	bus.Stop()
	if len(sink.received) != 1 {
		t.Fatalf("feedback count=%d", len(sink.received))
	}
	result := <-sink.received
	if !result.Fail.StateOnly || !result.Fail.CredentialScope || result.Fail.StatusCode != 429 {
		t.Fatalf("unexpected feedback: %+v", result.Fail)
	}
}

func TestCanceledTerminalLateLimitOnlyUpdatesState(t *testing.T) {
	hook := newStreamDeliveryResultHook()
	persisted := make(chan struct{}, 1)
	m := NewManager(
		&callbackAuthStore{
			save: func(a *Auth) error {
				if a.Quota.Exceeded {
					persisted <- struct{}{}
				}
				return nil
			},
		}, nil, hook,
	)
	a, err := m.Register(
		WithSkipPersist(t.Context()), &Auth{
			ID: t.Name(), Provider: "codex", Status: StatusActive,
			Metadata: map[string]any{"access_token": "synthetic"},
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(core.WithStreamDeliveryAcknowledgement(t.Context()))
	defer cancel()
	source := make(chan core.StreamChunk, 1)
	source <- core.StreamChunk{Payload: []byte(`{"type":"response.completed"}`), Acknowledge: func(error) { cancel() }}
	stream := m.wrapStreamResult(ctx, a, a.Provider, "model", nil, nil, source, OAuthModelAliasResult{})
	(<-stream.Chunks).Acknowledge(nil)
	if _, open := <-stream.Chunks; open {
		t.Fatal("continued after terminal cancellation")
	}
	if len(hook.result) != 1 || !(<-hook.result).Success {
		t.Fatal("missing terminal success")
	}
	source <- core.StreamChunk{
		Err: &requestScopedDispositionError{
			requestScopedTestError: &requestScopedTestError{status: 429, message: "limited"},
			disposition: core.ExecutionDisposition{
				DispatchPhase:  core.DispatchPhaseResponseStarted,
				Outcome:        core.ExecutionOutcomeRejectedBeforeProcessing,
				EffectScope:    core.StateEffectScopeCredential,
				RetryDirective: core.RetryDirectiveNoRetry,
			},
		},
	}
	close(source)
	select {
	case <-persisted:
	case <-time.After(2 * time.Second):
		t.Fatal("late quota did not reach active credential")
	}
	current, _ := m.GetByID(a.ID)
	if !current.Quota.Exceeded || current.Success != 1 || current.Failed != 0 || len(hook.result) != 0 {
		t.Fatal("late quota counted another execution")
	}
}

func TestStreamResultUsesOnlyObservedRefresh(t *testing.T) {
	m := NewManager(nil, nil, nil)
	e := &upstreamRefreshExecutor{
		refreshFn: func(_ context.Context, next *Auth) (*Auth, error) {
			next.Metadata["access_token"] = "synthetic-new"
			return next, nil
		},
	}
	a := registerUpstreamRefreshAuth(t, m, e, true)
	ctx := newUpstreamAttemptContext(t.Context(), true)
	if _, err := m.ForceRefreshAuth(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	updated, _ := m.GetByID(a.ID)
	if activeAttemptAuth(ctx, a) != a {
		t.Fatal("unobserved update changed stream ownership")
	}
	NotifyAccessTokenFingerprint(ctx, updated)
	if activeAttemptAuth(ctx, a).Generation != updated.Generation {
		t.Fatal("attempt ignored its own observed refresh")
	}
	updated.ID = "unrelated"
	NotifyAccessTokenFingerprint(ctx, updated)
	if activeAttemptAuth(ctx, a) != a {
		t.Fatal("accepted unrelated credential")
	}
}

func TestInterceptorBindsOnlyReturnedSignedMaterial(t *testing.T) {
	const provider = "antigravity"
	opts := core.Options{
		RequestAfterAuthInterceptor: func(
			_ context.Context, input core.RequestAfterAuthInterceptRequest,
		) core.RequestAfterAuthInterceptResponse {
			input.Request.Payload = []byte(`{"request":{"contents":[{"parts":[{"thoughtSignature":"synthetic"}]}]}}`)
			return core.RequestAfterAuthInterceptResponse{Handled: true, Request: input.Request, Options: input.Options}
		},
	}
	a := &Auth{ID: "first", Provider: provider}
	ctx := withRequestCredentialOwner(t.Context(), core.Request{}, opts)
	if err := bindRequestCredential(ctx, a); err != nil || requestOwnerAuthID(ctx) != "" {
		t.Fatal("ordinary request pinned")
	}
	_, _, _, err := applyRequestAfterAuthInterceptor(ctx, nil, provider, a, core.Request{}, opts, "model")
	if err != nil {
		t.Fatal(err)
	}
	if requestOwnerAuthID(ctx) != a.ID || bindRequestCredential(ctx, &Auth{ID: "other", Provider: provider}) == nil {
		t.Fatal("interceptor-provided material lost ownership")
	}
}

func TestUnrotatedTOSKeepsDisablementDespiteContinueRule(t *testing.T) {
	const provider = "antigravity"
	m := NewManager(nil, &WeightedRoundRobinSelector{}, nil)
	e := &upstreamRefreshExecutor{provider: provider}
	a := registerUpstreamRefreshAuth(t, m, e, true)
	m.SetConfig(
		&config.Config{
			OAuthRequestScopedErrors: map[string][]config.RequestScopedErrorRule{
				provider: {{Status: 403, Match: []string{"denied"}, Action: RequestScopedActionContinue}},
			},
		},
	)
	failure := upstreamRefreshTOS{NewAntigravityTOSViolation(&Error{HTTPStatus: 403, Message: "denied"}, 0)}
	e.refreshFn = func(context.Context, *Auth) (*Auth, error) { return nil, failure }
	m.SetAuthAffinity("test", a.ID)
	if _, err := m.ForceRefreshAuth(t.Context(), a.ID); !errors.Is(err, failure) {
		t.Fatalf("TOS error: %v", err)
	}
	current, _ := m.GetByID(a.ID)
	if !HasAntigravityTOSViolation(current) || m.AuthAffinity("test") != "" || m.shouldRefresh(current, time.Now()) {
		t.Fatal("unrotated refusal failed to stop refresh and invalidate affinity")
	}
	result := executionResult(a, provider, "model", failure, core.DispatchPhaseResponseStarted)
	if decision := m.applyRequestScopedErrorRule(t.Context(), a, failure, &result); decision.matched {
		t.Fatal("user rule consumed trusted terminal error")
	}
}
