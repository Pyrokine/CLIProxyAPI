package management

import (
	"context"
	"errors"
	"net/http"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/auth/googleultra"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/constant"
	sdkAuth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/auth"
	"github.com/gin-gonic/gin"
)

func (h *Handler) RequestGoogleUltraToken(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	cfg, ok := h.authFlowConfig(c)
	if !ok {
		return
	}
	login, err := googleultra.Begin(cfg, googleultra.CallbackPort)
	if err != nil {
		rejectMutation(c.Request.Context())
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": err.Error()})
		return
	}
	const provider = constant.GoogleUltra
	forwarder, ok := h.setupOAuthForwarder(c, cfg, provider, googleultra.CallbackPort, "/google-ultra/callback")
	if !ok {
		return
	}
	state := login.State
	registerOAuthSessionForAuthDir(state, provider, oauthRequestNonce(c), cfg.AuthDir, c.Request.Context())
	ctx, cancel := context.WithCancel(populateAuthContext(context.Background(), c))
	if !setOAuthSessionCancel(state, provider, cancel) {
		cancel()
		if forwarder != nil {
			stopCallbackForwarderInstance(googleultra.CallbackPort, forwarder)
		}
		c.JSON(http.StatusConflict, gin.H{"error": "OAuth session expired"})
		return
	}
	go func() {
		defer cancel()
		if forwarder != nil {
			defer stopCallbackForwarderInstance(googleultra.CallbackPort, forwarder)
		}
		result, err := waitForOAuthCallback(cfg.AuthDir, provider, state, googleultra.SignInTimeout)
		if err != nil {
			return
		}
		if result["error"] != "" {
			setPendingOAuthSessionError(state, provider, "Google AI Ultra authorization declined")
			return
		}
		if !oauthSessions.setPhase(state, provider, "exchanging") {
			return
		}
		record, err := sdkAuth.CompleteGoogleUltraLogin(ctx, login, result["state"], result["code"])
		if err != nil {
			message := "Google AI Ultra token exchange failed"
			if errors.Is(err, googleultra.ErrConsent) {
				message = googleultra.ErrConsent.Error()
			}
			setPendingOAuthSessionError(state, provider, message)
			return
		}
		if _, err := h.saveOAuthTokenRecord(ctx, cfg.AuthDir, state, provider, record); err != nil {
			setOAuthSaveError(state, err, "Failed to save Google AI Ultra credential")
			return
		}
		completeOAuthSession(state)
	}()
	CompleteMutation(c.Request.Context())
	c.JSON(
		http.StatusOK, gin.H{
			"status": "ok", "url": login.URL, "state": state, "expires_in": int(googleultra.SignInTimeout.Seconds()),
		},
	)
}
