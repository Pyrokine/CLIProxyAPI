package management

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/auth/copilot"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/misc"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor"
	sdkAuth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/auth"
	"github.com/gin-gonic/gin"
)

func (h *Handler) RequestCopilotToken(c *gin.Context) {
	cfg, ok := h.authFlowConfig(c)
	if !ok {
		return
	}
	if cfg.Home.Enabled {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "local OAuth is unavailable in Home mode"})
		return
	}
	clientID := copilot.OAuthClientID()
	if clientID == "" {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": copilot.ErrOAuthNotConfigured.Error()})
		return
	}
	nonce := oauthRequestNonce(c)
	if nonce == "" || len(nonce) > maxOAuthNonceLength {
		c.JSON(http.StatusBadRequest, gin.H{"error": "oauth initiator credential is required"})
		return
	}
	state, err := misc.GenerateRandomState()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate OAuth state"})
		return
	}
	state = copilot.Provider + "-" + state
	client := executor.NewProxyAwareHTTPClient(c.Request.Context(), cfg, nil, 30*time.Second)
	device, err := copilot.StartDeviceFlow(c.Request.Context(), client, clientID)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "failed to start Copilot device authorization"})
		return
	}
	registerOAuthSessionForAuthDir(state, copilot.Provider, nonce, cfg.AuthDir, c.Request.Context())
	ctx, cancel := context.WithTimeout(
		populateAuthContext(context.Background(), c),
		min(time.Duration(device.ExpiresIn)*time.Second, oauthSessionTTL),
	)
	if !setOAuthSessionCancel(state, copilot.Provider, cancel) {
		cancel()
		c.JSON(http.StatusConflict, gin.H{"error": "Copilot device authorization is no longer pending"})
		return
	}
	go func() {
		defer cancel()
		record, errLogin := sdkAuth.CompleteCopilotDeviceLogin(
			ctx, client, device, func() bool {
				return oauthSessions.setPhase(state, copilot.Provider, "exchanging")
			},
		)
		if errLogin != nil {
			message := "Copilot device authorization failed"
			if errors.Is(errLogin, context.DeadlineExceeded) {
				message = "Copilot device authorization expired"
			}
			setPendingOAuthSessionError(state, copilot.Provider, message)
			return
		}
		if _, errSave := h.saveOAuthTokenRecord(ctx, cfg.AuthDir, state, copilot.Provider, record); errSave != nil {
			setOAuthSaveError(state, errSave, "Failed to save Copilot credential")
			return
		}
		completeOAuthSession(state)
	}()
	CompleteMutation(c.Request.Context())
	c.JSON(
		http.StatusOK, gin.H{
			"status": "ok", "state": state, "flow": "device", "url": device.VerificationURI,
			"user_code": device.UserCode, "expires_in": min(device.ExpiresIn, int(oauthSessionTTL/time.Second)),
		},
	)
}
