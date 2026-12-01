package logging_test

import (
	"bufio"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/api/middleware"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/logging"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/api/handlers"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/api/handlers/openai"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/config"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
)

type websocketPipeResponse struct {
	*httptest.ResponseRecorder
	conn   net.Conn
	reader *bufio.Reader
}

func (w websocketPipeResponse) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return w.conn, bufio.NewReadWriter(w.reader, bufio.NewWriter(w.conn)), nil
}

func TestResponsesWebsocketPublishesTranscriptThroughRequestLogging(t *testing.T) {
	const route = "/v1/responses"
	dir := t.TempDir()
	engine := gin.New()
	engine.Use(logging.GinLogrusLogger())
	engine.Use(middleware.RequestLoggingMiddleware(logging.NewFileRequestLogger(true, dir, "", 0)))
	base := handlers.NewBaseAPIHandlers(&config.SDKConfig{RequestLog: true}, nil)
	engine.GET(route, openai.NewResponsesAPIHandler(base).ResponsesWebsocket)

	server, client := net.Pipe()
	t.Cleanup(func() { _ = server.Close(); _ = client.Close() })
	deadline := time.Now().Add(5 * time.Second)
	if err := server.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	if err := client.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		reader := bufio.NewReader(server)
		req, err := http.ReadRequest(reader)
		if err == nil {
			engine.ServeHTTP(websocketPipeResponse{httptest.NewRecorder(), server, reader}, req)
		}
		done <- err
	}()

	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	dialer := websocket.Dialer{
		NetDialContext: func(context.Context, string, string) (net.Conn, error) {
			return client, nil
		},
	}
	conn, _, err := dialer.DialContext(ctx, "ws://example.test"+route, nil)
	if err != nil {
		t.Fatal(err)
	}
	closeFrame := websocket.FormatCloseMessage(websocket.CloseGoingAway, "synthetic disconnect")
	if err := conn.WriteControl(websocket.CloseMessage, closeFrame, deadline); err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 || !strings.HasSuffix(entries[0].Name(), ".log") {
		t.Fatalf("unexpected WebSocket log files: %v, %v", entries, err)
	}
	body, err := os.ReadFile(filepath.Join(dir, entries[0].Name()))
	if err != nil {
		t.Fatal(err)
	}
	text := string(body)
	if !strings.Contains(text, "=== WEBSOCKET TIMELINE ===\n") || !strings.Contains(text, "websocket.disconnect") ||
		strings.Contains(text, "=== RESPONSE ===\n") {
		t.Fatalf("WebSocket log lost or replaced the transcript: %q", text)
	}
}
