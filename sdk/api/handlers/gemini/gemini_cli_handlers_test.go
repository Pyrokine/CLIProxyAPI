package gemini

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/access"
	sdkconfig "github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/api/handlers"
	"github.com/gin-gonic/gin"
)

type cliTestTransport func(*http.Request) (*http.Response, error)

func (f cliTestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestGeminiCLIAuxiliaryRequestCancellationAndReadFailure(t *testing.T) {
	gin.SetMode(gin.TestMode)
	originalTransport := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = originalTransport })
	handler := NewCLIAPIHandler(
		handlers.NewBaseAPIHandlers(
			&sdkconfig.SDKConfig{EnableGeminiCLIEndpoint: true}, nil,
		),
	)

	for _, name := range []string{"success", "cancellation", "incomplete response"} {
		t.Run(
			name, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				called := false
				http.DefaultTransport = cliTestTransport(
					func(req *http.Request) (*http.Response, error) {
						called = true
						if req.Method != http.MethodPost || req.URL.Path != "/v1internal:loadCodeAssist" {
							t.Errorf("unexpected outbound method or path: %s %s", req.Method, req.URL.Path)
						}
						if name == "cancellation" {
							cancel()
							if !errors.Is(req.Context().Err(), context.Canceled) {
								t.Error("outbound request did not inherit cancellation")
							}
							return nil, context.Canceled
						}
						var body io.Reader = strings.NewReader(`{"status":"ready"}`)
						if name == "incomplete response" {
							body = iotest.ErrReader(io.ErrUnexpectedEOF)
						}
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": {"application/json"}},
							Body:       io.NopCloser(body),
						}, nil
					},
				)
				recorder := httptest.NewRecorder()
				ginCtx, _ := gin.CreateTestContext(recorder)
				ginCtx.Request = httptest.NewRequestWithContext(
					ctx, http.MethodPost, "/v1internal:loadCodeAssist", strings.NewReader(`{}`),
				)
				ginCtx.Request.RemoteAddr, ginCtx.Request.Host = "127.0.0.1:12345", "localhost:8080"
				handler.CLIHandler(ginCtx)
				if !called {
					t.Fatal("auxiliary request did not reach the synthetic transport")
				}
				status, body := recorder.Code, recorder.Body.String()
				if name == "success" && (status != http.StatusOK || body != `{"status":"ready"}`) {
					t.Fatalf("successful response = %d %s", status, body)
				}
				if name == "incomplete response" && (status != http.StatusBadGateway || !strings.Contains(
					body, "failed to read Gemini CLI upstream response",
				)) {
					t.Fatalf("read error response = %d %s", status, body)
				}
			},
		)
	}
}

func TestGeminiCLIHandlerRequiresEndpointConfig(t *testing.T) {
	gin.SetMode(gin.TestMode)

	base := handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, nil)
	handler := NewCLIAPIHandler(base)
	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(rec)
	req := httptest.NewRequest(
		http.MethodPost, "http://127.0.0.1:8080/v1internal:generateContent", strings.NewReader(`{}`),
	)
	req.RemoteAddr = "127.0.0.1:12345"
	req.Host = "127.0.0.1:8080"
	ctx.Request = req

	handler.CLIHandler(ctx)

	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusForbidden)
	}
	if !strings.Contains(rec.Body.String(), "Gemini CLI endpoint is disabled") {
		t.Fatalf("response body = %q, want disabled endpoint error", rec.Body.String())
	}
}

func TestGeminiCLIHandlerAllowsEndpointConfigBeforeLocalCheck(t *testing.T) {
	gin.SetMode(gin.TestMode)

	base := handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{EnableGeminiCLIEndpoint: true}, nil)
	handler := NewCLIAPIHandler(base)
	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(rec)
	//goland:noinspection HttpUrlsUsage
	req := httptest.NewRequest(
		http.MethodPost, "http://example.com/v1internal:generateContent", strings.NewReader(`{}`),
	)
	req.RemoteAddr = "127.0.0.1:12345"
	req.Host = "example.com"
	ctx.Request = req

	handler.CLIHandler(ctx)

	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusForbidden)
	}
	if !strings.Contains(rec.Body.String(), "CLI reply only allow local access") {
		t.Fatalf("response body = %q, want local access error", rec.Body.String())
	}
}

func TestGeminiCLILocalRequestRejectsForwardedClient(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/v1internal:generateContent", nil)
	req.RemoteAddr = "127.0.0.1:12345"
	req.Host = "127.0.0.1:8080"
	req.Header.Set("X-Forwarded-For", "198.51.100.41")
	client := access.ResolveClientAddress(req, []string{"127.0.0.1/32"})
	req = req.WithContext(access.WithClientAddress(req.Context(), client))

	if isGeminiCLILocalRequest(req) {
		t.Fatal("forwarded client was treated as a local Gemini CLI request")
	}
}

func TestGeminiCLILocalRequestRequiresLoopbackRemoteAndHost(t *testing.T) {
	tests := []struct {
		name       string
		remoteAddr string
		host       string
		want       bool
	}{
		{name: "loopback remote and host", remoteAddr: "127.0.0.1:12345", host: "127.0.0.1:8080", want: true},
		{name: "loopback remote and localhost host", remoteAddr: "127.0.0.1:12345", host: "localhost:8080", want: true},
		{name: "loopback remote arbitrary host", remoteAddr: "127.0.0.1:12345", host: "example.com", want: false},
		{name: "non loopback remote", remoteAddr: "203.0.113.10:12345", host: "127.0.0.1:8080", want: false},
	}

	for _, tt := range tests {
		t.Run(
			tt.name, func(t *testing.T) {
				//goland:noinspection HttpUrlsUsage
				req := httptest.NewRequest(http.MethodPost, "http://"+tt.host+"/v1internal:generateContent", nil)
				req.RemoteAddr = tt.remoteAddr
				req.Host = tt.host

				if got := isGeminiCLILocalRequest(req); got != tt.want {
					t.Fatalf("isGeminiCLILocalRequest() = %v, want %v", got, tt.want)
				}
			},
		)
	}
}
