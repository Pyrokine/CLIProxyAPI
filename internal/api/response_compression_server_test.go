package api

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/interfaces"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/logging"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/redisqueue"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/api/handlers"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	coreexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	"github.com/klauspost/compress/zstd"
)

type responseCompressionLog struct {
	request []byte
	body    []byte
	headers http.Header
	stream  responseCompressionStreamLog
}

func (*responseCompressionLog) IsEnabled() bool { return true }

func (l *responseCompressionLog) LogRequest(
	_, _ string, _ map[string][]string, request []byte, _ int, headers map[string][]string,
	body, _, _, _, _ []byte, _ []*interfaces.ErrorMessage, _ string, _, _ time.Time,
) error {
	l.request, l.body, l.headers = bytes.Clone(request), bytes.Clone(body), http.Header(headers).Clone()
	return nil
}

func (l *responseCompressionLog) LogStreamingRequest(
	string,
	string,
	map[string][]string,
	[]byte,
	string,
) (logging.StreamingLogWriter, error) {
	l.stream = responseCompressionStreamLog{}
	return &l.stream, nil
}

type responseCompressionStreamLog struct {
	body    []byte
	headers http.Header
}

func (l *responseCompressionStreamLog) WriteChunkAsync(chunk []byte) {
	l.body = append(l.body, chunk...)
}
func (l *responseCompressionStreamLog) WriteStatus(_ int, header map[string][]string) error {
	l.headers = http.Header(header).Clone()
	return nil
}
func (*responseCompressionStreamLog) WriteAPIRequest([]byte) error           { return nil }
func (*responseCompressionStreamLog) WriteAPIResponse([]byte) error          { return nil }
func (*responseCompressionStreamLog) WriteAPIWebsocketTimeline([]byte) error { return nil }
func (*responseCompressionStreamLog) SetFirstChunkTimestamp(time.Time)       {}
func (*responseCompressionStreamLog) WriteRequestTimeline([]byte) error      { return nil }
func (*responseCompressionStreamLog) Close() error                           { return nil }

func newResponseCompressionServer(t *testing.T) (*Server, *responseCompressionLog) {
	t.Helper()
	logger := &responseCompressionLog{}
	server := newTestServerWithOptions(
		t,
		WithLocalManagementPassword("fixture-management"),
		WithUsageQueue(redisqueue.NewQueue()),
		WithRequestLoggerFactory(func(*config.Config, string) logging.RequestLogger { return logger }),
	)
	t.Cleanup(server.quotaScheduler.Stop)
	t.Cleanup(server.authRateLimiter.Stop)
	return server, logger
}

func TestResponseCompressionFlatConfig(t *testing.T) {
	const adjacent = "max-request-body-bytes: 8000\nclient:\n  claude:\n    show-codex-commentary: true\n"
	for _, tc := range []struct {
		yaml string
		want config.ResponseCompressionConfig
	}{
		{},
		{
			yaml: "response-compression:\n  enabled: false\n  min-bytes: 1024\n",
			want: config.ResponseCompressionConfig{MinBytes: 1024},
		},
		{
			yaml: "response-compression:\n  enabled: true\n  min-bytes: 4096\n",
			want: config.ResponseCompressionConfig{Enabled: true, MinBytes: 4096},
		},
	} {
		parsed, err := config.ParseConfigBytes([]byte(adjacent + tc.yaml))
		if err != nil {
			t.Fatal(err)
		}
		cloned, err := config.Clone(parsed)
		if err != nil {
			t.Fatal(err)
		}
		if cloned.ResponseCompression != tc.want || cloned.MaxRequestBodyBytes != 8000 ||
			!cloned.Client.Claude.ShowCodexCommentary {
			t.Fatalf("flat YAML round trip lost settings: %+v", cloned.ResponseCompression)
		}
	}
}

func TestResponseCompressionServerRouteAndIsolation(t *testing.T) {
	server, logger := newResponseCompressionServer(t)
	const origin = "https://fixture.invalid"
	request := func(method, path, key string, headers http.Header) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, nil)
		req.RemoteAddr = "127.0.0.1:12345"
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		req.Header.Set("Accept-Encoding", "gzip")
		req.Header.Set("Origin", origin)
		maps.Copy(req.Header, headers)
		rec := httptest.NewRecorder()
		server.engine.ServeHTTP(rec, req)
		return rec
	}

	const model = "response-compression-fixture-model"
	const message = `{"model":"` + model + `","messages":[{"role":"user","content":"synthetic"}]}`
	const answer = `{"id":"response-compression-fixture","choices":[{"message":{"content":"fixture answer"}}]}`
	executor := &compressionFixtureExecutor{response: []byte(answer)}
	server.handlers.AuthManager.RegisterExecutor(executor)
	registerC02Credential(
		t, server,
		&auth.Auth{ID: "response-compression-fixture-auth", Provider: executor.Identifier(), Status: auth.StatusActive},
		model,
	)

	cfg := *server.configSnapshot()
	cfg.CORSAllowedOrigins = []string{origin}
	cfg.AllowQueryAuth = true
	server.UpdateClients(&cfg)
	baseline := request(http.MethodGet, "/v1/models", "test-key", nil)
	if baseline.Code != http.StatusOK || baseline.Header().Get("Content-Encoding") != "" ||
		baseline.Header().Get("Vary") != "Origin" {
		t.Fatalf("default response unexpectedly changed: %d %v", baseline.Code, baseline.Header())
	}

	image, err := base64.StdEncoding.DecodeString(artifactTestPNGBase64)
	if err != nil {
		t.Fatal(err)
	}
	artifact, err := server.imageArtifacts.PutBytes(t.Context(), image, "image/png")
	if err != nil {
		t.Fatal(err)
	}
	access, err := server.imageArtifactSigner.Sign("test-key", artifact.ID)
	if err != nil {
		t.Fatal(err)
	}
	artifactPath := "/v1/artifacts/" + artifact.ID + "/content?access=" + url.QueryEscape(access)
	cases := []struct {
		name, method, path, key string
		header                  http.Header
		status                  int
		baseline                *httptest.ResponseRecorder
	}{
		{
			name: "management", method: http.MethodGet, path: "/v0/management/debug", key: "fixture-management",
			status: http.StatusOK,
		},
		{name: "callback", method: http.MethodGet, path: "/codex/callback", status: http.StatusBadRequest},
		{
			name: "rejected key", method: http.MethodGet, path: "/v1/models", key: "invalid-synthetic-key",
			status: http.StatusUnauthorized,
		},
		{name: "query auth", method: http.MethodGet, path: "/v1/models?key=test-key", status: http.StatusOK},
		{name: "artifact", method: http.MethodGet, path: artifactPath, key: "test-key", status: http.StatusOK},
		{name: "artifact head", method: http.MethodHead, path: artifactPath, key: "test-key", status: http.StatusOK},
		{
			name: "artifact range", method: http.MethodGet, path: artifactPath, key: "test-key",
			header: http.Header{"Range": {"bytes=0-9"}}, status: http.StatusPartialContent,
		},
		{name: "preflight", method: http.MethodOptions, path: "/v1/models", status: http.StatusNoContent},
		{
			name: "upgrade", method: http.MethodGet, path: "/v1/responses", key: "test-key",
			header: http.Header{"Connection": {"Upgrade"}, "Upgrade": {"websocket"}}, status: http.StatusBadRequest,
		},
	}
	for i := range cases {
		tc := &cases[i]
		tc.baseline = request(tc.method, tc.path, tc.key, tc.header)
		if tc.baseline.Code != tc.status {
			t.Fatalf("%s baseline status = %d, want %d", tc.name, tc.baseline.Code, tc.status)
		}
	}

	parsed, err := config.ParseConfigBytes([]byte("response-compression:\n  enabled: true\n  min-bytes: 1\n"))
	if err != nil {
		t.Fatal(err)
	}
	cfg = *server.configSnapshot()
	cfg.ResponseCompression = parsed.ResponseCompression
	server.UpdateClients(&cfg)
	rec := request(http.MethodGet, "/v1/models", "test-key", nil)
	header := rec.Result().Header
	if rec.Code != http.StatusOK || header.Get("Content-Encoding") != "gzip" ||
		header.Get("Vary") != "Origin, Accept-Encoding" ||
		header.Get("Access-Control-Allow-Origin") != origin ||
		header.Get("Cache-Control") != "no-store" {
		t.Fatalf("registered route after config reload: %d %v", rec.Code, header)
	}
	if body := decodedResponseBody(t, "gzip", rec.Body.Bytes()); !bytes.Equal(body, baseline.Body.Bytes()) {
		t.Fatal("wire encoding changed the model response")
	}
	inference := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(message))
	inference.Header.Set("Authorization", "Bearer test-key")
	inference.Header.Set("Content-Type", "application/json")
	inference.Header.Set("Accept-Encoding", "zstd")
	jsonResponse := httptest.NewRecorder()
	server.engine.ServeHTTP(jsonResponse, inference)
	if jsonResponse.Code != http.StatusOK || jsonResponse.Result().Header.Get("Content-Encoding") != "zstd" {
		t.Fatalf("JSON inference status=%d headers=%v", jsonResponse.Code, jsonResponse.Result().Header)
	}
	if body := decodedResponseBody(t, "zstd", jsonResponse.Body.Bytes()); string(body) != answer ||
		!bytes.Equal(
			body, logger.body,
		) || string(logger.request) != message || logger.headers.Get("Content-Encoding") != "" {
		t.Fatal("wire encoding changed the JSON bodies seen by the client or request logger")
	}
	for _, tc := range cases {
		t.Run(
			tc.name, func(t *testing.T) {
				got := request(tc.method, tc.path, tc.key, tc.header)
				if got.Code != tc.status || !bytes.Equal(got.Body.Bytes(), tc.baseline.Body.Bytes()) {
					t.Fatalf("response changed: status=%d, bytes=%d", got.Code, got.Body.Len())
				}
				for _, name := range []string{
					"Content-Encoding", "Cache-Control", "Vary", "Access-Control-Allow-Origin", "Content-Length",
					"Content-Range", "ETag",
				} {
					if got.Header().Get(name) != tc.baseline.Header().Get(name) {
						t.Errorf(
							"%s changed from %q to %q", name, tc.baseline.Header().Get(name), got.Header().Get(name),
						)
					}
				}
			},
		)
	}
	cfg = *server.configSnapshot()
	cfg.ResponseCompression.Enabled = false
	server.UpdateClients(&cfg)
	rec = request(http.MethodGet, "/v1/models", "test-key", nil)
	if rec.Header().Get("Content-Encoding") != "" || !bytes.Equal(rec.Body.Bytes(), baseline.Body.Bytes()) {
		t.Fatal("disabling compression did not restore the original response")
	}
}

type compressionFixtureExecutor struct {
	auth.ProviderExecutor
	calls    atomic.Int32
	response []byte
	chunks   []coreexecutor.StreamChunk
	setup    func(context.Context) error
}

func (*compressionFixtureExecutor) Identifier() string { return "response-compression-fixture" }
func (e *compressionFixtureExecutor) Execute(
	context.Context,
	*auth.Auth,
	coreexecutor.Request,
	coreexecutor.Options,
) (coreexecutor.Response, error) {
	e.calls.Add(1)
	return coreexecutor.Response{Payload: e.response}, nil
}
func (e *compressionFixtureExecutor) ExecuteStream(
	ctx context.Context,
	_ *auth.Auth,
	_ coreexecutor.Request,
	_ coreexecutor.Options,
) (*coreexecutor.StreamResult, error) {
	e.calls.Add(1)
	if e.setup != nil {
		if err := e.setup(ctx); err != nil {
			return nil, err
		}
	}
	chunks := make(chan coreexecutor.StreamChunk, len(e.chunks))
	for _, chunk := range e.chunks {
		chunks <- chunk
	}
	close(chunks)
	return &coreexecutor.StreamResult{Chunks: chunks}, nil
}

type compressionFixtureHook struct {
	auth.NoopHook
	result chan auth.Result
}

func (h compressionFixtureHook) OnResult(_ context.Context, result auth.Result) { h.result <- result }

type compressionFixtureTransport struct {
	*httptest.ResponseRecorder
	writeError, flushError error
	shortWrite             bool
	failFooter             []byte
	failFlushAt            int32
	writes, flushes        atomic.Int32
	deadline               time.Time
	flushed                [][]byte
	firstFlush             chan struct{}
}

func (w *compressionFixtureTransport) SetWriteDeadline(value time.Time) error {
	w.deadline = value
	return nil
}

func (w *compressionFixtureTransport) Write(data []byte) (int, error) {
	w.writes.Add(1)
	if w.shortWrite && len(data) > 0 {
		return w.ResponseRecorder.Write(data[:len(data)-1])
	}
	if w.writeError != nil && (len(w.failFooter) == 0 || bytes.Equal(data, w.failFooter)) {
		if w.deadline.IsZero() {
			return 0, errors.New("stream write deadline did not cover the failed write")
		}
		return 0, w.writeError
	}
	return w.ResponseRecorder.Write(data)
}

func (w *compressionFixtureTransport) FlushError() error {
	ordinal := w.flushes.Add(1)
	if w.deadline.IsZero() {
		return errors.New("stream write deadline did not reach the transport")
	}
	w.flushed = append(w.flushed, bytes.Clone(w.Body.Bytes()))
	if w.flushError != nil && (w.failFlushAt == 0 || ordinal == w.failFlushAt) {
		return w.flushError
	}
	w.ResponseRecorder.Flush()
	if w.firstFlush != nil && ordinal == 1 {
		close(w.firstFlush)
	}
	return nil
}

func TestResponseCompressionInitialStreamErrorAfterHeartbeat(t *testing.T) {
	server, _ := newResponseCompressionServer(t)
	cfg := *server.configSnapshot()
	cfg.ResponseCompression.Enabled = true
	cfg.Streaming.KeepAliveSeconds = 1
	server.UpdateClients(&cfg)

	transport := &compressionFixtureTransport{ResponseRecorder: httptest.NewRecorder(), firstFlush: make(chan struct{})}
	const model = "compression-setup-fixture-model"
	const message = "synthetic setup failure"
	executor := &compressionFixtureExecutor{
		setup: func(ctx context.Context) error {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-transport.firstFlush:
				return &auth.Error{HTTPStatus: http.StatusBadRequest, Message: message}
			}
		},
	}
	server.handlers.AuthManager.RegisterExecutor(executor)
	registerC02Credential(
		t, server,
		&auth.Auth{ID: "compression-setup-fixture-auth", Provider: executor.Identifier(), Status: auth.StatusActive},
		model,
	)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req := httptest.NewRequestWithContext(
		ctx, http.MethodPost, "/v1beta/models/"+model+":streamGenerateContent?alt=sse",
		strings.NewReader(`{"contents":[]}`),
	)
	req.Header.Set("Authorization", "Bearer test-key")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept-Encoding", "gzip")
	server.engine.ServeHTTP(transport, req)

	if transport.Code != http.StatusOK || transport.Result().Header.Get("Content-Encoding") != "gzip" ||
		len(transport.flushed) != 2 {
		t.Fatalf(
			"SSE setup result: status=%d encoding=%q flushes=%d", transport.Code,
			transport.Result().Header.Get("Content-Encoding"), len(transport.flushed),
		)
	}
	assertResponseCompressionFirstEvent(t, "gzip", transport.flushed[0], "\n\n")
	body := string(decodedResponseBody(t, "gzip", transport.flushed[1]))
	if !strings.HasPrefix(body, "\n\n{\"error\":") || !strings.HasSuffix(body, "\n\n") ||
		strings.Count(body, `{"error":`) != 1 || !strings.Contains(body, message) ||
		!strings.Contains(body, `"code":400`) || !strings.Contains(body, `"status":"INVALID_ARGUMENT"`) {
		t.Fatalf("unexpected setup error stream: %q", body)
	}
}

func compressionFixtureFooter(t *testing.T, encoding, content string) []byte {
	t.Helper()
	var output bytes.Buffer
	encoder, err := acquireResponseEncoder(encoding, &output)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = io.WriteString(encoder, content); err != nil {
		t.Fatal(err)
	}
	if err = encoder.Close(); err != nil {
		t.Fatal(err)
	}
	// gzip writes the CRC and size in Close; zstd writes the frame checksum.
	footerSize := 4
	if encoding == "gzip" {
		footerSize = 8
	}
	return output.Bytes()[output.Len()-footerSize:]
}

func TestResponseCompressionServerStreamDelivery(t *testing.T) {
	const chunk = `{"choices":[{"index":0,"delta":{"content":"compression fixture"},"finish_reason":null}]}`
	const finish = `{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`
	const responseCompleted = "event: response.completed\ndata: {\"type\":\"response.completed\"}\n\n"
	failure := errors.New("synthetic response transport failure")
	upstreamFailure := errors.New("synthetic upstream stream failure")
	for _, tc := range []struct {
		name, encoding                         string
		writeErr, flushErr, upstreamErr        error
		shortWrite, failFooter, failFinalFlush bool
		protocolTerminal                       bool
	}{
		{name: "gzip", encoding: "gzip"},
		{name: "zstd HTTP2", encoding: "zstd"},
		{name: "identity"},
		{name: "write failure", encoding: "gzip", writeErr: failure},
		{name: "short write", encoding: "zstd", shortWrite: true},
		{name: "flush failure", encoding: "zstd", flushErr: failure},
		{name: "gzip footer failure", encoding: "gzip", writeErr: failure, failFooter: true},
		{name: "zstd footer failure", encoding: "zstd", writeErr: failure, failFooter: true},
		{name: "gzip final flush failure", encoding: "gzip", flushErr: failure, failFinalFlush: true},
		{name: "zstd final flush unsupported", encoding: "zstd", flushErr: http.ErrNotSupported, failFinalFlush: true},
		{name: "gzip upstream error", encoding: "gzip", upstreamErr: upstreamFailure},
		{
			name: "zstd upstream error footer failure", encoding: "zstd", upstreamErr: upstreamFailure,
			writeErr: failure, failFooter: true,
		},
		{name: "zstd protocol terminal", encoding: "zstd", protocolTerminal: true},
		{
			name: "gzip protocol terminal footer failure", encoding: "gzip", protocolTerminal: true, writeErr: failure,
			failFooter: true,
		},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				server, logger := newResponseCompressionServer(t)
				cfg := *server.configSnapshot()
				cfg.ResponseCompression.Enabled = true
				cfg.Streaming.BootstrapRetries = 2
				server.UpdateClients(&cfg)
				transport := &compressionFixtureTransport{
					ResponseRecorder: httptest.NewRecorder(),
					writeError:       tc.writeErr, flushError: tc.flushErr, shortWrite: tc.shortWrite,
				}
				type acknowledgement struct {
					index           int
					err             error
					writes, flushes int32
				}
				acks := make(chan acknowledgement, 8)
				path := "/v1/chat/completions"
				firstEvent := "data: " + chunk + "\n\n"
				stream := firstEvent + "data: " + finish + "\n\ndata: [DONE]\n\n"
				executor := &compressionFixtureExecutor{
					chunks: []coreexecutor.StreamChunk{
						{Payload: []byte(chunk)}, {Payload: []byte(finish)}, {Terminal: true},
					},
				}
				switch {
				case tc.protocolTerminal:
					path = "/v1/responses"
					firstEvent, stream = responseCompleted, responseCompleted+"\n"
					executor.chunks = []coreexecutor.StreamChunk{{Payload: []byte(responseCompleted)}, {Terminal: true}}
				case tc.upstreamErr != nil:
					encoded := handlers.BuildErrorResponseBodyWithError(
						http.StatusInternalServerError, tc.upstreamErr.Error(), tc.upstreamErr,
					)
					stream = firstEvent + "data: " + string(encoded) + "\n\n"
					executor.chunks = []coreexecutor.StreamChunk{{Payload: []byte(chunk)}, {Err: tc.upstreamErr}}
				}
				if tc.failFooter {
					transport.failFooter = compressionFixtureFooter(t, tc.encoding, stream)
				}
				if tc.failFinalFlush {
					transport.failFlushAt = int32(len(executor.chunks))
				}
				for i := range executor.chunks {
					executor.chunks[i].Acknowledge = func(err error) {
						acks <- acknowledgement{
							index: i, err: err, writes: transport.writes.Load(), flushes: transport.flushes.Load(),
						}
					}
				}
				server.handlers.AuthManager.RegisterExecutor(executor)
				const model = "response-compression-fixture-model"
				for _, id := range []string{"compression-fixture-first", "compression-fixture-second"} {
					registerC02Credential(
						t, server, &auth.Auth{ID: id, Provider: executor.Identifier(), Status: auth.StatusActive},
						model,
					)
				}
				results := make(chan auth.Result, 8)
				t.Cleanup(server.handlers.AuthManager.AddHook(compressionFixtureHook{result: results}))
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				req := httptest.NewRequestWithContext(
					ctx,
					http.MethodPost,
					path,
					strings.NewReader(
						`{"model":"`+model+
							`","messages":[{"role":"user","content":"synthetic"}],"input":"synthetic","stream":true}`,
					),
				)
				req.Header.Set("Authorization", "Bearer test-key")
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Accept-Encoding", tc.encoding)
				if tc.encoding == "zstd" {
					req.Proto, req.ProtoMajor, req.ProtoMinor = "HTTP/2.0", 2, 0
				}
				server.engine.ServeHTTP(transport, req)
				header := transport.Result().Header
				if transport.Code != http.StatusOK || header.Get("Content-Encoding") != tc.encoding ||
					header.Get("X-Accel-Buffering") != "no" ||
					header.Get("Cache-Control") != "no-cache, no-transform" ||
					(req.ProtoMajor == 2 && header.Get("Connection") != "") {
					t.Fatalf("SSE wire headers: %d %v; body length=%d", transport.Code, header, transport.Body.Len())
				}
				receiveAck := func() acknowledgement {
					t.Helper()
					select {
					case ack := <-acks:
						return ack
					case <-ctx.Done():
						t.Fatal("missing executor acknowledgement")
						return acknowledgement{}
					}
				}
				var result auth.Result
				select {
				case result = <-results:
				case <-ctx.Done():
					t.Fatal("missing execution result")
				}
				if executor.calls.Load() != 1 ||
					result.Disposition.RetryDirective != coreexecutor.RetryDirectiveNoRetry {
					t.Fatalf("dispatches=%d, disposition=%+v", executor.calls.Load(), result.Disposition)
				}
				wantErr := tc.writeErr
				if tc.flushErr != nil {
					wantErr = tc.flushErr
				}
				if tc.shortWrite {
					wantErr = io.ErrShortWrite
				}
				eventCount := len(executor.chunks)
				if wantErr != nil && !tc.failFooter && !tc.failFinalFlush {
					eventCount = 1
				}
				wantFlushes := int32(eventCount)
				if tc.writeErr != nil || tc.shortWrite {
					wantFlushes--
				}
				for i := range eventCount {
					ack := receiveAck()
					if i == eventCount-1 && wantErr != nil {
						if ack.index != i || !errors.Is(ack.err, wantErr) || ack.writes == 0 ||
							ack.writes != transport.writes.Load() || ack.flushes != wantFlushes {
							t.Fatalf(
								"lost delivery failure or wrote after it: ack=%+v writes=%d want flushes=%d", ack,
								transport.writes.Load(), wantFlushes,
							)
						}
					} else if ack.index != i || ack.err != nil || ack.writes == 0 || ack.flushes != int32(i+1) {
						t.Fatalf("acknowledgement preceded the transport for event %d: %+v", i, ack)
					}
				}
				wantSuccess := tc.upstreamErr == nil && wantErr == nil
				if result.Success != wantSuccess || transport.flushes.Load() != wantFlushes ||
					!transport.deadline.IsZero() {
					t.Fatalf(
						"stream result or flush lifecycle: success=%t, flushes=%d, deadline=%v", result.Success,
						transport.flushes.Load(), transport.deadline,
					)
				}
				if eventCount == len(executor.chunks) {
					select {
					case ack := <-acks:
						t.Fatalf("extra acknowledgement: %+v", ack)
					default:
					}
				}
				if eventCount > 1 && tc.encoding != "" {
					assertResponseCompressionFirstEvent(t, tc.encoding, transport.flushed[0], firstEvent)
				}
				if wantErr == nil || tc.failFinalFlush {
					lastFlush := transport.flushed[wantFlushes-1]
					if !bytes.Equal(lastFlush, transport.Body.Bytes()) {
						t.Fatal("handler return emitted compressed bytes after the final flush")
					}
					if body := decodedResponseBody(t, tc.encoding, lastFlush); string(body) != stream ||
						!bytes.Equal(body, logger.stream.body) || logger.stream.headers.Get("Content-Encoding") != "" {
						t.Fatalf("SSE body or request log changed: %q / %q", body, logger.stream.body)
					}
				}
			},
		)
	}
}

func assertResponseCompressionFirstEvent(t *testing.T, encoding string, data []byte, expected string) {
	t.Helper()
	var reader io.Reader
	if encoding == "gzip" {
		r, err := gzip.NewReader(bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := r.Close(); err != nil {
				t.Errorf("close gzip stream fixture: %v", err)
			}
		}()
		reader = r
	} else {
		// Hide bytes.Reader's length so the decoder reads the open stream incrementally.
		r, err := zstd.NewReader(struct{ io.Reader }{bytes.NewReader(data)}, zstd.WithDecoderConcurrency(1))
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		reader = r
	}
	body := make([]byte, len(expected))
	if _, err := io.ReadFull(reader, body); err != nil || string(body) != expected {
		t.Fatalf("first transport flush did not contain a complete event: %q (%v)", body, err)
	}
}
