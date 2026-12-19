package executor

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	core "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/gorilla/websocket"
	"github.com/tidwall/gjson"
)

func TestCodexAutoTransportFlags(t *testing.T) {
	ctx := t.Context()
	ws := core.WithDownstreamWebsocket(ctx)
	for _, auth := range []*cliproxyauth.Auth{
		{Provider: "codex", Attributes: map[string]string{"http_to_websockets": "true"}},
		{Provider: "codex", Metadata: map[string]any{"http_to_websockets": true}},
	} {
		if !codexUseWebsocket(ctx, auth, core.Request{}, core.Options{}) ||
			codexUseWebsocket(ws, auth, core.Request{}, core.Options{}) ||
			codexUseWebsocket(ctx, auth, core.Request{}, core.Options{Alt: "responses/compact"}) ||
			codexUseWebsocket(
				ctx, auth, core.Request{}, core.Options{
					SourceFormat: translator.FromString("openai-image"),
					Metadata:     map[string]any{core.RequestPathMetadataKey: codexImagesGenerationsPath},
				},
			) {
			t.Fatal("transport policy changed the native WebSocket, image or compact route")
		}
	}
	auth := &cliproxyauth.Auth{
		Attributes: map[string]string{"websockets": "true", "http_to_websockets": "false"},
		Metadata:   map[string]any{"http_to_websockets": true},
	}
	if !codexUseWebsocket(ws, auth, core.Request{}, core.Options{}) ||
		codexUseWebsocket(ctx, auth, core.Request{}, core.Options{}) {
		t.Fatal("native and converted transports must remain independent")
	}
}

func TestCodexAutoTransportUpgradeAndHTTPFallback(t *testing.T) {
	for _, tc := range []struct {
		name      string
		upgrade   int
		fallback  bool
		lifecycle bool
	}{
		{"converted", 101, false, false}, {"bound", 101, false, true},
		{"unsupported", 426, true, false}, {"unavailable", 503, true, false},
		{"quota", 429, false, false}, {"bound rejection", 426, false, true},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				var handshakes, posts atomic.Int32
				srv := httptest.NewServer(
					http.HandlerFunc(
						func(w http.ResponseWriter, r *http.Request) {
							if r.Method == http.MethodPost {
								posts.Add(1)
								w.Header().Set("Content-Type", "text/event-stream")
								_, _ = io.WriteString(w, "data: "+runtimeCodexCompleted+"\n\n")
								return
							}
							handshakes.Add(1)
							if tc.upgrade != 101 {
								w.WriteHeader(tc.upgrade)
								return
							}
							upgrader := websocket.Upgrader{}
							conn, err := upgrader.Upgrade(w, r, http.Header{"X-Trace": {"mock"}})
							if err != nil {
								t.Error(err)
								return
							}
							defer closeWebsocketFixture(conn)
							_, payload, err := conn.ReadMessage()
							if err != nil || gjson.GetBytes(payload, "type").Str != "response.create" ||
								gjson.GetBytes(payload, "generate").Exists() ||
								gjson.GetBytes(payload, "previous_response_id").Exists() ||
								gjson.GetBytes(payload, "service_tier").Str != "priority" {
								t.Errorf("frame=%s err=%v", payload, err)
							}
							if err := conn.WriteMessage(
								websocket.TextMessage, []byte(runtimeCodexCompleted),
							); err != nil {
								t.Error(err)
							}
						},
					),
				)
				defer srv.Close()
				auth := runtimeCodexAuth(srv.URL)
				auth.Attributes["http_to_websockets"] = "true"
				exec := NewCodexAutoExecutor(&config.Config{})
				req := core.Request{
					Model: "gpt-5.4", Payload: []byte(`{"input":"ok","generate":false,
				"previous_response_id":"unbound","service_tier":"priority"}`),
				}
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				for _, stream := range []bool{false, true} {
					opts := core.Options{
						SourceFormat: translator.FormatOpenAIResponse, Stream: stream,
						Metadata: map[string]any{core.ExecutionSessionMetadataKey: "synthetic"},
					}
					lifecycle := &trackedWebsocketLifecycle{}
					if tc.lifecycle {
						opts.ExecutionLifecycle = lifecycle
					}
					var headers http.Header
					var payload []byte
					var err error
					if stream {
						var result *core.StreamResult
						result, err = exec.ExecuteStream(ctx, auth, req, opts)
						if err == nil {
							headers = result.Headers
							for chunk := range result.Chunks {
								if chunk.Err != nil {
									t.Fatal(chunk.Err)
								}
								payload = append(payload, chunk.Payload...)
							}
						}
					} else {
						var resp core.Response
						resp, err = exec.Execute(ctx, auth, req, opts)
						headers, payload = resp.Headers, resp.Payload
					}
					if tc.upgrade != 101 && !tc.fallback {
						if statusErrCode(err) != tc.upgrade {
							t.Fatalf("want %d, got %v", tc.upgrade, err)
						}
						continue
					}
					if err != nil || !strings.Contains(string(payload), "completed") || lifecycle.ends.Load() != 0 {
						t.Fatalf("stream=%t payload=%s err=%v", stream, payload, err)
					}
					if !tc.fallback && (headers.Get("X-Trace") != "mock" || headers.Get("Upgrade") != "" ||
						headers.Get("Connection") != "" || headers.Get("Sec-WebSocket-Accept") != "") {
						t.Fatalf("invalid HTTP response headers: %v", headers)
					}
					lifecycle.End("test complete")
				}
				var wantPosts int32
				if tc.fallback {
					wantPosts = 2
				}
				if handshakes.Load() != 2 || posts.Load() != wantPosts || len(exec.wsExec.sessions) != 0 {
					t.Fatalf(
						"upgrades=%d HTTP=%d sessions=%d", handshakes.Load(), posts.Load(), len(exec.wsExec.sessions),
					)
				}
			},
		)
	}
}

func TestCodexTransportCancellationAndHeaders(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := writeCodexRequest(ctx, nil, nil, nil, nil); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	resp := &http.Response{StatusCode: http.StatusServiceUnavailable}
	if canRetryCodexHTTP(ctx, core.Options{}, resp, statusErr{code: resp.StatusCode}, nil) {
		t.Fatal("cancelled request retried")
	}
	src := http.Header{
		"User-Agent": {"codex-tui/fixture"}, "X-Codex-Beta-Features": {"feature"},
		"X-Codex-Exclude": {"a", " b "}, "x-codex-exclude": {"c"}, "X-Codex-Exclude-Stream-Fields": {"x", "y"},
		"Authorization": {"not-forwarded"},
	}
	req := httptest.NewRequest(http.MethodPost, "/", nil)
	auth := runtimeCodexAuth("https://example.invalid")
	applyCodexHeaders(req, auth, "fixture", true, nil, src)
	ws := applyCodexWebsocketHeaders(t.Context(), nil, auth, "fixture", nil, false, src)
	for _, headers := range []http.Header{req.Header, ws} {
		if headers.Get("Authorization") != "Bearer fixture" || headers.Get("X-Codex-Beta-Features") != "feature" ||
			!slices.Equal(headers.Values("X-Codex-Exclude"), []string{"a", "b", "c"}) ||
			!slices.Equal(headers.Values("X-Codex-Exclude-Stream-Fields"), []string{"x", "y"}) {
			t.Fatal("wrong Codex feature headers")
		}
	}
}

func TestCodexQuotaErrorAndContinuationMetadata(t *testing.T) {
	const quota = `{"code":"subscription_sharing_usage_limit_exceeded","resets_in_seconds":19}`
	for _, event := range []string{
		`{"type":"error","code":"subscription_sharing_usage_limit_exceeded","resets_in_seconds":19}`,
		`{"type":"response.failed","response":{"error":` + quota + `}}`,
		`{"type":"error","body":{"error":` + quota + `}}`,
	} {
		err, failed := parseCodexEventError([]byte(event))
		billing, ok := errors.AsType[codexBillingQuotaError](err)
		if !failed || !ok || billing.StatusCode() != 429 ||
			billing.ExecutionDisposition().EffectScope != core.StateEffectScopeCredential ||
			billing.RetryAfter() == nil || *billing.RetryAfter() != 19*time.Second {
			t.Fatalf("quota classification: %v", err)
		}
	}
	conn := &websocket.Conn{}
	session := &codexWebsocketSession{responseStateConn: conn, terminalResponseIDs: make(map[string]codexEffortUpdate)}
	body := []byte(`{"model":"test","input":[{"type":"configuration_update","reasoning":{"effort":"high"}}]}`)
	reporter := &usageReporter{}
	update := session.continuationEffort(conn, body, reporter)
	terminal := []byte(`{"type":"response.completed","response":{"id":"parent"}}`)
	session.noteResponseEvent(conn, terminal)
	session.rememberEffort(conn, terminal, update)
	next := []byte(`{"model":"test","previous_response_id":"parent","reasoning":{"effort":"low"}}`)
	other := []byte(`{"model":"other","previous_response_id":"parent"}`)
	if session.continuationEffort(conn, next, reporter).effort != "high" || reporter.reasoningEffort != "high" ||
		session.continuationEffort(&websocket.Conn{}, next, reporter).effort != "" ||
		session.continuationEffort(conn, other, reporter).effort != "" ||
		session.continuationEffort(conn, []byte(`{"reasoning":{"effort":"low"}}`), reporter).effort != "" {
		t.Fatal("reasoning update escaped its parent connection or was lost")
	}
}
