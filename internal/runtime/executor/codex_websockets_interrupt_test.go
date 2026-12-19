package executor

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	"github.com/gorilla/websocket"
)

func TestCodexWebsocketNilCredentialRejectsCompactBeforeDial(t *testing.T) {
	executor := newCodexWebsocketsExecutor(&config.Config{})
	_, err := executor.ExecuteStream(
		t.Context(), nil, cliproxyexecutor.Request{}, cliproxyexecutor.Options{Alt: "responses/compact"},
	)
	if statusErrCode(err) != http.StatusBadRequest {
		t.Fatalf("compact stream error = %v", err)
	}
}

func TestCodexInterruptIdlessFailureEndsOnlyCurrentResponse(t *testing.T) {
	conn := &websocket.Conn{}
	sess := &codexWebsocketSession{responseStateConn: conn, terminalResponseIDs: make(map[string]codexEffortUpdate)}
	read := make(chan codexWebsocketRead)
	sess.setActive(conn, read)
	defer sess.clearActive(conn, read)
	sess.noteResponseEvent(conn, []byte(`{"type":"response.created","response":{"id":"active"}}`))
	sess.noteResponseEvent(conn, []byte(`{"type":"error","response_id":"other"}`))
	if sess.activeResponseID != "active" {
		t.Fatal("an unrelated failure ended the active response")
	}
	sess.noteResponseEvent(conn, []byte(`{"type":"response.failed"}`))
	if _, done := sess.terminalResponseIDs["active"]; !done || sess.activeResponseID != "" {
		t.Fatal("an idless terminal failure did not end the active response")
	}
}

func TestCodexInterruptPreservesFrameAndIgnoresTerminalTurn(t *testing.T) {
	upstreamFrames := make(chan [][]byte, 1)
	publishFirst := make(chan struct{}, 1)
	publishSecond := make(chan struct{}, 1)
	keepUpstreamOpen := make(chan struct{})
	upstream := httptest.NewServer(
		http.HandlerFunc(
			func(w http.ResponseWriter, r *http.Request) {
				conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
				if err != nil {
					t.Errorf("upgrade upstream: %v", err)
					return
				}
				defer func() { _ = conn.Close() }()
				_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
				send := func(payload string) bool {
					if err := conn.WriteMessage(websocket.TextMessage, []byte(payload)); err != nil {
						t.Errorf("send upstream frame: %v", err)
						return false
					}
					return true
				}
				select {
				case <-publishFirst:
				case <-keepUpstreamOpen:
					return
				}
				if !send(`{"type":"response.created","response":{"id":"r1"}}`) ||
					!send(`{"type":"response.failed","response":{"id":"queued"}}`) {
					return
				}
				var received [][]byte
				for len(received) < 2 {
					_, payload, errRead := conn.ReadMessage()
					if errRead != nil {
						t.Errorf("read upstream frame: %v", errRead)
						return
					}
					received = append(received, bytes.Clone(payload))
					if len(received) == 1 {
						if !send(`{"type":"response.completed","response":{"id":"r1","output":[]}}`) {
							return
						}
						select {
						case <-publishSecond:
						case <-keepUpstreamOpen:
							return
						}
						if !send(`{"type":"response.created","response":{"id":"r2"}}`) {
							return
						}
					}
				}
				upstreamFrames <- received
				<-keepUpstreamOpen
			},
		),
	)
	defer upstream.Close()
	defer close(keepUpstreamOpen)
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(upstream.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial upstream: %v", err)
	}
	defer func() { _ = conn.Close() }()

	executor := newCodexWebsocketsExecutor(&config.Config{})
	const sessionID = "offline-interrupt-test"
	defer executor.CloseExecutionSession(sessionID)
	sess := executor.getOrCreateSession(sessionID)
	sess.connMu.Lock()
	sess.conn = conn
	sess.connCloser = newWebsocketConnectionCloser(conn)
	sess.authID = "auth-1"
	sess.connMu.Unlock()
	sess.configureConn(conn)
	go executor.readUpstreamLoop(sess, conn)

	first := []byte(`{"type":"response.interrupt","response_id":"r1","mode":"discard_partial_items","extension":42}`)
	if errIdle := executor.InterruptExecutionSession(context.Background(), sessionID, first); !errors.Is(
		errIdle, cliproxyexecutor.ErrNoActiveUpstreamWebsocket,
	) {
		t.Fatalf("idle interrupt = %v", errIdle)
	}
	readCh := make(chan codexWebsocketRead, 4)
	sess.setActive(conn, readCh)
	if err := executor.InterruptExecutionSession(context.Background(), sessionID, first); err == nil {
		t.Fatal("interrupt was forwarded before response.created")
	}
	publishFirst <- struct{}{}
	read := func(event string) {
		t.Helper()
		select {
		case frame := <-readCh:
			if frame.err != nil || !bytes.Contains(frame.payload, []byte(event)) {
				t.Fatalf("expected %s, got %+v", event, frame)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("did not receive %s", event)
		}
	}
	read(`"response.created"`)
	read(`"response.failed"`)
	if err := executor.InterruptExecutionSession(
		context.Background(), sessionID,
		[]byte(`{"type":"response.interrupt","response_id":"unknown"}`),
	); err == nil {
		t.Fatal("interrupt targeting an unknown response was forwarded")
	}
	denied := cliproxyexecutor.WithWebsocketAuthCheck(
		context.Background(), func(authID string) bool {
			return false
		},
	)
	if errDenied := executor.InterruptExecutionSession(denied, sessionID, first); errDenied == nil {
		t.Fatal("disabled auth accepted the interrupt")
	}
	allowed := cliproxyexecutor.WithWebsocketAuthCheck(
		context.Background(), func(authID string) bool {
			return authID == "auth-1"
		},
	)
	if errForward := executor.InterruptExecutionSession(allowed, sessionID, first); errForward != nil {
		t.Fatalf("active interrupt: %v", errForward)
	}
	read(`"response.completed"`)
	sess.clearActive(conn, readCh)
	if errLate := executor.InterruptExecutionSession(allowed, sessionID, first); errLate != nil {
		t.Fatalf("late interrupt after completion = %v", errLate)
	}
	if errLate := executor.InterruptExecutionSession(denied, sessionID, first); errLate != nil {
		t.Fatalf("late interrupt after credential was disabled = %v", errLate)
	}
	readCh = make(chan codexWebsocketRead, 4)
	sess.setActive(conn, readCh)
	if errLate := executor.InterruptExecutionSession(allowed, sessionID, first); errLate != nil {
		t.Fatalf("late interrupt during next turn = %v", errLate)
	}
	second := []byte(`{"type":"response.interrupt","response_id":"r2"}`)
	publishSecond <- struct{}{}
	read(`"response.created"`)
	if errSecond := executor.InterruptExecutionSession(allowed, sessionID, second); errSecond != nil {
		t.Fatalf("next-turn interrupt: %v", errSecond)
	}
	select {
	case frames := <-upstreamFrames:
		if !bytes.Equal(frames[0], first) || !bytes.Equal(frames[1], second) {
			t.Fatalf("upstream frames = %q", frames)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("upstream did not receive next-turn interrupt")
	}
	completedDuringAuth := cliproxyexecutor.WithWebsocketAuthCheck(
		context.Background(), func(string) bool {
			sess.activeMu.Lock()
			sess.terminalResponseIDs["r2"] = codexEffortUpdate{}
			sess.activeMu.Unlock()
			return false
		},
	)
	if errLate := executor.InterruptExecutionSession(completedDuringAuth, sessionID, second); errLate != nil {
		t.Fatalf("interrupt completed during credential check = %v", errLate)
	}
	sess.clearActive(conn, readCh)
	disconnectErr := errors.New("synthetic upstream disconnect")
	sess.setUpstreamDisconnectError(conn, disconnectErr)
	if errLate := executor.InterruptExecutionSession(allowed, sessionID, second); !errors.Is(errLate, disconnectErr) {
		t.Fatalf("late interrupt after disconnect = %v, want %v", errLate, disconnectErr)
	}
}
