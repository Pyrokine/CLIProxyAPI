package middleware

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/interfaces"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/logging"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor"
	"github.com/gin-gonic/gin"
)

func TestRequestHeaderSnapshotSurvivesDownstreamMutation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	logsDir := t.TempDir()
	logger := logging.NewFileRequestLogger(true, logsDir, "", 10)
	engine := gin.New()
	engine.Use(RequestLoggingMiddleware(logger))
	engine.POST(
		"/v1/responses", func(c *gin.Context) {
			c.Request.Header["X-Audit"][0] = "downstream-value"
			c.JSON(http.StatusOK, gin.H{"ok": true})
		},
	)
	request := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"input":"synthetic"}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Audit", "entry-value")
	recorder := httptest.NewRecorder()
	engine.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("response status = %d", recorder.Code)
	}
	entries, err := os.ReadDir(logsDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("request logs = %d, want 1", len(entries))
	}
	body, err := os.ReadFile(filepath.Join(logsDir, entries[0].Name()))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), "entry-value") || strings.Contains(string(body), "downstream-value") {
		t.Fatalf("request log lost the entry header snapshot: %s", body)
	}
}

func TestCaptureRequestInfoMasksOnlyCredentialDeletionValue(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const fixture = "fixture-credential-value"
	for _, tc := range []struct {
		method, path string
		masked       bool
	}{
		{http.MethodDelete, "/v0/management/api-keys", true},
		{http.MethodGet, "/v0/management/api-keys", false},
		{http.MethodDelete, "/v1/resources", false},
	} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(tc.method, tc.path+"?value="+fixture+"&mode=visible", nil)
		info, err := captureRequestInfo(c, false)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(info.URL, fixture) == tc.masked || !strings.Contains(info.URL, "mode=visible") ||
			c.Request.URL.Query().Get("value") != fixture {
			t.Fatalf("wrong query capture for %s %s", tc.method, tc.path)
		}
	}
}

func TestCaptureRequestInfo_HeadersDeepCopy(t *testing.T) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	req := httptest.NewRequest(http.MethodPost, "/v1/test", nil)
	req.Header.Set("X-Audit", "original-value")
	c.Request = req

	info, err := captureRequestInfo(c, false)
	if err != nil {
		t.Fatalf("captureRequestInfo failed: %v", err)
	}

	// Mutate the original request header slice in place
	c.Request.Header["X-Audit"][0] = "mutated-value"

	if got := info.Headers["X-Audit"][0]; got != "original-value" {
		t.Fatalf("header slice was aliased: got %q, want %q", got, "original-value")
	}
}

func TestRequestLoggingMiddleware_StreamingResponsesUpstreamSections(t *testing.T) {
	gin.SetMode(gin.TestMode)

	logsDir := t.TempDir()
	logger := logging.NewFileRequestLogger(true, logsDir, "", 10)
	cfg := &config.Config{RequestLog: true}

	router := gin.New()
	router.Use(RequestLoggingMiddleware(logger))
	router.POST(
		"/v1/responses", func(c *gin.Context) {
			c.Header("Content-Type", "text/event-stream")
			//lint:ignore SA1029 验证已发布的 gin 字符串键兼容路径
			executorCtx := context.WithValue(context.Background(), "gin", c)
			executor.RecordAPIRequest(
				executorCtx, cfg,
				"https://api.example.com/v1/responses", http.MethodPost,
				http.Header{"Content-Type": []string{"application/json"}},
				[]byte(`{"model":"gpt-5-codex","input":[]}`), "", nil,
			)
			executor.AppendAPIResponseChunk(
				executorCtx, cfg, []byte("data: {\"type\":\"response.output_item.added\"}\n\n"),
			)
			_, _ = c.Writer.Write([]byte("data: {\"type\":\"response.output_item.added\"}\n\n"))
			if flusher, ok := c.Writer.(http.Flusher); ok {
				flusher.Flush()
			}
		},
	)

	request := httptest.NewRequest(
		http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-5-codex","input":[],"stream":true}`),
	)
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)

	if response.Code != http.StatusOK {
		t.Fatalf("response status = %d, want %d", response.Code, http.StatusOK)
	}

	entries, errReadDir := os.ReadDir(logsDir)
	if errReadDir != nil {
		t.Fatalf("read logs dir: %v", errReadDir)
	}
	var logPath string
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "v1-responses-") && strings.HasSuffix(entry.Name(), ".log") {
			logPath = logsDir + string(os.PathSeparator) + entry.Name()
			break
		}
	}
	if logPath == "" {
		t.Fatal("streaming request log was not created")
	}
	content, errReadLog := os.ReadFile(logPath)
	if errReadLog != nil {
		t.Fatalf("read log file: %v", errReadLog)
	}
	if !bytes.Contains(content, []byte("=== API REQUEST 1 ===")) {
		t.Fatalf("streaming log missing API REQUEST: %s", string(content))
	}
	if !bytes.Contains(content, []byte("=== API RESPONSE 1 ===")) {
		t.Fatalf("streaming log missing API RESPONSE: %s", string(content))
	}
}

type requestLogArtifactRecorder []logging.RequestLogArtifact

func (r *requestLogArtifactRecorder) SubmitRequestLogArtifact(artifact logging.RequestLogArtifact) bool {
	*r = append(*r, artifact)
	return true
}

func TestRequestLoggingMiddlewareSkipsOnlyUnroutedNotFound(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		routed, upstream, stream bool
		want                     int
	}{
		{name: "no route"},
		{name: "unrouted stream", stream: true},
		{name: "registered route", routed: true, want: 1},
		{name: "unrouted with upstream evidence", upstream: true, want: 1},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				logsDir := t.TempDir()
				logger := logging.NewFileRequestLogger(true, logsDir, "", 10)
				var artifacts requestLogArtifactRecorder
				logger.SetRequestLogArtifactSink(&artifacts)
				var requestID string
				router := gin.New()
				router.Use(
					func(c *gin.Context) { requestID = logging.EnsureGinRequestID(c) },
					RequestLoggingMiddleware(logger),
				)
				handle := func(c *gin.Context) {
					if tc.upstream {
						c.Set("API_RESPONSE", []byte(`{"error":"upstream fixture"}`))
					}
					if tc.stream {
						c.Header("Content-Type", "text/event-stream")
					}
					c.Status(http.StatusNotFound)
					_, _ = c.Writer.WriteString("not found")
				}
				if tc.routed {
					router.POST("/v1/fixture", handle)
				} else {
					router.NoRoute(handle)
				}
				response := httptest.NewRecorder()
				router.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/v1/fixture", nil))
				if response.Code != http.StatusNotFound || response.Body.String() != "not found" {
					t.Fatalf("response = %d %q", response.Code, response.Body.String())
				}
				entries, err := os.ReadDir(logsDir)
				if err != nil || len(entries) != tc.want {
					t.Fatalf("log artifacts=%v, want %d, err=%v", entries, tc.want, err)
				}
				wantState := logging.RequestLogAvailable
				if tc.want == 0 {
					wantState = logging.RequestLogNotCaptured
				}
				if len(artifacts) != 2 ||
					requestID == "" || artifacts[0].RequestID != requestID || artifacts[1].RequestID != requestID ||
					artifacts[0].State != logging.RequestLogPending || artifacts[1].State != wantState {
					t.Fatalf(
						"request %q log lifecycle = %+v, want pending followed by %s", requestID, artifacts, wantState,
					)
				}
			},
		)
	}
}

func TestRequestLoggingMiddlewarePreservesCommittedStatusWithStreamError(t *testing.T) {
	logsDir := t.TempDir()
	router := gin.New()
	router.Use(RequestLoggingMiddleware(logging.NewFileRequestLogger(true, logsDir, "", 10)))
	router.POST(
		"/v1/responses", func(c *gin.Context) {
			c.Header("Content-Type", "text/event-stream")
			_, _ = c.Writer.WriteString("data: first\n\n")
			c.Set(
				"API_RESPONSE_ERROR", []*interfaces.ErrorMessage{
					{
						StatusCode: http.StatusBadGateway, Error: errors.New("synthetic upstream stream ended early"),
					},
				},
			)
		},
	)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/v1/responses", nil))
	if response.Code != http.StatusOK || response.Body.String() != "data: first\n\n" {
		t.Fatalf("committed response = %d %q", response.Code, response.Body.String())
	}
	entries, err := os.ReadDir(logsDir)
	if err != nil || len(entries) != 1 || !strings.HasPrefix(entries[0].Name(), "error-") {
		t.Fatalf("stream error log = %v, err=%v", entries, err)
	}
	content, err := os.ReadFile(filepath.Join(logsDir, entries[0].Name()))
	if err != nil || !bytes.Contains(content, []byte("synthetic upstream stream ended early")) ||
		!bytes.Contains(content, []byte("Status: 200")) || !bytes.Contains(content, []byte("HTTP Status: 502")) {
		t.Fatalf("stream log = %s, err=%v", content, err)
	}
}
