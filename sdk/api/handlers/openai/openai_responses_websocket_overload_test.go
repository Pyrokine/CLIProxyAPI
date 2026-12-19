package openai

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/api/handlers"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	coreexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/tidwall/gjson"
)

type responsesOverloadError struct {
	status  int
	body    string
	headers http.Header
}

func (e *responsesOverloadError) Error() string        { return e.body }
func (e *responsesOverloadError) StatusCode() int      { return e.status }
func (e *responsesOverloadError) ResponseBody() []byte { return []byte(e.body) }
func (e *responsesOverloadError) Headers() http.Header { return e.headers.Clone() }

type responsesPoolRejection struct {
	*responsesOverloadError
}

func (*responsesPoolRejection) ExecutionDisposition() coreexecutor.ExecutionDisposition {
	return coreexecutor.ExecutionDisposition{
		DispatchPhase:  coreexecutor.DispatchPhaseMaybeSent,
		Outcome:        coreexecutor.ExecutionOutcomeRejectedBeforeProcessing,
		RetryDirective: coreexecutor.RetryDirectiveNextAuth, EffectScope: coreexecutor.StateEffectScopeExactModel,
	}
}

type responsesPoolReplayExecutor struct {
	websocketUpstreamDisconnectExecutor
	failure         error
	disconnectFirst bool
	calls           atomic.Int32
}

func (e *responsesPoolReplayExecutor) ExecuteStream(
	ctx context.Context,
	auth *coreauth.Auth,
	req coreexecutor.Request,
	opts coreexecutor.Options,
) (*coreexecutor.StreamResult, error) {
	if e.calls.Add(1) == 1 {
		return e.prewarmCaptureExecutor.ExecuteStream(ctx, auth, req, opts)
	}
	session, _ := opts.Metadata[coreexecutor.ExecutionSessionMetadataKey].(string)
	if e.disconnectFirst {
		e.TriggerDisconnect(session, e.failure)
		return nil, e.failure
	}
	chunks := make(chan coreexecutor.StreamChunk)
	go func() {
		defer close(chunks)
		select {
		case chunks <- coreexecutor.StreamChunk{Err: e.failure}:
		case <-ctx.Done():
			return
		}
		e.TriggerDisconnect(session, e.failure)
	}()
	return &coreexecutor.StreamResult{Chunks: chunks}, nil
}

func closeTestWebsocket(t *testing.T, conn *websocket.Conn) {
	t.Helper()
	if err := conn.Close(); err != nil && !isWebsocketConnectionClosedError(err) {
		t.Errorf("close websocket: %v", err)
	}
}

func TestResponsesWebsocketPinnedReplayUsesActualPoolForEitherErrorOrder(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, disconnectFirst := range []bool{false, true} {
		for _, scenario := range []struct {
			status  int
			healthy bool
		}{{503, true}, {503, false}, {401, true}} {
			t.Run(
				fmt.Sprintf(
					"disconnect-first=%t/status=%d/healthy=%t", disconnectFirst, scenario.status, scenario.healthy,
				), func(t *testing.T) {
					body := `{"error":{"code":"server_is_overloaded","message":"private upstream address"}}`
					if scenario.status == http.StatusUnauthorized {
						body = `{"error":{"code":"invalid_api_key","message":"synthetic unauthorized rejection"}}`
					}
					failure := &responsesPoolRejection{
						responsesOverloadError: &responsesOverloadError{
							status: scenario.status, body: body,
							headers: http.Header{"Retry-After": {"3"}, "Retry-After-Ms": {"3000"}},
						},
					}
					executor := &responsesPoolReplayExecutor{
						provider: "codex", subscribed: make(chan string, 4), closed: make(chan string, 1),
						failure: failure, disconnectFirst: disconnectFirst,
					}
					manager := coreauth.NewManager(nil, nil, nil)
					manager.RegisterExecutor(executor)
					const model = "delivery-websocket-pool-model"
					register := func(auth *coreauth.Auth) {
						t.Helper()
						if _, err := manager.Register(t.Context(), auth); err != nil {
							t.Fatal(err)
						}
						registry.GetGlobalRegistry().RegisterClient(
							auth.ID, auth.Provider, []*registry.ModelInfo{{ID: model}},
						)
						t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })
					}
					register(
						&coreauth.Auth{
							ID: t.Name() + "-failed", Provider: "codex", Status: coreauth.StatusActive,
							Attributes: map[string]string{"api_key": "synthetic-token", "websockets": "true"},
						},
					)
					handler := NewResponsesAPIHandler(handlers.NewBaseAPIHandlers(nil, manager))
					finished := make(chan struct{})
					server := httptest.NewServer(
						http.HandlerFunc(
							func(w http.ResponseWriter, r *http.Request) {
								c, _ := gin.CreateTestContext(w)
								c.Request = r
								handler.ResponsesWebsocket(c)
								close(finished)
							},
						),
					)
					defer server.Close()
					client, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
					if err != nil {
						t.Fatal(err)
					}
					defer closeTestWebsocket(t, client)
					if err := client.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
						t.Fatal(err)
					}
					if err := client.WriteMessage(
						websocket.TextMessage,
						[]byte(`{"type":"response.create","model":"delivery-websocket-pool-model",`+
							`"input":[{"role":"user","content":"hello"}]}`),
					); err != nil {
						t.Fatal(err)
					}
					_, first, err := client.ReadMessage()
					if err != nil || gjson.GetBytes(first, "type").String() != "response.completed" {
						t.Fatalf("first=%s err=%v", first, err)
					}
					alternative := &coreauth.Auth{
						ID: t.Name() + "-alternative", Provider: "codex", Status: coreauth.StatusActive,
						Attributes: map[string]string{"api_key": "synthetic-token", "websockets": "true"},
					}
					if !scenario.healthy {
						alternative.ModelStates = map[string]*coreauth.ModelState{
							model: {
								Unavailable: true, NextRetryAfter: time.Now().Add(9 * time.Second),
							},
						}
					}
					register(alternative)
					if err := client.WriteMessage(
						websocket.TextMessage,
						[]byte(`{"type":"response.create","previous_response_id":"generated-1",`+
							`"input":[{"role":"user","content":"continue"}]}`),
					); err != nil {
						t.Fatal(err)
					}
					_, payload, err := client.ReadMessage()
					wantClose := websocket.CloseServiceRestart
					if !scenario.healthy {
						if err != nil || gjson.GetBytes(
							payload, "error.code",
						).String() != "server_is_overloaded" || gjson.GetBytes(
							payload, "headers.Retry-After",
						).String() != "3" || gjson.GetBytes(
							payload, "headers.Retry-After-Ms",
						).Exists() || strings.Contains(string(payload), "private upstream") {
							t.Fatalf("overload frame=%s error=%v", payload, err)
						}
						_, _, err = client.ReadMessage()
						wantClose = websocket.CloseTryAgainLater
					}
					var closed *websocket.CloseError
					if !errors.As(err, &closed) || closed.Code != wantClose {
						t.Fatalf("payload=%s close=%v want=%d", payload, err, wantClose)
					}
					select {
					case <-finished:
					case <-time.After(time.Second):
						t.Fatal("websocket handler retained close ownership")
					}
					if executor.calls.Load() != 2 {
						t.Fatalf("executor calls=%d", executor.calls.Load())
					}
				},
			)
		}
	}
}

func TestResponsesWebsocketOverloadClosesAfterSanitizedError(t *testing.T) {
	for _, test := range []struct {
		name, body string
		headers    http.Header
	}{
		{
			"structured",
			`{"error":{"type":"service_unavailable_error","code":"server_is_overloaded",` +
				`"message":"https://private.example.invalid/secret","request_id":"previous-caller",` +
				`"param":"private-param"}}`,
			nil,
		},
		{"header only", `upstream unavailable`, http.Header{"Retry-After": {"4"}}},
		{
			"body header only",
			`{"headers":{"Retry-After":"5","Retry-After-Ms":"5000","Authorization":"Bearer synthetic-secret"}}`, nil,
		},
	} {
		t.Run(
			test.name, func(t *testing.T) {
				failure := &responsesOverloadError{
					status: http.StatusBadGateway, body: test.body, headers: test.headers,
				}
				frames, result, readErr := runResponsesWebsocketForwardError(
					t, nil, &handlers.ErrorMessage{StatusCode: http.StatusBadGateway, Error: failure},
				)
				var closed *websocket.CloseError
				if len(frames) != 1 || !errors.As(
					readErr, &closed,
				) || closed.Code != websocket.CloseTryAgainLater || !errors.Is(result.forward, websocket.ErrCloseSent) {
					t.Fatalf("frames=%q result=%+v close=%v", frames, result, readErr)
				}
				if gjson.GetBytes(frames[0], "status").Int() != 502 || gjson.GetBytes(
					frames[0], "error.code",
				).String() != "server_is_overloaded" {
					t.Fatalf("error=%s", frames[0])
				}
				for _, secret := range []string{
					"previous-caller", "private-param", "private.example.invalid", "synthetic-secret",
				} {
					if strings.Contains(string(frames[0]), secret) || strings.Contains(closed.Text, secret) {
						t.Fatalf("private detail %q exposed: %s / %s", secret, frames[0], closed.Text)
					}
				}
				if test.name == "header only" && gjson.GetBytes(frames[0], "headers.Retry-After").String() != "4" {
					t.Fatalf("wait missing: %s", frames[0])
				}
				if test.name == "body header only" && gjson.GetBytes(frames[0], "headers.Retry-After").String() != "5" {
					t.Fatalf("body wait missing: %s", frames[0])
				}
			},
		)
	}
}

func TestResponsesWebsocketTrustedRetryHeadersReplaceBothUpstreamUnits(t *testing.T) {
	failure := coreauth.NewHomeConcurrencyBusyError("synthetic busy", 1500*time.Millisecond)
	payload, err := buildResponsesWebsocketErrorPayload(
		&handlers.ErrorMessage{
			StatusCode: 429, Error: failure, Addon: http.Header{"Retry-After": {"999"}, "Retry-After-Ms": {"999000"}},
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if gjson.GetBytes(payload, "headers.Retry-After").String() != "2" || gjson.GetBytes(
		payload, "headers.Retry-After-Ms",
	).Exists() {
		t.Fatalf("headers=%s", payload)
	}
}

type responsesBlockedPingListener struct {
	net.Listener
	started chan struct{}
}

func (l *responsesBlockedPingListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &responsesBlockedPingConn{Conn: conn, started: l.started, release: make(chan struct{})}, nil
}

type responsesBlockedPingConn struct {
	net.Conn
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (c *responsesBlockedPingConn) Write(payload []byte) (int, error) {
	n, err := c.Conn.Write(payload)
	if err == nil && len(payload) > 0 && payload[0] == 0x80|websocket.PingMessage {
		close(c.started)
		<-c.release
	}
	return n, err
}

func (c *responsesBlockedPingConn) SetWriteDeadline(deadline time.Time) error {
	err := c.Conn.SetWriteDeadline(deadline)
	if !deadline.IsZero() && !deadline.After(time.Now()) {
		c.once.Do(func() { close(c.release) })
	}
	return err
}

func (c *responsesBlockedPingConn) Close() error {
	c.once.Do(func() { close(c.release) })
	return c.Conn.Close()
}

func TestResponsesWebsocketOverloadInterruptsBlockedPing(t *testing.T) {
	started := make(chan struct{})
	result := make(chan error, 1)
	server := httptest.NewUnstartedServer(
		http.HandlerFunc(
			func(w http.ResponseWriter, r *http.Request) {
				conn, err := responsesWebsocketUpgrader.Upgrade(w, r, nil)
				if err != nil {
					result <- err
					return
				}
				defer closeTestWebsocket(t, conn)
				writer := newResponsesWebsocketWriter(conn)
				writer.writeTimeout = time.Second
				pingDone := make(chan error, 1)
				go func() { pingDone <- writer.writePing() }()
				select {
				case <-started:
				case <-time.After(time.Second):
					result <- errors.New("ping did not start")
					return
				}
				wrote, err := writer.closeWithPayloadAndCloseFrame(
					[]byte(`{"type":"error","error":{"code":"server_is_overloaded"}}`), websocket.CloseTryAgainLater,
					"upstream overloaded",
				)
				if !wrote {
					err = errors.Join(err, errors.New("overload terminal was not written"))
				}
				writer.waitForClose()
				result <- errors.Join(err, <-pingDone)
			},
		),
	)
	server.Listener = &responsesBlockedPingListener{Listener: server.Listener, started: started}
	server.Start()
	defer server.Close()
	client, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer closeTestWebsocket(t, client)
	if err := client.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	_, payload, err := client.ReadMessage()
	if err != nil || gjson.GetBytes(payload, "error.code").String() != "server_is_overloaded" {
		t.Fatalf("terminal=%s error=%v", payload, err)
	}
	_, _, err = client.ReadMessage()
	var closed *websocket.CloseError
	if !errors.As(err, &closed) || closed.Code != websocket.CloseTryAgainLater {
		t.Fatalf("close=%v", err)
	}
	if err := <-result; err != nil {
		t.Fatal(err)
	}
}

func TestResponsesWebsocketOverloadTerminalWaitsForDataWriter(t *testing.T) {
	result := make(chan error, 1)
	server := httptest.NewServer(
		http.HandlerFunc(
			func(w http.ResponseWriter, r *http.Request) {
				conn, err := responsesWebsocketUpgrader.Upgrade(w, r, nil)
				if err != nil {
					result <- err
					return
				}
				writer := newResponsesWebsocketWriter(conn)
				writer.writeTimeout = time.Second
				writer.writeMu.Lock()
				closed := make(chan error, 1)
				go func() {
					_, err := writer.closeWithPayloadAndCloseFrame(
						[]byte(`{"type":"error","error":{"code":"server_is_overloaded"}}`),
						websocket.CloseTryAgainLater, "upstream overloaded",
					)
					closed <- err
				}()
				select {
				case err := <-closed:
					writer.writeMu.Unlock()
					result <- errors.Join(errors.New("terminal overtook active data writer"), err)
					return
				case <-time.After(10 * time.Millisecond):
				}
				if owned, err := writer.closeWithoutError(); owned || err != nil {
					writer.writeMu.Unlock()
					result <- errors.New("cleanup replaced the terminal close owner")
					return
				}
				select {
				case <-writer.closeDone:
					writer.writeMu.Unlock()
					result <- errors.New("terminal owner completed before writing")
					return
				default:
				}
				err = writer.writeMessageLocked(
					websocket.TextMessage, []byte(`{"type":"response.output_text.delta","delta":"first"}`),
				)
				writer.writeMu.Unlock()
				err = errors.Join(err, <-closed)
				writer.waitForClose()
				result <- err
			},
		),
	)
	defer server.Close()
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer closeTestWebsocket(t, conn)
	if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"response.output_text.delta", "error"} {
		_, payload, err := conn.ReadMessage()
		if err != nil || gjson.GetBytes(payload, "type").String() != kind {
			t.Fatalf("payload=%s error=%v", payload, err)
		}
	}
	_, _, err = conn.ReadMessage()
	var closed *websocket.CloseError
	if !errors.As(err, &closed) || closed.Code != websocket.CloseTryAgainLater {
		t.Fatalf("close=%v", err)
	}
	if err := <-result; err != nil {
		t.Fatal(err)
	}
}

func TestResponsesWebsocketDisconnectUsesForwardErrorDecision(t *testing.T) {
	result := make(chan error, 1)
	server := httptest.NewServer(
		http.HandlerFunc(
			func(w http.ResponseWriter, r *http.Request) {
				conn, err := responsesWebsocketUpgrader.Upgrade(w, r, nil)
				if err != nil {
					result <- err
					return
				}
				defer closeTestWebsocket(t, conn)
				c, _ := gin.CreateTestContext(httptest.NewRecorder())
				c.Request = r
				disconnected := make(chan responsesWebsocketDisconnect, 1)
				disconnected <- responsesWebsocketDisconnect{
					err: &responsesOverloadError{
						status: 503, body: `{"error":{"code":"server_is_overloaded"}}`,
					},
				}
				handler := NewResponsesAPIHandler(handlers.NewBaseAPIHandlers(nil, nil))
				_, _, _, message, err := handler.forwardResponsesWebsocket(
					c, newResponsesWebsocketWriter(conn), func(...any) {}, nil, nil, nil, "test", "",
					responsesWebsocketForwardOptions{upstreamErrors: disconnected},
				)
				if message == nil || !errors.Is(err, websocket.ErrCloseSent) {
					result <- errors.New("disconnect did not use forward failure")
					return
				}
				result <- nil
			},
		),
	)
	defer server.Close()
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer closeTestWebsocket(t, conn)
	if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := conn.ReadMessage(); err != nil {
		t.Fatal(err)
	}
	_, _, err = conn.ReadMessage()
	var closed *websocket.CloseError
	if !errors.As(err, &closed) || closed.Code != 1013 {
		t.Fatalf("close=%v", err)
	}
	if err := <-result; err != nil {
		t.Fatal(err)
	}
}
