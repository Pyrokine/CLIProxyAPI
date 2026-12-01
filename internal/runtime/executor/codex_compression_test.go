package executor

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/gorilla/websocket"
	"github.com/klauspost/compress/zstd"
	"github.com/tidwall/gjson"
)

func TestCodexHTTPCompressionPreservesTerminalAndNeverReplays(t *testing.T) {
	encoder, err := zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = encoder.Close() }()
	decoder, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1))
	if err != nil {
		t.Fatal(err)
	}
	defer decoder.Close()
	const terminal = ((`{"type":"response.completed","response":{"id":"synthetic",` +
		`"object":"response","status":"completed",`) +
		`"model":"gpt-5.5","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`)
	for _, tc := range []struct {
		name                    string
		comp, stream, replyComp bool
		status                  int
	}{
		{"default", false, false, false, 200}, {"bounded-reply", false, false, true, 200},
		{"encoded-sse", true, true, true, 200}, {"rejected-400", true, false, false, 400},
		{"rejected-415", true, true, false, 415}, {"lost", true, false, false, 0},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				calls := 0
				ctx := util.WithRoundTripper(
					t.Context(), proxyTestRoundTripper(
						func(r *http.Request) (*http.Response, error) {
							calls++
							if !strings.Contains(r.Header.Get("Accept-Encoding"), "zstd") {
								t.Error("did not advertise supported reply compression")
							}
							encoded := r.Header.Get("Content-Encoding") == "zstd"
							if encoded != tc.comp || encoded && r.GetBody != nil {
								t.Error("request compression differed from the selected policy or allowed body replay")
							}
							body, err := io.ReadAll(r.Body)
							if err != nil {
								return nil, err
							}
							if encoded {
								body, err = decoder.DecodeAll(body, nil)
								if err != nil {
									return nil, err
								}
							}
							if gjson.GetBytes(body, "model").String() != "gpt-5.5" {
								t.Error("request body changed during compression")
							}
							if tc.status == 0 {
								return nil, io.ErrUnexpectedEOF
							}
							headers := http.Header{}
							reply := []byte("data: " + terminal + "\n\n")
							if tc.status >= 400 {
								headers.Set("Retry-After", "2")
								reply = []byte(`{"error":{"message":"synthetic rejected body"}}`)
							}
							if tc.replyComp {
								headers.Set("Content-Encoding", "zstd")
								reply = encoder.EncodeAll(reply, nil)
							}
							return &http.Response{
								StatusCode: tc.status, Header: headers, Request: r,
								Body: io.NopCloser(bytes.NewReader(reply)),
							}, nil
						},
					),
				)
				exec := newCodexExecutor(
					&config.Config{
						Codex: config.CodexConfig{
							UpstreamRequestCompression: tc.comp, UpstreamRequestCompressionMinBytes: 1,
						},
					},
				)
				auth := &cliproxyauth.Auth{Provider: "codex", Metadata: map[string]any{"access_token": "synthetic"}}
				request := cliproxyexecutor.Request{
					Model: "gpt-5.5", Payload: []byte(`{"model":"gpt-5.5","input":"synthetic"}`),
				}
				options := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse}
				var response []byte
				var h http.Header
				var err error
				if tc.stream {
					var stream *cliproxyexecutor.StreamResult
					stream, err = exec.ExecuteStream(ctx, auth, request, options)
					if err == nil {
						h = stream.Headers
						for chunk := range stream.Chunks {
							if chunk.Err != nil {
								err = chunk.Err
							}
							response = append(response, chunk.Payload...)
						}
					}
				} else {
					var result cliproxyexecutor.Response
					result, err = exec.Execute(ctx, auth, request, options)
					response, h = result.Payload, result.Headers
				}
				if tc.status == 200 {
					if err != nil || !bytes.Contains(response, []byte("synthetic")) || h.Get("Content-Encoding") != "" {
						t.Fatalf("decoded result=%q, headers=%v, err=%v", response, h, err)
					}
				} else {
					var disposition cliproxyexecutor.ExecutionDispositionError
					if err == nil || !errors.As(
						err, &disposition,
					) || disposition.ExecutionDisposition().RetryDirective != cliproxyexecutor.RetryDirectiveNoRetry {
						t.Fatalf("failed request retained a retry: %v", err)
					}
				}
				if calls != 1 {
					t.Fatalf("request sent %d times", calls)
				}
			},
		)
	}
}

func TestCodexWebsocketCompressionNegotiatesWithPeer(t *testing.T) {
	for _, tc := range []struct {
		cfg        *bool
		peer, want bool
	}{
		{nil, true, true}, {new(true), true, true}, {new(false), true, false}, {new(true), false, false},
	} {
		t.Run(
			fmt.Sprint(tc.cfg, tc.peer), func(t *testing.T) {
				actual := make(chan string, 1)
				server := httptest.NewServer(
					http.HandlerFunc(
						func(w http.ResponseWriter, r *http.Request) {
							conn, err := (&websocket.Upgrader{EnableCompression: tc.peer}).Upgrade(w, r, nil)
							if err != nil {
								return
							}
							defer func() { _ = conn.Close() }()
							_ = conn.SetReadDeadline(time.Now().Add(time.Second))
							_, body, err := conn.ReadMessage()
							if err == nil {
								actual <- string(body)
							}
						},
					),
				)
				defer server.Close()
				exec := newCodexWebsocketsExecutor(
					&config.Config{Codex: config.CodexConfig{WebsocketCompression: tc.cfg}},
				)
				conn, negotiation, err := exec.dialCodexWebsocket(
					t.Context(), nil, "ws"+strings.TrimPrefix(server.URL, "http"), nil,
				)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = conn.Close() }()
				negotiated := strings.Contains(negotiation.Header.Get("Sec-WebSocket-Extensions"), "permessage-deflate")
				if negotiated != tc.want {
					t.Fatalf("negotiated compression = %t", negotiated)
				}
				payload := strings.Repeat("synthetic", 128)
				if err = conn.WriteMessage(websocket.TextMessage, []byte(payload)); err != nil {
					t.Fatal(err)
				}
				select {
				case got := <-actual:
					if got != payload {
						t.Fatal("payload changed after negotiation")
					}
				case <-time.After(time.Second):
					t.Fatal("peer did not receive the frame")
				}
			},
		)
	}
}
