package handlers

import (
	"context"
	"errors"
	"io"
	"net/http"
	"testing"
	"time"

	internalconfig "github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"

	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	coreexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	coreusage "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/usage"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/pluginapi"
)

func TestExecutionTargetCapturesPreparedDispatchOnce(t *testing.T) {
	const canonical = "delivery-target-canonical"
	key := t.Name()
	var executed coreexecutor.Options
	executor := &lifecycleCaptureExecutor{
		provider: "codex", stream: func(
			_ context.Context,
			_ *coreauth.Auth,
			req coreexecutor.Request,
			opts coreexecutor.Options,
		) (*coreexecutor.StreamResult, error) {
			if req.Model != canonical || opts.Headers.Get("X-Prepared") != "before-auth" {
				t.Fatalf("dispatch model=%s headers=%v", req.Model, opts.Headers)
			}
			executed = opts
			chunks := make(chan coreexecutor.StreamChunk, 1)
			chunks <- coreexecutor.StreamChunk{Payload: []byte(`{"choices":[{"finish_reason":"stop"}]}`)}
			close(chunks)
			return &coreexecutor.StreamResult{Chunks: chunks}, nil
		},
	}
	handler := newLifecycleHandler(t, canonical, executor)
	cfg := handler.ConfigSnapshot()
	cfg.APIKeyRules = map[string]internalconfig.APIKeyRule{
		key: {
			Providers: []string{"codex"}, CanonicalModels: []string{canonical},
			ModelMappings: map[string]string{"delivery-target-alias": canonical},
			Limits:        []internalconfig.APIKeyPolicyLimit{{Window: "1h", Requests: 10}},
		},
	}
	store := &apiKeyPolicyStoreStub{}
	handler.SetAPIKeyPolicyStore(store)
	beforeCalls, afterCalls := 0, 0
	handler.SetPluginHost(
		&lifecycleTestHost{
			interceptRequestBeforeAuth: func(
				_ context.Context,
				req pluginapi.RequestInterceptRequest,
			) pluginapi.RequestInterceptResponse {
				beforeCalls++
				return pluginapi.RequestInterceptResponse{
					Headers: http.Header{"X-Prepared": {"before-auth"}},
					Body:    []byte(`{"model":"delivery-target-canonical","input":[],"prepared":true}`),
				}
			},
			interceptRequestAfterAuth: func(
				_ context.Context,
				req pluginapi.RequestInterceptRequest,
			) pluginapi.RequestInterceptResponse {
				afterCalls++
				return pluginapi.RequestInterceptResponse{}
			},
		},
	)
	ctx := apiKeyPolicyContext(key, "delivery-target-request")
	ginCtx := util.GinContextValue(ctx).(*gin.Context)
	ginCtx.Request.Header.Set("X-Original", "original")
	ginCtx.Request.URL.RawQuery = "trace=original"
	var target ExecutionTarget
	observations := 0
	ctx = WithExecutionTargetObserver(ctx, func(value ExecutionTarget) { target = value; observations++ })
	chunks, _, errs := handler.ExecuteStreamChunksWithAuthManager(
		ctx, "openai", "delivery-target-alias", []byte(`{"model":"delivery-target-alias","stream":true}`), "",
	)
	for chunks != nil || errs != nil {
		select {
		case chunk, ok := <-chunks:
			if !ok {
				chunks = nil
			} else if chunk.Acknowledge != nil {
				chunk.Acknowledge(nil)
			}
		case message, ok := <-errs:
			if !ok {
				errs = nil
			} else if message != nil {
				t.Fatal(message.Error)
			}
		}
	}
	_, reservations, _ := store.snapshot()
	if observations != 1 || beforeCalls != 1 || afterCalls != 1 || reservations != 1 ||
		target.model != canonical || !target.UsesProvider("CODEX") || target.UsesProvider("gemini") {
		t.Fatalf(
			"observations=%d interceptors=%d/%d reservations=%d target=%+v", observations, beforeCalls, afterCalls,
			reservations, target,
		)
	}
	if coreusage.APIKeyIdentityFromContext(target.ctx) != coreusage.HashAPIKeyIdentity(key) ||
		coreusage.APIKeyReservationFromContext(target.ctx) == "" {
		t.Fatal("prepared identity or reservation was lost")
	}
	if _, live := util.GinContextValue(target.ctx).(*gin.Context); live ||
		target.opts.RequestAfterAuthInterceptor != nil || target.opts.WebSocketResponseObserver != nil ||
		target.opts.ExecutionLifecycle != nil {
		t.Fatal("background snapshot retained live request callbacks")
	}
	executed.Headers.Set("X-Prepared", "mutated")
	executed.Query.Set("trace", "mutated")
	executed.Metadata[coreexecutor.RequestedModelMetadataKey] = "mutated"
	for i := range executed.OriginalRequest {
		executed.OriginalRequest[i] = 'x'
	}
	ginCtx.Request.Header.Set("X-Original", "mutated")
	if target.opts.Headers.Get("X-Prepared") != "before-auth" || target.opts.Headers.Get("X-Original") != "original" ||
		target.opts.Query.Get("trace") != "original" ||
		target.opts.Metadata[coreexecutor.RequestedModelMetadataKey] != canonical ||
		!gjson.GetBytes(target.opts.OriginalRequest, "prepared").Bool() {
		t.Fatalf("snapshot changed with execution inputs: %+v", target.opts)
	}
}

type deliveryPoolFailure struct {
	status      int
	wait        time.Duration
	disposition coreexecutor.ExecutionDisposition
}

func (e *deliveryPoolFailure) Error() string              { return `{"error":{"code":"server_is_overloaded"}}` }
func (e *deliveryPoolFailure) StatusCode() int            { return e.status }
func (e *deliveryPoolFailure) RetryAfter() *time.Duration { return &e.wait }
func (e *deliveryPoolFailure) ExecutionDisposition() coreexecutor.ExecutionDisposition {
	return e.disposition
}

func TestExecutionTargetPoolProbePreservesPinAndReplayEligibility(t *testing.T) {
	const model = "delivery-pool-target"
	manager := coreauth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(&lifecycleCaptureExecutor{provider: "codex"})
	now := time.Now()
	failed := &coreauth.Auth{
		ID: t.Name() + "-failed", Provider: "codex", Status: coreauth.StatusActive,
		ModelStates: map[string]*coreauth.ModelState{
			model: {
				Unavailable: true, NextRetryAfter: now.Add(5 * time.Second),
			},
		},
	}
	alternative := &coreauth.Auth{
		ID: t.Name() + "-alternative", Provider: "codex", RelayOwner: "delivery-owner", Status: coreauth.StatusActive,
		ModelStates: map[string]*coreauth.ModelState{
			model: {
				Unavailable: true, NextRetryAfter: now.Add(9 * time.Second),
			},
		},
	}
	for _, auth := range []*coreauth.Auth{failed, alternative} {
		if _, err := manager.Register(t.Context(), auth); err != nil {
			t.Fatal(err)
		}
		registry.GetGlobalRegistry().RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: model}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })
	}
	var target ExecutionTarget
	ctx := WithExecutionTargetObserver(
		coreusage.WithAPIKeyIdentity(t.Context(), "delivery-owner"), func(value ExecutionTarget) { target = value },
	)
	observeExecutionTarget(
		ctx, []string{"codex"}, coreexecutor.Request{Model: model}, coreexecutor.Options{
			Metadata: map[string]any{
				coreexecutor.PinnedAuthMetadataKey: failed.ID, coreexecutor.PinSelectedAuthMetadataKey: true,
			},
		},
	)
	failure := &deliveryPoolFailure{
		status: 503, wait: 3 * time.Second, disposition: coreexecutor.ExecutionDisposition{
			DispatchPhase:  coreexecutor.DispatchPhaseResponseStarted,
			Outcome:        coreexecutor.ExecutionOutcomeRejectedBeforeProcessing,
			RetryDirective: coreexecutor.RetryDirectiveNextAuth,
		},
	}
	checkWait := func(err error, want string) {
		t.Helper()
		if !errors.Is(err, failure) || coreauth.SafeResponseHeaders(err).Get("Retry-After") != want {
			t.Fatalf("wait=%v want=%s error=%v", coreauth.SafeResponseHeaders(err), want, err)
		}
	}
	checkWait(target.AnnotatePoolRetryAfter(manager, failure), "5")
	checkWait(target.ReplayPoolRetryAfter(manager, failed.ID, failure), "5")
	manager.MarkResult(
		t.Context(),
		coreauth.Result{AuthID: alternative.ID, Provider: alternative.Provider, Model: model, Success: true},
	)
	healthy := target.ReplayPoolRetryAfter(manager, failed.ID, failure)
	checkWait(healthy, "")
	if coreauth.SafeResponseHeaders(healthy) == nil {
		t.Fatal("healthy alternative did not explicitly clear wait headers")
	}
	checkWait(target.AnnotatePoolRetryAfter(manager, failure), "5")
	if target.opts.Metadata[coreexecutor.PinnedAuthMetadataKey] != failed.ID ||
		target.opts.Metadata[coreexecutor.PinSelectedAuthMetadataKey] != true {
		t.Fatal("replay probe mutated the default pin")
	}
	for _, status := range []int{401, 503} {
		probe := *failure
		probe.status = status
		if status == 401 && target.AnnotatePoolRetryAfter(manager, &probe) != &probe {
			t.Fatal("default 401 started an explicit replay probe")
		}
		if headers := coreauth.SafeResponseHeaders(
			target.ReplayPoolRetryAfter(
				manager, failed.ID, &probe,
			),
		); headers == nil || len(headers) != 0 {
			t.Fatalf("status=%d healthy headers=%v", status, headers)
		}
		for _, disposition := range []coreexecutor.ExecutionDisposition{
			{Outcome: coreexecutor.ExecutionOutcomeUnknown, RetryDirective: coreexecutor.RetryDirectiveNextAuth},
			{
				Outcome:        coreexecutor.ExecutionOutcomeRejectedBeforeProcessing,
				RetryDirective: coreexecutor.RetryDirectiveNoRetry,
			},
		} {
			probe.disposition = disposition
			if target.ReplayPoolRetryAfter(manager, failed.ID, &probe) != &probe {
				t.Fatalf("unsafe replay changed the original error: %+v", disposition)
			}
		}
	}
	foreignTarget := target
	foreignTarget.ctx = coreusage.WithAPIKeyIdentity(target.ctx, "another-owner")
	checkWait(foreignTarget.ReplayPoolRetryAfter(manager, failed.ID, failure), "5")
	manager.SetConfig(&internalconfig.Config{Home: internalconfig.HomeConfig{Enabled: true}})
	if target.AnnotatePoolRetryAfter(manager, failure) != failure || target.ReplayPoolRetryAfter(
		manager, failed.ID, failure,
	) != failure {
		t.Fatal("Home authority was replaced by local timing")
	}
}

func TestStreamInterceptorHistoryDoesNotAliasDeliveredPayload(t *testing.T) {
	mutated := make(chan struct{})
	executor := &lifecycleCaptureExecutor{
		provider: "codex", stream: func(
			ctx context.Context,
			_ *coreauth.Auth,
			_ coreexecutor.Request,
			_ coreexecutor.Options,
		) (*coreexecutor.StreamResult, error) {
			chunks := make(chan coreexecutor.StreamChunk)
			go func() {
				defer close(chunks)
				select {
				case chunks <- coreexecutor.StreamChunk{Payload: []byte("original")}:
				case <-ctx.Done():
					return
				}
				select {
				case <-mutated:
				case <-ctx.Done():
					return
				}
				select {
				case chunks <- coreexecutor.StreamChunk{Payload: []byte("second")}:
				case <-ctx.Done():
				}
			}()
			return &coreexecutor.StreamResult{Chunks: chunks}, nil
		},
	}
	handler := newLifecycleHandler(t, "history-ownership", executor)
	history := make(chan string, 1)
	handler.SetPluginHost(
		&lifecycleTestHost{
			interceptStreamChunk: func(
				_ context.Context,
				req pluginapi.StreamChunkInterceptRequest,
			) pluginapi.StreamChunkInterceptResponse {
				if req.ChunkIndex == 1 {
					history <- string(req.HistoryChunks[0])
				}
				return pluginapi.StreamChunkInterceptResponse{Body: req.Body}
			},
		},
	)
	chunks, _, errs := handler.ExecuteStreamChunksWithAuthManager(
		t.Context(), "openai", "history-ownership", []byte(`{"stream":true}`), "",
	)
	first := <-chunks
	for index := range first.Payload {
		first.Payload[index] = 'x'
	}
	if first.Acknowledge != nil {
		first.Acknowledge(nil)
	}
	close(mutated)
	for chunks != nil || errs != nil {
		select {
		case chunk, ok := <-chunks:
			if !ok {
				chunks = nil
			} else if chunk.Acknowledge != nil {
				chunk.Acknowledge(nil)
			}
		case msg, ok := <-errs:
			if !ok {
				errs = nil
			} else if msg != nil {
				t.Fatalf("stream error: %v", msg.Error)
			}
		}
	}
	if got := <-history; got != "original" {
		t.Fatalf("history = %q", got)
	}
}

func TestChunkStreamDoesNotWaitForLegacyConsumerReceipt(t *testing.T) {
	executor := &lifecycleCaptureExecutor{
		provider: "codex", stream: func(
			context.Context,
			*coreauth.Auth,
			coreexecutor.Request,
			coreexecutor.Options,
		) (*coreexecutor.StreamResult, error) {
			chunks := make(chan coreexecutor.StreamChunk, 1)
			chunks <- coreexecutor.StreamChunk{Payload: []byte("data: {\"part\":true}\n\n")}
			close(chunks)
			return &coreexecutor.StreamResult{Chunks: chunks}, nil
		},
	}
	handler := newLifecycleHandler(t, "chunk-with-legacy-context", executor)
	completed := make(chan pluginapi.RequestCompletion, 1)
	handler.SetPluginHost(
		&lifecycleTestHost{
			completeRequest: func(
				_ context.Context,
				result pluginapi.RequestCompletion,
			) {
				completed <- result
			},
		},
	)
	ctx, finish := coreusage.WithStreamDelivery(t.Context())
	defer finish(context.Canceled)
	chunks, _, errs := handler.ExecuteStreamChunksWithAuthManager(
		ctx, "openai", "chunk-with-legacy-context", []byte(`{"stream":true}`), "",
	)
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	for chunks != nil || errs != nil {
		select {
		case chunk, ok := <-chunks:
			if !ok {
				chunks = nil
			} else if chunk.Acknowledge != nil {
				chunk.Acknowledge(nil)
				chunk.Acknowledge(io.ErrClosedPipe)
			}
		case err, ok := <-errs:
			if !ok {
				errs = nil
			} else if err != nil {
				t.Fatalf("chunk stream error: %+v", err)
			}
		case <-timer.C:
			t.Fatal("chunk stream waited for a separate whole-stream receipt")
		}
	}
	select {
	case result := <-completed:
		if result.Outcome != pluginapi.RequestCompletionSucceeded || result.StatusCode != http.StatusOK {
			t.Fatalf("chunk completion=%+v", result)
		}
	case <-timer.C:
		t.Fatal("chunk acknowledgement did not release lifecycle completion")
	}
}

func TestLegacyStreamLifecycleWaitsAfterOutputCloses(t *testing.T) {
	readFailure := &coreauth.Error{
		Code: "upstream_read_failed", HTTPStatus: http.StatusBadGateway, Message: "synthetic upstream read failure",
	}
	for _, test := range []struct {
		name        string
		deliveryErr error
		upstreamErr error
		cancel      bool
		outcome     pluginapi.RequestCompletionOutcome
		status      int
	}{
		{name: "delivered", outcome: pluginapi.RequestCompletionSucceeded, status: http.StatusOK},
		{
			name: "delivered after cancellation", cancel: true, outcome: pluginapi.RequestCompletionSucceeded,
			status: http.StatusOK,
		},
		{name: "canceled", deliveryErr: context.Canceled, cancel: true, outcome: pluginapi.RequestCompletionCanceled},
		{name: "deadline", deliveryErr: context.DeadlineExceeded, outcome: pluginapi.RequestCompletionCanceled},
		{
			name: "write failure", deliveryErr: io.ErrClosedPipe, outcome: pluginapi.RequestCompletionFailed,
			status: http.StatusInternalServerError,
		},
		{
			name: "read failure before canceled receipt", upstreamErr: readFailure, deliveryErr: context.Canceled,
			cancel: true, outcome: pluginapi.RequestCompletionFailed, status: http.StatusBadGateway,
		},
	} {
		t.Run(
			test.name, func(t *testing.T) {
				executor := &lifecycleCaptureExecutor{
					provider: "codex", stream: func(
						context.Context,
						*coreauth.Auth,
						coreexecutor.Request,
						coreexecutor.Options,
					) (*coreexecutor.StreamResult, error) {
						chunks := make(chan coreexecutor.StreamChunk, 2)
						chunks <- coreexecutor.StreamChunk{Payload: []byte("data: {\"part\":true}\n\n")}
						if test.upstreamErr != nil {
							chunks <- coreexecutor.StreamChunk{Err: test.upstreamErr}
						}
						close(chunks)
						return &coreexecutor.StreamResult{Chunks: chunks}, nil
					},
				}
				handler := newLifecycleHandler(t, "legacy-delivery-test", executor)
				completions := make(chan pluginapi.RequestCompletion, 2)
				handler.SetPluginHost(
					&lifecycleTestHost{
						completeRequest: func(_ context.Context, completion pluginapi.RequestCompletion) {
							completions <- completion
						},
					},
				)
				ctx, finish := coreusage.WithStreamDelivery(t.Context())
				defer finish(context.Canceled)
				ctx, cancel := context.WithCancel(ctx)
				defer cancel()
				data, _, errs := handler.ExecuteStreamWithAuthManager(
					ctx, "openai", "legacy-delivery-test", []byte(`{"stream":true}`), "",
				)
				timer := time.NewTimer(5 * time.Second)
				defer timer.Stop()
				for data != nil || errs != nil {
					select {
					case _, ok := <-data:
						if !ok {
							data = nil
						}
					case msg, ok := <-errs:
						if !ok {
							errs = nil
						} else if msg != nil && test.upstreamErr == nil {
							t.Fatalf("unexpected stream error: %+v", msg)
						}
					case <-timer.C:
						t.Fatal("output channels waited for a consumer receipt")
					}
				}
				select {
				case completion := <-completions:
					t.Fatalf("request completed before the consumer receipt: %+v", completion)
				default:
				}
				if test.cancel {
					cancel()
				}
				finish(test.deliveryErr)
				select {
				case completion := <-completions:
					if completion.Outcome != test.outcome || completion.StatusCode != test.status {
						t.Fatalf("completion=%+v, want %s/%d", completion, test.outcome, test.status)
					}
					wantErr := test.deliveryErr
					if test.upstreamErr != nil {
						wantErr = test.upstreamErr
					}
					if wantErr != nil && completion.Error != wantErr.Error() {
						t.Fatalf("concrete error replaced by receipt cleanup: %+v", completion)
					}
				case <-timer.C:
					t.Fatal("consumer receipt did not release request completion")
				}
			},
		)
	}
}
