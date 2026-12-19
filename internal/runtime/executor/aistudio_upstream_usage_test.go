package executor

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/wsrelay"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/usage"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/gorilla/websocket"
)

func TestAIStudioUpstreamPartialFailureRetainsReceivedUsage(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		for _, scenario := range []string{"relay-error", "non-2xx", "truncated-json"} {
			t.Run(
				map[bool]string{false: "execute/", true: "stream/"}[streaming]+scenario, func(t *testing.T) {
					id := "synthetic-" + t.Name()
					connected := make(chan struct{})
					relay := wsrelay.NewManager(
						wsrelay.Options{
							ProviderFactory: func(*http.Request) (
								string,
								error,
							) {
								return id, nil
							}, OnConnected: func(string) { close(connected) },
						},
					)
					server := httptest.NewServer(relay.Handler())
					t.Cleanup(server.Close)
					t.Cleanup(func() { _ = relay.Stop(context.Background()) })
					conn, response, err := websocket.DefaultDialer.Dial(
						"ws"+strings.TrimPrefix(
							server.URL, "http",
						)+relay.Path(), nil,
					)
					if response != nil && response.Body != nil {
						t.Cleanup(func() { _ = response.Body.Close() })
					}
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = conn.Close() })
					select {
					case <-connected:
					case <-time.After(time.Second):
						t.Fatal("relay not registered")
					}
					done := make(chan error, 1)
					go func() {
						var request struct {
							ID string `json:"id"`
						}
						if err := conn.ReadJSON(&request); err != nil {
							done <- err
							return
						}
						status := 200
						if scenario == "non-2xx" {
							status = 503
						}
						data := `data: {"modelVersion":"reported-model","usageMetadata":{` +
							`"promptTokenCount":5,"candidatesTokenCount":3,"totalTokenCount":8}}` + "\n\n"
						if scenario == "truncated-json" {
							data = `data: {"usageMetadata":{"promptTokenCount":5`
						}
						messages := []map[string]any{
							{
								"id": request.ID, "type": wsrelay.MessageTypeStreamStart,
								"payload": map[string]any{"status": status},
							},
							{
								"id": request.ID, "type": wsrelay.MessageTypeStreamChunk,
								"payload": map[string]any{"data": data[:len(data)/2]},
							},
							{
								"id": request.ID, "type": wsrelay.MessageTypeStreamChunk,
								"payload": map[string]any{"data": data[len(data)/2:]},
							},
							{
								"id": request.ID, "type": wsrelay.MessageTypeError,
								"payload": map[string]any{"message": "synthetic bridge failure"},
							},
						}
						if scenario == "non-2xx" {
							messages[len(messages)-1] = map[string]any{
								"id": request.ID, "type": wsrelay.MessageTypeStreamEnd,
							}
						}
						for _, message := range messages {
							if err := conn.WriteJSON(message); err != nil {
								done <- err
								return
							}
						}
						done <- nil
					}()
					plugin := &captureUsagePlugin{records: make(chan usage.Record, 2)}
					registerTestUsagePlugin(t, plugin)
					ctx := usage.WithRequestedModelAlias(t.Context(), t.Name())
					e := NewAIStudioExecutor(nil, "aistudio", relay)
					auth := &cliproxyauth.Auth{ID: id, Provider: "aistudio"}
					req := cliproxyexecutor.Request{
						Model:   "gemini-test",
						Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}`),
					}
					opts := cliproxyexecutor.Options{SourceFormat: translator.FormatGemini}
					var failure error
					if streaming {
						result, err := e.ExecuteStream(ctx, auth, req, opts)
						failure = err
						if err == nil {
							for chunk := range result.Chunks {
								if chunk.Err != nil {
									failure = chunk.Err
								}
							}
						}
					} else {
						_, failure = e.Execute(ctx, auth, req, opts)
					}
					if failure == nil {
						t.Fatal("partial failure reported success")
					}
					if err := <-done; err != nil {
						t.Fatal(err)
					}
					record := testWaitForDevinUsageRecord(t, plugin.records)
					wantInput, wantOutput := int64(5), int64(3)
					if scenario == "truncated-json" {
						wantInput, wantOutput = 0, 0
					}
					if !record.Failed || record.Completed ||
						record.Detail.InputTokens != wantInput || record.Detail.OutputTokens != wantOutput {
						t.Fatalf("usage=%+v failure=%v", record, failure)
					}
				},
			)
		}
	}
}

func TestAIStudioUpstreamCancellationObservesBufferedFinalFrame(t *testing.T) {
	id := "synthetic-cancel-pending"
	connected := make(chan struct{})
	relay := wsrelay.NewManager(
		wsrelay.Options{
			ProviderFactory: func(*http.Request) (string, error) { return id, nil },
			OnConnected:     func(string) { close(connected) },
		},
	)
	server := httptest.NewServer(relay.Handler())
	t.Cleanup(server.Close)
	t.Cleanup(func() { _ = relay.Stop(context.Background()) })
	conn, response, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+relay.Path(), nil)
	if response != nil && response.Body != nil {
		t.Cleanup(func() { _ = response.Body.Close() })
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	select {
	case <-connected:
	case <-time.After(time.Second):
		t.Fatal("relay not registered")
	}
	done := make(chan error, 1)
	go func() {
		var request struct {
			ID string `json:"id"`
		}
		if err := conn.ReadJSON(&request); err != nil {
			done <- err
			return
		}
		if err := conn.WriteJSON(
			map[string]any{
				"id": request.ID, "type": wsrelay.MessageTypeStreamStart, "payload": map[string]any{"status": 200},
			},
		); err != nil {
			done <- err
			return
		}
		data := "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"first\"}]}}]}\n\n" +
			"data: {\"usageMetadata\":{\"promptTokenCount\":11,\"candidatesTokenCount\":7,\"totalTokenCount\":18}}\n\n"
		done <- conn.WriteJSON(
			map[string]any{
				"id": request.ID, "type": wsrelay.MessageTypeStreamChunk, "payload": map[string]any{"data": data},
			},
		)
	}()
	plugin := &captureUsagePlugin{records: make(chan usage.Record, 2)}
	registerTestUsagePlugin(t, plugin)
	ctx, cancel := context.WithCancel(usage.WithRequestedModelAlias(t.Context(), t.Name()))
	defer cancel()
	stream, err := NewAIStudioExecutor(nil, "aistudio", relay).ExecuteStream(
		ctx, &cliproxyauth.Auth{ID: id, Provider: "aistudio"}, cliproxyexecutor.Request{
			Model: "gemini-test", Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}`),
		}, cliproxyexecutor.Options{SourceFormat: translator.FormatGemini},
	)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case chunk := <-stream.Chunks:
		if chunk.Err != nil {
			t.Fatal(chunk.Err)
		}
	case <-time.After(time.Second):
		t.Fatal("first content not delivered")
	}
	cancel()
	for range stream.Chunks {
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	record := testWaitForDevinUsageRecord(t, plugin.records)
	if !record.Failed || record.Completed || record.Fail.StatusCode != 499 ||
		record.Detail.InputTokens != 11 || record.Detail.OutputTokens != 7 {
		t.Fatalf("canceled final frame usage=%+v", record)
	}
}
