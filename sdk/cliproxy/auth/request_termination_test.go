package auth

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"testing"
	"time"

	internalconfig "github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executionregistry"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
)

func TestRequestTerminatedErrorSkipsRetryAndCreditsFallback(t *testing.T) {
	errTerminated := &cliproxyexecutor.RequestTerminatedError{HTTPStatus: http.StatusTooManyRequests}
	if !isRequestScopedError(errTerminated) {
		t.Fatal("isRequestScopedError() = false")
	}
	manager := &Manager{}
	manager.runtimeConfig.Store(
		&internalconfig.Config{
			QuotaExceeded: internalconfig.QuotaExceeded{AntigravityCredits: true},
		},
	)
	if shouldAttemptAntigravityCreditsFallback(manager, errTerminated) {
		t.Fatal("terminated request must not use Antigravity credits fallback")
	}
	if _, retry := manager.shouldRetryAfterError(
		context.Background(), cliproxyexecutor.Options{}, errTerminated,
		0,
		[]string{"antigravity"},
		"claude-test",
		1,
	); retry {
		t.Fatal("terminated request must not wait for cooldown retry")
	}
}

func TestApplyRequestAfterAuthInterceptorReturnsTerminationBeforeHandledRequest(t *testing.T) {
	originalReq := cliproxyexecutor.Request{Model: "model", Payload: []byte(`{"original":true}`)}
	originalOpts := cliproxyexecutor.Options{
		Headers: http.Header{"X-Original": {"one"}},
		RequestAfterAuthInterceptor: func(
			context.Context,
			cliproxyexecutor.RequestAfterAuthInterceptRequest,
		) cliproxyexecutor.RequestAfterAuthInterceptResponse {
			return cliproxyexecutor.RequestAfterAuthInterceptResponse{
				Handled:         true,
				Request:         cliproxyexecutor.Request{Model: "changed"},
				Terminate:       true,
				StatusCode:      http.StatusForbidden,
				ResponseHeaders: http.Header{"X-Policy": {"blocked"}},
				ResponseBody:    []byte(`{"error":"blocked"}`),
			}
		},
	}

	_, gotReq, gotOpts, errIntercept := applyRequestAfterAuthInterceptor(
		context.Background(),
		nil,
		"codex",
		nil,
		originalReq,
		originalOpts,
		"model",
	)
	var terminated *cliproxyexecutor.RequestTerminatedError
	if !errors.As(errIntercept, &terminated) || terminated == nil {
		t.Fatalf("interceptor error = %v, want RequestTerminatedError", errIntercept)
	}
	if gotReq.Model != originalReq.Model || string(gotReq.Payload) != string(originalReq.Payload) {
		t.Fatalf("terminated request = %#v, want original %#v", gotReq, originalReq)
	}
	if gotOpts.Headers.Get("X-Original") != "one" {
		t.Fatalf("terminated options = %#v", gotOpts)
	}
	if terminated.StatusCode() != http.StatusForbidden ||
		terminated.ResponseHeaders().Get("X-Policy") != "blocked" ||
		string(terminated.ResponseBody()) != `{"error":"blocked"}` {
		t.Fatalf("termination response = %#v", terminated)
	}
}

func TestCredentialOnlyInterceptionSelectsAlternateBeforeDispatch(t *testing.T) {
	const provider, model = "home-retry-contract", "refusal-test-model"
	const refused, available = "home-retry-a", "home-retry-b"
	for _, mode := range []string{"local", "home"} {
		for _, kind := range []string{"execute", "count", "stream"} {
			for _, scenario := range []string{"alternate", "exhausted", "pinned", "whole request"} {
				t.Run(
					mode+"/"+kind+"/"+scenario, func(t *testing.T) {
						hook := &resultCaptureHook{}
						manager := NewManager(nil, &FillFirstSelector{}, hook)
						executor := &retryContractHomeExecutor{}
						manager.RegisterExecutor(executor)
						manager.SetRetryConfig(0, time.Second, 2)
						executions := executionregistry.New()
						dispatcher := &retryContractHomeDispatcher{authIDs: []string{refused, available}}
						if mode == "home" {
							manager.SetConfig(&internalconfig.Config{Home: internalconfig.HomeConfig{Enabled: true}})
							manager.PublishHomeDispatch(dispatcher, executions, 1)
						} else {
							for _, id := range dispatcher.authIDs {
								if _, err := manager.Register(
									WithSkipPersist(t.Context()), &Auth{ID: id, Provider: provider},
								); err != nil {
									t.Fatal(err)
								}
							}
							registerSchedulerModels(t, provider, model, dispatcher.authIDs...)
						}
						var attempts []string
						opts := cliproxyexecutor.Options{
							RequestAfterAuthInterceptor: func(
								_ context.Context,
								in cliproxyexecutor.RequestAfterAuthInterceptRequest,
							) cliproxyexecutor.RequestAfterAuthInterceptResponse {
								attempts = append(attempts, in.AuthID)
								if in.AuthID == available && scenario != "exhausted" {
									return cliproxyexecutor.RequestAfterAuthInterceptResponse{}
								}
								return cliproxyexecutor.RequestAfterAuthInterceptResponse{
									Terminate: true, CredentialOnly: scenario != "whole request",
									StatusCode:      http.StatusForbidden,
									ResponseHeaders: http.Header{"X-Policy": {in.AuthID}},
									ResponseBody:    []byte("local policy refusal"),
								}
							},
						}
						if scenario == "pinned" {
							opts.Metadata = map[string]any{cliproxyexecutor.PinnedAuthMetadataKey: refused}
						}
						request := cliproxyexecutor.Request{Model: model}
						var err error
						switch kind {
						case "execute":
							_, err = manager.Execute(t.Context(), []string{provider}, request, opts)
						case "count":
							_, err = manager.ExecuteCount(t.Context(), []string{provider}, request, opts)
						case "stream":
							var result *cliproxyexecutor.StreamResult
							result, err = manager.ExecuteStream(t.Context(), []string{provider}, request, opts)
							if err == nil {
								readOpenAICompatStreamPayload(t, result)
							}
						}
						if scenario == "alternate" {
							if err != nil || !slices.Equal(executor.Calls(), []string{available}) {
								t.Fatalf("dispatches = %v, error = %v", executor.Calls(), err)
							}
						} else {
							termination, ok := errors.AsType[*cliproxyexecutor.RequestTerminatedError](err)
							want := refused
							if scenario == "exhausted" {
								want = available
							}
							if !ok ||
								termination.ResponseHeaders().Get("X-Policy") != want || len(executor.Calls()) != 0 {
								t.Fatalf(
									"dispatches = %v; expected terminal interceptor response for %s, got %v",
									executor.Calls(), want, err,
								)
							}
						}
						wantAttempts := []string{refused}
						if scenario == "alternate" || scenario == "exhausted" {
							wantAttempts = append(wantAttempts, available)
						}
						if !slices.Equal(attempts, wantAttempts) {
							t.Fatalf("intercepted %v, want %v", attempts, wantAttempts)
						}
						for _, result := range hook.Results() {
							if !result.Success || result.AuthID != available {
								t.Fatalf("a refused credential was recorded: %+v", result)
							}
						}
						if mode == "home" {
							if active := executions.FreezeInFlight(time.Now()).Executions; len(active) != 0 {
								t.Fatalf("Home leases remained active: %v", active)
							}
							if exclusions := dispatcher.Excluded(); len(wantAttempts) == 2 &&
								(len(exclusions) < 2 || !slices.Contains(
									exclusions[1], refused,
								)) {
								t.Fatalf("Home did not receive refused credential exclusion: %v", exclusions)
							}
						}
					},
				)
			}
		}
	}
}

func TestRequestAfterAuthInterceptorOwnsControlledContainers(t *testing.T) {
	for _, handled := range []bool{false, true} {
		name := "unhandled"
		if handled {
			name = "handled"
		}
		t.Run(
			name, func(t *testing.T) {
				opaque := &struct{ value string }{value: "caller-owned"}
				request := cliproxyexecutor.Request{
					Model: "model", Payload: []byte(`{"value":"original"}`),
					Metadata: map[string]any{"request": "original", "opaque": opaque},
				}
				options := cliproxyexecutor.Options{
					Headers: http.Header{"X-Original": {"one"}}, Query: url.Values{"q": {"one"}},
					OriginalRequest: []byte(`{"value":"baseline"}`),
					Metadata:        map[string]any{"option": "original", "opaque": opaque},
				}
				var captured cliproxyexecutor.RequestAfterAuthInterceptRequest
				options.RequestAfterAuthInterceptor = func(
					_ context.Context,
					in cliproxyexecutor.RequestAfterAuthInterceptRequest,
				) cliproxyexecutor.RequestAfterAuthInterceptResponse {
					captured = in
					if in.Request.Metadata["opaque"] != opaque || in.Options.Metadata["opaque"] != opaque {
						t.Error("opaque metadata ownership changed")
					}
					in.Request.Payload[10] = 'x'
					in.Options.OriginalRequest[10] = 'y'
					in.Request.Metadata["request"] = "changed"
					in.Options.Metadata["option"] = "changed"
					in.Options.Headers["X-Original"][0] = "changed"
					in.Options.Query["q"][0] = "changed"
					return cliproxyexecutor.RequestAfterAuthInterceptResponse{
						Handled: handled, Request: in.Request, Options: in.Options,
					}
				}
				_, got, opts, err := applyRequestAfterAuthInterceptor(
					t.Context(), nil, "codex", nil, request, options, "model",
				)
				if err != nil {
					t.Fatal(err)
				}
				if string(request.Payload) !=
					`{"value":"original"}` ||
					string(options.OriginalRequest) !=
						`{"value":"baseline"}` ||
					request.Metadata["request"] != "original" || options.Metadata["option"] != "original" ||
					options.Headers.Get("X-Original") != "one" ||
					options.Query.Get("q") != "one" {
					t.Fatal("callback changed caller-owned request containers")
				}
				captured.Request.Payload[10] = 'z'
				captured.Options.OriginalRequest[10] = 'z'
				captured.Request.Metadata["request"] = "late"
				captured.Options.Metadata["option"] = "late"
				captured.Options.Headers["X-Original"][0] = "late"
				captured.Options.Query["q"][0] = "late"
				wantRequest, wantOriginal, want := `{"value":"original"}`, `{"value":"baseline"}`, "original"
				wantHeader := "one"
				if handled {
					//goland:noinspection SpellCheckingInspection
					wantRequest, wantOriginal, want, wantHeader = `{"value":"xriginal"}`, `{"value":"yaseline`+
						`"}`, "changed", "changed"
				}
				if string(got.Payload) != wantRequest || string(opts.OriginalRequest) != wantOriginal ||
					got.Metadata["request"] != want || opts.Metadata["option"] != want ||
					opts.Headers.Get("X-Original") != wantHeader || opts.Query.Get("q") != wantHeader ||
					got.Metadata["opaque"] != opaque || opts.Metadata["opaque"] != opaque {
					t.Fatal("late callback mutation changed the selected execution containers")
				}
			},
		)
	}
}
