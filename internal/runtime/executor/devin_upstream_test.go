package executor

import (
	"bytes"
	"encoding/base64"
	"net/http"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/clienterror"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor/helps"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
)

func TestDevinClaudeReleasesPendingTextAfterSignature(t *testing.T) {
	e := NewDevinExecutor(&config.Config{})
	out := make(chan cliproxyexecutor.StreamChunk, 32)
	state := &devinStreamState{
		executor: e, ctx: t.Context(), req: cliproxyexecutor.Request{Model: "devin/test"},
		responseFormat:  translator.FormatClaude,
		response:        newDevinStreamingResponseAccumulator(false),
		reporter:        newUsageReporter(t.Context(), e, "devin/test", nil),
		activeTextIndex: -1, thoughtStepIndex: -1, out: out,
	}
	for _, frame := range []helps.DevinFrameResult{
		{ThinkingText: "thinking"}, {ContentText: "early-answer"}, {DeltaSignature: []byte("sealed.v1.")},
	} {
		if err := state.processFrame(frame); err != nil {
			t.Fatal(err)
		}
	}
	if len(state.pendingActions) != 1 || state.activeTextType != "thought" {
		t.Fatal("incomplete signature closed the thought")
	}
	tail := helps.DevinFrameResult{DeltaSignature: []byte("fixture"), ContentText: "next"}
	if err := state.processFrame(tail); err != nil {
		t.Fatal(err)
	}
	if len(state.pendingActions) != 0 || state.activeTextType != "model_output" {
		t.Fatal("text still waiting for EOS")
	}
	close(out)
	var frames []byte
	for chunk := range out {
		frames = append(frames, chunk.Payload...)
	}
	if bytes.Count(frames, []byte("early-answer")) != 1 || !bytes.Contains(frames, []byte("next")) {
		t.Fatalf("frames=%s", frames)
	}
}

func TestDevinThoughtSignatureBoundaries(t *testing.T) {
	channel := testDevinBytesField(testDevinVarintField(nil, 1, 18), 8, []byte("thinking"))
	container := testDevinBytesField(testDevinBytesField(nil, 1, channel), 5, make([]byte, 64))
	prefix := testDevinBytesField(testDevinVarintField(nil, 1, 4), 2, container)
	thought := devinThoughtSignature{raw: []byte(base64.StdEncoding.EncodeToString(prefix)), kind: "anthropic"}
	if thought.complete() {
		t.Fatal("closed a thought before its trailer")
	}
	thought.raw = []byte(base64.StdEncoding.EncodeToString(testDevinVarintField(prefix, 3, 1)))
	if !thought.complete() {
		t.Fatal("missed the final trailer")
	}
	for _, gemini := range []string{
		validGeminiExecutorThoughtSignature(),
		base64.StdEncoding.EncodeToString(append([]byte{1, 0x8f, 0x3d, 0x6b, 0x5f}, make([]byte, 16)...)),
	} {
		thought = devinThoughtSignature{raw: []byte(gemini)}
		if thought.complete() {
			t.Fatal("closed a Gemini thought before its type frame")
		}
		thought.add(nil, "gemini")
		if !thought.complete() {
			t.Fatal("missed the late Gemini type frame")
		}
	}
}

func TestDevinDirectAndStreamPolicyError(t *testing.T) {
	const message = "Your request was blocked by our content policy. Please check the request."
	const direct = `{"code":"permission_denied","message":"` + message + `"}`
	const trailer = `{"error":` + direct + `}`
	for _, text := range []string{direct, trailer, "permission_denied: " + message} {
		raw := []byte(text)
		err := classifyDevinRequestRejection(newUpstreamStatusErr(http.StatusForbidden, raw, nil), raw)
		if !err.IsRequestScoped() || !clienterror.IsUnauthorizedClient(403, err, err.msg) ||
			err.Error() != "devin upstream error (permission_denied): "+message {
			t.Fatal(err)
		}
	}
	data := helps.WrapConnectEnvelope(testDevinBytesField(nil, 3, []byte("started")))
	data = append(data, helps.WrapConnectEnvelopeWithFlag(helps.ConnectFlagEndStream, []byte(trailer))...)
	for _, format := range []translator.Format{
		translator.FormatInteractions, translator.FormatOpenAI, translator.FormatOpenAIResponse,
	} {
		ctx, finish := xaiOutcomeContext(t)
		out := make(chan cliproxyexecutor.StreamChunk, 32)
		e := NewDevinExecutor(&config.Config{})
		e.streamDevinFrames(
			nil, ctx, bytes.NewReader(data), cliproxyexecutor.Request{Model: "devin/test"},
			cliproxyexecutor.Options{ResponseFormat: format}, nil, newUsageReporter(ctx, e, "test", nil), out,
		)
		close(out)
		var failed, rejected bool
		for chunk := range out {
			if chunk.Err != nil {
				rejected = clienterror.IsUnauthorizedClient(testExecutorStatusCode(chunk.Err), chunk.Err, "")
				continue
			}
			payload := chunk.Payload
			if decoded, ok, valid := sseDataPayload(payload); ok && valid {
				payload = decoded
			}
			node := gjson.GetBytes(payload, "error")
			if format == translator.FormatOpenAIResponse {
				node = gjson.GetBytes(payload, "response.error")
			}
			if node.Exists() {
				failed = node.Get("code").Str == "unauthorized_client" && node.Get("type").Str == "permission_error"
			}
		}
		if records := finish(); !failed || !rejected || len(records) != 1 || !records[0].Failed {
			t.Fatalf("%s: failed=%t rejected=%t usage=%+v", format, failed, rejected, records)
		}
	}
}
