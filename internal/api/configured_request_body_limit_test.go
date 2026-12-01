package api

import (
	"bytes"
	"compress/gzip"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	proxyconfig "github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/logging"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/usage"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/api/handlers"
	"github.com/gin-gonic/gin"
)

type countedFixtureBody struct {
	io.Reader
	reads int
}

func (body *countedFixtureBody) Read(dst []byte) (int, error) {
	body.reads++
	return body.Reader.Read(dst)
}

func TestConfiguredRequestBodyLimit(t *testing.T) {
	t.Setenv("MANAGEMENT_PASSWORD", "fixture-management")
	logsDir := t.TempDir()
	server := newTestServerWithOptions(
		t, WithRequestLoggerFactory(
			func(cfg *proxyconfig.Config, _ string) logging.RequestLogger {
				cfg.RequestLog = true
				return logging.NewFileRequestLogger(true, logsDir, "", 10)
			},
		),
	)
	t.Cleanup(server.quotaScheduler.Stop)
	setLimit := func(yaml string) {
		t.Helper()
		input, err := proxyconfig.ParseConfigBytes([]byte(yaml))
		if err != nil {
			t.Fatal(err)
		}
		cfg := *server.configSnapshot()
		cfg.MaxRequestBodyBytes = input.MaxRequestBodyBytes
		server.UpdateClients(&cfg)
	}
	server.engine.POST(
		"/fixture-http-body", append(
			server.publicAuthMiddlewares(), func(c *gin.Context) {
				body, err := handlers.ReadRequestBodyWithLimit(c, 64)
				if err != nil {
					c.Status(handlers.RequestBodyErrorStatus(err))
					return
				}
				c.Data(http.StatusOK, "text/plain", body)
			},
		)...,
	)
	request := func(path, key, encoding string, payload []byte, length, version int64) (
		*httptest.ResponseRecorder,
		int,
	) {
		t.Helper()
		body := &countedFixtureBody{Reader: bytes.NewReader(payload)}
		req := httptest.NewRequest(http.MethodPost, path, body)
		req.RemoteAddr = "127.0.0.1:12345"
		req.ContentLength = length
		req.ProtoMajor = int(version)
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		if encoding != "" {
			req.Header.Set("Content-Encoding", encoding)
		}
		record := httptest.NewRecorder()
		server.engine.ServeHTTP(record, req)
		return record, body.reads
	}
	setLimit("max-request-body-bytes: 48\n")
	const public = "/v1/chat/completions"
	const fixture = "/fixture-http-body"
	t.Run(
		"declared length does not read", func(t *testing.T) {
			for _, version := range []int64{1, 2} {
				got, reads := request(public, "test-key", "", []byte("fixture"), 49, version)
				if got.Code != http.StatusRequestEntityTooLarge || reads != 0 {
					t.Fatalf("HTTP/%d declared overflow: status %d, reads %d", version, got.Code, reads)
				}
				if (got.Header().Get("Connection") == "close") != (version == 1) {
					t.Fatalf("HTTP/%d connection header = %q", version, got.Header().Get("Connection"))
				}
			}
		},
	)
	t.Run(
		"authentication rejection does not read", func(t *testing.T) {
			got, reads := request(public, "synthetic-invalid-key", "", []byte("private fixture"), -1, 1)
			if got.Code != http.StatusUnauthorized || reads != 0 {
				t.Fatalf("unauthorized body: status %d, reads %d", got.Code, reads)
			}
		},
	)
	t.Run(
		"unknown raw size and decoded size", func(t *testing.T) {
			plain := []byte(strings.Repeat(" ", 49))
			got, _ := request(public, "test-key", "", plain, -1, 1)
			if got.Code != http.StatusRequestEntityTooLarge {
				t.Fatalf("unknown length returned %d: %s", got.Code, got.Body)
			}
			var compressed bytes.Buffer
			writer, err := gzip.NewWriterLevel(&compressed, gzip.BestCompression)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := writer.Write(bytes.Repeat([]byte(" "), 1024)); err != nil {
				t.Fatal(err)
			}
			if err := writer.Close(); err != nil {
				t.Fatal(err)
			}
			if compressed.Len() >= 48 {
				t.Fatal("compressed fixture must fit the wire limit")
			}
			got, _ = request(public, "test-key", "gzip", compressed.Bytes(), int64(compressed.Len()), 1)
			if got.Code != http.StatusRequestEntityTooLarge {
				t.Fatalf("decoded overflow returned %d: %s", got.Code, got.Body)
			}
		},
	)
	t.Run(
		"accepted request keeps exact body and log", func(t *testing.T) {
			payload := []byte("fixture-" + strings.Repeat("a", 40))
			got, _ := request(fixture, "test-key", "", payload, int64(len(payload)), 1)
			if got.Code != http.StatusOK || !bytes.Equal(got.Body.Bytes(), payload) {
				t.Fatalf("body at the cap returned %d: %s", got.Code, got.Body)
			}
			entries, err := os.ReadDir(logsDir)
			if err != nil {
				t.Fatal(err)
			}
			for _, entry := range entries {
				if entry.IsDir() {
					continue
				}
				data, err := os.ReadFile(filepath.Join(logsDir, entry.Name()))
				if err != nil {
					t.Fatal(err)
				}
				if bytes.Contains(data, payload) {
					return
				}
			}
			t.Fatal("accepted body is missing from the request log")
		},
	)
	t.Run(
		"specific management and realtime consumers report overflow", func(t *testing.T) {
			server.SetUsagePersister(usage.NewPersister(t.TempDir(), proxyconfig.UsageRetention{}))
			payload := []byte(strings.Repeat(" ", 49) + "[")
			for _, path := range []string{
				"/v0/management/config.yaml/validate",
				"/v0/management/api-call",
				"/v0/management/auth-files?name=fixture.json",
				"/v0/management/auth-files/refresh",
				"/v0/management/quota/fetch",
				"/v0/management/plugins/fixture-plugin/quota",
				"/v0/management/oauth-callback",
				"/v0/management/plugin-store/fixture-plugin/install",
				"/v0/management/usage/import",
				"/v1/realtime/client_secrets",
				"/v1/realtime/sessions",
			} {
				key := "test-key"
				if strings.HasPrefix(path, "/v0/management/") {
					key = "fixture-management"
				}
				got, _ := request(path, key, "", payload, -1, 1)
				if got.Code != http.StatusRequestEntityTooLarge {
					t.Errorf("%s returned %d: %s", path, got.Code, got.Body)
				}
			}
			for _, target := range []struct{ method, path string }{
				{http.MethodDelete, "/v0/management/auth-files?name=absent-fixture.json"},
				{http.MethodPatch, "/v0/management/auth-files/fields"},
				{http.MethodPatch, "/v0/management/auth-files/status"},
			} {
				req := httptest.NewRequest(target.method, target.path, bytes.NewReader(payload))
				req.ContentLength = -1
				req.RemoteAddr = "127.0.0.1:12345"
				req.Header.Set("Authorization", "Bearer fixture-management")
				got := httptest.NewRecorder()
				server.engine.ServeHTTP(got, req)
				if got.Code != http.StatusRequestEntityTooLarge {
					t.Errorf("%s %s returned %d: %s", target.method, target.path, got.Code, got.Body)
				}
			}
		},
	)
	t.Run(
		"multipart overflow is classified before file parsing", func(t *testing.T) {
			var body bytes.Buffer
			writer := multipart.NewWriter(&body)
			if _, err := writer.CreateFormFile("file", "fixture.json"); err != nil {
				t.Fatal(err)
			}
			if err := writer.Close(); err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(http.MethodPost, "/v0/management/vertex/import", &body)
			req.ContentLength = -1
			req.RemoteAddr = "127.0.0.1:12345"
			req.Header.Set("Authorization", "Bearer fixture-management")
			req.Header.Set("Content-Type", writer.FormDataContentType())
			got := httptest.NewRecorder()
			server.engine.ServeHTTP(got, req)
			if got.Code != http.StatusRequestEntityTooLarge {
				t.Fatalf("Vertex import returned %d: %s", got.Code, got.Body)
			}
		},
	)
	for _, yaml := range []string{
		"max-request-body-bytes: 0\n", "max-request-body-bytes: -1\n", "max-request-body-bytes: 1024\n",
	} {
		t.Run(
			strings.TrimSpace(yaml), func(t *testing.T) {
				setLimit(yaml)
				payload := []byte(strings.Repeat("b", 64))
				got, _ := request(fixture, "test-key", "", payload, int64(len(payload)), 1)
				if got.Code != http.StatusOK || !bytes.Equal(got.Body.Bytes(), payload) {
					t.Fatalf("route limit was reduced: %d", got.Code)
				}
				got, _ = request(fixture, "test-key", "", append(payload, 'b'), -1, 1)
				if got.Code != http.StatusRequestEntityTooLarge {
					t.Fatalf("route limit was raised: %d", got.Code)
				}
			},
		)
	}
}
