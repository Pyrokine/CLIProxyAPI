package gemini

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/api/handlers"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/config"
	"github.com/gin-gonic/gin"
)

func TestGeminiActionUsesLastColonAndRejectsUnknownMethods(t *testing.T) {
	h := NewAPIHandler(handlers.NewBaseAPIHandlers(&config.SDKConfig{}, nil))
	router := gin.New()
	router.POST(
		"/v1beta/models/*action", func(c *gin.Context) {
			c.Set(handlers.MaxRequestBodyBytesContextKey, int64(1))
			h.GeminiHandler(c)
		},
	)
	for action, status := range map[string]int{
		"fixture:version:generateContent": http.StatusRequestEntityTooLarge,
		"fixture:unknownMethod":           http.StatusNotFound,
		"fixture:":                        http.StatusNotFound,
	} {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1beta/models/"+action, strings.NewReader(`{}`)))
		if rec.Code != status {
			t.Fatalf("%s status = %d, want %d: %s", action, rec.Code, status, rec.Body.String())
		}
	}
}
