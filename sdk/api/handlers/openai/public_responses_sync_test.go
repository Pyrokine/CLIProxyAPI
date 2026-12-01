package openai

import (
	"bytes"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/api/handlers"
	coreexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	sdkconfig "github.com/Pyrokine/CLIProxyAPI/v6/sdk/config"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/tidwall/gjson"
)

func TestPublicOpenAIRequestRoutesReturn413(t *testing.T) {
	gin.SetMode(gin.TestMode)
	base := handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, nil)
	api := NewAPIHandler(base)
	responses := NewResponsesAPIHandler(base)
	for path, endpoint := range map[string]gin.HandlerFunc{
		"/v1/chat/completions": api.ChatCompletions, "/v1/completions": api.Completions,
		"/v1/responses": responses.Responses, "/v1/responses/compact": responses.Compact,
		"/v1/images/generations": api.ImagesGenerations, "/v1/videos": api.VideosCreate,
		"/v1/xai/videos/generations": api.XAIVideosGenerations,
	} {
		t.Run(
			path, func(t *testing.T) {
				router := gin.New()
				router.POST(
					path, func(c *gin.Context) {
						c.Set(handlers.MaxRequestBodyBytesContextKey, int64(8))
						endpoint(c)
					},
				)
				rec := httptest.NewRecorder()
				router.ServeHTTP(
					rec, httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"model":"fixture"}`)),
				)
				if rec.Code != http.StatusRequestEntityTooLarge {
					t.Fatalf("status = %d, body = %s", rec.Code, rec.Body)
				}
			},
		)
	}
}

func TestPublicResponsesFragmentRecoveryPreservesSSEBoundaries(t *testing.T) {
	for _, image := range []bool{false, true} {
		var a *sseFrameAccumulator
		if image {
			a = newBoundedSSEFrameAccumulator(1024)
		} else {
			a = newResponsesSSEFrameAccumulator()
		}
		var frames [][]byte
		for _, chunk := range []string{
			"event: response.output_text.delta\ndata: {\"type\"", ": keepalive",
			`data: :"response.output_text.delta","delta":"`, `data: synthetic"}` + "\n\r", "\n",
		} {
			frames = append(frames, a.AddChunk([]byte(chunk))...)
		}
		if len(frames) != 1 || a.Err() != nil || !bytes.Contains(frames[0], []byte(": keepalive\n")) {
			t.Fatalf("image=%t, frames=%q, error=%v", image, frames, a.Err())
		}
		payload, _, valid := responsesSSEDataPayload(frames[0])
		if !valid || gjson.GetBytes(payload, "delta").String() != "synthetic" {
			t.Fatalf("image=%t recovered JSON=%q, valid=%t", image, payload, valid)
		}
	}
	a := newResponsesSSEFrameAccumulator()
	if frames := a.AddChunk([]byte("event: fixture\ndata:\n\n")); len(frames) != 1 || a.Err() != nil ||
		a.sawResponsesTerminal {
		t.Fatalf("empty frame=%q unexpected terminal=%t error=%v", frames, a.sawResponsesTerminal, a.Err())
	}
	malformed := newResponsesSSEFrameAccumulator()
	if frames := malformed.AddChunk(
		[]byte("event: response.completed\ndata: 42\n\n")); malformed.sawResponsesTerminal ||
		malformed.Err() == nil ||
		len(frames) != 0 {
		t.Fatalf("scalar data marked completion: %q, error=%v", frames, malformed.Err())
	}
	if frames := a.AddChunk(
		[]byte("event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\n" +
			"data: \"delta\":\"legitimate\"}\n\n"),
	); len(frames) != 1 || a.Err() != nil || !bytes.Contains(frames[0], []byte("\ndata: ")) {
		t.Fatalf("valid multiline changed: %q %v", frames, a.Err())
	}
}

func TestPublicResponsesDuplicateToolsAndReplayPreserveReferences(t *testing.T) {
	const current = ((`{"model":"fixture","previous_response_id":"resp_parent",` +
		`"input":[{"type":"function_call_output",`) +
		`"call_id":"call_2","output":"ok"},{"type":"function_call_output","call_id":"call_2","output":"ok"},{` +
		`"type":"function_call_output","call_id":"call_2","output":"other"},{"type":"message","id":"m",` +
		`"content":"same"},{"type":"message","id":"m","content":"same"}]}`)
	out := dedupeResponsesRequestToolItems([]byte(current))
	if got := gjson.GetBytes(out, "input").Array(); len(got) != 4 || got[0].Get("output").String() != "ok" ||
		got[1].Get("output").String() != "other" || gjson.GetBytes(
		out, "previous_response_id",
	).String() != "resp_parent" {
		t.Fatalf("duplicate request changed legitimate input: %s", out)
	}
	const clientHistory = (`{"input":[{"type":"message","id":"client","internal_chat_message_metadata_passthrough":{` +
		`"content_token_count":5}}]}`)
	const upstreamOutput = ((`[{"type":"function_call","id":"generated","call_id":"call_1",` +
		`"name":"fixture","arguments":"{}",`) +
		`"internal_chat_message_metadata_passthrough":{"content_token_count":5,"content_token_count":6,` +
		`"keep":9007199254740993},"internal_chat_message_metadata_passthrough":{"content_token_count":7}}]`)
	const appended = `[{"type":"function_call_output","call_id":"call_1","output":"ok"}]`
	merged, err := mergeResponsesWebsocketInput([]byte(clientHistory), []byte(upstreamOutput), appended)
	if err != nil {
		t.Fatal(err)
	}
	items := gjson.ParseBytes(merged).Array()
	if len(items) != 3 || !strings.Contains(items[0].Raw, `"content_token_count":5`) || strings.Contains(
		items[1].Raw, "token_count",
	) || !strings.Contains(items[1].Raw, `"keep":9007199254740993`) || items[2].Get("call_id").String() != "call_1" {
		t.Fatalf("unexpected merged history: %s", merged)
	}
	turn := newResponsesWebsocketToolCacheTurn("synthetic-turn")
	turn.recordResponse([]byte(`{"type":"response.completed","response":{"output":` + upstreamOutput + `}}`))
	if got := string(turn.calls["call_1"]); got == "" || strings.Contains(got, "token_count") || !strings.Contains(
		got, `"keep":9007199254740993`,
	) {
		t.Fatalf("unexpected cached tool: %s", got)
	}
}

func TestPublicWebsocketResponseFailedIsNotEOF(t *testing.T) {
	payload := []byte(
		(`{"type":"response.failed","headers":{"X-Private":"fixture-private"},"response":{` +
			`"id":"response_fixture","account_id":"fixture-account","status":"failed","error":{"status_code":400,` +
			`"code":"context_length_exceeded","message":"too long"}}}`),
	)
	frames, result, _ := runResponsesWebsocketForwardError(t, payload, nil)
	if len(frames) != 1 || result.errMsg == nil || result.errMsg.StatusCode != http.StatusBadRequest ||
		result.ackCount != 1 ||
		result.ackErr != nil {
		t.Fatalf("failed frame delivery=%q result=%+v", frames, result)
	}
	if !errors.Is(result.forward, websocket.ErrCloseSent) || gjson.GetBytes(
		frames[0], "response.error.code",
	).String() != "context_length_exceeded" ||
		bytes.Contains(frames[0], []byte("fixture-private")) || bytes.Contains(frames[0], []byte("fixture-account")) {
		t.Fatalf("failed frame = %q result=%+v", frames, result)
	}
}

type publicWebsocketDispositionFixture struct {
	disposition coreexecutor.ExecutionDisposition
}

func (e publicWebsocketDispositionFixture) Error() string { return "synthetic websocket rejection" }
func (e publicWebsocketDispositionFixture) ExecutionDisposition() coreexecutor.ExecutionDisposition {
	return e.disposition
}

func TestPublicWebsocketReplayRequiresUncommittedKnownRejection(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusTooManyRequests} {
		for _, tc := range []struct {
			phase   coreexecutor.DispatchPhase
			outcome coreexecutor.ExecutionOutcome
			retry   coreexecutor.RetryDirective
			want    bool
		}{
			{
				coreexecutor.DispatchPhaseNotSent, coreexecutor.ExecutionOutcomeRejectedBeforeProcessing,
				coreexecutor.RetryDirectiveNextAuth, true,
			},
			{
				coreexecutor.DispatchPhaseMaybeSent, coreexecutor.ExecutionOutcomeUnknown,
				coreexecutor.RetryDirectiveNextAuth, false,
			},
			{
				coreexecutor.DispatchPhaseDownstreamCommitted, coreexecutor.ExecutionOutcomeRejectedBeforeProcessing,
				coreexecutor.RetryDirectiveNextAuth, false,
			},
			{
				coreexecutor.DispatchPhaseNotSent, coreexecutor.ExecutionOutcomeRejectedBeforeProcessing,
				coreexecutor.RetryDirectiveNoRetry, false,
			},
		} {
			msg := &handlers.ErrorMessage{
				StatusCode: status, Error: publicWebsocketDispositionFixture{
					coreexecutor.ExecutionDisposition{
						DispatchPhase: tc.phase, Outcome: tc.outcome, RetryDirective: tc.retry,
					},
				},
			}
			if got := shouldReplayResponsesWebsocketPinnedAuthFailure(msg); got != tc.want {
				t.Errorf("status=%d disposition=%+v, replay=%t", status, tc, got)
			}
		}
		if shouldReplayResponsesWebsocketPinnedAuthFailure(
			&handlers.ErrorMessage{
				StatusCode: status, Error: errors.New("plain upstream status"),
			},
		) {
			t.Errorf("status %d alone authorized replay", status)
		}
	}
}

func TestPublicWebsocketNegotiatedCompressionRetainsDecodedLimit(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	h := NewResponsesAPIHandler(handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, nil))
	router.GET("/v1/responses", h.ResponsesWebsocket)
	server := httptest.NewServer(router)
	defer server.Close()
	dialer := websocket.Dialer{EnableCompression: true, HandshakeTimeout: 2 * time.Second}
	endpoint := "ws" + strings.TrimPrefix(server.URL, "http") + "/v1/responses"
	conn, resp, err := dialer.Dial(endpoint, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if !strings.Contains(resp.Header.Get("Sec-WebSocket-Extensions"), "permessage-deflate") {
		t.Fatalf("compression not negotiated: %v", resp.Header)
	}
	if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := conn.WriteMessage(websocket.TextMessage, bytes.Repeat([]byte{'x'}, wsMaxMessageBytes+1)); err != nil {
		t.Fatal(err)
	}
	_, _, err = conn.ReadMessage()
	if !websocket.IsCloseError(err, websocket.CloseMessageTooBig) {
		t.Fatalf("inflated message returned %v, want close 1009", err)
	}
}

func TestPublicResponsesEmptyMetadataCannotConsumeTerminal(t *testing.T) {
	for _, ending := range []string{
		"event: response.completed\ndata: {\"type\":\"response.completed\"}\n\n",
		"data: {\"type\":\"response.completed\"}\n\n",
		"id: synthetic\n: keepalive\ndata: {\"response\":{\"id\":\"fixture\"}}\nevent: response.completed\n\n",
	} {
		for split := 1; split < len(ending); split++ {
			a := newResponsesSSEFrameAccumulator()
			var frames [][]byte
			for _, part := range []string{"event: response.metadata\ndata:", ending[:split], ending[split:]} {
				frames = append(frames, a.AddChunk([]byte(part))...)
			}
			frames = append(frames, a.Finalize()...)
			if a.Err() != nil || len(frames) != 1 || bytes.Contains(frames[0], []byte("response.metadata")) {
				t.Fatalf("split=%d: frames=%q error=%v", split, frames, a.Err())
			}
		}
	}
}

func TestPublicChatWireFailureDoesNotWriteDone(t *testing.T) {
	h := NewAPIHandler(handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, nil))
	for _, legacy := range []bool{false, true} {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		data := make(chan coreexecutor.StreamChunk, 1)
		var ack, outcome error
		data <- coreexecutor.StreamChunk{Terminal: true, Acknowledge: func(err error) { ack = err }}
		close(data)
		var transform func([]byte) []byte
		if legacy {
			transform = convertChatCompletionsStreamChunkToCompletions
		}
		h.handleStreamResult(
			c, rec, func(err error) { outcome = err }, data, nil, transform, coreexecutor.StreamChunk{
				Payload: []byte(
					(`{"error":{"type":"invalid_request_error","code":"context_length_exceeded",` +
						`"message":"submission too long; access_token=synthetic-secret"},"status_code":400}`),
				),
			},
		)
		body := rec.Body.String()
		if ack == nil || outcome == nil || rec.Code != http.StatusBadRequest || strings.Count(
			body, "data:",
		) != 1 || !strings.Contains(body, "context_length_exceeded") || strings.Contains(
			body, "[DONE]",
		) || strings.Contains(body, "synthetic-secret") {
			t.Fatalf("legacy=%t status=%d ack=%v outcome=%v body=%s", legacy, rec.Code, ack, outcome, body)
		}
	}
}

func TestPublicWebsocketPingsWhileNoTurnIsActive(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	manager := handlers.NewBaseAPIHandlers(
		&sdkconfig.SDKConfig{Streaming: sdkconfig.StreamingConfig{KeepAliveSeconds: 1}}, nil,
	)
	h := NewResponsesAPIHandler(manager)
	handlerDone := make(chan struct{})
	router.GET(
		"/v1/responses", func(c *gin.Context) {
			defer close(handlerDone)
			h.ResponsesWebsocket(c)
		},
	)
	server := httptest.NewServer(router)
	defer server.Close()
	client, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/v1/responses", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close() }()
	if err := client.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	stopReading := errors.New("synthetic ping received")
	client.SetPingHandler(func(string) error { return stopReading })
	if _, _, err := client.ReadMessage(); !errors.Is(err, stopReading) {
		t.Fatalf("idle socket did not ping: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	if err := client.WriteControl(
		websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), deadline,
	); err != nil {
		t.Fatal(err)
	}
	select {
	case <-handlerDone:
	case <-time.After(time.Until(deadline)):
		t.Fatal("idle socket handler did not return after normal close")
	}
}

func TestPublicWebsocketLateFailureDoesNotSendSecondTerminal(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const completion = `{"type":"response.completed","response":{"id":"synthetic-complete","output":[]}}`
	lateFailure := errors.New("synthetic transport failure after completion")
	type outcome struct{ forward, completedAck, failureAck error }
	results := make(chan outcome, 1)
	server := httptest.NewServer(
		http.HandlerFunc(
			func(w http.ResponseWriter, req *http.Request) {
				conn, err := responsesWebsocketUpgrader.Upgrade(w, req, nil)
				if err != nil {
					results <- outcome{forward: err}
					return
				}
				defer func() { _ = conn.Close() }()
				c, _ := gin.CreateTestContext(httptest.NewRecorder())
				c.Request = req
				data := make(chan coreexecutor.StreamChunk, 1)
				errs := make(chan *handlers.ErrorMessage, 1)
				var got outcome
				data <- coreexecutor.StreamChunk{
					Payload: []byte(completion), Acknowledge: func(err error) {
						got.completedAck = err
						errs <- &handlers.ErrorMessage{
							StatusCode: http.StatusTooManyRequests, Error: lateFailure,
							Acknowledge: func(err error) { got.failureAck = err },
						}
						close(data)
					},
				}
				h := NewResponsesAPIHandler(handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, nil))
				_, _, _, _, got.forward = h.forwardResponsesWebsocket(
					c, newResponsesWebsocketWriter(conn), func(...any) {}, data, errs, nil, "late-fixture", "",
				)
				results <- got
			},
		),
	)
	defer server.Close()
	client, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close() }()
	if err := client.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	_, payload, err := client.ReadMessage()
	if err != nil || string(payload) != completion {
		t.Fatalf("first frame=%q error=%v", payload, err)
	}
	if _, payload, err := client.ReadMessage(); err == nil {
		t.Fatalf("unexpected second terminal: %s", payload)
	}
	select {
	case result := <-results:
		if result.completedAck != nil || !errors.Is(result.failureAck, lateFailure) || !errors.Is(
			result.forward, lateFailure,
		) {
			t.Fatalf("receipt state=%+v", result)
		}
	case <-time.After(time.Second):
		t.Fatal("forwarder did not return the late failure")
	}
}

func TestPublicWebsocketRejectsUntrustedErrorMetadata(t *testing.T) {
	upstream := errors.New(
		(`{"error":{"code":"invalid_value","message":"synthetic error","headers":{"X-Body":"body-private"},` +
			`"account_id":"account-private"}}`),
	)
	frames, result, _ := runResponsesWebsocketForwardError(
		t, nil, &handlers.ErrorMessage{
			StatusCode: http.StatusBadRequest, Error: upstream,
			Addon: http.Header{"X-Request-Id": {"synthetic-id"}, "Authorization": {"header-private"}},
		},
	)
	if len(frames) != 1 || result.errMsg == nil || !errors.Is(result.errMsg.Error, upstream) {
		t.Fatalf("frames=%q result=%+v", frames, result)
	}
	if got := string(frames[0]); strings.Contains(got, "-private") ||
		gjson.Get(got, "headers.X-Request-Id").String() != "synthetic-id" || gjson.Get(
		got, "error.code",
	).String() != "invalid_value" {
		t.Fatalf("public error frame contains unsafe metadata or lost diagnostics: %s", got)
	}
}
