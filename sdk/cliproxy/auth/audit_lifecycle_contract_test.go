package auth

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
)

func TestWaitForCooldownWithoutContext(t *testing.T) {
	synctest.Test(
		t, func(t *testing.T) {
			const wait = time.Second
			start := time.Now()
			//lint:ignore SA1012 A missing context must not skip the cooldown.
			if err := waitForCooldown(nil, wait, wait); err != nil {
				t.Fatalf("waitForCooldown(nil): %v", err)
			}
			if elapsed := time.Since(start); elapsed != wait {
				t.Fatalf("cooldown lasted %s, want %s", elapsed, wait)
			}
		},
	)
}

func TestAuditDiscardStreamChunksEndsOnCancelAndBound(t *testing.T) {
	synctest.Test(
		t, func(t *testing.T) {
			for _, canceled := range []bool{false, true} {
				ctx, cancel := context.WithCancel(t.Context())
				done := discardStreamChunks(ctx, make(chan executor.StreamChunk), nil)
				if canceled {
					cancel()
				} else {
					time.Sleep(time.Second)
				}
				synctest.Wait()
				select {
				case <-done:
				default:
					t.Fatal("stream discard still waiting")
				}
				cancel()
			}
		},
	)
}

type auditStreamExecutor struct {
	ProviderExecutor
	result *executor.StreamResult
	err    error
}

func (e auditStreamExecutor) ExecuteStream(
	context.Context,
	*Auth,
	executor.Request,
	executor.Options,
) (*executor.StreamResult, error) {
	return e.result, e.err
}

func TestAuditLocalStreamBootstrapRejectsMissingSource(t *testing.T) {
	manager := NewManager(nil, nil, nil)
	result, err := manager.executeStreamWithBootstrap(
		t.Context(), &Auth{ID: "synthetic", Provider: "synthetic"}, auditStreamExecutor{}, "synthetic",
		executor.Request{Model: "synthetic"}, executor.Options{}, "synthetic", OAuthModelAliasResult{},
	)
	if err == nil || result != nil {
		t.Fatalf("result=%v error=%v", result, err)
	}
}

func TestAuditStreamBootstrapPreservesSameAttemptErrorHeaders(t *testing.T) {
	manager := NewManager(nil, nil, nil)
	credential := &Auth{ID: "synthetic", Provider: "synthetic"}
	cause := &Error{Code: "synthetic_rejection", HTTPStatus: http.StatusBadGateway}
	for _, home := range []bool{false, true} {
		headers := http.Header{"X-Request-Id": {"same-attempt"}}
		upstream := auditStreamExecutor{result: &executor.StreamResult{Headers: headers}, err: cause}
		var err error
		if home {
			_, err = manager.startHomeStreamAttempt(
				t.Context(), homePreparedAttempt{
					ctx: t.Context(), auth: credential, executor: upstream, request: executor.Request{Model: "example"},
				}, &HomeDispatchSelection{Provider: "synthetic"}, "example",
			)
		} else {
			_, err = manager.executeStreamWithBootstrap(
				t.Context(), credential, upstream, "synthetic",
				executor.Request{Model: "example"}, executor.Options{}, "example", OAuthModelAliasResult{},
			)
		}
		headers.Set("X-Request-Id", "other-attempt")
		wrapped, ok := errors.AsType[*streamBootstrapError](err)
		if !ok || !errors.Is(err, cause) || wrapped.Headers().Get("X-Request-Id") != "same-attempt" {
			t.Fatalf("home=%t: error %v lost its cause or headers", home, err)
		}
		if retryDirectiveAllowsRedispatch(executionDispositionForError(err, executor.DispatchPhaseMaybeSent)) {
			t.Fatalf("home=%t: wrapping an unknown outcome allowed replay", home)
		}
	}
}

func TestStreamBootstrapErrorKeepsCauseAndIsolatesHeaderSnapshots(t *testing.T) {
	original := &Error{Code: "synthetic_rejection", Message: "request rejected", HTTPStatus: http.StatusBadRequest}
	headers := http.Header{"X-Request-Id": {"reply-1"}, "Retry-After": {"5"}}
	first := newStreamBootstrapError(original, headers)
	headers.Set("Retry-After", "9")
	if reused := newStreamBootstrapError(first, nil); !errors.Is(reused, first) {
		t.Fatal("headerless wrapping lost the first wrapper")
	}
	later := newStreamBootstrapError(first, http.Header{"X-Request-Id": {"reply-2"}})
	for _, tc := range []struct {
		err       error
		id, retry string
	}{{first, "reply-1", "5"}, {later, "reply-2", ""}} {
		wrapped, ok := errors.AsType[*streamBootstrapError](tc.err)
		if !ok || !errors.Is(wrapped.Unwrap(), original) || statusCodeFromError(wrapped) != http.StatusBadRequest {
			t.Fatalf("bootstrap lost cause or status: %v", tc.err)
		}
		if _, nested := errors.AsType[*streamBootstrapError](wrapped.Unwrap()); nested {
			t.Fatal("bootstrap contains another bootstrap wrapper")
		}
		got := wrapped.Headers()
		if got.Get("X-Request-Id") != tc.id || got.Get("Retry-After") != tc.retry {
			t.Fatalf("wrong header snapshot: %v", got)
		}
	}
}

// noinspection GoDirectComparisonOfErrors
func TestReadStreamBootstrapPreservesFirstDeliverableBoundary(t *testing.T) {
	failure := &Error{Code: "synthetic_bootstrap_failure", Message: "synthetic bootstrap failure"}
	payload := []byte("data: {\"text\":\"first\"}\n\n")
	metadata := []byte("event: response.created\ndata: {\"type\":\"response.created\"}\n\n")
	for _, test := range []struct {
		name      string
		chunks    []executor.StreamChunk
		buffered  int
		remaining int
		closed    bool
		failed    bool
	}{
		{
			name: "empty-before-payload", chunks: []executor.StreamChunk{{}, {}, {Payload: payload}, {Err: failure}},
			buffered: 1, remaining: 1,
		},
		{
			name: "metadata-is-deliverable", chunks: []executor.StreamChunk{{Payload: metadata}, {Payload: payload}},
			buffered: 1, remaining: 1,
		},
		{
			name: "empty-then-error", chunks: []executor.StreamChunk{{}, {Err: failure}, {Payload: payload}},
			failed: true, remaining: 1,
		},
		{
			name: "error-precedes-same-chunk-payload", chunks: []executor.StreamChunk{{Payload: payload, Err: failure}},
			failed: true,
		},
		{name: "only-empty-chunks", chunks: []executor.StreamChunk{{}, {}}, closed: true},
		{name: "closed-source", closed: true},
	} {
		t.Run(
			test.name, func(t *testing.T) {
				chunks := make(chan executor.StreamChunk, len(test.chunks))
				for _, chunk := range test.chunks {
					chunks <- chunk
				}
				close(chunks)
				buffered, closed, err := readStreamBootstrap(t.Context(), chunks)
				if len(buffered) != test.buffered || closed != test.closed || len(chunks) != test.remaining ||
					(test.failed && err != failure) || (!test.failed && err != nil) {
					t.Fatalf("buffered=%d closed=%v remaining=%d error=%v", len(buffered), closed, len(chunks), err)
				}
				if len(buffered) != 0 {
					want := test.chunks[len(test.chunks)-test.remaining-1]
					if string(buffered[0].Payload) != string(want.Payload) || buffered[0].Err != nil {
						t.Fatalf("first deliverable chunk changed: %+v", buffered[0])
					}
				}
			},
		)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if buffered, closed, err := readStreamBootstrap(
		ctx, make(chan executor.StreamChunk),
	); len(buffered) != 0 || closed || err != context.Canceled {
		t.Fatalf("canceled bootstrap: buffered=%d closed=%v error=%v", len(buffered), closed, err)
	}
}

func TestReadStreamBootstrapNoPayloadAcknowledgements(t *testing.T) {
	acks := make(chan error, 2)
	ack := func(err error) { acks <- err }
	chunks := make(chan executor.StreamChunk, 2)
	chunks <- executor.StreamChunk{Acknowledge: ack}
	chunks <- executor.StreamChunk{Terminal: true, Acknowledge: ack}
	buffered, closed, err := readStreamBootstrap(t.Context(), chunks)
	if len(buffered) != 0 || closed || err == nil || len(acks) != 2 {
		t.Fatalf(
			"empty stream bootstrap: buffered=%d closed=%v error=%v acknowledgements=%d", len(buffered), closed, err,
			len(acks),
		)
	}
	if first, second := <-acks, <-acks; first != nil || !errors.Is(second, err) {
		t.Fatalf("acknowledgements=(%v, %v) want (nil, %v)", first, second, err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	observed := errors.New("provider already reported failure")
	chunks <- executor.StreamChunk{Err: observed, Acknowledge: ack}
	if _, _, err := readStreamBootstrap(ctx, chunks); !errors.Is(err, observed) || len(acks) != 1 || !errors.Is(
		<-acks, observed,
	) {
		t.Fatalf("canceled bootstrap lost the observed provider error: %v", err)
	}
}

func TestAuditHomeSessionLocksAreSerializedAndReclaimed(t *testing.T) {
	manager := NewManager(nil, nil, nil)
	var workers sync.WaitGroup
	var active atomic.Int32
	for range 64 {
		workers.Go(
			func() {
				release := manager.lockHomeSession("same-session")
				if active.Add(1) != 1 {
					t.Error("same session executed concurrently")
				}
				active.Add(-1)
				release()
			},
		)
	}
	workers.Wait()
	manager.homeSessionLocks.Range(
		func(key, value any) bool {
			t.Errorf(
				"session lock retained: %v", key,
			)
			return true
		},
	)
	for range 64 {
		manager.lockHomeSession("independent-session")()
	}
	manager.homeSessionLocks.Range(
		func(key, value any) bool {
			t.Errorf(
				"completed session lock retained: %v", key,
			)
			return true
		},
	)
}

func TestAuditHomeUnavailableErrorStatus(t *testing.T) {
	for _, code := range []string{
		"auth_not_found", "auth_unavailable", "refresh_temporarily_unavailable", "home_unavailable",
	} {
		err := decodeHomeDispatchError([]byte(`{"error":{"type":"` + code + `","message":"synthetic unavailable"}}`))
		status, ok := err.(interface{ StatusCode() int })
		if !ok || status.StatusCode() != http.StatusServiceUnavailable {
			t.Fatalf("%s = %v", code, err)
		}
	}
}

func TestAuditExplicitCredentialKindAndExternalIndex(t *testing.T) {
	credential := &Auth{
		ID: "synthetic", Provider: "claude", Index: "assigned-by-owner",
		Attributes: map[string]string{AttributeAuthKind: AuthKindOAuth, AttributeAPIKey: "legacy-key"},
		Metadata:   map[string]any{"access_token": "synthetic"},
	}
	if kind, identity := credential.AccountInfo(); kind != "oauth" || identity != "" {
		t.Fatalf("OAuth account=%s/%s", kind, identity)
	}
	credential.Attributes[AttributeAuthKind] = AuthKindAPIKey
	credential.Metadata["email"] = "synthetic@example.invalid"
	if kind, identity := credential.AccountInfo(); kind != "api_key" || identity != "legacy-key" {
		t.Fatalf("API-key account=%s/%s", kind, identity)
	}
	manager := NewManager(nil, nil, nil)
	if _, err := manager.Register(t.Context(), credential); err != nil {
		t.Fatal(err)
	}
	current, ok := manager.GetByID(credential.ID)
	if !ok || current.Index != "assigned-by-owner" {
		t.Fatalf("external index replaced: %+v", current)
	}
}
