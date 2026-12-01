package auth

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"strings"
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
	if opts == nil {
		opts = &LoginOptions{}
	}

	callbackPort := antigravity.CallbackPort
	if opts.CallbackPort > 0 {
		callbackPort = opts.CallbackPort
	}

	authSvc := antigravity.NewAuth(cfg, nil)

	state, err := misc.GenerateRandomState()
	if err != nil {
		return nil, fmt.Errorf("antigravity: failed to generate state: %w", err)
	}

	srv, port, cbChan, errServer := startAntigravityCallbackServer(callbackPort)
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

	var cbRes callbackResult
	timeoutTimer := time.NewTimer(5 * time.Minute)
	defer timeoutTimer.Stop()

	var manualPromptTimer *time.Timer
	var manualPromptC <-chan time.Time
	if opts.Prompt != nil {
		manualPromptTimer = time.NewTimer(15 * time.Second)
		manualPromptC = manualPromptTimer.C
		defer manualPromptTimer.Stop()
	}

waitForCallback:
	for {
		select {
		case res := <-cbChan:
			cbRes = res
			break waitForCallback
		case <-manualPromptC:
			manualPromptC = nil
			if manualPromptTimer != nil {
				manualPromptTimer.Stop()
			}
			select {
			case res := <-cbChan:
				cbRes = res
				break waitForCallback
			default:
			}
			input, errPrompt := opts.Prompt("Paste the antigravity callback URL (or press Enter to keep waiting): ")
			if errPrompt != nil {
				return nil, errPrompt
			}
			parsed, errParse := misc.ParseOAuthCallback(input)
			if errParse != nil {
				return nil, errParse
			}
			if parsed == nil {
				continue
			}
			cbRes = callbackResult{
				Code:  parsed.Code,
				State: parsed.State,
				Error: parsed.Error,
			}
			break waitForCallback
		case <-timeoutTimer.C:
			return nil, fmt.Errorf("antigravity: authentication timed out")
		}
	}

	if cbRes.Error != "" {
		return nil, fmt.Errorf("antigravity: authentication failed: %s", cbRes.Error)
	}
	if cbRes.State != state {
		return nil, fmt.Errorf("antigravity: invalid state")
	}
	if cbRes.Code == "" {
		return nil, fmt.Errorf("antigravity: missing authorization code")
	}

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
	projectID := ""
	if accessToken != "" {
		fetchedProjectID, errProject := authSvc.FetchProjectID(ctx, accessToken)
		if errProject != nil {
			return nil, fmt.Errorf("antigravity: failed to fetch project ID: %w", errProject)
		}
		projectID = fetchedProjectID
		log.Infof("antigravity: obtained project ID %s", util.HideAPIKey(projectID))
	}
	if strings.TrimSpace(projectID) == "" {
		return nil, fmt.Errorf("antigravity: project ID discovery returned empty project")
	}

	fmt.Println("Antigravity authentication successful")
	if projectID != "" {
		fmt.Printf("Using GCP project: %s\n", util.HideAPIKey(projectID))
	}
	return BuildAntigravityAuth(
		&AntigravityTokenResponse{
			AccessToken:  tokenResp.AccessToken,
			RefreshToken: tokenResp.RefreshToken,
			ExpiresIn:    tokenResp.ExpiresIn,
			TokenType:    tokenResp.TokenType,
		}, email, projectID,
	), nil
}

type callbackResult struct {
	Code  string
	Error string
	State string
}

func startAntigravityCallbackServer(port int) (*http.Server, int, <-chan callbackResult, error) {
	if port <= 0 {
		port = antigravity.CallbackPort
	}
	addr := fmt.Sprintf(":%d", port)
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, 0, nil, err
	}
	port = listener.Addr().(*net.TCPAddr).Port
	resultCh := make(chan callbackResult, 1)

	mux := http.NewServeMux()
	mux.HandleFunc(
		"/oauth-callback", func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query()
			res := callbackResult{
				Code:  strings.TrimSpace(q.Get("code")),
				Error: strings.TrimSpace(q.Get("error")),
				State: strings.TrimSpace(q.Get("state")),
			}
			resultCh <- res
			if res.Code != "" && res.Error == "" {
				_, _ = w.Write([]byte("<h1>Login successful</h1><p>You can close this window.</p>"))
			} else {
				_, _ = w.Write([]byte("<h1>Login failed</h1><p>Please check the CLI output.</p>"))
			}
		},
	)

	srv := &http.Server{Handler: mux}
	go func() {
		if errServe := srv.Serve(listener); errServe != nil && !strings.Contains(errServe.Error(), "Server closed") {
			log.Warnf("antigravity callback server error: %v", errServe)
		}
	}()

	return srv, port, resultCh, nil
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
	internalTokenResp := &antigravity.TokenResponse{
		AccessToken:  tokenResp.AccessToken,
		RefreshToken: tokenResp.RefreshToken,
		ExpiresIn:    tokenResp.ExpiresIn,
		TokenType:    tokenResp.TokenType,
	}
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
