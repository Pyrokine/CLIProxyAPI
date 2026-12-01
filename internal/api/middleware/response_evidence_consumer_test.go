package middleware

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/logging"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/api/handlers"
	"github.com/gin-gonic/gin"
)

func TestRequestLoggingPublishesExecutorResponseEvidence(t *testing.T) {
	for _, tc := range []struct {
		name      string
		full      bool
		responded bool
		failed    bool
	}{
		{name: "error only with upstream response", responded: true, failed: true},
		{name: "full with upstream response", full: true, responded: true, failed: true},
		{name: "full with local dial failure", full: true, failed: true},
		{name: "error only omits recovered failure", responded: true},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				dir := t.TempDir()
				cfg := &config.Config{}
				cfg.RequestLog = tc.full
				base := handlers.NewBaseAPIHandlers(&config.SDKConfig{RequestLog: tc.full}, nil)
				router := gin.New()
				router.Use(RequestLoggingMiddleware(logging.NewFileRequestLogger(tc.full, dir, "", 10)))
				router.POST(
					"/v1/responses", func(c *gin.Context) {
						ctx, finish := base.GetContextWithCancel(nil, c, t.Context())
						executor.RecordAPIRequest(
							ctx, cfg, "https://api.example.com/v1/responses", http.MethodPost,
							nil, []byte(`{"input":"user fixture"}`), "openai", nil,
						)
						if tc.responded {
							executor.RecordAPIResponseMetadata(
								ctx, cfg, http.StatusOK,
								http.Header{"Content-Type": {"application/json"}},
							)
							executor.AppendAPIResponseChunk(
								ctx, cfg,
								[]byte(`{"output":"upstream fixture","access_token":"synthetic-upstream-value"}`),
							)
						}
						localErr := errors.New("fixture transport diagnostic: access_token=synthetic-diagnostic-value")
						executor.RecordAPIResponseError(ctx, cfg, localErr)
						if tc.failed {
							base.WriteErrorResponse(
								c, &handlers.ErrorMessage{
									StatusCode: http.StatusBadGateway, Error: errors.New("provider request failed"),
								},
							)
							finish(localErr)
							return
						}
						c.Status(http.StatusOK)
						finish()
					},
				)

				response := httptest.NewRecorder()
				router.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/v1/responses", nil))
				entries, err := os.ReadDir(dir)
				if err != nil {
					t.Fatal(err)
				}
				if !tc.failed {
					if response.Code != http.StatusOK || len(entries) != 0 {
						t.Fatalf("successful request status=%d produced logs %v", response.Code, entries)
					}
					return
				}
				if response.Code != http.StatusBadGateway || len(entries) != 1 {
					t.Fatalf("failed request status=%d logs=%v", response.Code, entries)
				}
				body, err := os.ReadFile(filepath.Join(dir, entries[0].Name()))
				if err != nil {
					t.Fatal(err)
				}
				content := string(body)
				upstream, downstream, found := strings.Cut(content, "=== RESPONSE ===\n")
				if !found || !strings.Contains(downstream, "fixture transport diagnostic") ||
					strings.Contains(upstream, "fixture transport diagnostic") || strings.Contains(
					content, "synthetic-diagnostic-value",
				) {
					t.Fatal("local diagnostic must appear only in the downstream response section and be masked")
				}
				if strings.Contains(upstream, "=== API RESPONSE 1 ===") != tc.responded {
					t.Fatalf(
						"upstream response evidence present = %v, want %v",
						strings.Contains(upstream, "=== API RESPONSE 1 ==="), tc.responded,
					)
				}
				if tc.responded && (!strings.Contains(upstream, "Status: 200") || !strings.Contains(
					upstream, "upstream fixture",
				) ||
					strings.Contains(content, "synthetic-upstream-value")) {
					t.Fatal("upstream HTTP status and body must be captured with credential values masked")
				}
			},
		)
	}
}
