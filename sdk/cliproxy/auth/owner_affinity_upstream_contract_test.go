package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executionregistry"
	core "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
)

func invokeUpstreamAuthEntry(
	m *Manager,
	entry string,
	ctx context.Context,
	providers []string,
	req core.Request,
	opts core.Options,
) error {
	switch entry {
	case "count":
		_, err := m.ExecuteCount(ctx, providers, req, opts)
		return err
	case "stream":
		_, err := m.ExecuteStream(ctx, providers, req, opts)
		return err
	default:
		_, err := m.Execute(ctx, providers, req, opts)
		return err
	}
}

func TestUpstreamRequestBoundMaterialDetection(t *testing.T) {
	for _, payload := range []string{
		`{"contents":[{"parts":[{"thoughtSignature":"opaque"}]}]}`,
		`{"contents":[{"parts":[{"thought_signature":"opaque"}]}]}`,
		`{"messages":[{"content":[{"type":"thinking","signature":"opaque"}]}]}`,
		`{"input":[{"encrypted_content":"opaque"}]}`,
		`{"continuation_token":"opaque"}`,
		`{"request":{"continuationToken":"opaque"}}`,
		`{"labels":{"prompt_cache_keep_alive":true}}`,
		`{"request":{"labels":{"request_id":"prefix-keepalive-suffix"}}}`,
	} {
		if !hasBoundRequestMaterial([]byte(payload)) {
			t.Fatalf("missed bound material: %s", payload)
		}
	}
	for _, payload := range []string{
		`{"contents":[{"parts":[{"thoughtSignature":"skip_thought_signature_validator"}]}]}`,
		`{"contents":[{"parts":[{"text":"ordinary"}]}]}`,
		`{"tools":[{"parameters":{"properties":{"signature":{"type":"string"}}}}]}`,
	} {
		if hasBoundRequestMaterial([]byte(payload)) {
			t.Fatalf("unbound payload was constrained: %s", payload)
		}
	}
}

func TestUpstreamRequestOwnerSurvivesLocalAndHomeRetries(t *testing.T) {
	for _, entry := range []string{"execute", "count", "stream"} {
		for _, homeMode := range []bool{false, true} {
			name := entry + "/local"
			if homeMode {
				name = entry + "/home"
			}
			t.Run(
				name, func(t *testing.T) {
					failure := (&Error{
						HTTPStatus: 503, Message: "synthetic bound upstream refusal",
					}).WithExecutionDisposition(
						core.ExecutionDisposition{
							DispatchPhase:  core.DispatchPhaseResponseStarted,
							Outcome:        core.ExecutionOutcomeRejectedBeforeProcessing,
							RetryDirective: core.RetryDirectiveNextAuth, EffectScope: core.StateEffectScopeExactModel,
						}, 0,
					)
					e := &roundExecutor{provider: "antigravity", failure: failure}
					m := NewManager(nil, &FillFirstSelector{}, nil)
					m.SetRetryConfig(1, 0, 2)
					m.RegisterExecutor(e)
					var dispatcher *roundsHomeDispatcher
					if homeMode {
						m.SetConfig(&config.Config{Home: config.HomeConfig{Enabled: true}})
						dispatcher = &roundsHomeDispatcher{provider: "antigravity", retry: new(1)}
						m.PublishHomeDispatch(dispatcher, executionregistry.New(), 1)
					} else {
						for _, id := range []string{"owner-a", "owner-b"} {
							if _, err := m.Register(
								WithSkipPersist(t.Context()), &Auth{
									ID: id, Provider: "antigravity", Metadata: map[string]any{"disable_cooling": true},
								},
							); err != nil {
								t.Fatal(err)
							}
						}
						registerReservationContextModels(t, "antigravity", "round-model", "owner-a", "owner-b")
					}
					err := invokeUpstreamAuthEntry(
						m, entry, t.Context(), []string{"antigravity"}, core.Request{
							Model: "round-model", Payload: []byte(`{"continuation_token":"synthetic-bound"}`),
						}, core.Options{},
					)
					if err == nil || !errors.Is(err, failure) || len(e.calls) == 0 {
						t.Fatalf("owner failure err=%v calls=%v", err, e.calls)
					}
					for _, id := range e.calls {
						if id != e.calls[0] {
							t.Fatalf("bound request changed credential: %v", e.calls)
						}
					}
					if dispatcher != nil {
						for _, c := range dispatcher.constraints[1:] {
							if c.PinnedAuthID != e.calls[0] {
								t.Fatalf("Home lost request owner: %+v", c)
							}
						}
					}
				},
			)
		}
	}
}

func TestUpstreamRequestOwnerPermissionAndVerifiedRotation(t *testing.T) {
	base := &Auth{
		ID: "owner", Provider: "antigravity", registrationGeneration: 7, Metadata: map[string]any{
			"access_token": "synthetic-access", "refresh_token": "synthetic-grant", "scope": "a b",
			"email":                " Person@Example.com ",
			"aicode_scope_granted": true,
		},
	}
	for _, test := range []struct {
		name string
		edit func(*Auth)
		want bool
	}{
		{"scope-order", func(a *Auth) { a.Metadata["scope"] = " b a a " }, true},
		{"email-case", func(a *Auth) { a.Metadata["email"] = "person@example.com" }, true},
		{
			"email-fill", func(a *Auth) {
				delete(a.Metadata, "email")
				a.Attributes = map[string]string{"email": "person@example.com"}
			}, true,
		},
		{"unverified-access", func(a *Auth) { a.Metadata["access_token"] = "synthetic-renewed" }, false},
		{
			"verified-access", func(a *Auth) {
				a.Metadata["access_token"] = "synthetic-renewed"
				a.oauthRefreshOrigin, a.oauthRefreshGrant = oauthRequestOrigin(base), oauthRequestGrant(a)
			}, true,
		},
		{
			"verified-rotation", func(a *Auth) {
				a.Metadata["access_token"], a.Metadata["refresh_token"] = "synthetic-renewed", "synthetic-renewed-grant"
				a.oauthRefreshOrigin, a.oauthRefreshGrant = oauthRequestOrigin(base), oauthRequestGrant(a)
			}, true,
		},
		{
			"unverified-rotation",
			func(a *Auth) { a.Metadata["access_token"], a.Metadata["refresh_token"] = "other", "other-grant" }, false,
		},
		{"scope-case", func(a *Auth) { a.Metadata["scope"] = "A b" }, false},
		{"scope-type", func(a *Auth) { a.Metadata["scope"] = []string{"a", "b"} }, false},
		{"email-conflict", func(a *Auth) { a.Attributes = map[string]string{"email": "other@example.com"} }, false},
		{"scope-grant", func(a *Auth) { a.Metadata["aicode_scope_granted"] = false }, false},
		{"project", func(a *Auth) { a.Metadata["project_id"] = "other" }, false},
		{"proxy", func(a *Auth) { a.ProxyURL = "http://proxy.invalid" }, false},
		{"endpoint", func(a *Auth) { a.Attributes = map[string]string{"base_url": "https://upstream.invalid"} }, false},
		{"registration", func(a *Auth) { a.registrationGeneration++ }, false},
	} {
		t.Run(
			test.name, func(t *testing.T) {
				a := base.Clone()
				test.edit(a)
				if got := sameRequestCredential(base, a); got != test.want {
					t.Fatalf("credential accepted=%t, want %t", got, test.want)
				}
			},
		)
	}
	ctx := withRequestCredentialOwner(
		t.Context(), core.Request{Payload: []byte(`{"signature":"opaque"}`)}, core.Options{},
	)
	if err := bindRequestCredential(ctx, base); err != nil {
		t.Fatal(err)
	}
	upstream := &Error{HTTPStatus: 429, Message: "original refusal"}
	rememberRequestOwnerFailure(ctx, base.ID, upstream)
	changed := base.Clone()
	changed.Metadata["scope"] = "changed"
	err := bindRequestCredential(ctx, changed)
	if !isRequestStopError(err) || !errors.Is(err, upstream) {
		t.Fatalf("owner rejection lost upstream cause: %v", err)
	}
	hook := &resultCaptureHook{}
	m := NewManager(nil, nil, hook)
	m.recordHomePrepareFailure(
		ctx, changed, changed.Provider, "target", fmt.Errorf("prepare: %w", err), nil, core.Options{}, false,
	)
	if len(hook.Results()) != 0 {
		t.Fatal("Home attributed a wrapped owner rejection to the changed credential")
	}
}

func TestUpstreamAffinityModelConfigSetterOrderAndHotUpdate(t *testing.T) {
	for _, order := range []string{"config-first", "selector-first"} {
		t.Run(
			order, func(t *testing.T) {
				m := NewManager(nil, nil, nil)
				s := NewSessionAffinitySelectorWithConfig(
					SessionAffinityConfig{
						Fallback: &FillFirstSelector{}, RebindOn: "quota",
					},
				)
				t.Cleanup(s.Stop)
				cfg := &config.Config{}
				cfg.Routing.SessionAffinityRebindOnModels = []string{" target(high) "}
				if order == "config-first" {
					m.SetConfigSnapshot(cfg)
					m.SetSelector(s)
				} else {
					m.SetSelector(s)
					m.SetConfigSnapshot(cfg)
				}
				if s.rebindModeForModel("target(low)") != affinityRebindNever ||
					s.rebindModeForModel("other") != affinityRebindQuota {
					t.Fatal("model policy was not propagated")
				}
				opts := core.Options{Headers: http.Header{"X-Session-Id": {"model-policy"}}, Metadata: map[string]any{}}
				picked, err := s.Pick(t.Context(), "antigravity", "target", opts, []*Auth{{ID: "a"}, {ID: "b"}})
				if err != nil || picked.ID != "a" {
					t.Fatalf("initial affinity=%v err=%v", picked, err)
				}
				failure := executionResult(
					picked, "antigravity", "target", &Error{HTTPStatus: 429, Message: "quota"},
					core.DispatchPhaseResponseStarted,
				)
				failure.Options = opts
				s.OnResult(failure)
				if id, _ := s.LookupAffinity("antigravity", "target", "header:model-policy"); id != "a" {
					t.Fatalf("never model released its binding: %q", id)
				}
				m.SetConfigSnapshot(&config.Config{})
				if s.rebindModeForModel("target") != affinityRebindQuota {
					t.Fatal("hot update did not restore the configured default")
				}
				failure.Options.Metadata = map[string]any{}
				s.OnResult(failure)
				if id, _ := s.LookupAffinity("antigravity", "target", "header:model-policy"); id != "" {
					t.Fatalf("quota default retained failed binding: %q", id)
				}
			},
		)
	}
}

func TestUpstreamLCPFailureReleasesSessionWithGenerationAndForkGuards(t *testing.T) {
	for _, mode := range []string{"current", "stale", "fork"} {
		t.Run(
			mode, func(t *testing.T) {
				s := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{TTL: time.Hour})
				t.Cleanup(s.Stop)
				older := map[string]any{core.CallerScopeMetadataKey: "caller"}
				setLCPMetadata(older, []string{"a"}, 1, nil, "env")
				if !s.rememberLCP("test", "model", core.Options{Metadata: older}, "auth") {
					t.Fatal("older LCP was not bound")
				}
				metadata := map[string]any{core.CallerScopeMetadataKey: "caller"}
				setLCPMetadata(metadata, []string{"a", "b"}, 1, nil, "env")
				opts := core.Options{Metadata: metadata}
				if !s.rememberLCP("test", "model", opts, "auth") {
					t.Fatal("LCP was not bound")
				}
				sessionID := sessionMetadataString(metadata, core.LCPAffinitySessionIDMetadataKey)
				if mode == "stale" {
					s.matcher.BindFingerprintsWithContext(
						lcpAffinityNamespace("test", "model", metadata), []string{"a", "b"}, nil, "env", 1, "auth",
					)
				}
				if mode == "fork" {
					metadata[core.IsForkMetadataKey] = true
				}
				s.RecordResult("test", "model", opts, "auth", false)
				bound, _, found := s.matcher.LookupSession(sessionID)
				if mode == "current" && found ||
					mode != "current" && (!found || len(bound) != 1 || bound[0] != "auth") {
					t.Fatalf("session after %s failure: bound=%v found=%t", mode, bound, found)
				}
			},
		)
	}
}

func TestUpstreamCredentialQuotaProjectionUsesDominantDeadline(t *testing.T) {
	now := time.Now()
	for _, mode := range []string{"credential", "model", "indefinite", "model-quota"} {
		t.Run(
			mode, func(t *testing.T) {
				credentialUntil, modelUntil := now.Add(2*time.Hour), now.Add(time.Hour)
				if mode == "model" {
					modelUntil = now.Add(3 * time.Hour)
				}
				if mode == "indefinite" {
					credentialUntil = time.Time{}
				}
				a := &Auth{
					ID: "quota-projection", Unavailable: true, Status: StatusError,
					NextRetryAfter: credentialUntil, StateEffectScope: core.StateEffectScopeCredential,
					Quota:       QuotaState{Exceeded: true, NextRecoverAt: credentialUntil},
					ModelStates: map[string]*ModelState{"model": {Unavailable: true, NextRetryAfter: modelUntil}},
				}
				if mode == "model-quota" {
					a.ModelStates["model"].Quota = QuotaState{Exceeded: true, NextRecoverAt: modelUntil}
				}
				projection := clientModelProjectionForAuth(a, "model", now)
				if !projection.Suspended || projection.QuotaExceeded != (mode == "model-quota") {
					t.Fatalf("projection=%+v", projection)
				}
				if mode == "model" {
					if projection.SuspendReason == "credential_quota" || !projection.SuspendUntil.Equal(modelUntil) {
						t.Fatalf("model dominant projection=%+v", projection)
					}
				} else if projection.SuspendReason != "credential_quota" ||
					!projection.SuspendUntil.Equal(credentialUntil) {
					t.Fatalf("credential dominant projection=%+v", projection)
				}
			},
		)
	}
}
