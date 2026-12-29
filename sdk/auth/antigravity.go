package auth

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/auth/antigravity"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/misc"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/config"
	log "github.com/sirupsen/logrus"
)

// AntigravityAuthenticator implements OAuth login for the antigravity provider.
//
//goland:noinspection GoUnnecessarilyExportedIdentifiers
type AntigravityAuthenticator struct{}

// NewAntigravityAuthenticator constructs a new authenticator instance.
func NewAntigravityAuthenticator() Authenticator { return &AntigravityAuthenticator{} }

// Provider returns the provider key for antigravity.
func (AntigravityAuthenticator) Provider() string { return "antigravity" }

// RefreshLead 指定 Antigravity 凭证在到期前 30 分钟刷新
func (AntigravityAuthenticator) RefreshLead() *time.Duration {
	return new(30 * time.Minute)
}

// Login launches a local OAuth flow to obtain antigravity tokens and persists them.
func (AntigravityAuthenticator) Login(ctx context.Context, cfg *config.Config, opts *LoginOptions) (
	*coreauth.Auth,
	error,
) {
	if cfg == nil {
		return nil, fmt.Errorf("cliproxy auth: configuration is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if opts == nil {
		opts = &LoginOptions{}
	}

	callbackPort := antigravity.CallbackPort
	if opts.CallbackPort > 0 {
		callbackPort = opts.CallbackPort
	}

	authSvc, err := antigravity.NewLogin(cfg, nil)
	if err != nil {
		return nil, err
	}
	state, err := misc.GenerateRandomState()
	if err != nil {
		return nil, fmt.Errorf("antigravity: failed to generate state: %w", err)
	}

	callback := antigravityCallback{results: make(chan *misc.OAuthCallback, 1)}
	srv, port, errServer := startAntigravityCallbackServer(callbackPort, callback.handler(state))
	if errServer != nil {
		return nil, fmt.Errorf("antigravity: failed to start callback server: %w", errServer)
	}
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()

	redirectURI := fmt.Sprintf("http://localhost:%d/oauth-callback", port)
	authURL := authSvc.BuildAuthURL(state, redirectURI)

	openBrowserForAuth("antigravity", authURL, port, opts.NoBrowser)

	fmt.Println("Waiting for antigravity authentication callback...")

	cbRes, err := misc.WaitForOAuthCallback(ctx, "antigravity", opts.Prompt, callback.results, nil)
	if errors.Is(err, misc.ErrOAuthCallbackTimeout) {
		return nil, fmt.Errorf("antigravity: authentication timed out")
	}
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if cbRes.State != state {
		return nil, fmt.Errorf("antigravity: invalid state")
	}
	cbRes = callback.accept(cbRes)
	if cbRes.Error != "" {
		return nil, fmt.Errorf("antigravity: authentication failed: %s", cbRes.Error)
	}
	if cbRes.Code == "" {
		return nil, fmt.Errorf("antigravity: missing authorization code")
	}

	ctx, cancelLogin := context.WithTimeout(ctx, time.Minute)
	defer cancelLogin()
	tokenResp, errToken := authSvc.ExchangeCodeForTokens(ctx, cbRes.Code, redirectURI)
	if errToken != nil {
		return nil, fmt.Errorf("antigravity: token exchange failed: %w", errToken)
	}

	accessToken := strings.TrimSpace(tokenResp.AccessToken)
	if accessToken == "" {
		return nil, fmt.Errorf("antigravity: token exchange returned empty access token")
	}

	email, errInfo := authSvc.FetchUserInfo(ctx, accessToken)
	if errInfo != nil {
		return nil, fmt.Errorf("antigravity: fetch user info failed: %w", errInfo)
	}
	email = strings.TrimSpace(email)
	if email == "" {
		return nil, fmt.Errorf("antigravity: empty email returned from user info")
	}

	// Fetch project ID via loadCodeAssist (same approach as Gemini CLI)
	projectID, errProject := authSvc.FetchProjectID(ctx, accessToken)
	if errProject != nil {
		return nil, fmt.Errorf("antigravity: failed to fetch project ID: %w", errProject)
	}
	log.Infof("antigravity: obtained project ID %s", util.HideAPIKey(projectID))
	if strings.TrimSpace(projectID) == "" {
		return nil, fmt.Errorf("antigravity: project ID discovery returned empty project")
	}

	fmt.Println("Antigravity authentication successful")
	fmt.Printf("Using GCP project: %s\n", util.HideAPIKey(projectID))
	return antigravityRecord(tokenResp, email, projectID), nil
}

type antigravityCallback struct {
	first   atomic.Pointer[misc.OAuthCallback]
	results chan *misc.OAuthCallback
}

func (c *antigravityCallback) accept(result *misc.OAuthCallback) *misc.OAuthCallback {
	if c.first.CompareAndSwap(nil, result) {
		return result
	}
	return c.first.Load()
}

func startAntigravityCallbackServer(port int, callback http.HandlerFunc) (*http.Server, int, error) {
	if port <= 0 {
		port = antigravity.CallbackPort
	}
	listener, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", fmt.Sprint(port)))
	if err != nil {
		return nil, 0, err
	}
	port = listener.Addr().(*net.TCPAddr).Port

	mux := http.NewServeMux()
	mux.HandleFunc("/oauth-callback", callback)

	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		if err := srv.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Warnf("antigravity callback server error: %v", err)
		}
	}()

	return srv, port, nil
}

func (c *antigravityCallback) handler(state string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		res := &misc.OAuthCallback{
			Code:  strings.TrimSpace(q.Get("code")),
			Error: strings.TrimSpace(q.Get("error")),
			State: q.Get("state"),
		}
		if r.Method != http.MethodGet || res.State != state || (res.Code == "" && res.Error == "") {
			http.Error(w, "Invalid OAuth callback", http.StatusBadRequest)
			return
		}
		if c.accept(res) != res {
			http.Error(w, "OAuth callback already received", http.StatusConflict)
			return
		}
		c.results <- res
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte("<h1>OAuth callback received</h1><p>Return to the CLI for the login result.</p>"))
	}
}

// FetchAntigravityProjectID exposes project discovery for external callers.
func FetchAntigravityProjectID(ctx context.Context, accessToken string, httpClient *http.Client) (string, error) {
	cfg := &config.Config{}
	authSvc := antigravity.NewAuth(cfg, httpClient)
	return authSvc.FetchProjectID(ctx, accessToken)
}

// AntigravityDefaultCallbackPort is the default loopback callback port.
//
//goland:noinspection GoUnnecessarilyExportedIdentifiers
const AntigravityDefaultCallbackPort = antigravity.CallbackPort

// AntigravityTokenResponse contains the tokens returned by Antigravity OAuth.
type AntigravityTokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int64  `json:"expires_in"`
	TokenType    string `json:"token_type"`
	Scope        string `json:"scope"`
}

// AntigravityDefaultCallbackURI returns the default loopback redirect URI.
func AntigravityDefaultCallbackURI() string {
	return fmt.Sprintf("http://localhost:%d/oauth-callback", AntigravityDefaultCallbackPort)
}

// AntigravityUserAgent returns the canonical Antigravity Hub user agent.
//
//goland:noinspection GoUnnecessarilyExportedIdentifiers,GoUnusedExportedFunction
func AntigravityUserAgent() string {
	return misc.AntigravityUserAgent()
}

// StartAntigravityVersionUpdater runs the shared version updater until ctx ends or the returned stop function is
// called.
// A nil proxy provider inherits the process proxy; a non-nil provider is read for each fetch.
// Starting a new updater stops the previous worker.
func StartAntigravityVersionUpdater(ctx context.Context, proxyURL func() string) func() {
	return misc.StartAntigravityVersionUpdater(ctx, proxyURL)
}

// BuildAntigravityAuthURL builds an OAuth authorization URL without starting a callback server.
func BuildAntigravityAuthURL(state, redirectURI string) string {
	return antigravity.NewAuth(nil, nil).BuildAuthURL(state, redirectURI)
}

// ExchangeAntigravityCode exchanges an authorization code through the supplied HTTP client.
//
//goland:noinspection GoUnnecessarilyExportedIdentifiers
func ExchangeAntigravityCode(
	ctx context.Context,
	code, redirectURI string,
	httpClient *http.Client,
) (*AntigravityTokenResponse, error) {
	if strings.TrimSpace(redirectURI) == "" {
		redirectURI = AntigravityDefaultCallbackURI()
	}
	tokenResp, errExchange := antigravity.NewAuth(nil, httpClient).ExchangeCodeForTokens(ctx, code, redirectURI)
	if errExchange != nil {
		return nil, errExchange
	}
	if tokenResp == nil {
		return nil, fmt.Errorf("antigravity: empty token response")
	}
	return &AntigravityTokenResponse{
		AccessToken:  tokenResp.AccessToken,
		RefreshToken: tokenResp.RefreshToken,
		ExpiresIn:    tokenResp.ExpiresIn,
		TokenType:    tokenResp.TokenType,
		Scope:        tokenResp.Scope,
	}, nil
}

// FetchAntigravityUserInfo retrieves the account email through the supplied HTTP client.
//
//goland:noinspection GoUnnecessarilyExportedIdentifiers
func FetchAntigravityUserInfo(
	ctx context.Context,
	accessToken string,
	httpClient *http.Client,
) (string, error) {
	return antigravity.NewAuth(nil, httpClient).FetchUserInfo(ctx, accessToken)
}

// BuildAntigravityAuth creates an in-memory credential record without persisting it.
//
//goland:noinspection GoUnnecessarilyExportedIdentifiers
func BuildAntigravityAuth(
	tokenResp *AntigravityTokenResponse,
	email, projectID string,
) *coreauth.Auth {
	if tokenResp == nil {
		return nil
	}
	return antigravityRecord(
		&antigravity.TokenResponse{
			AccessToken:  tokenResp.AccessToken,
			RefreshToken: tokenResp.RefreshToken,
			ExpiresIn:    tokenResp.ExpiresIn,
			TokenType:    tokenResp.TokenType,
			Scope:        tokenResp.Scope,
		}, email, projectID,
	)
}

func antigravityRecord(internalTokenResp *antigravity.TokenResponse, email, projectID string) *coreauth.Auth {
	email = strings.TrimSpace(email)
	projectID = strings.TrimSpace(projectID)
	fileName := antigravity.CredentialFileName(email)
	label := email
	if label == "" {
		label = "antigravity"
	}
	return &coreauth.Auth{
		ID:       fileName,
		Provider: "antigravity",
		FileName: fileName,
		Label:    label,
		Metadata: antigravity.BuildMetadata(internalTokenResp, email, projectID),
	}
}

// CompleteAntigravityOAuth performs the headless OAuth exchange and returns an in-memory credential.
func CompleteAntigravityOAuth(
	ctx context.Context,
	code, redirectURI string,
	httpClient *http.Client,
) (*coreauth.Auth, error) {
	tokenResp, errExchange := ExchangeAntigravityCode(ctx, code, redirectURI, httpClient)
	if errExchange != nil {
		return nil, fmt.Errorf("antigravity: token exchange failed: %w", errExchange)
	}
	accessToken := strings.TrimSpace(tokenResp.AccessToken)
	if accessToken == "" {
		return nil, fmt.Errorf("antigravity: token exchange returned empty access token")
	}
	email, errUserInfo := FetchAntigravityUserInfo(ctx, accessToken, httpClient)
	if errUserInfo != nil {
		return nil, fmt.Errorf("antigravity: fetch user info failed: %w", errUserInfo)
	}
	email = strings.TrimSpace(email)
	if email == "" {
		return nil, fmt.Errorf("antigravity: empty email returned from user info")
	}
	projectID, errProject := FetchAntigravityProjectID(ctx, accessToken, httpClient)
	if errProject != nil {
		return nil, fmt.Errorf("antigravity: failed to fetch project ID: %w", errProject)
	}
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return nil, fmt.Errorf("antigravity: project ID discovery returned empty project")
	}
	return BuildAntigravityAuth(tokenResp, email, projectID), nil
}
