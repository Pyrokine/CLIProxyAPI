package gemini

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/api/handlers"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	coreexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	sdkconfig "github.com/Pyrokine/CLIProxyAPI/v6/sdk/config"
	"github.com/gin-gonic/gin"
)

type geminiBootstrapFixture struct {
	coreauth.ProviderExecutor
	start <-chan struct{}
}

func (geminiBootstrapFixture) Identifier() string { return "gemini-bootstrap-fixture" }

func (e geminiBootstrapFixture) ExecuteStream(
	ctx context.Context,
	_ *coreauth.Auth,
	_ coreexecutor.Request,
	_ coreexecutor.Options,
) (*coreexecutor.StreamResult, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-e.start:
		return nil, &coreauth.Error{HTTPStatus: http.StatusBadRequest, Message: "synthetic validation failure"}
	}
}

type geminiHeartbeatRecorder struct {
	*httptest.ResponseRecorder
	ready chan struct{}
	once  sync.Once
}

func (w *geminiHeartbeatRecorder) Write(p []byte) (int, error) {
	if bytes.Equal(p, []byte("\n\n")) {
		w.once.Do(func() { close(w.ready) })
	}
	return w.ResponseRecorder.Write(p)
}

func TestPublicGeminiSetupHeartbeatAndOriginalFailure(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const model = "public-gemini-bootstrap-fixture"
	for _, alt := range []string{"sse", "json"} {
		t.Run(
			alt, func(t *testing.T) {
				manager := coreauth.NewManager(nil, nil, nil)
				rec := &geminiHeartbeatRecorder{ResponseRecorder: httptest.NewRecorder(), ready: make(chan struct{})}
				if alt == "json" {
					rec.once.Do(func() { close(rec.ready) })
				}
				executor := geminiBootstrapFixture{start: rec.ready}
				manager.RegisterExecutor(executor)
				auth := &coreauth.Auth{ID: t.Name(), Provider: executor.Identifier(), Status: coreauth.StatusActive}
				if _, err := manager.Register(t.Context(), auth); err != nil {
					t.Fatal(err)
				}
				models := registry.GetGlobalRegistry()
				models.RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: model}})
				defer models.UnregisterClient(auth.ID)
				h := NewAPIHandler(
					handlers.NewBaseAPIHandlers(
						&sdkconfig.SDKConfig{Streaming: sdkconfig.StreamingConfig{KeepAliveSeconds: 1}}, manager,
					),
				)
				router := gin.New()
				router.POST("/v1beta/models/*action", h.GeminiHandler)
				ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
				defer cancel()
				req := httptest.NewRequestWithContext(
					ctx, http.MethodPost, "/v1beta/models/"+model+":streamGenerateContent?alt="+alt,
					strings.NewReader(`{"contents":[]}`),
				)
				router.ServeHTTP(rec, req)
				body := rec.Body.String()
				if !strings.Contains(body, "synthetic validation failure") {
					t.Fatalf("original failure lost: status=%d body=%s", rec.Code, body)
				}
				if alt == "sse" {
					if rec.Code != http.StatusOK || !strings.HasPrefix(body, "\n\n{\"error\":") ||
						!strings.Contains(
							body,
							`"code":400`,
						) || !strings.Contains(body, `"status":"INVALID_ARGUMENT"`) ||
						strings.Contains(body, "event: error") {
						t.Fatalf("committed SSE status=%d body=%s", rec.Code, body)
					}
				} else if rec.Code != http.StatusBadRequest || strings.Contains(
					body, "keep-alive",
				) || strings.Contains(body, "event:") {
					t.Fatalf("legacy JSON status=%d body=%s", rec.Code, body)
				}
			},
		)
	}
}

func TestPublicGeminiBodyLimitReturns413(t *testing.T) {
	h := NewAPIHandler(handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, nil))
	router := gin.New()
	router.POST(
		"/v1beta/models/*action", func(c *gin.Context) {
			c.Set(handlers.MaxRequestBodyBytesContextKey, int64(6))
			h.GeminiHandler(c)
		},
	)
	rec := httptest.NewRecorder()
	router.ServeHTTP(
		rec, httptest.NewRequest(
			http.MethodPost, "/v1beta/models/synthetic:generateContent", strings.NewReader(`{"contents":[]}`),
		),
	)
	if rec.Code != http.StatusRequestEntityTooLarge || !strings.Contains(rec.Body.String(), "request body too large") {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body)
	}
}
