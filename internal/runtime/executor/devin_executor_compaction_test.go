package executor

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor/helps"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func TestDevinResponsesCompactionAndReplay(t *testing.T) {
	const summaryText = "previous discussion resolved the example"
	var sent [][]byte
	ctx := util.WithRoundTripper(
		t.Context(), devinTestRoundTripper(
			func(req *http.Request) (*http.Response, error) {
				if req.URL.Path != helps.DevinChatPath {
					t.Fatalf("unexpected path: %s", req.URL.Path)
				}
				_, wire, err := helps.ReadConnectFrame(req.Body)
				if err != nil {
					t.Fatal(err)
				}
				sent = append(sent, wire)
				frame := testDevinBytesField(nil, 3, []byte(summaryText))
				usage := testDevinVarintField(nil, 2, 2)
				usage = testDevinVarintField(usage, 3, 3)
				usage = testDevinVarintField(usage, 5, 1)
				data := append(
					helps.WrapConnectEnvelope(testDevinBytesField(frame, 7, usage)),
					helps.WrapConnectEnvelopeWithFlag(helps.ConnectFlagEndStream, []byte(`{}`))...,
				)
				return &http.Response{
					StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/connect+proto"}},
					Body: io.NopCloser(bytes.NewReader(data)), Request: req,
				}, nil
			},
		),
	)
	executor := NewDevinExecutor(&config.Config{})
	auth := devinCompactionTestAuth()
	opts := devinCompactionTestOptions("caller-a", "session-a")
	req := cliproxyexecutor.Request{
		Model: "devin/swe-2", Payload: []byte(`{
		"input":[{"role":"user","content":"outline our example"},{"type":"compaction_trigger"}],
		"tools":[{"type":"function","name":"unused_tool","parameters":{"type":"object"}}]
	}`),
	}
	stream, err := executor.ExecuteStream(ctx, auth, req, opts)
	if err != nil {
		t.Fatal(err)
	}
	if stream.Headers.Get("Content-Type") != "text/event-stream" || len(sent) != 1 ||
		!bytes.Contains(sent[0], []byte("outline our example")) ||
		!bytes.Contains(sent[0], []byte("summary of the preceding conversation")) ||
		bytes.Contains(sent[0], []byte("unused_tool")) || bytes.Contains(sent[0], []byte("compaction_trigger")) {
		t.Fatal("summary did not use the same Devin endpoint with text-only inline history")
	}
	var terminal gjson.Result
	completed := 0
	for chunk := range stream.Chunks {
		if chunk.Err != nil {
			t.Fatal(chunk.Err)
		}
		data, _, _ := sseDataPayload(chunk.Payload)
		event := gjson.ParseBytes(data)
		if event.Get("type").String() == "response.completed" {
			terminal = event.Get("response")
			completed++
		}
	}
	capsule := terminal.Get("output.0.encrypted_content").String()
	if completed != 1 || !strings.HasPrefix(capsule, responsesCompactionCapsulePrefix) || strings.Contains(
		capsule, summaryText,
	) ||
		terminal.Get("usage.input_tokens").Int() != 3 || terminal.Get("usage.output_tokens").Int() != 3 ||
		terminal.Get("usage.input_tokens_details.cached_tokens").Int() != 1 {
		t.Fatalf("unexpected compact terminal: %s", terminal.Raw)
	}
	replay, err := sjson.SetBytes(
		[]byte(`{"input":[
		{"type":"compaction","encrypted_content":"foreign-envelope"},
		{"type":"compaction"},
		{"role":"user","content":"continue"}
	]}`), "input.1.encrypted_content", capsule,
	)
	if err != nil {
		t.Fatal(err)
	}
	replayReq := cliproxyexecutor.Request{Model: req.Model, Payload: replay}
	if _, err = executor.Execute(ctx, auth, replayReq, opts); err != nil {
		t.Fatal(err)
	}
	if len(sent) != 2 || !bytes.Contains(sent[1], []byte(summaryText)) || !bytes.Contains(
		sent[1], []byte("continue"),
	) ||
		bytes.Contains(sent[1], []byte(capsule)) || bytes.Contains(sent[1], []byte("foreign-envelope")) {
		t.Fatal("replay did not use only the current scoped summary and subsequent input")
	}
	for _, testcase := range []struct{ name, caller, session string }{
		{"caller", "caller-b", "session-a"}, {"session", "caller-a", "session-b"},
	} {
		t.Run(
			testcase.name, func(t *testing.T) {
				if _, err := executor.Execute(
					ctx, auth, replayReq, devinCompactionTestOptions(testcase.caller, testcase.session),
				); err == nil {
					t.Fatal("wrong replay scope was accepted")
				}
			},
		)
	}
	replaced := auth.Clone()
	replaced.Generation++
	if _, err = executor.Execute(ctx, replaced, replayReq, opts); err == nil || len(sent) != 2 {
		t.Fatal("wrong caller, session or credential generation dispatched upstream")
	}
}

func TestDevinResponsesCompactionDoesNotInventCompletion(t *testing.T) {
	for _, cancel := range []bool{false, true} {
		baseCtx, cancelRequest := context.WithCancel(t.Context())
		ctx := util.WithRoundTripper(
			baseCtx, devinTestRoundTripper(
				func(req *http.Request) (*http.Response, error) {
					if cancel {
						cancelRequest()
						return nil, context.Canceled
					}
					frame := testDevinBytesField(nil, 3, []byte("partial summary"))
					return &http.Response{
						StatusCode: http.StatusOK, Header: make(http.Header), Request: req,
						Body: io.NopCloser(bytes.NewReader(helps.WrapConnectEnvelope(frame))),
					}, nil
				},
			),
		)
		executor := NewDevinExecutor(&config.Config{})
		stream, err := executor.ExecuteStream(
			ctx, devinCompactionTestAuth(),
			cliproxyexecutor.Request{
				Model:   "devin/swe-2",
				Payload: []byte(`{"input":[{"role":"user","content":"hello"},{"type":"compaction_trigger"}]}`),
			},
			devinCompactionTestOptions("caller-a", "session-a"),
		)
		cancelRequest()
		if stream != nil || err == nil || (cancel && !errors.Is(err, context.Canceled)) {
			t.Fatalf("missing terminal or cancellation must not publish a capsule: stream=%v err=%v", stream, err)
		}
	}
}

func devinCompactionTestAuth() *cliproxyauth.Auth {
	return &cliproxyauth.Auth{
		ID: "fixture-devin", Generation: 1, Attributes: map[string]string{
			"api_key": "synthetic-session", "base_url": "https://devin.test",
		},
	}
}

func devinCompactionTestOptions(caller, session string) cliproxyexecutor.Options {
	return cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatOpenAIResponse, Metadata: map[string]any{
			cliproxyexecutor.CallerScopeMetadataKey: caller, cliproxyexecutor.CanonicalSessionIDMetadataKey: session,
		},
	}
}
