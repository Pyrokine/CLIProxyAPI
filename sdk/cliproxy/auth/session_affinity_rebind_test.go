package auth

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	internalconfig "github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	core "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
)

const affinityTestModel = "claude-affinity-rebind-model"

func rebindTestOptions() core.Options {
	return core.Options{Headers: http.Header{"X-Session-ID": {"rebind-test"}}, Metadata: make(map[string]any)}
}

func rebindTestManager(
	t *testing.T,
	policy string,
	providers []string,
	run func(*Auth) (core.Response, error),
) (*Manager, *SessionAffinitySelector, string, string) {
	t.Helper()
	selector := NewSessionAffinitySelectorWithConfig(
		SessionAffinityConfig{
			Fallback: &FillFirstSelector{}, RebindOn: policy,
		},
	)
	t.Cleanup(selector.Stop)
	manager := NewManager(nil, selector, nil)
	manager.SetRetryConfig(0, 0, 0)
	for _, provider := range providers {
		manager.RegisterExecutor(
			&requestScopedTestExecutor{
				provider: provider,
				execute:  run,
				count:    run,
				stream: func(auth *Auth) (*core.StreamResult, error) {
					response, err := run(auth)
					if err != nil {
						return nil, err
					}
					chunks := make(chan core.StreamChunk, 2)
					chunks <- core.StreamChunk{Payload: response.Payload}
					chunks <- core.StreamChunk{Terminal: true}
					close(chunks)
					return &core.StreamResult{Chunks: chunks}, nil
				},
			},
		)
	}
	a, b := "a-"+t.Name(), "b-"+t.Name()
	for id, provider := range map[string]string{a: providers[0], b: providers[len(providers)-1]} {
		client := &Auth{ID: id, Provider: provider, Status: StatusActive}
		if id == a {
			client.Attributes = map[string]string{"priority": "1"}
		}
		registerProjectionTestClient(t, id, provider, &registry.ModelInfo{ID: affinityTestModel})
		if _, err := manager.Register(WithSkipPersist(t.Context()), client); err != nil {
			t.Fatal(err)
		}
	}
	return manager, selector, a, b
}

func rebindTestFailure(
	status int,
	scope core.StateEffectScope,
	outcome core.ExecutionOutcome,
	retry core.RetryDirective,
) error {
	return &requestScopedDispositionError{
		requestScopedTestError: &requestScopedTestError{
			status: status, message: "synthetic upstream refusal", retryAfter: new(time.Minute),
		},
		disposition: core.ExecutionDisposition{
			DispatchPhase: core.DispatchPhaseResponseStarted, Outcome: outcome, RetryDirective: retry,
			EffectScope: scope,
		},
	}
}

func TestSessionAffinityRebindExecution(t *testing.T) {
	temporary := rebindTestFailure(
		http.StatusBadGateway, core.StateEffectScopeExactModel, core.ExecutionOutcomeRejectedBeforeProcessing,
		core.RetryDirectiveNextAuth,
	)
	quota := rebindTestFailure(
		http.StatusTooManyRequests, core.StateEffectScopeQuotaFamily, core.ExecutionOutcomeRejectedBeforeProcessing,
		core.RetryDirectiveRetryAfter,
	)
	terminal := rebindTestFailure(
		http.StatusForbidden, core.StateEffectScopeCredential, core.ExecutionOutcomeRejectedBeforeProcessing,
		core.RetryDirectiveNextAuth,
	)
	uncertain := rebindTestFailure(
		http.StatusBadGateway, core.StateEffectScopeProvider, core.ExecutionOutcomeUnknown, core.RetryDirectiveNoRetry,
	)
	for _, test := range []struct {
		name, policy string
		failure      error
		wantStatus   int
		retains      bool
	}{
		{"missing-policy", "", temporary, 0, false},
		{"explicit-any", "any", temporary, 0, false},
		{"quota-temporary", "quota", temporary, 0, true},
		{"quota-exhausted", "quota", quota, 0, false},
		{"quota-unknown-outcome", "quota", uncertain, http.StatusBadGateway, true},
		{"quota-credential-invalid", "quota", terminal, 0, false},
		{"never-temporary", "never", temporary, http.StatusBadGateway, true},
		{"never-quota", "never", quota, http.StatusTooManyRequests, true},
		{"never-credential-invalid", "never", terminal, 0, false},
	} {
		for _, entry := range []string{"execute", "stream"} {
			t.Run(
				test.name+"/"+entry, func(t *testing.T) {
					providers := []string{"affinity-primary", "affinity-secondary"}
					var fail bool
					var called []string
					manager, selector, a, b := rebindTestManager(
						t, test.policy, providers, func(auth *Auth) (core.Response, error) {
							called = append(called, auth.ID)
							if fail && auth.Provider == providers[0] {
								return core.Response{}, test.failure
							}
							return core.Response{Payload: []byte(auth.ID)}, nil
						},
					)
					invoke := func() (string, error) {
						req := core.Request{Model: affinityTestModel, Payload: []byte(`{"input":"synthetic"}`)}
						opts := rebindTestOptions()
						if entry == "execute" {
							resp, err := manager.Execute(t.Context(), providers, req, opts)
							return string(resp.Payload), err
						}
						opts.Stream = true
						stream, err := manager.ExecuteStream(t.Context(), providers, req, opts)
						if err != nil {
							return "", err
						}
						var payload []byte
						for chunk := range stream.Chunks {
							if chunk.Err != nil {
								err = chunk.Err
							}
							payload = append(payload, chunk.Payload...)
						}
						return string(payload), err
					}
					if got, err := invoke(); err != nil || got != a {
						t.Fatalf("initial execution = %q, %v; want %q", got, err, a)
					}
					fail = true
					called = nil
					got, err := invoke()
					if test.wantStatus != 0 {
						if !errors.Is(
							err, test.failure,
						) || statusCodeFromError(err) != test.wantStatus || !slices.Equal(called, []string{a}) {
							t.Fatalf(
								"temporary error = %v (status %d), calls = %v", err, statusCodeFromError(err), called,
							)
						}
					} else if err != nil || got != b || !slices.Equal(called, []string{a, b}) {
						t.Fatalf("redispatch = %q, %v; calls = %v", got, err, called)
					}
					wantBinding := b
					if test.retains {
						wantBinding = a
					}
					if binding, _ := selector.LookupAffinity(
						"mixed", affinityTestModel, "rebind-test",
					); binding != wantBinding {
						t.Fatalf("binding = %q, want %q", binding, wantBinding)
					}
					if errors.Is(test.failure, temporary) || errors.Is(test.failure, quota) {
						fail = false
						if _, _, err := manager.ResetCooldown(WithSkipPersist(t.Context()), a); err != nil {
							t.Fatal(err)
						}
						if got, err := invoke(); err != nil || got != wantBinding {
							t.Fatalf("after recovery = %q, %v; want %q", got, err, wantBinding)
						}
					}
				},
			)
		}
	}
}

func TestSessionAffinityRebindNeverStopsCooldownRoundsAndCredits(t *testing.T) {
	const provider = "antigravity"
	var called []string
	var fail bool
	quota := rebindTestFailure(
		http.StatusTooManyRequests, core.StateEffectScopeQuotaFamily,
		core.ExecutionOutcomeRejectedBeforeProcessing, core.RetryDirectiveRetryAfter,
	)
	manager, _, a, b := rebindTestManager(
		t, "never", []string{provider}, func(auth *Auth) (core.Response, error) {
			called = append(called, auth.ID)
			if fail {
				return core.Response{}, quota
			}
			return core.Response{Payload: []byte(auth.ID)}, nil
		},
	)
	cfg := &internalconfig.Config{}
	cfg.QuotaExceeded.AntigravityCredits = true
	manager.SetConfig(cfg)
	manager.SetRetryConfig(3, 2*time.Minute, 1)
	req := core.Request{Model: affinityTestModel}
	resp, err := manager.Execute(t.Context(), []string{provider}, req, rebindTestOptions())
	if err != nil {
		t.Fatalf("initial execution: %v", err)
	}
	if string(resp.Payload) != a {
		t.Fatalf("initial execution = %q, want %q", resp.Payload, a)
	}
	candidate, _ := manager.GetByID(b)
	result := executionResult(candidate, provider, affinityTestModel, quota, core.DispatchPhaseResponseStarted)
	result.RetryAfter = new(time.Minute)
	manager.MarkResult(t.Context(), result)
	if manager.hasAvailableFreeAuth(
		t.Context(), []string{provider}, affinityTestModel,
		core.Options{Metadata: map[string]any{core.PinnedAuthMetadataKey: b}},
	) {
		t.Fatal("fixture left the alternate credential available in the free pool")
	}
	called = nil
	fail = true
	if _, err := manager.Execute(t.Context(), []string{provider}, req, rebindTestOptions()); !errors.Is(
		err, quota,
	) || !slices.Equal(called, []string{a}) {
		t.Fatalf("never request ran extra attempts: error = %v, calls = %v", err, called)
	}
}

func TestSessionAffinityRebindNeverChecksLiveEligibility(t *testing.T) {
	const provider = "affinity-never-local"
	for _, remove := range []string{"disable", "delete", "model", "pin"} {
		t.Run(
			remove, func(t *testing.T) {
				manager, _, a, b := rebindTestManager(t, "never", []string{provider}, nil)
				opts := rebindTestOptions()
				if got, err := manager.SelectAuth(
					t.Context(), provider, affinityTestModel, opts,
				); err != nil || got.ID != a {
					t.Fatalf("initial = %v, %v", got, err)
				}
				delay := time.Minute
				manager.MarkResult(
					t.Context(), Result{
						AuthID: a, Provider: provider, Model: affinityTestModel, Options: opts, RetryAfter: &delay,
						Error: &Error{HTTPStatus: http.StatusBadGateway},
						Disposition: core.ExecutionDisposition{
							DispatchPhase:  core.DispatchPhaseResponseStarted,
							Outcome:        core.ExecutionOutcomeRejectedBeforeProcessing,
							RetryDirective: core.RetryDirectiveNextAuth, EffectScope: core.StateEffectScopeExactModel,
						},
					},
				)
				if got, err := manager.SelectAuth(
					t.Context(), provider, affinityTestModel, rebindTestOptions(),
				); got != nil ||
					statusCodeFromError(
						err,
					) != http.StatusBadGateway || SafeResponseHeaders(err).Get("Retry-After") == "" {
					t.Fatalf(
						"selection did not expose the real cooldown status: %v, %v (%d)", got, err,
						statusCodeFromError(err),
					)
				}
				next := rebindTestOptions()
				switch remove {
				case "disable":
					auth, _ := manager.GetByID(a)
					auth.Disabled, auth.Status = true, StatusDisabled
					if _, err := manager.Update(WithSkipPersist(t.Context()), auth); err != nil {
						t.Fatal(err)
					}
				case "delete":
					if err := manager.Remove(WithSkipPersist(t.Context()), a); err != nil {
						t.Fatal(err)
					}
				case "model":
					registry.GetGlobalRegistry().UnregisterClient(a)
				case "pin":
					next.Metadata[core.PinnedAuthMetadataKey] = b
				}
				if got, err := manager.SelectAuth(
					t.Context(), provider, affinityTestModel, next,
				); err != nil || got.ID != b {
					t.Fatalf("ineligible binding = %v, %v; want %s", got, err, b)
				}
			},
		)
	}
}

func TestSessionAffinityRebindKeepsLCPCompactionIdentity(t *testing.T) {
	const provider = "affinity-rebind-lcp"
	for _, policy := range []string{"quota", "never"} {
		t.Run(
			policy, func(t *testing.T) {
				manager, _, a, b := rebindTestManager(t, policy, []string{provider}, nil)
				request := func(messages string) core.Options {
					return core.Options{
						OriginalRequest: []byte(`{"messages":[` + messages + `]}`),
						SourceFormat:    translator.FormatOpenAI,
						Metadata:        map[string]any{core.CallerScopeMetadataKey: "lcp-rebind-caller"},
					}
				}
				base := request(
					(`{"role":"user","content":"one"},{"role":"user","content":"two"},{"role":"user",` +
						`"content":"three"},{"role":"user","content":"four"},{"role":"user","content":"five"}`),
				)
				if selected, err := manager.SelectAuth(
					t.Context(), provider, affinityTestModel, base,
				); err != nil || selected.ID != a {
					t.Fatalf("bind LCP = %v, %v", selected, err)
				}
				parentID := sessionMetadataString(base.Metadata, core.CanonicalSessionIDMetadataKey)
				if parentID == "" {
					t.Fatal("LCP binding did not publish parent identity")
				}
				delay := time.Minute
				manager.MarkResult(
					t.Context(), Result{
						AuthID: a, Provider: provider, Model: affinityTestModel, Options: base, RetryAfter: &delay,
						Error: &Error{HTTPStatus: http.StatusServiceUnavailable},
						Disposition: core.ExecutionDisposition{
							DispatchPhase:  core.DispatchPhaseResponseStarted,
							Outcome:        core.ExecutionOutcomeRejectedBeforeProcessing,
							RetryDirective: core.RetryDirectiveNextAuth, EffectScope: core.StateEffectScopeExactModel,
						},
					},
				)
				compact := func() core.Options {
					return request(
						(`{"role":"user","content":"summary of one to three"},{"role":"user","content":"four"},{` +
							`"role":"user","content":"five"},{"role":"user","content":"six"}`),
					)
				}
				compacted := compact()
				selected, err := manager.SelectAuth(t.Context(), provider, affinityTestModel, compacted)
				if policy == "never" {
					if selected != nil || statusCodeFromError(err) != http.StatusServiceUnavailable {
						t.Fatalf("never compaction = %v, %v", selected, err)
					}
				} else if err != nil || selected.ID != b {
					t.Fatalf("quota compaction = %v, %v", selected, err)
				}
				if sessionMetadataString(compacted.Metadata, core.ParentSessionIDMetadataKey) != parentID ||
					!metadataBool(compacted.Metadata, core.IsCompactionMetadataKey) {
					t.Fatalf("temporary selection lost the LCP compaction lineage: %#v", compacted.Metadata)
				}
				if _, _, err := manager.ResetCooldown(WithSkipPersist(t.Context()), a); err != nil {
					t.Fatal(err)
				}
				if selected, err := manager.SelectAuth(
					t.Context(), provider, affinityTestModel, compact(),
				); err != nil || selected.ID != a {
					t.Fatalf("compaction after recovery = %v, %v; want %s", selected, err, a)
				}
			},
		)
	}
}

func TestSessionAffinityRebindIgnoresDelayedBorrowedResult(t *testing.T) {
	synctest.Test(
		t, func(t *testing.T) {
			const provider = "affinity-rebind-delayed"
			fallbackStarted, finishFallback := make(chan struct{}), make(chan struct{})
			var fail bool
			manager, selector, a, b := rebindTestManager(
				t, "quota", []string{provider}, func(auth *Auth) (core.Response, error) {
					if !fail {
						return core.Response{Payload: []byte(auth.ID)}, nil
					}
					if authPriority(auth) > 0 {
						return core.Response{}, rebindTestFailure(
							http.StatusServiceUnavailable, core.StateEffectScopeExactModel,
							core.ExecutionOutcomeRejectedBeforeProcessing, core.RetryDirectiveNextAuth,
						)
					}
					close(fallbackStarted)
					<-finishFallback
					return core.Response{}, rebindTestFailure(
						http.StatusForbidden, core.StateEffectScopeCredential,
						core.ExecutionOutcomeRejectedBeforeProcessing, core.RetryDirectiveNextAuth,
					)
				},
			)
			if got, _, _, err := manager.pickNextMixed(
				t.Context(), []string{provider}, affinityTestModel, rebindTestOptions(), nil,
			); err != nil || got.ID != a {
				t.Fatalf("initial binding = %v, %v", got, err)
			}
			fail = true
			finished := make(chan error, 1)
			go func() {
				_, err := manager.Execute(
					context.Background(), []string{provider}, core.Request{Model: affinityTestModel},
					rebindTestOptions(),
				)
				finished <- err
			}()
			defer func() {
				close(finishFallback)
				if err := <-finished; statusCodeFromError(err) != http.StatusForbidden {
					t.Fatalf("delayed fallback status = %v", err)
				}
				if got, _ := selector.LookupAffinity("mixed", affinityTestModel, "rebind-test"); got != b {
					t.Fatalf("borrowed result changed the newer binding: %q", got)
				}
			}()
			<-fallbackStarted
			auth, _ := manager.GetByID(a)
			auth.Disabled, auth.Status = true, StatusDisabled
			if _, err := manager.Update(WithSkipPersist(t.Context()), auth); err != nil {
				t.Fatal(err)
			}
			if got, _, _, err := manager.pickNextMixed(
				t.Context(), []string{provider}, affinityTestModel, rebindTestOptions(), nil,
			); err != nil || got.ID != b {
				t.Fatalf("new binding = %v, %v", got, err)
			}
		},
	)
}
