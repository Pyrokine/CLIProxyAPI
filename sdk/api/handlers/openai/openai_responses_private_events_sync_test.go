package openai

import (
	"bytes"
	"net/http"
	"testing"
)

func TestResponsesSSEFiltersPrivateFramesForStandardClients(t *testing.T) {
	acc := newResponsesSSEFrameAccumulator()
	chunks := [][]byte{
		[]byte("event: responsesapi.websocket_timing\ndata: {\"type\":\"responsesapi.websocket_timing\"}\n\n"),
		[]byte(
			"event: codex.response.metadata\ndata: {\"type\":\"codex.response.metadata\",\"secret\":\"hidden\"}\n\n",
		),
		[]byte("event: response.output_text.delta\ndata: {\"type\":\"codex.rate_limits\"}\n\n"),
		[]byte(
			("event: response.output_text.delta\ndata: {\"type\":" +
				"\"response.output_text.delta\",\"delta\":" +
				"\"visible\"}\n\n"),
		),
		[]byte("event: response.completed\ndata: {\"type\":\"response.completed\"}\n\n"),
	}
	var frames [][]byte
	for _, chunk := range chunks {
		frames = append(frames, acc.AddChunk(chunk)...)
	}
	frames = append(frames, acc.Finalize()...)
	if err := acc.Err(); err != nil {
		t.Fatal(err)
	}
	if len(frames) != 2 || !bytes.Contains(frames[0], []byte("visible")) ||
		!bytes.Contains(frames[1], []byte("response.completed")) {
		t.Fatalf("public frames = %q, want text delta and completion only", frames)
	}
}

func TestResponsesSSEPreservesCodexMetadataButNotRateLimits(t *testing.T) {
	acc := newResponsesSSEFrameAccumulator()
	acc.isCodexClient = true
	var frames [][]byte
	frames = append(
		frames,
		acc.AddChunk(
			[]byte("event: codex.response.metadata\ndata: {\"type\":\"codex.response.metadata\"}\n\n"),
		)...,
	)
	frames = append(
		frames, acc.AddChunk([]byte("event: codex.rate_limits\ndata: {\"type\":\"codex.rate_limits\"}\n\n"))...,
	)
	frames = append(frames, acc.AddChunk([]byte("event: responsesapi.timing\ndata: invalid-json\n\n"))...)
	frames = append(
		frames,
		acc.AddChunk(
			[]byte(
				"event: response.failed\ndata: {\"type\":\"response.failed\",\"error\":{\"message\":\"denied\"}}\n\n",
			),
		)...,
	)
	if err := acc.Err(); err != nil {
		t.Fatalf("private telemetry caused a malformed-frame failure: %v", err)
	}
	if len(frames) != 2 || !bytes.Contains(frames[0], []byte("codex.response.metadata")) ||
		!bytes.Contains(frames[1], []byte("response.failed")) {
		t.Fatalf("Codex client frames = %q, want metadata and failure only", frames)
	}
}

func TestPublicResponsesMetadataKeepsBusinessUsagePrivateTelemetrySeparate(t *testing.T) {
	const metadata = ("event: response.metadata\ndata: {\"type\":\"response.metadata\"," +
		"\"marker\":\"fixture-metadata\"}\n\n")
	const subscription = "data: {\"type\":\"response.subscription_usage\",\"consumed\":17}\n\n"
	const finished = ("event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"usage\":{" +
		"\"output_tokens\":3}}}\n\n")
	for _, codex := range []bool{false, true} {
		a := newResponsesSSEFrameAccumulator()
		a.isCodexClient = codex
		var frames [][]byte
		if !codex {
			frames = append(frames, a.AddChunk([]byte("data: {\"type\":\"response.metadata\",\"missing\":\n\n"))...)
		}
		for _, frame := range []string{metadata, subscription, finished} {
			frames = append(frames, a.AddChunk([]byte(frame))...)
		}
		frames = append(frames, a.Finalize()...)
		got := bytes.Join(frames, nil)
		if a.Err() != nil || bytes.Contains(got, []byte("subscription_usage")) ||
			bytes.Contains(got, []byte("fixture-metadata")) != codex || !bytes.Contains(
			got, []byte(`"output_tokens":3`),
		) {
			t.Fatalf("codex=%t output=%s error=%v", codex, got, a.Err())
		}
	}
	for _, codex := range []bool{false, true} {
		headers := make(http.Header)
		if codex {
			headers.Set("Originator", "codex_cli_rs")
		}
		frames, result, _ := runResponsesWebsocketForwardErrorWithHeaders(
			t, []byte(metadata+subscription+finished), nil, headers,
		)
		got := bytes.Join(frames, nil)
		if result.errMsg != nil || result.forward != nil || bytes.Contains(got, []byte("subscription_usage")) ||
			bytes.Contains(got, []byte("fixture-metadata")) != codex || !bytes.Contains(
			got, []byte(`"output_tokens":3`),
		) {
			t.Fatalf("websocket codex=%t output=%q result=%+v", codex, got, result)
		}
	}
}
