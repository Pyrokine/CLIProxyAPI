package wsrelay

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"testing"
)

func TestStreamPendingEventsPropagatesPendingFailure(t *testing.T) {
	ctx := t.Context()
	pending := newPendingRequest(ctx, make(chan struct{}))
	pending.fail(errPendingBufferFull)

	event, ok := <-streamPendingEvents(ctx, pending)
	if !ok {
		t.Fatal("stream closed without an error event")
	}
	if event.Type != MessageTypeError || !errors.Is(event.Err, errPendingBufferFull) {
		t.Fatalf("stream event = %+v, want pending buffer error", event)
	}
}

func TestNonStreamReturnsPartialResponseWithOriginalFailure(t *testing.T) {
	for _, kind := range []string{"error", "closed", "canceled", "terminal body", "no chunks"} {
		t.Run(
			kind, func(t *testing.T) {
				s, client := newSessionTestPair(t)
				manager := NewManager(Options{})
				manager.sessions["fixture"] = s
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				failure := errors.New("synthetic bridge failure")
				done := make(chan error, 1)
				go func() {
					var request message
					if err := client.ReadJSON(&request); err != nil {
						done <- err
						return
					}
					value, ok := s.pending.Load(request.ID)
					if !ok {
						done <- errors.New("pending request missing")
						return
					}
					pending := value.(*pendingRequest)
					if kind != "no chunks" {
						if err := pending.deliver(
							message{
								Type: MessageTypeStreamStart, Payload: map[string]any{
									"status": float64(200), "headers": map[string]any{"X-Test": "start"},
									"final_url": "https://bridge.example.test/final",
								},
							},
						); err != nil {
							done <- err
							return
						}
						if err := pending.deliver(
							message{
								Type: MessageTypeStreamChunk,
								Payload: map[string]any{
									"data": `{"usageMetadata":{"promptTokenCount":7,` +
										`"candidatesTokenCount":3,"totalTokenCount":10}}`,
								},
							},
						); err != nil {
							done <- err
							return
						}
					}
					switch kind {
					case "closed":
						s.cleanup(errClosed)
					case "canceled":
						cancel()
					case "terminal body":
						if err := pending.deliver(
							message{
								Type: MessageTypeHTTPResp, Payload: map[string]any{
									"status": float64(503), "body": `{"error":"rejected"}`,
									"headers": map[string]any{"X-Test": "terminal"},
								},
							},
						); err != nil {
							done <- err
							return
						}
					default:
						pending.fail(failure)
					}
					done <- nil
				}()
				response, err := manager.NonStream(
					ctx, "fixture", &HTTPRequest{URL: "https://synthetic.invalid/request"},
				)
				if workerErr := <-done; workerErr != nil {
					t.Fatal(workerErr)
				}
				if kind == "no chunks" {
					if response != nil || !errors.Is(err, failure) {
						t.Fatalf("response=%+v, error=%v", response, err)
					}
					return
				}
				if response == nil || response.FinalURL != "https://bridge.example.test/final" {
					t.Fatalf("response=%+v, error=%v", response, err)
				}
				if kind == "terminal body" {
					if err != nil || response.Status != http.StatusServiceUnavailable ||
						string(response.Body) != `{"error":"rejected"}` || len(response.StreamBody) == 0 ||
						response.Headers.Get("X-Test") != "terminal" {
						t.Fatalf("response=%+v, error=%v", response, err)
					}
				} else {
					want := failure
					if kind == "closed" {
						want = errClosed
					}
					if kind == "canceled" {
						want = context.Canceled
					}
					if !errors.Is(err, want) || len(response.Body) == 0 ||
						response.Status != http.StatusOK || response.Headers.Get("X-Test") != "start" {
						t.Fatalf("response=%+v, error=%v", response, err)
					}
				}
			},
		)
	}
}

func TestCanceledStreamKeepsAcceptedPartialAndOriginalError(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	pending := newPendingRequest(ctx, make(chan struct{}))
	body := `data: {"usageMetadata":{"promptTokenCount":7,"candidatesTokenCount":3,"totalTokenCount":10}}` + "\n\n"
	if err := pending.deliver(
		message{
			Type:    MessageTypeStreamStart,
			Payload: map[string]any{"status": float64(200), "final_url": "https://bridge.example.test/final"},
		},
	); err != nil {
		t.Fatal(err)
	}
	for _, chunk := range []string{body[:len(body)/2], body[len(body)/2:]} {
		if err := pending.deliver(
			message{
				Type: MessageTypeStreamChunk, Payload: map[string]any{"data": chunk},
			},
		); err != nil {
			t.Fatal(err)
		}
	}
	failure := errors.New("synthetic bridge failure")
	pending.fail(failure)
	cancel()
	var received []byte
	var streamErr error
	for event := range streamPendingEvents(ctx, pending) {
		received = append(received, event.Payload...)
		streamErr = errors.Join(streamErr, event.Err)
	}
	if string(received) != body || !errors.Is(streamErr, context.Canceled) || !errors.Is(streamErr, failure) {
		t.Fatalf("body=%q, error=%v", received, streamErr)
	}
}

func TestWriteChunkWithLimit(t *testing.T) {
	var body bytes.Buffer
	if err := writeChunkWithLimit(&body, []byte("1234"), 6); err != nil {
		t.Fatalf("write first chunk: %v", err)
	}
	if err := writeChunkWithLimit(&body, []byte("56"), 6); err != nil {
		t.Fatalf("write chunk at limit: %v", err)
	}
	if got := body.String(); got != "123456" {
		t.Fatalf("body = %q, want %q", got, "123456")
	}

	if err := writeChunkWithLimit(&body, []byte("7"), 6); err == nil {
		t.Fatal("expected response size error")
	}
	if got := body.String(); got != "123456" {
		t.Fatalf("body changed after rejected chunk: %q", got)
	}
}

func TestResponseFinalURLProtocol(t *testing.T) {
	for _, value := range []any{
		nil, "https://user:synthetic-secret@final.example.test/result?api_key=synthetic-secret&region=test",
		"relative/path", 42,
	} {
		payload := map[string]any{"status": float64(503), "final_url": value}
		resp := decodeResponse(payload)
		if resp.Status != 503 {
			t.Fatalf("status=%d", resp.Status)
		}
		if _, valid := value.(string); valid && value != "relative/path" {
			if resp.FinalURL != "https://final.example.test/result?api_key=%2A%2A%2A&region=test" {
				t.Fatalf("final URL=%q", resp.FinalURL)
			}
		} else if resp.FinalURL != "" {
			t.Fatalf("invented final URL=%q", resp.FinalURL)
		}
	}
	for _, kind := range []string{MessageTypeStreamStart, MessageTypeHTTPResp} {
		ctx := t.Context()
		pending := newPendingRequest(ctx, make(chan struct{}))
		if err := pending.deliver(
			message{
				Type: kind, Payload: map[string]any{"final_url": "https://final.example.test/result"},
			},
		); err != nil {
			t.Fatal(err)
		}
		if kind == MessageTypeStreamStart {
			if err := pending.deliver(message{Type: MessageTypeStreamEnd}); err != nil {
				t.Fatal(err)
			}
		}
		events := streamPendingEvents(ctx, pending)
		event, ok := <-events
		if !ok || event.FinalURL != "https://final.example.test/result" {
			t.Fatalf("event=%+v", event)
		}
		for range events {
		}
	}
}
