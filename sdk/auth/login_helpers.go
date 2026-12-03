package auth

import (
	"context"
	"errors"
	"fmt"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/auth/oauthcommon"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/browser"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/misc"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	log "github.com/sirupsen/logrus"
)

// openBrowserForAuth attempts to open a browser for OAuth authentication.
// Falls back to printing the URL with SSH tunnel instructions.
func openBrowserForAuth(providerName, authURL string, port int, noBrowser bool) {
	if !noBrowser {
		fmt.Printf("Opening browser for %s authentication\n", providerName)
		if !browser.IsAvailable() {
			log.Warn("No browser available; please open the URL manually")
			util.PrintSSHTunnelInstructions(port)
			fmt.Printf("Visit the following URL to continue authentication:\n%s\n", authURL)
		} else if err := browser.OpenURL(authURL); err != nil {
			log.Warnf("Failed to open browser automatically: %v", err)
			util.PrintSSHTunnelInstructions(port)
			fmt.Printf("Visit the following URL to continue authentication:\n%s\n", authURL)
		}
	} else {
		util.PrintSSHTunnelInstructions(port)
		fmt.Printf("Visit the following URL to continue authentication:\n%s\n", authURL)
	}
}

func waitForOAuthCallback(
	ctx context.Context,
	oauthServer *oauthcommon.OAuthServer,
	prompt func(string) (string, error),
) (*oauthcommon.OAuthResult, error) {
	result, err := oauthServer.WaitForCallback(ctx, prompt)
	if errors.Is(err, misc.ErrOAuthCallbackTimeout) {
		return nil, oauthcommon.NewAuthenticationError(oauthcommon.ErrCallbackTimeout, err)
	}
	return result, err
}
