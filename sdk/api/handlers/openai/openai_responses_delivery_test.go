package openai

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	runtimeexecutor "github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/api/handlers"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	coreexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	sdkconfig "github.com/Pyrokine/CLIProxyAPI/v6/sdk/config"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/tidwall/gjson"
)

const responsesNumberedMetadata = `data: {"type":"response.metadata","sequence_number":1}` + "\n\n" +
	`data: {"type":"codex.rate_limits","sequence_number":2}` + "\n\n" +
	`data: {"type":"response.subscription_usage"}` + "\n\n" +
	`data: {"type":"responsesapi.timing","sequence_number":1.5}` + "\n\n"

const responsesFilteredTurn = `data: {"type":"response.created","sequence_number":0}` + "\n\n" +
	responsesNumberedMetadata +
	`data: {"type":"response.output_item.done","sequence_number":3,"output_index":0,` +
	`"item":{"id":"progress","type":"message","phase":"commentary"}}` + "\n\n" +
	`data: {"type":"response.completed","sequence_number":4,"response":{"id":"r","output":[]}}` + "\n\n"

const responsesFilteredRefusal = responsesNumberedMetadata +
	`data: {"type":"response.incomplete","sequence_number":3,"response":{"id":"r","status":"incomplete",` +
	`"incomplete_details":{"reason":"content_filter"},` +
	`"error":{"code":"policy","message":"Declined: Bearer fixture-value"},` +
	`"usage":{"total_tokens":7},"output":[{"type":"message","content":[{"text":"partial"}]}]}}` + "\n\n"

func TestResponsesSSEHeaderFollowsPayload(t *testing.T) {
	for _, header := range []string{
		"response.completed", "response.done", "response.failed",
		"response.error", "response.incomplete", "error",
	} {
		a := newResponsesSSEFrameAccumulator()
		var frames [][]byte
		for _, chunk := range []string{
			"event: " + header + "\r\nid: 19\r\n: keep-alive\r\ndata: {\"type\":\"response.output_item.",
			`done","output_index":0,"item":{"type":"message","id":"original"}}` + "\r\n\r\n",
			"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"output\":[]}}\n\n",
			"data: {\"type\":\"response.completed\"}\n\n",
		} {
			frames = append(frames, a.AddChunk([]byte(chunk))...)
		}
		frames = append(frames, a.Finalize()...)
		if a.Err() != nil || a.failure != nil || len(frames) != 2 ||
			responsesSSEEventName(frames[0]) != "response.output_item.done" ||
			!bytes.Contains(frames[0], []byte("id: 19")) ||
			!bytes.Contains(frames[0], []byte(": keep-alive")) {
			t.Fatalf("header=%s frames=%q err=%v failure=%v", header, frames, a.Err(), a.failure)
		}
		payload, _, _ := responsesSSEDataPayload(frames[1])
		if gjson.GetBytes(payload, "response.output.0.id").Str != "original" {
			t.Fatalf("lost output item after %s: %q", header, frames)
		}
	}
}

func TestResponsesSSEPrivateSequenceAndTerminal(t *testing.T) {
	for _, codex := range []bool{false, true} {
		a := newResponsesSSEFrameAccumulator()
		a.isCodexClient = codex
		frames := a.AddChunk([]byte(responsesNumberedMetadata + responsesFilteredTurn))
		frames = append(frames, a.Finalize()...)
		count := 3
		if codex {
			count = 4
			frames = frames[1:] // metadata preceding the new response
		}
		if len(frames) != count || a.Err() != nil {
			t.Fatalf("codex=%v frames=%q error=%v", codex, frames, a.Err())
		}
		for index, frame := range frames {
			payload, _, valid := responsesSSEDataPayload(frame)
			if !valid || gjson.GetBytes(payload, "sequence_number").Int() != int64(index) {
				t.Fatalf("index=%d frame=%q", index, frame)
			}
			if index == count-1 && gjson.GetBytes(payload, "response.output.0.phase").Str != "commentary" {
				t.Fatalf("missing progress item: %s", payload)
			}
		}
	}
	for _, seq := range []string{`"1"`, `-1`, `1.0`, `2e1`, `9223372036854775808`, `null`} {
		a := newResponsesSSEFrameAccumulator()
		frames := a.AddChunk(
			[]byte(`data: {"type":"response.metadata","sequence_number":` + seq + "}\n\n" +
				`data: {"type":"response.done","sequence_number":9007199254740993}` + "\n\n"),
		)
		if len(frames) != 1 || !bytes.Contains(frames[0], []byte("9007199254740993")) {
			t.Fatalf("invalid private sequence %s changed public event: %q", seq, frames)
		}
	}
}

func checkResponsesRefusal(t *testing.T, payload []byte) {
	t.Helper()
	data := gjson.ParseBytes(payload)
	if data.Get("type").Str != "response.incomplete" || data.Get("response.error.code").Str != "policy" ||
		data.Get(
			"response.error.message",
		).Str != "Declined: Bearer [REDACTED]" || data.Get("sequence_number").Int() != 1 ||
		data.Get("response.usage.total_tokens").
			Int() !=
			7 || data.Get("response.output.0.content.0.text").Str != "partial" {
		t.Fatalf("refusal lost content or exposed extra details: %s", payload)
	}
}

func TestResponsesSSERefusalAndExplicitFailure(t *testing.T) {
	a := newResponsesSSEFrameAccumulator()
	frames := a.AddChunk([]byte(responsesFilteredRefusal))
	if len(frames) != 1 || a.failure != nil || !a.sawResponsesTerminal {
		t.Fatalf("refusal marked as protocol failure: %q %v", frames, a.failure)
	}
	payload, _, _ := responsesSSEDataPayload(frames[0])
	checkResponsesRefusal(t, payload)
	for _, failure := range []string{
		"event: error\n" + strings.TrimPrefix(responsesFilteredRefusal, responsesNumberedMetadata),
		strings.Replace(responsesFilteredRefusal, "content_filter", "max_output_tokens", 1),
		strings.Replace(responsesFilteredRefusal, `"response":`, `"error":{"message":"failed"},"response":`, 1),
		"event: response.failed\ndata: {\"type\":\"rate_limit_error\",\"message\":\"limited\"}\n\n",
	} {
		a := newResponsesSSEFrameAccumulator()
		frames := a.AddChunk([]byte(failure + `data: {"type":"response.completed"}` + "\n\n"))
		if len(frames) != 1 || a.failure == nil || isResponsesTerminalSSEFrame(frames[0]) ||
			bytes.Contains(frames[0], []byte("fixture-value")) {
			t.Fatalf("did not honor explicit failure: frames=%q failure=%v", frames, a.failure)
		}
	}
}

func TestResponsesClaudeRefusalDelivery(t *testing.T) {
	const model = "claude-fixture-refusal"
	const wire = `data: {"type":"message_start","message":{"id":"msg_1","model":"` + model +
		`","usage":{"input_tokens":4}}}

data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"partial"}}

data: {"type":"content_block_stop","index":0}

data: {"type":"message_delta","delta":{"stop_reason":"refusal","stop_details":{"type":"refusal",` +
		`"category":"policy","explanation":"Declined: Bearer fixture-value","internal":"not-public"}},` +
		`"usage":{"output_tokens":3}}

data: {"type":"message_stop"}

`
	for _, stream := range []bool{false, true} {
		t.Run(
			fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
				manager := coreauth.NewManager(nil, nil, nil)
				calls := 0
				manager.RegisterExecutor(
					&mediaTransportExecutor{
						ProviderExecutor: runtimeexecutor.NewClaudeExecutor(&config.Config{}),
						transport: mediaRegressionTransport(
							func(req *http.Request) (*http.Response, error) {
								calls++
								return &http.Response{
									Request: req, StatusCode: http.StatusOK,
									Header: http.Header{
										"Content-Type": {"text/event-stream"},
									}, Body: io.NopCloser(strings.NewReader(wire)),
								}, nil
							},
						),
					},
				)
				auth := &coreauth.Auth{
					ID: t.Name(), Provider: "claude", Status: coreauth.StatusActive,
					Attributes: map[string]string{"api_key": "synthetic-key", "base_url": "https://example.test"},
				}
				if _, err := manager.Register(t.Context(), auth); err != nil {
					t.Fatal(err)
				}
				registry.GetGlobalRegistry().RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: model}})
				t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })
				h := NewResponsesAPIHandler(handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager))
				recorder := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(recorder)
				request := fmt.Sprintf(`{"model":"%s","input":"fixture","stream":%t}`, model, stream)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(request))
				h.Responses(c)
				body := recorder.Body.String()
				if recorder.Code != http.StatusOK || calls != 1 || strings.Contains(body, "fixture-value") ||
					strings.Contains(body, "not-public") {
					t.Fatalf("status=%d calls=%d body=%s", recorder.Code, calls, body)
				}
				response := gjson.Parse(body)
				if stream {
					terminals := 0
					for line := range strings.SplitSeq(body, "\n") {
						if raw, ok := strings.CutPrefix(line, "data:"); ok {
							switch gjson.Get(raw, "type").Str {
							case "response.incomplete":
								terminals++
								response = gjson.Get(raw, "response")
							case "response.completed", "response.done", "response.failed", "error":
								t.Fatalf("unexpected terminal: %s", line)
							}
						}
					}
					if terminals != 1 {
						t.Fatalf("expected a single refusal: %s", body)
					}
				}
				if response.Get("status").Str != "incomplete" ||
					response.Get("incomplete_details.reason").Str != "content_filter" ||
					response.Get("error.code").Str != "policy" ||
					response.Get("error.message").Str != "Declined: Bearer [REDACTED]" ||
					response.Get("output.0.content.0.text").Str != "partial" ||
					response.Get("usage.total_tokens").Int() != 7 {
					t.Fatalf("refusal not preserved: %s", body)
				}
			},
		)
	}
}

func TestResponsesFilteredTransportError(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusBadGateway} {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		h := NewResponsesAPIHandler(handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, nil))
		failure := errors.New(`{"sequence_number":3,"error":{"code":"server_error","message":"upstream feedback"}}`)
		errs := make(chan *handlers.ErrorMessage, 1)
		errs <- &handlers.ErrorMessage{StatusCode: status, Error: failure}
		close(errs)
		h.forwardResponsesStreamChunks(
			c, c.Writer, func(error) {}, nil, nil, errs,
			coreexecutor.StreamChunk{Payload: []byte(responsesNumberedMetadata)},
		)
		payload, _, _ := responsesSSEDataPayload(recorder.Body.Bytes())
		if gjson.GetBytes(payload, "type").Str != "error" || gjson.GetBytes(payload, "sequence_number").Raw != "1" ||
			bytes.Contains(payload, []byte("upstream feedback")) != (status == http.StatusBadRequest) {
			t.Fatalf("incorrect transport error for %d: %s", status, recorder.Body.String())
		}
	}
}

type responsesPipeWriter struct {
	*httptest.ResponseRecorder
	conn   net.Conn
	reader *bufio.Reader
}

func (w responsesPipeWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return w.conn, bufio.NewReadWriter(w.reader, bufio.NewWriter(w.conn)), nil
}

func responsesTestPipe(t *testing.T, serve http.Handler) *websocket.Conn {
	t.Helper()
	peer, client := net.Pipe()
	done := make(chan error, 1)
	go func() {
		reader := bufio.NewReader(peer)
		req, err := http.ReadRequest(reader)
		if err == nil {
			serve.ServeHTTP(responsesPipeWriter{httptest.NewRecorder(), peer, reader}, req)
		}
		done <- errors.Join(err, peer.Close())
	}()
	t.Cleanup(
		func() {
			_ = client.Close()
			select {
			case err := <-done:
				if err != nil {
					t.Error(err)
				}
			case <-time.After(3 * time.Second):
				t.Error("pipe did not close")
			}
		},
	)
	dialer := websocket.Dialer{
		NetDialContext:   func(context.Context, string, string) (net.Conn, error) { return client, nil },
		HandshakeTimeout: 2 * time.Second,
	}
	conn, _, err := dialer.DialContext(t.Context(), "ws://example.test/v1/responses", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.SetDeadline(time.Now().Add(4 * time.Second)); err != nil {
		t.Fatal(err)
	}
	return conn
}

func TestResponsesWebsocketPublicSequence(t *testing.T) {
	for _, test := range []struct {
		name, stream string
		count        int
	}{
		{"completed", responsesNumberedMetadata + responsesFilteredTurn, 3},
		{
			"header", "event: response.metadata\ndata: {\"sequence_number\":0}\n\n" +
				"event: codex.rate_limits\ndata: {\"type\":\"response.output_text.delta\",\"sequence_number\":1}\n\n" +
				"event: response.done\ndata: {\"sequence_number\":2,\"response\":{\"id\":\"r\"}}\n\n", 1,
		},
		{"refusal", responsesFilteredRefusal, 1},
		{
			"unsuccessful", `{"type":"response.completed","response":{"status":"failed","error":{"message":"failed"}}}`,
			1,
		},
		{
			"explicit error", responsesNumberedMetadata + "event: error\n" +
				strings.TrimPrefix(responsesFilteredRefusal, responsesNumberedMetadata), 1,
		},
		{
			"failure",
			responsesNumberedMetadata + `data: {"type":"error","status":400,"sequence_number":3,` +
				`"error":{"code":"invalid_value","message":"failed"}}` + "\n\n",
			1,
		},
	} {
		t.Run(
			test.name, func(t *testing.T) {
				conn := responsesTestPipe(
					t, http.HandlerFunc(
						func(w http.ResponseWriter, req *http.Request) {
							ws, err := responsesWebsocketUpgrader.Upgrade(w, req, nil)
							if err != nil {
								t.Error(err)
								return
							}
							defer closeTestWebsocket(t, ws)
							c, _ := gin.CreateTestContext(httptest.NewRecorder())
							c.Request = req
							h := NewResponsesAPIHandler(handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, nil))
							data := make(chan coreexecutor.StreamChunk, 2)
							stream := test.stream
							if test.name == "header" {
								header, rest, _ := strings.Cut(stream, "\n")
								data <- coreexecutor.StreamChunk{Payload: []byte(header + "\n")}
								stream = rest
							}
							var acknowledged int
							var ackErr error
							data <- coreexecutor.StreamChunk{
								Payload: []byte(stream), Terminal: true, Acknowledge: func(err error) {
									acknowledged++
									ackErr = err
								},
							}
							close(data)
							timeline := newWebsocketTimelineRecorder(c)
							_, _, _, _, forwardErr := h.forwardResponsesWebsocket(
								c,
								newResponsesWebsocketWriter(ws),
								func(...any) {},
								data,
								nil,
								timeline,
								"test",
								"",
							)
							if log := timeline.String(); !strings.Contains(log, "websocket.response") ||
								strings.Contains(log, "fixture-value") {
								t.Error("websocket timeline missing the response or retaining raw refusal details")
							}
							wantAckError := test.name == "unsuccessful" || test.name == "refusal"
							if acknowledged != 1 || (ackErr != nil) != wantAckError {
								t.Errorf("terminal acknowledgements=%d error=%v", acknowledged, ackErr)
							}
							if forwardErr != nil && !errors.Is(forwardErr, websocket.ErrCloseSent) {
								t.Error(forwardErr)
							}
						},
					),
				)
				for index := 0; index < test.count; index++ {
					_, payload, err := conn.ReadMessage()
					if err != nil {
						t.Fatal(err)
					}
					if test.name == "refusal" {
						checkResponsesRefusal(t, payload)
					} else if test.name == "failure" || test.name == "explicit error" {
						if gjson.GetBytes(payload, "sequence_number").Raw != "1" ||
							gjson.GetBytes(payload, "type").Str != "error" {
							t.Errorf("failure=%s", payload)
						}
					} else if gjson.GetBytes(payload, "sequence_number").Int() != int64(index) ||
						test.name == "header" && gjson.GetBytes(payload, "type").Str != "response.done" ||
						index == 2 && gjson.GetBytes(payload, "response.output.0.phase").Str != "commentary" {
						t.Fatalf("public event %d = %s", index, payload)
					}
				}
			},
		)
	}
}

func TestResponsesWebsocketPrewarmSwitchesToLocalRoute(t *testing.T) {
	t.Run("new", func(t *testing.T) { testResponsesPrewarmFallback(t, false) })
	t.Run("continuation", func(t *testing.T) { testResponsesPrewarmFallback(t, true) })
}

func testResponsesPrewarmFallback(t *testing.T, continuation bool) {
	const model = "fixture-prewarm-stream"
	native := &websocketUpstreamDisconnectExecutor{
		provider:   "codex",
		subscribed: make(chan string, 2),
		closed:     make(chan string, 2),
	}
	other := &prewarmCaptureExecutor{}
	manager := coreauth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(native)
	manager.RegisterExecutor(other)
	register := func(provider string) {
		auth := &coreauth.Auth{ID: t.Name() + provider, Provider: provider, Status: coreauth.StatusActive}
		if provider == "codex" {
			auth.Attributes = map[string]string{"websockets": "true"}
		}
		if _, err := manager.Register(t.Context(), auth); err != nil {
			t.Fatal(err)
		}
		registry.GetGlobalRegistry().RegisterClient(auth.ID, provider, []*registry.ModelInfo{{ID: model}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })
	}
	register(native.Identifier())
	h := NewResponsesAPIHandler(handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager))
	router := gin.New()
	router.GET("/v1/responses", h.ResponsesWebsocket)
	conn := responsesTestPipe(t, router)
	send := func(request string) {
		t.Helper()
		if err := conn.WriteMessage(websocket.TextMessage, []byte(request)); err != nil {
			t.Fatal(err)
		}
	}
	read := func(kind string) gjson.Result {
		t.Helper()
		_, payload, err := conn.ReadMessage()
		if err != nil || gjson.GetBytes(payload, "type").Str != kind {
			t.Fatalf("expected %s: %s %v", kind, payload, err)
		}
		return gjson.ParseBytes(payload)
	}
	send(
		`{"type":"response.create","model":"` + model + `","generate":false,"input":[{"type":"message","id":"first"}]}`,
	)
	read("response.completed")
	previous := ""
	wantNative := 1
	wantInput := `["warm","next"]`
	if continuation {
		send(
			`{"type":"response.create","previous_response_id":"generated-1",` +
				`"input":[{"type":"message","id":"second"}]}`,
		)
		read("response.completed")
		previous = `"previous_response_id":"generated-2",`
		wantNative = 2
		wantInput = `["first","output-1","second","output-2","warm","next"]`
	}
	register(other.Identifier())
	send(`{"type":"response.create","previous_response_id":"unknown","generate":false,"input":[]}`)
	if failure := read("error"); failure.Get("error.code").Str != "previous_response_not_found" {
		t.Fatalf("unknown warm-up parent: %s", failure.Raw)
	}
	send(`{"type":"response.create",` + previous + `"generate":false,"input":[{"type":"message","id":"warm"}]}`)
	warm := read("response.created")
	read("response.done")
	if warm.Get("response.model").Str != model || !strings.HasPrefix(warm.Get("response.id").Str, "resp_prewarm_") {
		t.Fatal(warm.Raw)
	}
	nextSession := func(notice <-chan string) string {
		t.Helper()
		select {
		case id := <-notice:
			return id
		case <-time.After(time.Second):
			t.Fatal("missing native session notification")
			return ""
		}
	}
	session := nextSession(native.subscribed)
	if session == "" || nextSession(native.closed) != session || nextSession(native.subscribed) != session {
		t.Fatal("native disconnect subscription not renewed for the same session")
	}
	registry.GetGlobalRegistry().UnregisterClient(t.Name() + native.Identifier())
	send(
		`{"type":"response.create","previous_response_id":"` + warm.Get(
			"response.id",
		).Str + `","input":[{"type":"message","id":"next"}]}`,
	)
	read("response.completed")
	native.prewarmCaptureExecutor.mu.Lock()
	defer native.prewarmCaptureExecutor.mu.Unlock()
	other.mu.Lock()
	defer other.mu.Unlock()
	if len(native.payloads) != wantNative || gjson.GetBytes(native.payloads[0], "generate").Type != gjson.False ||
		len(other.payloads) != 1 {
		t.Fatalf("unexpected execution count: native=%q fallback=%q", native.payloads, other.payloads)
	}
	forwarded := gjson.ParseBytes(other.payloads[0])
	if forwarded.Get("generate").Exists() || forwarded.Get("previous_response_id").Exists() ||
		forwarded.Get("input.#.id").Raw != wantInput {
		t.Fatalf("prewarm was not replayed once: %s", forwarded.Raw)
	}
}
