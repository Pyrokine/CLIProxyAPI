package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/auth/copilot"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/browser"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/config"
	log "github.com/sirupsen/logrus"
)

// CopilotAuthenticator uses the operator's registered GitHub OAuth App for device authorization.
type CopilotAuthenticator struct{}

func (*CopilotAuthenticator) Provider() string { return copilot.Provider }

func (*CopilotAuthenticator) RefreshLead() *time.Duration {
	lead := 5 * time.Minute
	return &lead
}

func CopilotOAuthAvailable() bool { return copilot.OAuthClientID() != "" }

func (*CopilotAuthenticator) Login(ctx context.Context, cfg *config.Config, opts *LoginOptions) (
	*coreauth.Auth,
	error,
) {
	if cfg == nil {
		return nil, errors.New("copilot: configuration is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	client := util.SetProxy(&cfg.SDKConfig, &http.Client{Timeout: 30 * time.Second})
	device, err := copilot.StartDeviceFlow(ctx, client, copilot.OAuthClientID())
	if err != nil {
		return nil, err
	}
	fmt.Printf("Open %s and enter GitHub device code: %s\n", device.VerificationURI, device.UserCode)
	if (opts == nil || !opts.NoBrowser) && browser.IsAvailable() {
		if err = browser.OpenURL(device.VerificationURI); err != nil {
			log.Warn("Could not open GitHub device authorization URL; open the displayed URL manually")
		}
	}
	return CompleteCopilotDeviceLogin(ctx, client, device, nil)
}

func CompleteCopilotDeviceLogin(
	ctx context.Context,
	client *http.Client,
	device copilot.DeviceCode,
	approved func() bool,
) (*coreauth.Auth, error) {
	grant, err := copilot.PollDeviceFlow(ctx, client, device)
	if err != nil {
		return nil, err
	}
	if approved != nil && !approved() {
		return nil, context.Canceled
	}
	account, err := copilot.GetAccount(ctx, client, grant)
	if err != nil {
		return nil, err
	}
	inference, err := copilot.Exchange(ctx, client, grant)
	if err != nil {
		return nil, err
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	accountID := strconv.FormatInt(account.ID, 10)
	name := "copilot-" + accountID + ".json"
	now := time.Now().UTC()
	return &coreauth.Auth{
		ID: name, FileName: name, Provider: copilot.Provider, Label: strings.TrimSpace(account.Login),
		Status: coreauth.StatusActive, CreatedAt: now, UpdatedAt: now, LastRefreshedAt: now,
		Attributes: map[string]string{coreauth.AttributeAuthKind: coreauth.AuthKindOAuth},
		Metadata: map[string]any{
			"type": copilot.Provider, "auth_kind": "oauth", "account_id": accountID, "username": account.Login,
			"refresh_token": grant, "access_token": inference.AccessToken, "base_url": inference.BaseURL,
			"expired": inference.ExpiresAt.Format(time.RFC3339), "last_refresh": now.Format(time.RFC3339),
		},
	}, nil
}
