package executor

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/wsrelay"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/gorilla/websocket"
)

func TestAIStudioStreamTerminatesOrReportsLateHTTPError(t *testing.T) {
	for _, tc := range []struct {
		name, terminalType string
		status             int
		missingStart       bool
		noContent          bool
	}{
		{name: "clean end without finish reason", terminalType: wsrelay.MessageTypeStreamEnd},
		{name: "end before start acknowledgement", terminalType: wsrelay.MessageTypeStreamEnd, missingStart: true},
		{
			name: "http error after start", terminalType: wsrelay.MessageTypeHTTPResp,
			status: http.StatusServiceUnavailable,
		},
		{
			name: "quota error after start before output", terminalType: wsrelay.MessageTypeHTTPResp,
			status: http.StatusTooManyRequests, noContent: true,
		},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				const authID = "aistudio-stream-termination"
				connected := make(chan struct{})
				manager := wsrelay.NewManager(
					wsrelay.Options{
						ProviderFactory: func(*http.Request) (string, error) {
							return authID, nil
						},
						OnConnected: func(string) { close(connected) },
					},
				)
				server := httptest.NewServer(manager.Handler())
				t.Cleanup(server.Close)
				t.Cleanup(func() { _ = manager.Stop(context.Background()) })
				conn, resp, err := websocket.DefaultDialer.Dial(
					"ws"+strings.TrimPrefix(
						server.URL, "http",
					)+manager.Path(), nil,
				)
				if resp != nil && resp.Body != nil {
					t.Cleanup(func() { _ = resp.Body.Close() })
				}
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = conn.Close() })
				select {
				case <-connected:
				case <-t.Context().Done():
					t.Fatal(t.Context().Err())
				}
				clientDone := make(chan error, 1)
				go func() {
					var request struct {
						ID string `json:"id"`
					}
					if errRead := conn.ReadJSON(&request); errRead != nil {
						clientDone <- errRead
						return
					}
					if tc.missingStart {
						clientDone <- conn.WriteJSON(map[string]any{"id": request.ID, "type": tc.terminalType})
						return
					}
					if errWrite := conn.WriteJSON(
						map[string]any{
							"id": request.ID, "type": wsrelay.MessageTypeStreamStart,
							"payload": map[string]any{"status": http.StatusOK},
						},
					); errWrite != nil {
						clientDone <- errWrite
						return
					}
					fragments := []string{
						"da", `ta: {"candidates":[{"content":{"parts":[{"text":"ans`,
						`wer"}]}}]}` + "\r\n\r", "\n: heartbeat\n\n",
					}
					if tc.noContent {
						fragments = nil
					}
					for _, fragment := range fragments {
						if errWrite := conn.WriteJSON(
							map[string]any{
								"id": request.ID, "type": wsrelay.MessageTypeStreamChunk,
								"payload": map[string]any{"data": fragment},
							},
						); errWrite != nil {
							clientDone <- errWrite
							return
						}
					}
					terminal := map[string]any{"id": request.ID, "type": tc.terminalType}
					if tc.status != 0 {
						terminal["payload"] = map[string]any{
							"status": tc.status, "body": `{"error":"capacity unavailable"}`,
						}
					}
					clientDone <- conn.WriteJSON(terminal)
				}()

				exec := NewAIStudioExecutor(nil, "aistudio", manager)
				stream, err := exec.ExecuteStream(
					context.Background(), &cliproxyauth.Auth{ID: authID},
					cliproxyexecutor.Request{
						Model: "gemini-test",
						Payload: []byte(
							`{"model":"gemini-test","messages":[{"role":"user","content":"hello"}]}`,
						),
					},
					cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude},
				)
				if tc.missingStart {
					if errClient := <-clientDone; errClient != nil {
						t.Fatal(errClient)
					}
					if stream != nil || testExecutorStatusCode(err) != http.StatusBadGateway {
						t.Fatalf("unconfirmed startup returned stream=%v, error=%v", stream, err)
					}
					disposition := err.(cliproxyexecutor.ExecutionDispositionError).ExecutionDisposition()
					if disposition.RetryDirective != cliproxyexecutor.RetryDirectiveNoRetry ||
						disposition.EffectScope != cliproxyexecutor.StateEffectScopeRequest {
						t.Fatalf("unconfirmed startup classified as %+v", disposition)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				var output strings.Builder
				var streamErr error
				for chunk := range stream.Chunks {
					output.Write(chunk.Payload)
					if chunk.Err != nil {
						streamErr = chunk.Err
					}
				}
				if errClient := <-clientDone; errClient != nil {
					t.Fatal(errClient)
				}
				if tc.status != 0 {
					if status, ok := streamErr.(interface{ StatusCode() int }); !ok ||
						status.StatusCode() !=
							tc.status ||
						!strings.Contains(
							streamErr.Error(), "capacity unavailable",
						) ||
						strings.Contains(output.String(), `"type":"message_stop"`) {
						t.Fatalf(
							"HTTP %d stream error = %v, output = %s",
							tc.status,
							streamErr,
							output.String(),
						)
					}
					classified, ok := errors.AsType[cliproxyexecutor.ExecutionDispositionError](streamErr)
					if !ok {
						t.Fatalf("upstream error has no dispatch classification: %v", streamErr)
					}
					disposition := classified.ExecutionDisposition()
					if disposition.RetryDirective != cliproxyexecutor.RetryDirectiveNoRetry ||
						disposition.EffectScope != cliproxyexecutor.StateEffectScopeRequest {
						t.Fatalf("accepted stream error classified as %+v", disposition)
					}
					return
				}
				if streamErr != nil || !strings.Contains(output.String(), `"stop_reason":"end_turn"`) ||
					!strings.Contains(output.String(), `"type":"message_stop"`) {
					t.Fatalf("clean end stream error = %v, output = %s", streamErr, output.String())
				}
			},
		)
	}
}
