package management

import (
	"net/http"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/gin-gonic/gin"
)

func TestOAuthCallbackPreparationFailureLeavesNoPendingSession(t *testing.T) {
	dir := t.TempDir()
	h := &Handler{cfg: &config.Config{AuthDir: dir}}
	for _, start := range []gin.HandlerFunc{
		h.RequestAnthropicToken, h.RequestCodexToken, h.RequestAntigravityToken, h.RequestIFlowToken,
	} {
		resp := runConfigListRequest(start, http.MethodGet, "/oauth/start?is_webui=true", "")
		if resp.Code != http.StatusInternalServerError {
			t.Fatalf("callback preparation status=%d body=%s", resp.Code, resp.Body.String())
		}
	}
	oauthSessions.mu.RLock()
	defer oauthSessions.mu.RUnlock()
	for _, session := range oauthSessions.sessions {
		if session.AuthDir == dir {
			t.Fatal("OAuth session published without a callback destination")
		}
	}
}
