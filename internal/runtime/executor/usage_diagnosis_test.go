package executor

import (
	"errors"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/usage"
	"github.com/tidwall/gjson"
)

func TestDiagnosisOutputRequiresContent(t *testing.T) {
	for _, payload := range []string{
		`{"choices":[{"delta":{"role":"assistant","content":""}}]}`,
		`{"choices":[{"delta":{"content":[]},"finish_reason":"stop"}]}`,
		`{"type":"response.completed"}`, `{"type":"response.failed"}`, `{"type":"error","error":{"code":401}}`,
		`{"type":"message_stop"}`, `{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`,
		`{"type":"content_block_delta","delta":{"signature":"metadata"}}`,
		`{"candidates":[{"finishReason":"STOP"}]}`, `{"response":{"error":{"message":"private"}}}`,
	} {
		if hasModelOutput(gjson.Parse(payload)) {
			t.Fatalf("classified metadata as output: %s", payload)
		}
	}
	for _, payload := range []string{
		`{"choices":[{"delta":{"content":"text"}}]}`,
		`{"choices":[{"message":{"content":[{"type":"text","text":"result"}]}}]}`,
		`{"type":"response.output_text.delta","delta":"text"}`,
		`{"type":"content_block_delta","delta":{"partial_json":"{}"}}`,
		`{"candidates":[{"content":{"parts":[{"functionCall":{"name":"lookup"}}]}}]}`,
	} {
		if !hasModelOutput(gjson.Parse(payload)) {
			t.Fatalf("missed model output: %s", payload)
		}
	}
}

func TestDiagnosisInteractionsTiming(t *testing.T) {
	synctest.Test(
		t, func(t *testing.T) {
			r := newUsageReporter(t.Context(), "gemini", "m", nil)
			r.markStream()
			r.observeUpstreamRequest(upstreamRequestLog{URL: "https://up.example/v1/interactions", Method: "POST"})
			r.observeResponseModel([]byte(`{"event_type":"step.start","interaction":{"error":{"code":429}}}`))
			r.observeResponseModel([]byte(`{"event_type":"step.delta","delta":{"type":"thought_signature"}}`))
			time.Sleep(40 * time.Millisecond)
			r.observeResponseModel([]byte(`{"event_type":"step.delta","delta":{"type":"text","text":"output"}}`))
			time.Sleep(160 * time.Millisecond)
			r.observeResponseModel([]byte(`{"event_type":"interaction.completed"}`))
			a := r.attemptSnapshot()
			if a.FirstOutputMs == nil || *a.FirstOutputMs != 40 || a.GenerationMs == nil || *a.GenerationMs != 160 {
				t.Fatalf("unexpected Interactions timing: %+v", a)
			}
		},
	)
}

func TestDiagnosisRelayWithoutFinalURL(t *testing.T) {
	r := newUsageReporter(t.Context(), "aistudio", "m", nil)
	ctx := r.withContext(t.Context())
	recordAPIRequest(ctx, nil, upstreamRequestLog{URL: "https://up.example/v1/chat", Method: "POST"})
	recordAIStudioResponseMetadata(ctx, nil, 200, nil, "")
	d := r.requestDiagnosis(&usage.Record{Completed: true})
	a := d.Attempts[0]
	if a.Transport != "websocket_relay" || a.Method != "POST" || d.StatusCode != 200 ||
		a.ResponseURL != "" || a.ResponseURLSource != "" {
		t.Fatalf("missing relay or invented target: %+v", a)
	}
}

func TestDiagnosisTransportSequenceAndTimingWithoutRequestLog(t *testing.T) {
	synctest.Test(
		t, func(t *testing.T) {
			manager := usage.NewManager(4)
			records := make(chan usage.Record, 4)
			manager.Register(&captureUsagePlugin{records: records})
			ctx := usage.WithManager(t.Context(), manager)
			r := newUsageReporter(ctx, "compat", "m", nil)
			r.markStream()
			ctx = r.withContext(ctx)
			ws := upstreamRequestLog{URL: "wss://up.example/v1/messages?key=private"}
			recordAPIRequest(ctx, nil, ws)
			recordAPIWebsocketRequest(ctx, nil, ws)
			recordAPIWebsocketUpgradeRejection(ctx, nil, ws, 429, http.Header{"Retry-After": {"1.5"}}, nil)
			recordAPIWebsocketError(ctx, nil, "dial", errors.New("private"))
			recordAPIRequest(ctx, nil, upstreamRequestLog{URL: "https://up.example/v1/messages"})
			time.Sleep(25 * time.Millisecond)
			recordAPIResponseMetadata(ctx, nil, 200, nil)
			appendAPIResponseChunk(ctx, nil, []byte(`{"choices":[{"delta":{"role":"assistant"}}]}`))
			time.Sleep(100 * time.Millisecond)
			appendAPIResponseChunk(ctx, nil, []byte(`{"choices":[{"delta":{"content":"model output"}}]}`))
			time.Sleep(2 * time.Second)
			appendAPIResponseChunk(ctx, nil, []byte(`{"choices":[{"finish_reason":"stop"}]}`))
			time.Sleep(time.Second)
			r.publish(ctx, usage.Detail{OutputTokens: 5})
			manager.Stop()
			got := (<-records).Diagnosis
			if got == nil || len(got.Attempts) != 2 {
				t.Fatalf("expected one handshake and one HTTP request: %+v", got)
			}
			a, b := got.Attempts[0], got.Attempts[1]
			if a.Transport != "websocket" || a.StatusCode != 429 || a.Category != "rate_limited" ||
				a.Stage != "response" || a.RetryAfterMs == nil ||
				*a.RetryAfterMs != 1500 || a.UpstreamURL != "wss://up.example/v1/messages" {
				t.Fatalf("unexpected handshake: %+v", a)
			}
			if b.Transport != "http" || b.StatusCode != 200 || b.Outcome != "completed" ||
				b.HeadersMs == nil || *b.HeadersMs != 25 ||
				b.FirstOutputMs == nil || *b.FirstOutputMs != 125 || b.GenerationMs == nil || *b.GenerationMs != 2000 ||
				b.DurationMs == nil || *b.DurationMs != 3125 {
				t.Fatalf("unexpected response: %+v", b)
			}
		},
	)
}
