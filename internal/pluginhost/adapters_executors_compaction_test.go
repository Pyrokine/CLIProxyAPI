package pluginhost

import (
	"bytes"
	"context"
	"net/http"
	"testing"

	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	coreexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/usage"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/pluginapi"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
)

func TestPluginCompactionUsesSelectedExecutorAndChecksReplayOwner(t *testing.T) {
	const chat = sdktranslator.FormatOpenAI
	const responses = sdktranslator.FormatOpenAIResponse
	const payload = `{"model":"fixture","input":[{"role":"user","content":"message"},{"type":"compaction_trigger"}]}`
	const result = `{"model":"fixture","choices":[{"message":{"role":"assistant","content":"summary text"},` +
		`"finish_reason":"stop"}],"usage":{"prompt_tokens":4,"completion_tokens":2,"total_tokens":6}}`
	for _, mode := range []string{"compact", "stream", "incomplete", "missing context"} {
		t.Run(
			mode, func(t *testing.T) {
				ctx := usage.WithAPIKeyIdentity(t.Context(), "fixture-caller")
				auth := &coreauth.Auth{ID: "fixture", Provider: "fixture-provider", Generation: 3}
				calls := 0
				adapter := &executorAdapter{
					host: New(), pluginID: "test", provider: auth.Provider,
					inputFormats: []sdktranslator.Format{chat}, outputFormats: []sdktranslator.Format{chat},
					executor: &fakeExecutor{
						execute: func(_ context.Context, req pluginapi.ExecutorRequest) (
							pluginapi.ExecutorResponse, error,
						) {
							calls++
							if req.AuthID != auth.ID || req.Alt != "" || req.Stream || req.Format != chat.String() ||
								!bytes.Contains(req.Payload, []byte("message")) ||
								bytes.Contains(req.Payload, []byte("compaction_trigger")) {
								t.Fatalf("unexpected native summary request: %s", req.Payload)
							}
							body := []byte(result)
							if mode == "incomplete" {
								body = bytes.Replace(body, []byte(`"stop"`), []byte(`"length"`), 1)
							}
							return pluginapi.ExecutorResponse{
								Payload: body, Headers: http.Header{"Content-Length": {"42"}},
							}, nil
						},
					},
				}
				request := coreexecutor.Request{Model: "fixture", Format: responses, Payload: []byte(payload)}
				options := coreexecutor.Options{
					SourceFormat: responses, ResponseFormat: responses,
					Metadata: map[string]any{coreexecutor.CanonicalSessionIDMetadataKey: "fixture-session"},
				}
				if mode == "compact" {
					options.Metadata = nil
					options.Headers = http.Header{"Session-Id": {"fixture-session"}}
				}
				records := registerExecutorUsageCapture(t)
				var item gjson.Result
				if mode == "stream" {
					options.Stream = true
					stream, err := adapter.ExecuteStream(ctx, auth, request, options)
					if err != nil {
						t.Fatal(err)
					}
					if stream.Headers.Get("Content-Length") != "" ||
						stream.Headers.Get("Content-Type") != "text/event-stream" {
						t.Fatal("invalid summary headers")
					}
					for chunk := range stream.Chunks {
						data, _ := executorSSEData(chunk.Payload)
						if gjson.GetBytes(data, "type").String() == "response.completed" {
							item = gjson.GetBytes(data, "response.output.0")
							if gjson.GetBytes(data, "response.usage.total_tokens").Int() != 6 {
								t.Fatal("missing summary usage")
							}
						}
					}
				} else {
					options.Alt = "responses/compact"
					request.Payload = []byte(`{"model":"fixture","input":"message"}`)
					if mode == "missing context" {
						request.Payload = []byte(
							`{"previous_response_id":"other","input":[{"type":"compaction_trigger"}]}`,
						)
					}
					resp, err := adapter.Execute(ctx, auth, request, options)
					if mode == "incomplete" || mode == "missing context" {
						if err == nil || !readExecutorUsageRecord(t, records).Failed ||
							(mode == "missing context" && calls != 0) {
							t.Fatalf("invalid summary accepted, error=%v calls=%d", err, calls)
						}
						assertNoSecondExecutorUsage(t, records)
						return
					}
					if err != nil {
						t.Fatal(err)
					}
					item = gjson.GetBytes(resp.Payload, "output.0")
				}
				if calls != 1 || item.Get("type").String() != "compaction" ||
					item.Get("encrypted_content").String() == "" {
					t.Fatal("summary did not return an opaque compaction item")
				}
				if record := readExecutorUsageRecord(t, records); record.Detail.TotalTokens != 6 || record.Failed {
					t.Fatalf("summary tokens=%d failed=%t", record.Detail.TotalTokens, record.Failed)
				}
				assertNoSecondExecutorUsage(t, records)
				request.Payload = []byte(`{"model":"fixture","input":[` + item.Raw + `]}`)
				options.Alt, options.Stream = "", false
				prepared, err := adapter.prepareExecutorCall(ctx, auth, request, options, false)
				if err != nil || !bytes.Contains(prepared.req.Payload, []byte("summary text")) {
					t.Fatalf("same-scope history failed: %v", err)
				}
				auth.Generation++
				if _, err := adapter.prepareExecutorCall(ctx, auth, request, options, false); err == nil {
					t.Fatal("new credential generation accepted old history")
				}
			},
		)
	}
}
