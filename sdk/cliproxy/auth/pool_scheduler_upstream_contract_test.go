package auth

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	core "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/pluginapi"
)

func TestUpstreamSchedulerRejectionStopsAllEntryPoints(t *testing.T) {
	for _, entry := range []string{"execute", "count", "stream"} {
		t.Run(
			entry, func(t *testing.T) {
				m := NewManager(nil, nil, nil)
				m.SetHomeClientProvider(func() HomeClient { return nil })
				m.SetRetryConfig(3, time.Second, 2)
				e := &roundExecutor{}
				m.RegisterExecutor(e)
				if _, err := m.Register(
					WithSkipPersist(t.Context()), &Auth{ID: t.Name(), Provider: "test"},
				); err != nil {
					t.Fatal(err)
				}
				registerReservationContextModels(t, "test", "round-model", t.Name())
				body := json.RawMessage(` {"error":{"code":"admission_denied","message":"synthetic policy"}} `)
				s := &fakePluginScheduler{
					handled: true, resp: pluginapi.SchedulerPickResponse{
						Handled: true, Reject: true, RejectHTTPStatus: 409, RejectRetryAfterSeconds: 7,
						RejectBody: body,
					},
				}
				m.SetPluginScheduler(s)
				err := invokeRetryRound(m, entry, t.Context(), core.Options{})
				rejection, found := errors.AsType[*schedulerRejectionError](err)
				if !found || statusCodeFromError(err) != 409 || s.calls != 1 || len(e.calls) != 0 || !isRequestStopError(err) ||
					SafeResponseHeaders(err).Get("Retry-After") != "7" || string(rejection.ResponseBody()) != string(body) {
					t.Fatalf(
						"rejection=%v picks=%d upstream=%v headers=%v", err, s.calls, e.calls, SafeResponseHeaders(err),
					)
				}
				got := executionDispositionForError(err, core.DispatchPhaseMaybeSent)
				if got.DispatchPhase != core.DispatchPhaseNotSent || got.RetryDirective != core.RetryDirectiveNoRetry || got.EffectScope != core.StateEffectScopeRequest {
					t.Fatalf("rejection disposition=%+v", got)
				}
				body[1] = 'x'
				if string(rejection.ResponseBody()) == string(body) {
					t.Fatal("rejection body aliases mutable plugin data")
				}
			},
		)
	}
}

func TestUpstreamSchedulerRejectionValidatesPublicFields(t *testing.T) {
	for _, body := range []string{`[]`, `null`, `"text"`, `{invalid}`} {
		err := newSchedulerRejectionError(
			"reject", "synthetic", pluginapi.SchedulerPickResponse{
				RejectHTTPStatus: 200, RejectRetryAfterSeconds: -1, RejectBody: json.RawMessage(body),
			},
		)
		rejected := err.(*schedulerRejectionError)
		if rejected.StatusCode() != 503 || len(rejected.ResponseBody()) != 0 || rejected.RetryAfter() != nil || SafeResponseHeaders(err) == nil || len(SafeResponseHeaders(err)) != 0 {
			t.Fatalf("invalid public fields body=%s result=%+v", body, rejected)
		}
	}
}

func TestUpstreamRetryAfterHeaderForms(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	for _, test := range []struct {
		name, field, value string
		want               time.Duration
		present            bool
	}{
		{"integer", "Retry-After", "3", 3 * time.Second, true},
		{"fraction", "Retry-After", "0.25", 250 * time.Millisecond, true},
		{"millisecond", "retry-after-ms", "1500.5", 1500500 * time.Microsecond, true},
		{"date", "Retry-After", now.Add(9 * time.Second).Format(http.TimeFormat), 9 * time.Second, true},
		{"past-date", "Retry-After", now.Add(-time.Second).Format(http.TimeFormat), 0, true},
		{"zero", "Retry-After", "0", 0, true},
		{"negative", "Retry-After", "-1", 0, false},
		{"overflow", "Retry-After", "999999999999999999999", 0, false},
		{"nan", "Retry-After", "NaN", 0, false},
	} {
		t.Run(
			test.name, func(t *testing.T) {
				got := retryAfterFromHeaders(http.Header{test.field: {test.value}}, now)
				if (got != nil) != test.present || got != nil && *got != test.want {
					t.Fatalf("parsed=%v want=%v present=%t", got, test.want, test.present)
				}
			},
		)
	}
	for _, body := range []string{
		`{"headers":{"Retry-After":"2.5"}}`,
		`{"error":{"headers":{"Retry-After-Ms":"2500"}}}`,
		`{"response":{"headers":{"retry-after":["2.5"]}}}`,
		`{"response":{"error":{"headers":{"Retry-After":"2.5"}}}}`,
	} {
		got := retryAfterFromError(&Error{HTTPStatus: 503, Message: body})
		if got == nil || *got != 2500*time.Millisecond {
			t.Fatalf("nested wait body=%s parsed=%v", body, got)
		}
	}
}

func TestUpstreamPoolOverloadAndUnauthorizedEligibility(t *testing.T) {
	for _, status := range []int{502, 503, 401} {
		for _, mode := range []string{"healthy", "cooling", "disabled", "pinned", "unsupported", "home", "no-retry"} {
			t.Run(
				fmt.Sprintf("%d/%s", status, mode), func(t *testing.T) {
					m := NewManager(nil, &FillFirstSelector{}, nil)
					m.SetHomeClientProvider(func() HomeClient { return nil })
					m.RegisterExecutor(&roundExecutor{})
					now := time.Now()
					first := &Auth{ID: t.Name() + "-failed", Provider: "test", Status: StatusActive}
					other := &Auth{ID: t.Name() + "-other", Provider: "test", Status: StatusActive}
					if mode == "cooling" {
						other.Unavailable, other.NextRetryAfter = true, now.Add(12*time.Second)
						other.StateEffectScope = core.StateEffectScopeCredential
					}
					if mode == "disabled" {
						other.Disabled = true
					}
					for _, a := range []*Auth{first, other} {
						if _, err := m.Register(WithSkipPersist(t.Context()), a); err != nil {
							t.Fatal(err)
						}
					}
					registerReservationContextModels(t, "test", "round-model", first.ID)
					if mode != "unsupported" {
						registerReservationContextModels(t, "test", "round-model", other.ID)
					}
					directive := core.RetryDirectiveNextAuth
					if mode == "no-retry" {
						directive = core.RetryDirectiveNoRetry
					}
					cause := (&Error{HTTPStatus: status, Message: "original upstream body"}).WithExecutionDisposition(
						core.ExecutionDisposition{
							DispatchPhase:  core.DispatchPhaseResponseStarted,
							Outcome:        core.ExecutionOutcomeRejectedBeforeProcessing,
							RetryDirective: directive, EffectScope: core.StateEffectScopeCredential,
						}, 0,
					)
					failure := &poolCooldownTestUpstreamError{error: cause, wait: 30 * time.Second}
					opts := core.Options{}
					if mode == "pinned" {
						opts.Metadata = map[string]any{core.PinnedAuthMetadataKey: first.ID}
					}
					if mode == "home" {
						m.SetConfig(&config.Config{Home: config.HomeConfig{Enabled: true}})
					}
					got := m.AnnotatePoolRetryAfter(
						t.Context(), opts, []string{"test"}, "round-model", failure, first.ID,
					)
					if !errors.Is(
						got, failure,
					) || got.Error() != failure.Error() || statusCodeFromError(got) != status {
						t.Fatalf("pool changed upstream cause/status: %v", got)
					}
					headers := SafeResponseHeaders(got)
					if mode == "home" || mode == "no-retry" || status == 401 && mode != "healthy" {
						if got != failure {
							t.Fatalf("ineligible inference replaced error: %v", got)
						}
						return
					}
					if mode == "healthy" {
						if headers == nil || len(headers) != 0 {
							t.Fatalf("healthy alternative should clear stale wait: %v", headers)
						}
					} else if mode == "cooling" {
						wait := retryAfterFromError(got)
						if wait == nil || *wait < 11*time.Second || *wait > 12*time.Second {
							t.Fatalf("pool earliest wait=%v", wait)
						}
					} else if headers.Get("Retry-After") != "30" {
						t.Fatalf("failed credential was counted as healthy: %v", headers)
					}
					var cooldown interface{ IsModelCooldown() bool }
					if errors.As(got, &cooldown) && cooldown.IsModelCooldown() {
						t.Fatal("overload or 401 was reported as model quota")
					}
				},
			)
		}
	}
}

func TestUpstreamPool401WithoutFailureIdentityPreservesError(t *testing.T) {
	m := NewManager(nil, nil, nil)
	failure := &Error{HTTPStatus: 401, Message: "original unauthorized"}
	if got := m.AnnotatePoolRetryAfter(
		t.Context(), core.Options{}, []string{"test"}, "model", failure,
	); got != failure || SafeResponseHeaders(got) != nil {
		t.Fatalf("ordinary 401 acquired pool inference: %v", got)
	}
}
