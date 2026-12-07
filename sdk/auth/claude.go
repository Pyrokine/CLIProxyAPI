package auth

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/auth/claude"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/auth/oauthcommon"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/misc"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/config"
	log "github.com/sirupsen/logrus"
)

// ClaudeAuthenticator implements the OAuth login flow for Anthropic Claude accounts.
type ClaudeAuthenticator struct {
	CallbackPort int
}

// NewClaudeAuthenticator constructs a Claude authenticator with default settings.
func NewClaudeAuthenticator() *ClaudeAuthenticator {
	return &ClaudeAuthenticator{CallbackPort: 54545}
}

func (a *ClaudeAuthenticator) Provider() string {
	return "claude"
}

func (a *ClaudeAuthenticator) RefreshLead() *time.Duration {
	return new(4 * time.Hour)
}

func (a *ClaudeAuthenticator) Login(ctx context.Context, cfg *config.Config, opts *LoginOptions) (
	*coreauth.Auth,
	error,
) {
	if cfg == nil {
		return nil, fmt.Errorf("cliproxy auth: configuration is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if opts == nil {
		opts = &LoginOptions{}
	}

	callbackPort := a.CallbackPort
	if opts.CallbackPort > 0 {
		callbackPort = opts.CallbackPort
	}

	pkceCodes, err := misc.GeneratePKCECodes()
	if err != nil {
		return nil, fmt.Errorf("claude pkce generation failed: %w", err)
	}

	state, err := misc.GenerateRandomState()
	if err != nil {
		return nil, fmt.Errorf("claude state generation failed: %w", err)
	}

	oauthServer := oauthcommon.NewOAuthServer(
		callbackPort, oauthcommon.ServerConfig{
			CallbackPath:       "/callback",
			DefaultPlatformURL: "https://console.anthropic.com/",
			ProviderName:       "Claude",
		},
	)
	if err = oauthServer.Start(); err != nil {
		if strings.Contains(err.Error(), "already in use") {
			return nil, oauthcommon.NewAuthenticationError(oauthcommon.ErrPortInUse, err)
		}
		return nil, oauthcommon.NewAuthenticationError(oauthcommon.ErrServerStartFailed, err)
	}
	defer func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if stopErr := oauthServer.Stop(stopCtx); stopErr != nil {
			log.Warnf("claude oauth server stop error: %v", stopErr)
		}
	}()

	authSvc := claude.NewAuth(cfg)

	authURL, returnedState, err := authSvc.GenerateAuthURL(state, pkceCodes)
	if err != nil {
		return nil, fmt.Errorf("claude authorization url generation failed: %w", err)
	}
	state = returnedState

	openBrowserForAuth("Claude", authURL, callbackPort, opts.NoBrowser)
	fmt.Println("Waiting for Claude authentication callback...")

	result, err := waitForOAuthCallback(ctx, oauthServer, opts.Prompt)
	if err != nil {
		return nil, err
	}

	if result.Error != "" {
		return nil, oauthcommon.NewOAuthError(result.Error, result.ErrorDescription, http.StatusBadRequest)
	}

	if result.State != state {
		log.Errorf("State mismatch: expected %s, got %s", state, result.State)
		return nil, oauthcommon.NewAuthenticationError(oauthcommon.ErrInvalidState, fmt.Errorf("state mismatch"))
	}

	log.Debug("Claude authorization code received; exchanging for tokens")
	log.Debugf("Code: %s, State: %s", result.Code[:min(20, len(result.Code))], state)

	authBundle, err := authSvc.ExchangeCodeForTokens(ctx, result.Code, state, pkceCodes)
	if err != nil {
		log.Errorf("Token exchange failed: %v", err)
		return nil, oauthcommon.NewAuthenticationError(oauthcommon.ErrCodeExchangeFailed, err)
	}

	tokenStorage := authSvc.CreateTokenStorage(authBundle)

	if tokenStorage == nil || tokenStorage.Email == "" {
		return nil, fmt.Errorf("claude token storage missing account information")
	}

	fileName := claude.CredentialFileName(
		tokenStorage.Email,
		tokenStorage.OrganizationUUID,
		tokenStorage.AccountUUID,
	)
	metadata := map[string]any{
		"email": tokenStorage.Email,
	}
	if tokenStorage.AccountUUID != "" {
		metadata["account_uuid"] = tokenStorage.AccountUUID
	}
	if tokenStorage.OrganizationUUID != "" {
		metadata["organization_uuid"] = tokenStorage.OrganizationUUID
	}
	if tokenStorage.OrganizationName != "" {
		metadata["organization_name"] = tokenStorage.OrganizationName
	}
	if tokenStorage.OrganizationType != "" {
		metadata["organization_type"] = tokenStorage.OrganizationType
	}
	if tokenStorage.RateLimitTier != "" {
		metadata["rate_limit_tier"] = tokenStorage.RateLimitTier
	}
	if len(tokenStorage.DeviceIDs) > 0 {
		metadata[claude.DeviceIDsMetadataKey] = append([]string(nil), tokenStorage.DeviceIDs...)
	}

	fmt.Println("Claude authentication successful")
	if authBundle.APIKey != "" {
		fmt.Println("Claude API key obtained and stored")
	}

	return &coreauth.Auth{
		ID:       fileName,
		Provider: a.Provider(),
		FileName: fileName,
		Storage:  tokenStorage,
		Metadata: metadata,
	}, nil
}
