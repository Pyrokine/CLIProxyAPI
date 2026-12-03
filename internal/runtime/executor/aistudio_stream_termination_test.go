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
		responses          bool
		candidate          string
		relayError         string
		wantOutputError    string
	}{
		{name: "clean end without finish reason", terminalType: wsrelay.MessageTypeStreamEnd},
		{name: "end before start acknowledgement", terminalType: wsrelay.MessageTypeStreamEnd, missingStart: true},
		{
			name: "empty candidate", terminalType: wsrelay.MessageTypeStreamEnd,
			candidate:       `{"content":{"parts":[]},"finishReason":"STOP"}`,
			wantOutputError: "empty upstream stream",
		},
		{
			name: "malformed candidate before relay ends", terminalType: wsrelay.MessageTypeStreamEnd,
			candidate:       `{"finishReason":"MALFORMED_FUNCTION_CALL"}`,
			wantOutputError: "MALFORMED_FUNCTION_CALL",
		},
		{
			name: "relay error after empty candidate", terminalType: wsrelay.MessageTypeError,
			candidate: `{"content":{"parts":[]},"finishReason":"STOP"}`, relayError: "fixture relay request failed",
		},
		{
			name: "relay error after empty Responses candidate", terminalType: wsrelay.MessageTypeError,
			responses: true,
			candidate: `{"content":{"parts":[]},"finishReason":"STOP"}`, relayError: "fixture relay request failed",
		},
		{
			name: "relay error after malformed candidate", terminalType: wsrelay.MessageTypeError,
			candidate: `{"finishReason":"MALFORMED_FUNCTION_CALL"}`, relayError: "fixture relay request failed",
		},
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
					} else if tc.candidate != "" {
						fragments = []string{
							`data: {"candidates":[` + tc.candidate + `],"usageMetadata":` +
								`{"promptTokenCount":3,"candidatesTokenCount":0,"totalTokenCount":3}}` + "\n\n",
						}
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
					if tc.relayError != "" {
						terminal["payload"] = map[string]any{"error": tc.relayError}
					}
					if tc.status != 0 {
						terminal["payload"] = map[string]any{
							"status": tc.status, "body": `{"error":"capacity unavailable"}`,
						}
					}
					clientDone <- conn.WriteJSON(terminal)
				}()

				exec := NewAIStudioExecutor(nil, "aistudio", manager)
				format := sdktranslator.FormatClaude
				payload := []byte(`{"model":"gemini-test","messages":[{"role":"user","content":"hello"}]}`)
				if tc.responses {
					format = sdktranslator.FormatOpenAIResponse
					payload = []byte(`{"model":"gemini-test","input":"hello"}`)
				}
				stream, err := exec.ExecuteStream(
					t.Context(), &cliproxyauth.Auth{ID: authID},
					cliproxyexecutor.Request{Model: "gemini-test", Payload: payload},
					cliproxyexecutor.Options{SourceFormat: format},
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
				if tc.relayError != "" {
					classified, ok := errors.AsType[cliproxyexecutor.ExecutionDispositionError](streamErr)
					if !ok || !strings.Contains(streamErr.Error(), tc.relayError) ||
						strings.Contains(output.String(), `"stop_reason":"end_turn"`) ||
						strings.Contains(output.String(), `"type":"message_stop"`) ||
						strings.Contains(output.String(), `"type":"response.completed"`) {
						t.Fatalf("relay error = %v, output = %s", streamErr, output.String())
					}
					disposition := classified.ExecutionDisposition()
					if disposition.DispatchPhase != cliproxyexecutor.DispatchPhaseResponseStarted ||
						disposition.RetryDirective != cliproxyexecutor.RetryDirectiveNoRetry {
						t.Fatalf("accepted relay error classified as %+v", disposition)
					}
					return
				}
				if tc.wantOutputError != "" {
					if testExecutorStatusCode(streamErr) != http.StatusBadGateway ||
						!strings.Contains(streamErr.Error(), tc.wantOutputError) ||
						strings.Contains(output.String(), `"stop_reason":"end_turn"`) ||
						strings.Contains(output.String(), `"type":"message_stop"`) {
						t.Fatalf(
							"invalid output became a successful stream: error=%v output=%s",
							streamErr,
							output.String(),
						)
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
