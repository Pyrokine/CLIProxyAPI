package executor

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func TestCodexLocalCompactionBindsCapsuleAndDispatchesOnce(t *testing.T) {
	const terminal = `{"type":"response.completed","response":{"id":"resp_synthetic","status":"completed",` +
		`"model":"gpt-5.5","output":[{"id":"msg_synthetic","type":"message","role":"assistant",` +
		(`"content":[{"type":"output_text","text":"summary evidence"}]}],"usage":{"input_tokens":9,` +
			`"output_tokens":2,"total_tokens":11}}}`)
	var sent []byte
	calls := 0
	ctx := util.WithRoundTripper(
		t.Context(), devinTestRoundTripper(
			func(r *http.Request) (*http.Response, error) {
				calls++
				var err error
				sent, err = io.ReadAll(r.Body)
				if err != nil {
					return nil, err
				}
				return &http.Response{
					StatusCode: http.StatusOK, Request: r,
					Header: http.Header{"Content-Type": {"text/event-stream"}},
					Body:   io.NopCloser(strings.NewReader("data: " + terminal + "\n\n")),
				}, nil
			},
		),
	)
	cfg := &config.Config{
		Payload: config.PayloadConfig{
			Override: []config.PayloadRule{
				{
					Models: []config.PayloadModelRule{{Name: "gpt-5.5", Protocol: "codex"}},
					Params: map[string]any{"tools": []map[string]any{{"type": "function", "name": "synthetic_tool"}}},
				},
			},
		},
	}
	exec := newCodexExecutor(cfg)
	auth := runtimeCodexAuth("http://127.0.0.1:1")
	request := cliproxyexecutor.Request{
		Model: "gpt-5.5", Metadata: map[string]any{
			"cliproxy.resolved_api_key_model_info": &registry.ModelInfo{ID: "gpt-5.5", IsCompat: true},
		}, Payload: []byte(`{"input":[{"type":"message","role":"user","content":"complete history"},` +
			`{"type":"compaction_trigger"}]}`),
	}
	opts := cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatOpenAIResponse, Metadata: map[string]any{
			cliproxyexecutor.ExecutionSessionMetadataKey: "synthetic-session",
			cliproxyexecutor.CallerScopeMetadataKey:      "synthetic-owner",
		},
	}
	result, err := exec.Execute(ctx, auth, request, opts)
	if err != nil {
		t.Fatal(err)
	}
	capsule := gjson.GetBytes(result.Payload, "output.0.encrypted_content").Str
	if calls != 1 || capsule == "" || gjson.GetBytes(result.Payload, "usage.total_tokens").Int() != 11 {
		t.Fatalf("calls=%d, unexpected compaction result: %s", calls, result.Payload)
	}
	if gjson.GetBytes(sent, "tools").Exists() || gjson.GetBytes(sent, "tool_choice").Str != "none" ||
		gjson.GetBytes(sent, `input.#(type=="compaction_trigger")`).Exists() {
		t.Fatalf("summary request retained tools or a trigger: %s", sent)
	}
	follow := request
	follow.Payload, err = sjson.SetBytes(
		[]byte(`{"input":[{"type":"compaction"}]}`), "input.0.encrypted_content", capsule,
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := exec.Execute(ctx, auth, follow, opts); err != nil {
		t.Fatal(err)
	}
	if calls != 2 || !strings.Contains(string(sent), "summary evidence") || strings.Contains(string(sent), capsule) {
		t.Fatalf("capsule was not expanded for its owner, calls=%d", calls)
	}
	if _, err := exec.CountTokens(ctx, auth, follow, opts); err != nil || calls != 2 {
		t.Fatalf("local count: calls=%d err=%v", calls, err)
	}
	foreign := opts
	foreign.Metadata = map[string]any{
		cliproxyexecutor.ExecutionSessionMetadataKey: "synthetic-session",
		cliproxyexecutor.CallerScopeMetadataKey:      "another-owner",
	}
	if _, err := exec.Execute(ctx, auth, follow, foreign); statusErrCode(err) != http.StatusBadRequest || calls != 2 {
		t.Fatalf("another caller could use the capsule: calls=%d err=%v", calls, err)
	}
	incremental := request
	incremental.Payload = []byte(`{"previous_response_id":"resp_ag_compact_1","input":[]}`)
	if _, err := exec.Execute(ctx, auth, incremental, opts); statusErrCode(err) != http.StatusBadRequest || calls != 2 {
		t.Fatalf("local response ID was sent upstream: calls=%d err=%v", calls, err)
	}

	for _, call := range []func(context.Context) (*cliproxyexecutor.StreamResult, error){
		func(ctx context.Context) (*cliproxyexecutor.StreamResult, error) {
			return exec.ExecuteStream(ctx, auth, request, opts)
		},
		func(ctx context.Context) (*cliproxyexecutor.StreamResult, error) {
			return newCodexWebsocketsExecutor(cfg).ExecuteStream(
				cliproxyexecutor.WithDownstreamWebsocket(ctx), auth, request, opts,
			)
		},
	} {
		before := calls
		stream, err := call(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var ended bool
		for chunk := range stream.Chunks {
			if chunk.Err != nil {
				t.Fatal(chunk.Err)
			}
			data, _, _ := sseDataPayload(chunk.Payload)
			if gjson.GetBytes(data, "type").Str == "response.completed" {
				ended = gjson.GetBytes(data, "response.output.0.type").Str == "compaction"
			}
		}
		if !ended || calls != before+1 {
			t.Fatalf("compaction stream terminal=%t, dispatches=%d", ended, calls-before)
		}
	}
}
