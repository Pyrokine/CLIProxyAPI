package executor

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
)

type recordingClaudeStreamObserver struct {
	lines    []string
	outcomes []claudeStreamOutcome
	onFinish func(claudeStreamOutcome)
}

func (o *recordingClaudeStreamObserver) ObserveClaudeSSELine(line []byte) {
	o.lines = append(o.lines, string(append([]byte(nil), line...)))
}

func (o *recordingClaudeStreamObserver) FinishClaudeStream(outcome claudeStreamOutcome) {
	o.outcomes = append(o.outcomes, outcome)
	if o.onFinish != nil {
		o.onFinish(outcome)
	}
}

func consumeClaudeStreamForObserverTest(
	t *testing.T,
	body string,
) (*recordingClaudeStreamObserver, []cliproxyexecutor.StreamChunk) {
	t.Helper()
	return consumeClaudeStreamReaderForObserverTest(
		t,
		context.Background(),
		strings.NewReader(body),
	)
}

func consumeClaudeStreamReaderForObserverTest(
	t *testing.T,
	ctx context.Context,
	body io.Reader,
) (*recordingClaudeStreamObserver, []cliproxyexecutor.StreamChunk) {
	t.Helper()
	observer := &recordingClaudeStreamObserver{}
	out := make(chan cliproxyexecutor.StreamChunk, 32)
	consumeClaudeStream(
		ctx,
		&config.Config{},
		body,
		out,
		newUsageReporter(ctx, NewClaudeExecutor(&config.Config{}), "claude-test", nil),
		false,
		false,
		nil,
		false,
		http.StatusOK, false,
		func(line []byte) ([][]byte, error) {
			return [][]byte{append([]byte(nil), line...)}, nil
		},
		observer,
	)
	close(out)
	chunks := make([]cliproxyexecutor.StreamChunk, 0, len(out))
	for chunk := range out {
		chunks = append(chunks, chunk)
	}
	return observer, chunks
}

func TestConsumeClaudeStreamObserverSeesUpstreamErrorBeforeValidator(t *testing.T) {
	observer, chunks := consumeClaudeStreamForObserverTest(
		t,
		`data: {"type":"error","error":{"message":"bad signature"}}`,
	)
	if len(observer.lines) != 1 || !strings.Contains(observer.lines[0], `"type":"error"`) {
		t.Fatalf("observer lines = %q", observer.lines)
	}
	if len(observer.outcomes) != 1 || observer.outcomes[0] != claudeStreamOutcomeUpstreamError {
		t.Fatalf("observer outcomes = %v", observer.outcomes)
	}
	if len(chunks) != 1 || chunks[0].Err == nil || len(chunks[0].Payload) != 0 {
		t.Fatalf("stream chunks = %+v", chunks)
	}
}

func TestConsumeClaudeStreamObserverDistinguishesValidationFailure(t *testing.T) {
	observer, chunks := consumeClaudeStreamForObserverTest(t, `data: {not-json}`)
	if len(observer.outcomes) != 1 || observer.outcomes[0] != claudeStreamOutcomeValidationFailure {
		t.Fatalf("observer outcomes = %v", observer.outcomes)
	}
	if len(chunks) != 1 || chunks[0].Err == nil {
		t.Fatalf("stream chunks = %+v", chunks)
	}
}

func TestConsumeClaudeStreamObserverReportsIncompleteTerminalState(t *testing.T) {
	body := strings.Join(
		[]string{
			`data: {"type":"message_start","message":{"id":"msg","model":"claude-test"}}`,
			`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}`,
		}, "\n",
	)
	observer, chunks := consumeClaudeStreamForObserverTest(t, body)
	if len(observer.outcomes) != 1 || observer.outcomes[0] != claudeStreamOutcomeIncomplete {
		t.Fatalf("observer outcomes = %v", observer.outcomes)
	}
	if len(chunks) != 3 || chunks[len(chunks)-1].Err == nil {
		t.Fatalf("stream chunks = %+v", chunks)
	}
}

func TestConsumeClaudeStreamObserverDistinguishesReadFailureAndCancellation(t *testing.T) {
	readObserver, readChunks := consumeClaudeStreamReaderForObserverTest(
		t,
		context.Background(),
		&terminalErrorReader{err: io.ErrUnexpectedEOF},
	)
	if len(readObserver.outcomes) != 1 || readObserver.outcomes[0] != claudeStreamOutcomeReadFailure {
		t.Fatalf("read failure outcomes = %v", readObserver.outcomes)
	}
	if len(readChunks) != 1 || !errors.Is(readChunks[0].Err, io.ErrUnexpectedEOF) {
		t.Fatalf("read failure chunks = %+v", readChunks)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	cancelObserver, cancelChunks := consumeClaudeStreamReaderForObserverTest(
		t,
		ctx,
		&terminalErrorReader{err: io.ErrUnexpectedEOF},
	)
	if len(cancelObserver.outcomes) != 1 || cancelObserver.outcomes[0] != claudeStreamOutcomeCanceled {
		t.Fatalf("cancellation outcomes = %v", cancelObserver.outcomes)
	}
	if len(cancelChunks) > 1 ||
		(len(cancelChunks) == 1 && !errors.Is(cancelChunks[0].Err, io.ErrUnexpectedEOF)) {
		t.Fatalf("cancellation chunks = %+v", cancelChunks)
	}
}

func TestConsumeClaudeStreamObserverReportsOneCompleteOutcome(t *testing.T) {
	body := strings.Join(
		[]string{
			`data: {"type":"message_start","message":{"id":"msg","model":"claude-test"}}`,
			`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}`,
			`data: {"type":"message_stop"}`,
		}, "\n",
	)
	observer, chunks := consumeClaudeStreamForObserverTest(t, body)
	if len(observer.lines) != 3 {
		t.Fatalf("observer lines = %d, want 3", len(observer.lines))
	}
	if len(observer.outcomes) != 1 || observer.outcomes[0] != claudeStreamOutcomeComplete {
		t.Fatalf("observer outcomes = %v", observer.outcomes)
	}
	if len(chunks) != 3 {
		t.Fatalf("stream chunks = %d, want 3", len(chunks))
	}
	for _, chunk := range chunks {
		if chunk.Err != nil {
			t.Fatalf("complete stream error = %v", chunk.Err)
		}
	}
}

func TestConsumeClaudeStreamAssemblesMultilineEvents(t *testing.T) {
	const start = "event: message_start\r\ndata: {\"type\":\"message_start\",\r\n" +
		"data: \"message\":{\"id\":\"msg_synthetic\",\"model\":\"claude-test\",\"usage\":{\"input_tokens\":4}}}\r\n\r\n"
	const delta = "event: message_delta\ndata: {\"type\":\"message_delta\",\ndata: " +
		"\"delta\":{\"stop_reason\":\"end_turn\"}}\n\n"
	for _, test := range []struct {
		stop string
		want claudeStreamOutcome
	}{
		{"event: message_stop\ndata: {\ndata: \"type\":\"message_stop\"}\n\n", claudeStreamOutcomeComplete},
		{"event: message_stop\ndata: {\"type\":\"message_stop\"}\ndata: x\n\n", claudeStreamOutcomeValidationFailure},
	} {
		observer, chunks := consumeClaudeStreamForObserverTest(t, start+delta+test.stop)
		if len(observer.outcomes) != 1 || observer.outcomes[0] != test.want {
			t.Fatalf("outcomes = %v, want %v", observer.outcomes, test.want)
		}
		if len(chunks) == 0 || (chunks[len(chunks)-1].Err == nil) != (test.want == claudeStreamOutcomeComplete) {
			t.Fatalf("terminal chunk = %+v", chunks)
		}
		if !strings.Contains(strings.Join(observer.lines, "\n"), `"input_tokens":4`) {
			t.Fatalf("observer missed assembled input usage: %q", observer.lines)
		}
	}
}

func TestConsumeClaudeStreamTerminalReadErrorRequiresDeliveredFrame(t *testing.T) {
	start := `data: {"type":"message_start","message":{"id":"msg","model":"claude-test"}}`
	delta := `data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}`
	stop := `data: {"type":"message_stop"}`
	for _, test := range []struct {
		name      string
		body      string
		converted bool
		outcome   claudeStreamOutcome
		failed    bool
	}{
		{
			name: "complete-raw-frame", body: start + "\n" + delta + "\n" + stop + "\n\n",
			outcome: claudeStreamOutcomeComplete,
		},
		{
			name: "complete-converted-frame", body: start + "\n" + delta + "\n" + stop + "\n", converted: true,
			outcome: claudeStreamOutcomeComplete,
		},
		{
			name: "unterminated-raw-frame", body: start + "\n" + delta + "\n" + stop + "\n",
			outcome: claudeStreamOutcomeReadFailure, failed: true,
		},
		{
			name: "missing-terminal", body: start + "\n" + delta + "\n\n", outcome: claudeStreamOutcomeReadFailure,
			failed: true,
		},
		{name: "missing-start", body: stop + "\n\n", outcome: claudeStreamOutcomeIncomplete, failed: true},
	} {
		t.Run(
			test.name, func(t *testing.T) {
				ctx := context.Background()
				observer := &recordingClaudeStreamObserver{}
				out := make(chan cliproxyexecutor.StreamChunk, 32)
				consumeClaudeStream(
					ctx, &config.Config{}, &terminalErrorReader{data: []byte(test.body), err: io.ErrUnexpectedEOF}, out,
					newUsageReporter(ctx, NewClaudeExecutor(&config.Config{}), "claude-test", nil), false, false, nil,
					false, http.StatusOK, false,
					func(line []byte) ([][]byte, error) {
						payload := append([]byte(nil), line...)
						if test.converted && strings.Contains(string(line), `"type":"message_stop"`) {
							payload = append(payload, '\n', '\n')
						}
						return [][]byte{payload}, nil
					}, observer,
				)
				close(out)
				if len(observer.outcomes) != 1 || observer.outcomes[0] != test.outcome {
					t.Fatalf("outcomes = %v, want %v", observer.outcomes, test.outcome)
				}
				failed := false
				for chunk := range out {
					failed = failed || chunk.Err != nil
				}
				if failed != test.failed {
					t.Fatalf("stream failure = %t, want %t", failed, test.failed)
				}
			},
		)
	}
}
