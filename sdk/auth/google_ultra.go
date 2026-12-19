package auth

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net"
	"net/http"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/auth/googleultra"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/constant"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/misc"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/config"
	log "github.com/sirupsen/logrus"
)

func init() {
	registerRefreshLead(constant.GoogleUltra, NewGoogleUltraAuthenticator)
}

type GoogleUltraAuthenticator struct{}

func NewGoogleUltraAuthenticator() Authenticator             { return GoogleUltraAuthenticator{} }
func (GoogleUltraAuthenticator) Provider() string            { return constant.GoogleUltra }
func (GoogleUltraAuthenticator) RefreshLead() *time.Duration { return new(15 * time.Minute) }

func (GoogleUltraAuthenticator) Login(
	ctx context.Context, cfg *config.Config, opts *LoginOptions,
) (*coreauth.Auth, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if opts == nil {
		opts = &LoginOptions{}
	}
	port := opts.CallbackPort
	if port == 0 {
		port = googleultra.CallbackPort
	}
	login, err := googleultra.Begin(cfg, port)
	if err != nil {
		return nil, err
	}
	listener, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return nil, fmt.Errorf("google-ultra: callback listener: %w", err)
	}
	callback := antigravityCallback{results: make(chan *misc.OAuthCallback, 1)}
	mux := http.NewServeMux()
	mux.HandleFunc(googleultra.CallbackPath, callback.handler(login.State))
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	serverErrors := make(chan error, 1)
	go func() {
		if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serverErrors <- err
		}
	}()
	defer func() {
		if errClose := server.Close(); errClose != nil {
			log.Warnf("google-ultra: close callback server: %v", errClose)
		}
	}()
	openBrowserForAuth("Google AI Ultra", login.URL, port, opts.NoBrowser)
	result, err := misc.WaitForOAuthCallback(ctx, constant.GoogleUltra, opts.Prompt, callback.results, serverErrors)
	if err != nil {
		return nil, err
	}
	if result == nil || result.State != login.State {
		return nil, errors.New("google-ultra: invalid callback state")
	}
	result = callback.accept(result)
	if result.Error != "" {
		return nil, errors.New("google-ultra: authorization declined")
	}
	return CompleteGoogleUltraLogin(ctx, login, result.State, result.Code)
}

// RefreshGoogleUltra returns an independent candidate for the manager's generation-checked save.
func RefreshGoogleUltra(
	ctx context.Context, cfg *config.Config, auth *coreauth.Auth, client *http.Client,
) (*coreauth.Auth, error) {
	if auth == nil || auth.Provider != constant.GoogleUltra || auth.AuthKind() == coreauth.AuthKindAPIKey ||
		coreauth.IsPluginVirtualAuth(auth) || auth.Attributes[AttributePluginOwned] == "true" {
		return nil, errors.New("google-ultra: OAuth credential required")
	}
	updated := auth.Clone()
	meta, err := googleultra.Refresh(ctx, cfg, client, updated.Metadata)
	if err != nil {
		return nil, err
	}
	updated.Metadata = meta
	updated.LastRefreshedAt = time.Now().UTC()
	return updated, nil
}

// CompleteGoogleUltraLogin leaves publication to the caller's credential store.
func CompleteGoogleUltraLogin(
	ctx context.Context, login *googleultra.Login, state, code string,
) (*coreauth.Auth, error) {
	meta, err := login.Exchange(ctx, state, code)
	if err != nil {
		return nil, err
	}
	subject := meta["account_id"].(string)
	name := fmt.Sprintf("google-ultra-%x.json", sha256.Sum256([]byte(subject)))
	return &coreauth.Auth{
		Provider: constant.GoogleUltra, ID: name, FileName: name, Label: "Google AI Ultra", Metadata: meta,
	}, nil
}
