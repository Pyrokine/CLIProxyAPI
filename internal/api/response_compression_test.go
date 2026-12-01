package api

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/httpwire"
	"github.com/gin-gonic/gin"
	"github.com/klauspost/compress/zstd"
)

func TestResponseCompressionNegotiation(t *testing.T) {
	for _, tc := range []struct {
		name     string
		accept   []string
		encoding string
		identity bool
	}{
		{name: "absent", identity: true},
		{name: "empty", accept: []string{""}, identity: true},
		{name: "browser", accept: []string{"gzip, deflate, br, zstd"}, encoding: "zstd", identity: true},
		{name: "multiple fields", accept: []string{"zstd;q=0.1", " GZIP ; Q=0.9 "}, encoding: "gzip", identity: true},
		{name: "zero overrides wildcard", accept: []string{"zstd;q=0, *;q=0.5"}, encoding: "gzip", identity: true},
		{name: "zero overrides duplicate", accept: []string{"gzip;q=0", "gzip"}, identity: true},
		{name: "explicit weight overrides wildcard", accept: []string{"*;q=0, gzip;q=0.5"}, encoding: "gzip"},
		{name: "identity preference", accept: []string{"gzip;q=0.8,identity"}, identity: true},
		{
			name: "identity overrides wildcard", accept: []string{"gzip, *;q=0, identity"}, encoding: "gzip",
			identity: true,
		},
		{name: "wildcard", accept: []string{"*;q=0.75"}, encoding: "zstd", identity: true},
		{name: "nothing accepted", accept: []string{"*;q=0"}},
		{name: "invalid weights", accept: []string{"gzip;q=NaN, zstd;q=1.001"}, identity: true},
		{name: "invalid parameters", accept: []string{"gzip;q=1e0, zstd;q=0; q=1"}, identity: true},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				if encoding, identity := negotiateResponseEncoding(tc.accept); encoding != tc.encoding ||
					identity != tc.identity {
					t.Fatalf(
						"negotiated %q identity=%t, want %q identity=%t", encoding, identity, tc.encoding, tc.identity,
					)
				}
			},
		)
	}
}

func responseCompressionRouter(minBytes int) *gin.Engine {
	engine := gin.New()
	engine.Use(func(c *gin.Context) { serveWithResponseCompression(c, minBytes) })
	return engine
}

func decodedResponseBody(t testing.TB, encoding string, raw []byte) []byte {
	t.Helper()
	switch encoding {
	case "gzip":
		reader, err := gzip.NewReader(bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		body, readErr := io.ReadAll(reader)
		if err := errors.Join(readErr, reader.Close()); err != nil {
			t.Fatal(err)
		}
		return body
	case "zstd":
		reader, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1))
		if err != nil {
			t.Fatal(err)
		}
		defer reader.Close()
		body, err := reader.DecodeAll(raw, nil)
		if err != nil {
			t.Fatal(err)
		}
		return body
	default:
		return raw
	}
}

func TestResponseCompressionRepresentation(t *testing.T) {
	const plain = `{"response":"synthetic downstream JSON"}`
	const short = `{}`
	for _, tc := range []struct {
		name, accept, contentType, body, encoding string
		requestHeader, responseHeader             http.Header
		status                                    int
		head, size, noVary                        bool
	}{
		{name: "gzip", accept: "gzip", body: plain, size: true, encoding: "gzip"},
		{
			name: "zstd structured JSON", accept: "zstd", contentType: "application/example+json; charset=utf-8",
			body: plain, encoding: "zstd",
		},
		{name: "absent", body: plain, size: true},
		{name: "none acceptable stays compatible", accept: "gzip;q=0, *;q=0", body: plain},
		{name: "short known", accept: "gzip", body: short, size: true},
		{name: "short unknown", accept: "zstd", body: short},
		{name: "short identity forbidden", accept: "gzip, identity;q=0", body: short, size: true, encoding: "gzip"},
		{name: "headers only", accept: "zstd"},
		{name: "empty write", accept: "gzip", size: true},
		{name: "head", accept: "gzip", head: true, noVary: true},
		{name: "no content", accept: "gzip", status: http.StatusNoContent, noVary: true},
		{name: "reset content", accept: "gzip", status: http.StatusResetContent, noVary: true},
		{name: "not modified", accept: "gzip", status: http.StatusNotModified, noVary: true},
		{name: "unauthorized", accept: "gzip", status: http.StatusUnauthorized, body: plain, noVary: true},
		{
			name: "existing encoding", accept: "gzip", body: plain,
			responseHeader: http.Header{"Content-Encoding": {"br"}}, noVary: true,
		},
		{
			name: "range request", accept: "gzip", body: plain, requestHeader: http.Header{"Range": {"bytes=0-4"}},
			noVary: true,
		},
		{
			name: "range response", accept: "gzip", status: http.StatusPartialContent, body: plain,
			responseHeader: http.Header{"Content-Range": {"bytes 0-4/100"}}, noVary: true,
		},
		{
			name: "upgrade request", accept: "gzip", body: plain, requestHeader: http.Header{"Upgrade": {"websocket"}},
			noVary: true,
		},
		{
			name: "attachment", accept: "zstd", body: plain,
			responseHeader: http.Header{"Content-Disposition": {"attachment"}}, noVary: true,
		},
		{
			name: "cookie", accept: "zstd", body: plain,
			responseHeader: http.Header{"Set-Cookie": {"fixture=synthetic"}}, noVary: true,
		},
		{
			name: "validator", accept: "gzip", body: plain, responseHeader: http.Header{"Etag": {`"fixture"`}},
			noVary: true,
		},
		{name: "media", accept: "gzip", body: plain, contentType: "image/svg+xml", noVary: true},
		{
			name: "already varies", accept: "zstd", body: plain, encoding: "zstd",
			responseHeader: http.Header{"Vary": {"Origin, accept-encoding", "Accept-Encoding"}},
		},
		{
			name: "wildcard vary", accept: "gzip", body: plain, encoding: "gzip",
			responseHeader: http.Header{"Vary": {"Origin, Accept-Encoding", "*"}},
		},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				engine := responseCompressionRouter(16)
				method := http.MethodGet
				if tc.head {
					method = http.MethodHead
				}
				status := tc.status
				if status == 0 {
					status = http.StatusOK
				}
				engine.Handle(
					method, "/v1/models", func(c *gin.Context) {
						contentType := tc.contentType
						if contentType == "" {
							contentType = "application/json"
						}
						c.Header("Content-Type", contentType)
						c.Header("Cache-Control", "no-store")
						c.Header("Vary", "Origin")
						maps.Copy(c.Writer.Header(), tc.responseHeader)
						if tc.size {
							c.Header("Content-Length", strconv.Itoa(len(tc.body)))
						}
						c.Status(status)
						if tc.body == "" && !tc.size {
							c.Writer.WriteHeaderNow()
							return
						}
						prefix, suffix := tc.body[:len(tc.body)/2], tc.body[len(tc.body)/2:]
						if _, err := c.Writer.WriteString(prefix); err != nil {
							t.Fatal(err)
						}
						if _, err := c.Writer.Write([]byte(suffix)); err != nil {
							t.Fatal(err)
						}
					},
				)
				req := httptest.NewRequest(method, "/v1/models", nil)
				maps.Copy(req.Header, tc.requestHeader)
				if tc.accept != "" {
					req.Header.Set("Accept-Encoding", tc.accept)
				}
				rec := httptest.NewRecorder()
				engine.ServeHTTP(rec, req)
				header := rec.Result().Header
				if rec.Code != status || header.Get("Cache-Control") != "no-store" {
					t.Fatalf("status or cache policy changed: %d %v", rec.Code, header)
				}
				if got := header.Get("Content-Encoding"); got != tc.encoding+tc.responseHeader.Get("Content-Encoding") {
					t.Fatalf("Content-Encoding = %q, want newly applied %q", got, tc.encoding)
				}
				if got := decodedResponseBody(t, tc.encoding, rec.Body.Bytes()); string(got) != tc.body {
					t.Fatalf("body = %q, want %q", got, tc.body)
				}
				length := ""
				if tc.size && tc.encoding == "" {
					length = strconv.Itoa(len(tc.body))
				}
				if got := header.Get("Content-Length"); got != length {
					t.Fatalf("Content-Length = %q, want %q", got, length)
				}
				vary := strings.ToLower(strings.Join(header.Values("Vary"), ","))
				varyCount := 1
				if tc.noVary {
					varyCount = 0
				}
				if vary != "*" && (strings.Count(vary, "accept-encoding") != varyCount || !strings.Contains(
					vary, "origin",
				)) {
					t.Fatalf("unexpected Vary: %q", vary)
				}
			},
		)
	}
}

func TestResponseCompressionBoundedDecision(t *testing.T) {
	for _, tc := range []struct{ setting, threshold int }{
		{0, defaultResponseCompressionMinBytes}, {1 << 20, maxResponseCompressionMinBytes},
	} {
		engine := responseCompressionRouter(tc.setting)
		rec := httptest.NewRecorder()
		prefix := `{"part":"` + strings.Repeat("a", tc.threshold-10)
		engine.GET(
			"/v1/models", func(c *gin.Context) {
				c.Header("Content-Type", "application/json")
				c.Header("X-Fixture", "before")
				c.Status(http.StatusCreated)
				c.Writer.WriteHeaderNow()
				c.Header("X-Fixture", "after")
				c.Status(http.StatusAccepted)
				if n, err := c.Writer.WriteString(prefix); n != len(prefix) || err != nil || c.Writer.Size() != n ||
					rec.Body.Len() != 0 {
					t.Fatalf(
						"write below threshold: wrote %d (%v), logical size %d, wire bytes %d", n, err, c.Writer.Size(),
						rec.Body.Len(),
					)
				}
				if _, err := c.Writer.WriteString(`"}`); err != nil {
					t.Fatal(err)
				}
			},
		)
		req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
		req.Header.Set("Accept-Encoding", "zstd")
		engine.ServeHTTP(rec, req)
		header := rec.Result().Header
		if rec.Code != http.StatusCreated || header.Get("X-Fixture") != "before" ||
			header.Get("Content-Encoding") != "zstd" {
			t.Fatalf("status/committed headers changed: %d %v", rec.Code, header)
		}
		if got := decodedResponseBody(t, "zstd", rec.Body.Bytes()); string(got) != prefix+`"}` {
			t.Fatal("multi-write response did not round trip")
		}
	}
}

func TestResponseCompressionFlushAndCancellation(t *testing.T) {
	const event = "data: fixture\n\n"
	for _, cancelAfterFlush := range []bool{false, true} {
		engine := responseCompressionRouter(1024)
		ctx, cancel := context.WithCancelCause(t.Context())
		stop := errors.New("fixture cancellation")
		rec := httptest.NewRecorder()
		var firstFlush []byte
		engine.POST(
			"/v1/responses", func(c *gin.Context) {
				c.Header("Content-Type", "text/event-stream")
				if !cancelAfterFlush {
					c.Writer.Flush()
				}
				if _, err := c.Writer.WriteString(event); err != nil {
					t.Fatal(err)
				}
				if err := httpwire.FlushResponse(c.Writer); err != nil {
					t.Fatal(err)
				}
				firstFlush = bytes.Clone(rec.Body.Bytes())
				if cancelAfterFlush {
					cancel(stop)
					if _, err := c.Writer.WriteString("data: never sent\n\n"); !errors.Is(err, stop) {
						t.Errorf("write after cancellation: %v", err)
					}
					if err := httpwire.FlushResponse(c.Writer); !errors.Is(err, stop) {
						t.Errorf("flush after cancellation: %v", err)
					}
				}
			},
		)
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/responses", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		engine.ServeHTTP(rec, req)
		cancel(nil)
		if !rec.Flushed || !bytes.Equal(rec.Body.Bytes(), firstFlush) {
			t.Fatal("handler return emitted bytes after the final flush")
		}
		if !cancelAfterFlush && (rec.Header().Get("Content-Encoding") != "" || rec.Body.String() != event) {
			t.Fatal("a header-only flush should choose the original representation")
		}
		if cancelAfterFlush && (rec.Header().Get("Content-Encoding") != "gzip" || len(firstFlush) == 0) {
			t.Fatal("SSE did not flush encoded bytes before cancellation")
		}
	}
}

func TestResponseCompressionSensitiveRoutes(t *testing.T) {
	engine := responseCompressionRouter(1)
	const response = `{"credential":"synthetic-fixture"}`
	for _, path := range []string{
		"/v0/management/session", "/v0/management/oauth-callback", "/v1/realtime/client_secrets",
		"/v1/realtime/translations/client_secrets", "/v1/live", "/v1/images/generations", "/v1/videos",
	} {
		engine.POST(
			path, func(c *gin.Context) {
				c.Data(http.StatusOK, "application/json", []byte(response))
			},
		)
		req := httptest.NewRequest(http.MethodPost, path, nil)
		req.Header.Set("Accept-Encoding", "gzip, zstd")
		rec := httptest.NewRecorder()
		engine.ServeHTTP(rec, req)
		if rec.Body.String() != response || rec.Result().Header.Get("Content-Encoding") != "" ||
			rec.Result().Header.Get("Vary") != "" {
			t.Errorf("%s changed a non-negotiated response", path)
		}
	}
}

func TestResponseCompressionPanicDropsBufferedBody(t *testing.T) {
	engine := gin.New()
	engine.Use(
		gin.CustomRecoveryWithWriter(
			io.Discard, func(c *gin.Context, _ any) { c.AbortWithStatus(http.StatusInternalServerError) },
		),
	)
	engine.Use(func(c *gin.Context) { serveWithResponseCompression(c, 1024) })
	engine.GET(
		"/v1/models", func(c *gin.Context) {
			c.Header("Content-Type", "application/json")
			c.Header("Content-Length", "2048")
			_, _ = c.Writer.WriteString(`{"partial":`)
			panic("fixture")
		},
	)
	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, req)
	header := rec.Result().Header
	if rec.Code != http.StatusInternalServerError || rec.Body.Len() != 0 ||
		header.Get("Content-Encoding") != "" || header.Get("Content-Length") != "" {
		t.Fatalf("panic leaked a buffered response: status=%d header=%v body=%q", rec.Code, header, rec.Body.Bytes())
	}
}

func TestResponseCompressionEncoderReuse(t *testing.T) {
	for _, encoding := range []string{"gzip", "zstd"} {
		for i := range 12 {
			t.Run(
				encoding+"/"+strconv.Itoa(i), func(t *testing.T) {
					t.Parallel()
					body := `{"name":` + strconv.Quote(t.Name()) + `}`
					engine := responseCompressionRouter(1)
					var writer gin.ResponseWriter
					engine.GET(
						"/v1/models", func(c *gin.Context) {
							writer = c.Writer
							c.Data(http.StatusOK, "application/json", []byte(body))
						},
					)
					req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
					req.Header.Set("Accept-Encoding", encoding)
					rec := httptest.NewRecorder()
					engine.ServeHTTP(rec, req)
					if n, err := writer.WriteString("late write"); n != 0 || !errors.Is(err, io.ErrClosedPipe) {
						t.Fatalf("write after response: %d, %v", n, err)
					}
					if got := decodedResponseBody(t, encoding, rec.Body.Bytes()); string(got) != body {
						t.Fatalf("encoder mixed response data: %q, want %q", got, body)
					}
				},
			)
		}
	}
}

func BenchmarkResponseCompression(b *testing.B) {
	gin.SetMode(gin.TestMode)
	for _, accept := range []string{"identity", "gzip", "zstd"} {
		for _, stream := range []bool{false, true} {
			name := accept + "/json"
			if stream {
				name = accept + "/sse"
			}
			b.Run(
				name, func(b *testing.B) {
					engine := responseCompressionRouter(1024)
					payload := []byte(`{"text":"` + strings.Repeat("response compression fixture content ", 120) + `"}`)
					event := []byte("data: " + string(payload[:160]) + "\n\n")
					engine.POST(
						"/v1/responses", func(c *gin.Context) {
							if stream {
								c.Header("Content-Type", "text/event-stream")
								for range 16 {
									_, _ = c.Writer.Write(event)
									c.Writer.Flush()
								}
								return
							}
							c.Data(http.StatusOK, "application/json", payload)
						},
					)
					req := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
					req.Header.Set("Accept-Encoding", accept)
					b.ReportAllocs()
					var wireBytes int
					for b.Loop() {
						rec := httptest.NewRecorder()
						engine.ServeHTTP(rec, req)
						wireBytes = rec.Body.Len()
					}
					b.ReportMetric(float64(wireBytes), "wire-B/response")
				},
			)
		}
	}
}
