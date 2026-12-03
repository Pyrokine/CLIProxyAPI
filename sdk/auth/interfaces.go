package auth

import (
	"context"
	"errors"
	"time"

	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/config"
)

//goland:noinspection GoUnnecessarilyExportedIdentifiers,GoUnusedGlobalVariable
var ErrRefreshNotSupported = errors.New("cliproxy auth: refresh not supported")

// LoginOptions captures generic knobs shared across authenticators.
// Provider-specific logic can inspect Metadata for extra parameters.
type LoginOptions struct {
	NoBrowser    bool
	ProjectID    string
	CallbackPort int
	Metadata     map[string]string
	// For browser login, Prompt may still be reading when the callback or cancellation completes.
	Prompt func(prompt string) (string, error)
	// ProxyURL overrides the configured proxy for this login and its saved credential.
	ProxyURL string
}

// Authenticator manages login and optional refresh flows for a provider.
type Authenticator interface {
	Provider() string
	Login(ctx context.Context, cfg *config.Config, opts *LoginOptions) (*coreauth.Auth, error)
	RefreshLead() *time.Duration
}
