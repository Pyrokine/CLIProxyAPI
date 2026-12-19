package auth

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executionregistry"
	core "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
)

func TestUpstreamDeliveredTerminalCancellation(t *testing.T) {
	for _, test := range []struct {
		name, payload  string
		ackFailure     bool
		unacknowledged bool
		success        bool
	}{
		{
			"responses",
			"event: response.completed\ndata: " +
				`{"type":"response.completed","response":{"status":"completed"}}` + "\n\n",
			false, false, true,
		},
		{"responses-crlf", "data: {\"type\":\"response.completed\"}\r\n\r\n", false, false, true},
		{"responses-cr", "data: {\"type\":\"response.completed\"}\r\r", false, false, true},
		{"native-json", `{"type":"response.completed"}`, false, false, true},
		{"claude", "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n", false, false, true},
		{"gemini", "data: {\"candidates\":[{\"finishReason\":\"STOP\"}]}\n\n", false, false, true},
		{"chat", "data: {\"choices\":[{\"finish_reason\":\"stop\"}]}\n\n", false, false, true},
		{"interactions", "data: {\"type\":\"interaction.completed\"}\n\n", false, false, true},
		{
			"empty-optional-details", `{"type":"response.completed","response":{"error":{},"incomplete_details":{}}}`,
			false, false, true,
		},
		{
			"incomplete", "data: {\"type\":\"response.incomplete\",\"response\":{\"status\":\"incomplete\"}}\n\n",
			false, false, false,
		},
		{"error", "data: {\"type\":\"error\",\"error\":{\"message\":\"synthetic failure\"}}\n\n", false, false, false},
		{"done-only", "data: [DONE]\n\n", false, false, false},
		{"failed-ack", `{"type":"response.completed"}`, true, false, false},
		{"missing-ack", `{"type":"response.completed"}`, false, true, false},
	} {
		t.Run(
			test.name, func(t *testing.T) {
				hook := newStreamDeliveryResultHook()
				m := NewManager(nil, &QuotaAwareSelector{}, hook)
				a, err := m.Register(
					WithSkipPersist(t.Context()), &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive},
				)
				if err != nil {
					t.Fatal(err)
				}
				m.scheduler.mu.Lock()
				lease := m.scheduler.acquireQuotaInFlightLocked(a, a.Provider, time.Now())
				m.scheduler.mu.Unlock()
				ctx, cancel := context.WithCancel(core.WithStreamDeliveryAcknowledgement(t.Context()))
				defer cancel()
				ctx, _ = withQuotaInFlightTransfer(ctx, lease)
				source := make(chan core.StreamChunk, 3)
				defer close(source)
				one, two := len(test.payload)/3, len(test.payload)*2/3
				for _, fragment := range []string{test.payload[:one], test.payload[one:two], test.payload[two:]} {
					source <- core.StreamChunk{Payload: []byte(fragment)}
				}
				stream := m.wrapStreamResult(ctx, a, a.Provider, "model", nil, nil, source, OAuthModelAliasResult{})
				for index := range 3 {
					select {
					case chunk := <-stream.Chunks:
						if chunk.Acknowledge == nil {
							t.Fatal("missing downstream acknowledgement")
						}
						if index == 2 && test.unacknowledged {
							break
						}
						var writeErr error
						if index == 2 && test.ackFailure {
							writeErr = errors.New("synthetic downstream failure")
						}
						chunk.Acknowledge(writeErr)
					case <-time.After(time.Second):
						t.Fatal("fragment was not forwarded")
					}
				}
				cancel()
				select {
				case _, open := <-stream.Chunks:
					if open {
						t.Fatal("wrapper forwarded a new chunk after cancellation")
					}
				case <-time.After(time.Second):
					t.Fatal("acknowledged terminal waited for an unclosed source")
				}
				select {
				case result := <-hook.result:
					if result.Success != test.success {
						t.Fatalf("terminal result success=%t error=%v", result.Success, result.Error)
					}
				case <-time.After(time.Second):
					t.Fatal("terminal result was not recorded")
				}
				select {
				case duplicate := <-hook.result:
					t.Fatalf("duplicate terminal result: %+v", duplicate)
				default:
				}
				waitForQuotaInFlightCounts(t, m, 0)
			},
		)
	}
}

func TestUpstreamDeliveredTerminalPreservesQueuedConcreteFailure(t *testing.T) {
	hook := newStreamDeliveryResultHook()
	m := NewManager(nil, nil, hook)
	a, err := m.Register(WithSkipPersist(t.Context()), &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(core.WithStreamDeliveryAcknowledgement(t.Context()))
	defer cancel()
	source := make(chan core.StreamChunk, 2)
	defer close(source)
	failure := &Error{HTTPStatus: 502, Message: "concrete upstream failure after terminal"}
	source <- core.StreamChunk{
		Payload: []byte(`{"type":"response.completed"}`), Acknowledge: func(error) {
			source <- core.StreamChunk{Err: failure}
			cancel()
		},
	}
	stream := m.wrapStreamResult(ctx, a, a.Provider, "model", nil, nil, source, OAuthModelAliasResult{})
	chunk := <-stream.Chunks
	chunk.Acknowledge(nil)
	select {
	case extra, open := <-stream.Chunks:
		if open {
			t.Fatalf("chunk after terminal cancellation: %+v", extra)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("wrapper did not stop after terminal cancellation")
	}
	select {
	case result := <-hook.result:
		if result.Success || result.Error == nil || !strings.Contains(result.Error.Message, failure.Message) {
			t.Fatalf("queued concrete error lost: success=%t error=%v", result.Success, result.Error)
		}
	case <-time.After(time.Second):
		t.Fatal("concrete failure was not recorded")
	}
}

func TestUpstreamDeliveredTerminalEndsHomeScopeOnce(t *testing.T) {
	registry := executionregistry.New()
	pending, err := registry.BeginDispatch()
	if err != nil {
		t.Fatal(err)
	}
	released := make(chan struct{}, 2)
	registry.SetReleaseSink(func(executionregistry.ReleaseGroup, int64) { released <- struct{}{} })
	scope, err := registry.Install(
		pending, executionregistry.ScopeSpec{
			RequestID: "terminal", CredentialID: "home-terminal", Model: "model", Accounted: true,
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	a := &Auth{ID: "home-terminal", Provider: "codex"}
	selection, err := newHomeDispatchSelection(a, nil, a.Provider, scope)
	if err != nil {
		t.Fatal(err)
	}
	hook := newStreamDeliveryResultHook()
	m := NewManager(nil, nil, hook)
	ctx, cancel := context.WithCancel(core.WithStreamDeliveryAcknowledgement(t.Context()))
	defer cancel()
	source := make(chan core.StreamChunk, 1)
	defer close(source)
	source <- core.StreamChunk{Payload: []byte(`{"type":"response.completed"}`)}
	stream := m.wrapStreamResult(ctx, a, a.Provider, "model", nil, nil, source, OAuthModelAliasResult{})
	owned := wrapHomeOwnedStream(ctx, stream, selection, func() {}, true)
	chunk := <-owned.Chunks
	chunk.Acknowledge(nil)
	cancel()
	select {
	case _, open := <-owned.Chunks:
		if open {
			t.Fatal("Home forwarded a new chunk after cancellation")
		}
	case <-time.After(time.Second):
		t.Fatal("Home scope waited for source close")
	}
	select {
	case result := <-hook.result:
		if !result.Success || !result.RuntimeOnly {
			t.Fatalf("Home terminal result=%+v", result)
		}
	case <-time.After(time.Second):
		t.Fatal("Home terminal success was not recorded")
	}
	selection.End("duplicate")
	if selection.Active() || len(released) != 1 {
		t.Fatalf("Home terminal active=%t releases=%d", selection.Active(), len(released))
	}
}

func TestUpstreamDeliveredTerminalIgnoresLaterSourceCancellation(t *testing.T) {
	hook := newStreamDeliveryResultHook()
	m := NewManager(nil, nil, hook)
	ctx := core.WithStreamDeliveryAcknowledgement(t.Context())
	source := make(chan core.StreamChunk, 2)
	source <- core.StreamChunk{Payload: []byte(`{"type":"response.completed"}`)}
	source <- core.StreamChunk{Err: context.Canceled}
	close(source)
	stream := m.wrapStreamResult(
		ctx, &Auth{ID: t.Name(), Provider: "codex"}, "codex", "model", nil, nil, source, OAuthModelAliasResult{},
	)
	chunk := <-stream.Chunks
	chunk.Acknowledge(nil)
	select {
	case extra, open := <-stream.Chunks:
		if open {
			t.Fatalf("source cancellation escaped a completed response: %+v", extra)
		}
	case <-time.After(time.Second):
		t.Fatal("completed stream waited after source cancellation")
	}
	select {
	case result := <-hook.result:
		if !result.Success {
			t.Fatalf("completed stream result=%+v", result)
		}
	case <-time.After(time.Second):
		t.Fatal("completed stream result was not recorded")
	}
}
