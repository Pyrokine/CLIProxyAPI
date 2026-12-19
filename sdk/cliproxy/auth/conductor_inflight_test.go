package auth

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executionregistry"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
)

func checkStandaloneInFlight(t *testing.T, m *Manager, byProvider map[string]int64) InFlightSnapshot {
	t.Helper()
	var count int64
	for _, n := range byProvider {
		count += n
	}
	got := m.InFlightSnapshot()
	if got.InFlight != count || got.ByProvider == nil || !maps.Equal(got.ByProvider, byProvider) ||
		got.OldestStartedAt.IsZero() != (count == 0) {
		t.Fatalf("in-flight snapshot = %+v, want %d requests by %v", got, count, byProvider)
	}
	return got
}

type inFlightSelector func(context.Context, []*Auth) (*Auth, error)

func (pick inFlightSelector) Pick(ctx context.Context, _, _ string, _ executor.Options, auths []*Auth) (*Auth, error) {
	return pick(ctx, auths)
}

type inFlightCountExecutor struct{ *routeTraceTestExecutor }

func (e inFlightCountExecutor) CountTokens(
	ctx context.Context,
	auth *Auth,
	req executor.Request,
	opts executor.Options,
) (executor.Response, error) {
	return e.Execute(ctx, auth, req, opts)
}

func TestStandaloneInFlightGoogleUltra(t *testing.T) {
	m := NewManager(nil, nil, nil)
	_, request := m.beginStandaloneInFlight(t.Context())
	request.setProvider("google-ultra")
	checkStandaloneInFlight(t, m, map[string]int64{"google-ultra": 1})
	request.end()
	checkStandaloneInFlight(t, m, nil)
}

func TestStandaloneInFlightConcurrentSelectionAndExecution(t *testing.T) {
	synctest.Test(
		t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			selectGate := make(chan struct{})
			m := NewManager(
				nil, inFlightSelector(
					func(ctx context.Context, auths []*Auth) (*Auth, error) {
						select {
						case <-selectGate:
							return auths[0], nil
						case <-ctx.Done():
							return nil, ctx.Err()
						}
					},
				), nil,
			)
			const model = "in-flight-concurrent-model"
			const compat = "openai-compatible-https://private-in-flight.example.invalid"
			gates := []chan struct{}{make(chan struct{}), make(chan struct{})}
			for i, provider := range []string{"codex", compat} {
				exec := inFlightCountExecutor{
					&routeTraceTestExecutor{
						provider: provider,
						executeWithContextFn: func(ctx context.Context, _ *Auth) (executor.Response, error) {
							select {
							case <-gates[i]:
								return executor.Response{}, nil
							case <-ctx.Done():
								return executor.Response{}, ctx.Err()
							}
						},
					},
				}
				m.RegisterExecutor(exec)
				registerRouteTraceTestAuths(
					t, m, provider, model, &Auth{ID: "in-flight-" + provider, Provider: provider},
				)
			}

			done := make(chan error, 2)
			req := executor.Request{Model: model}
			go func() {
				_, err := m.Execute(ctx, []string{"codex"}, req, executor.Options{})
				done <- err
			}()
			synctest.Wait()
			waiting := checkStandaloneInFlight(t, m, map[string]int64{"": 1})
			waiting.ByProvider["codex"] = 4
			checkStandaloneInFlight(t, m, map[string]int64{"": 1})
			close(selectGate)
			synctest.Wait()
			first := checkStandaloneInFlight(t, m, map[string]int64{"codex": 1})
			if !first.OldestStartedAt.Equal(waiting.OldestStartedAt) {
				t.Fatal("selection changed the request start time")
			}

			time.Sleep(time.Second)
			go func() {
				_, err := m.ExecuteCount(ctx, []string{compat}, req, executor.Options{})
				done <- err
			}()
			synctest.Wait()
			both := checkStandaloneInFlight(t, m, map[string]int64{"codex": 1, "openai-compatibility": 1})
			if !both.OldestStartedAt.Equal(first.OldestStartedAt) {
				t.Fatal("a later count request displaced the oldest request")
			}
			close(gates[0])
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			rest := checkStandaloneInFlight(t, m, map[string]int64{"openai-compatibility": 1})
			if rest.OldestStartedAt.Sub(first.OldestStartedAt) != time.Second {
				t.Fatalf("new oldest timestamp = %v, original = %v", rest.OldestStartedAt, first.OldestStartedAt)
			}
			close(gates[1])
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			checkStandaloneInFlight(t, m, nil)
		},
	)
}

func TestStandaloneInFlightSpansCooldownAndAntigravitySelection(t *testing.T) {
	synctest.Test(
		t, func(t *testing.T) {
			const model = "claude-in-flight-retry-model"
			m := NewManager(nil, nil, nil)
			m.SetConfig(&config.Config{QuotaExceeded: config.QuotaExceeded{AntigravityCredits: true}})
			m.SetRetryConfig(1, time.Minute, 2)
			recorder := &routeTraceTestRecorder{}
			var attempts []InFlightSnapshot
			primary := &routeTraceTestExecutor{
				provider: "codex", executeFn: func(*Auth) (executor.Response, error) {
					attempts = append(attempts, m.InFlightSnapshot())
					return executor.Response{}, routeTraceTestError{
						status: http.StatusTooManyRequests, retryAfter: 30 * time.Second,
						message: "synthetic quota rejection",
					}
				},
			}
			fallback := &routeTraceTestExecutor{
				provider: "antigravity", executeFn: func(*Auth) (executor.Response, error) {
					attempts = append(attempts, m.InFlightSnapshot())
					return executor.Response{Payload: []byte("credit response")}, nil
				},
			}
			m.RegisterExecutor(primary)
			m.RegisterExecutor(fallback)
			registerRouteTraceTestAuths(t, m, "codex", model, &Auth{ID: "in-flight-retry-primary", Provider: "codex"})
			registerRouteTraceTestAuths(
				t, m, "antigravity", model, &Auth{
					ID: "in-flight-retry-credits", Provider: "antigravity",
					ModelStates: map[string]*ModelState{
						model: {
							Status: StatusError, Unavailable: true, NextRetryAfter: time.Now().Add(time.Hour),
							Quota: QuotaState{Exceeded: true, NextRecoverAt: time.Now().Add(time.Hour)},
						},
					},
				},
			)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				resp, err := m.Execute(
					ctx, []string{"codex", "antigravity"}, executor.Request{Model: model},
					routeTraceTestOptions(recorder.Add),
				)
				if err == nil && string(resp.Payload) != "credit response" {
					t.Errorf("response = %q, want credit response", resp.Payload)
				}
				done <- err
			}()
			synctest.Wait()
			waiting := checkStandaloneInFlight(t, m, map[string]int64{"codex": 1})
			if len(attempts) != 1 || !waiting.OldestStartedAt.Equal(attempts[0].OldestStartedAt) {
				t.Fatalf("cooldown snapshot = %+v, dispatches = %v", waiting, attempts)
			}
			if !sawCooldownWait(recorder.Events()) {
				t.Fatal("the request did not reach a nonzero retry wait")
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if len(attempts) != 3 || len(primary.ExecuteCalls()) != 2 || len(fallback.ExecuteCalls()) != 1 {
				t.Fatalf(
					"dispatch snapshots = %v, primary calls = %v, credits calls = %v", attempts, primary.ExecuteCalls(),
					fallback.ExecuteCalls(),
				)
			}
			for i, provider := range []string{"codex", "codex", "antigravity"} {
				got := attempts[i]
				if got.InFlight != 1 || !maps.Equal(got.ByProvider, map[string]int64{provider: 1}) ||
					!got.OldestStartedAt.Equal(waiting.OldestStartedAt) {
					t.Fatalf("snapshot for %s dispatch = %+v, want same request", provider, got)
				}
			}
			checkStandaloneInFlight(t, m, nil)
		},
	)
}

func sawCooldownWait(events []executor.RouteTraceEvent) bool {
	for _, event := range events {
		if event.Action == "cooldown.wait" && event.RetryAfterMS > 0 {
			return true
		}
	}
	return false
}

func TestStandaloneInFlightStreamCancellationBeforeConsume(t *testing.T) {
	synctest.Test(
		t, func(t *testing.T) {
			for _, withAcknowledgement := range []bool{false, true} {
				m := NewManager(nil, nil, nil)
				const model = "in-flight-unconsumed-model"
				m.RegisterExecutor(&routeTraceTestExecutor{provider: "codex"})
				registerRouteTraceTestAuths(t, m, "codex", model, &Auth{ID: "in-flight-unconsumed", Provider: "codex"})
				ctx, cancel := context.WithCancel(t.Context())
				if withAcknowledgement {
					ctx = executor.WithStreamDeliveryAcknowledgement(ctx)
				}
				stream, err := m.ExecuteStream(
					ctx, []string{"codex"}, executor.Request{Model: model}, executor.Options{Stream: true},
				)
				if err != nil {
					cancel()
					t.Fatal(err)
				}
				checkStandaloneInFlight(t, m, map[string]int64{"codex": 1})
				cancel()
				synctest.Wait()
				if _, ok := <-stream.Chunks; ok {
					t.Fatal("canceled stream emitted a chunk")
				}
				checkStandaloneInFlight(t, m, nil)
			}
		},
	)
}

func TestStandaloneInFlightBootstrapFailureWaitsForReceiptOrCancel(t *testing.T) {
	for _, mode := range []string{"delivery", "redispatch", "disconnect"} {
		t.Run(
			mode, func(t *testing.T) {
				synctest.Test(
					t, func(t *testing.T) {
						m := NewManager(nil, nil, nil)
						const model = "in-flight-bootstrap-model"
						cause := routeTraceTestError{
							status: http.StatusTooManyRequests, retryAfter: time.Minute,
							message: "synthetic bootstrap error",
						}
						exec := &routeTraceTestExecutor{
							provider: "codex", streamFn: func(*Auth) (*executor.StreamResult, error) {
								source := make(chan executor.StreamChunk, 1)
								source <- executor.StreamChunk{Err: cause}
								close(source)
								return &executor.StreamResult{
									Headers: http.Header{"X-Request-Id": {"bootstrap-fixture"}}, Chunks: source,
								}, nil
							},
						}
						m.RegisterExecutor(exec)
						registerRouteTraceTestAuths(
							t, m, "codex", model, &Auth{ID: "in-flight-bootstrap", Provider: "codex"},
						)
						ctx, cancel := context.WithCancel(executor.WithStreamDeliveryAcknowledgement(t.Context()))
						defer cancel()
						stream, err := m.ExecuteStream(
							ctx, []string{"codex"}, executor.Request{Model: model}, executor.Options{Stream: true},
						)
						if err != nil {
							t.Fatal(err)
						}
						failure := <-stream.Chunks
						if !errors.Is(
							failure.Err, cause,
						) || failure.Acknowledge == nil || stream.Headers.Get("X-Request-Id") != "bootstrap-fixture" {
							t.Fatalf("bootstrap response = %+v, headers = %v", failure, stream.Headers)
						}
						checkStandaloneInFlight(t, m, map[string]int64{"codex": 1})
						switch mode {
						case "delivery":
							failure.Acknowledge(errors.New("synthetic write failure"))
						case "redispatch":
							failure.Acknowledge(nil)
						case "disconnect":
							cancel()
						}
						if _, ok := <-stream.Chunks; ok {
							t.Fatal("bootstrap response emitted a second chunk")
						}
						checkStandaloneInFlight(t, m, nil)
					},
				)
			},
		)
	}
}

func TestStandaloneInFlightLeavesHomeRegistryAuthoritative(t *testing.T) {
	synctest.Test(
		t, func(t *testing.T) {
			m := NewManager(nil, nil, nil)
			m.SetConfig(&config.Config{Home: config.HomeConfig{Enabled: true}})
			const id = "in-flight-home-credential"
			dispatcher := &accountedHomeExecutionDispatcher{
				auths: []Auth{
					{
						ID: id, Provider: "codex", Status: StatusActive,
					},
				},
			}
			registry := executionregistry.New()
			t.Cleanup(func() { _ = registry.Close() })
			var released atomic.Int64
			registry.SetReleaseSink(func(_ executionregistry.ReleaseGroup, n int64) { released.Add(n) })
			m.PublishHomeDispatch(dispatcher, registry, 1)
			m.RegisterExecutor(&routeTraceTestExecutor{provider: "codex"})
			ctx, cancel := context.WithCancel(executor.WithStreamDeliveryAcknowledgement(t.Context()))
			defer cancel()
			stream, err := m.ExecuteStream(
				ctx, []string{"codex"}, executor.Request{Model: "in-flight-home-model"}, executor.Options{Stream: true},
			)
			if err != nil {
				t.Fatal(err)
			}
			payload := <-stream.Chunks
			if payload.Acknowledge == nil || string(payload.Payload) != id {
				t.Fatalf("unexpected Home payload: %+v", payload)
			}
			payload.Acknowledge(nil)
			terminal := <-stream.Chunks
			if !terminal.Terminal || terminal.Acknowledge == nil {
				t.Fatalf("unexpected Home terminal: %+v", terminal)
			}
			checkStandaloneInFlight(t, m, nil)
			if active := registry.FreezeInFlight(time.Now()).Executions; len(active) != 1 ||
				active[0].CredentialID != id ||
				released.Load() != 0 {
				t.Fatalf("Home registry before terminal ACK: %v, releases = %d", active, released.Load())
			}
			terminal.Acknowledge(nil)
			if _, ok := <-stream.Chunks; ok {
				t.Fatal("Home stream emitted an extra terminal")
			}
			checkStandaloneInFlight(t, m, nil)
			if active := registry.FreezeInFlight(time.Now()).Executions; len(active) != 0 || released.Load() != 1 {
				t.Fatalf("Home registry after terminal ACK: %v, releases = %d", active, released.Load())
			}
		},
	)
}
