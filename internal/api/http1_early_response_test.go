package api

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

type readDeadlineRecorder struct {
	*httptest.ResponseRecorder
	readDeadline time.Time
}

func (r *readDeadlineRecorder) SetReadDeadline(deadline time.Time) error {
	r.readDeadline = deadline
	return nil
}

func TestHTTP1EarlyErrorsCloseOnlyWhenBodyRemains(t *testing.T) {
	server := newTestServer(t)
	t.Cleanup(server.quotaScheduler.Stop)
	cfg := *server.configSnapshot()
	cfg.MaxRequestBodyBytes = 1024
	server.setConfig(&cfg)
	server.engine.POST(
		"/body-lifecycle/:stage", func(c *gin.Context) {
			switch c.Param("stage") {
			case "status":
				c.Status(http.StatusBadRequest)
			case "flush":
				c.Status(http.StatusServiceUnavailable)
				c.Writer.Flush()
			case "read", "success":
				if _, err := io.Copy(io.Discard, c.Request.Body); err != nil {
					t.Errorf("read fixture body: %v", err)
				}
				if c.Param("stage") == "read" {
					c.JSON(http.StatusBadRequest, gin.H{"error": "fixture rejected"})
				} else {
					c.Status(http.StatusNoContent)
				}
			}
		},
	)
	for _, tc := range []struct {
		name      string
		path      string
		version   int
		hasBody   bool
		status    int
		wantClose bool
	}{
		{"early auth rejection", "/v1/chat/completions", 1, true, http.StatusUnauthorized, true},
		{"status-only rejection", "/body-lifecycle/status", 1, true, http.StatusBadRequest, true},
		{"flushed rejection", "/body-lifecycle/flush", 1, true, http.StatusServiceUnavailable, true},
		{"error after reading", "/body-lifecycle/read", 1, true, http.StatusBadRequest, false},
		{"normal keep-alive", "/body-lifecycle/success", 1, true, http.StatusNoContent, false},
		{"HTTP/1 error without a body", "/body-lifecycle/status", 1, false, http.StatusBadRequest, false},
		{"HTTP/2 error", "/body-lifecycle/status", 2, true, http.StatusBadRequest, false},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				var payload io.Reader
				if tc.hasBody {
					payload = strings.NewReader(`{"message":"fixture"}`)
				}
				req := httptest.NewRequest(http.MethodPost, tc.path, payload)
				req.ProtoMajor = tc.version
				record := &readDeadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
				server.engine.ServeHTTP(record, req)
				result := record.Result()
				defer func() { _ = result.Body.Close() }()
				if result.StatusCode != tc.status || (result.Header.Get("Connection") == "close") != tc.wantClose {
					t.Fatalf("response = %d, Connection: %q", result.StatusCode, result.Header.Get("Connection"))
				}
				if got := !record.readDeadline.IsZero() && !record.readDeadline.After(time.Now()); got != tc.wantClose {
					t.Fatalf("expired read deadline = %t, want %t", got, tc.wantClose)
				}
			},
		)
	}
}
