// Package codex provides authentication and token management for OpenAI's Codex API.
// It handles the OAuth2 flow, including generating authorization URLs, exchanging
// authorization codes for tokens, and refreshing expired tokens. The package also
// defines data structures for storing and managing Codex authentication credentials.
package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/auth"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/misc"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	log "github.com/sirupsen/logrus"
)

// OAuth configuration constants for OpenAI Codex
const (
	authURL     = "https://auth.openai.com/oauth/authorize"
	tokenURL    = "https://auth.openai.com/oauth/token"
	ClientID    = "app_EMoamEEZ73f0CkXaXp7hrann"
	redirectURI = "http://localhost:1455/auth/callback"
)

var codexRefreshTimeout = 30 * time.Second
var errMissingAccessToken = errors.New("token response is missing access_token")

// Auth handles the OpenAI OAuth2 authentication flow.
// It manages the HTTP client and provides methods for generating authorization URLs,
// exchanging authorization codes for tokens, and refreshing access tokens.
type Auth struct {
	httpClient *http.Client
}

// NewAuth 创建认证服务，已提供的 HTTP client 保留其传输与超时配置
func NewAuth(cfg *config.Config, httpClients ...*http.Client) *Auth {
	if len(httpClients) > 0 && httpClients[0] != nil {
		return &Auth{httpClient: httpClients[0]}
	}
	client := &http.Client{}
	if cfg != nil {
		client = util.SetProxy(&cfg.SDKConfig, client)
	}
	return &Auth{httpClient: client}
}

// GenerateAuthURL creates the OAuth authorization URL with PKCE (Proof Key for Code Exchange).
// It constructs the URL with the necessary parameters, including the client ID,
// response type, redirect URI, scopes, and PKCE challenge.
func (o *Auth) GenerateAuthURL(state string, pkceCodes *misc.PKCECodes) (string, error) {
	if pkceCodes == nil {
		return "", fmt.Errorf("PKCE codes are required")
	}

	params := url.Values{
		"client_id":                  {ClientID},
		"response_type":              {"code"},
		"redirect_uri":               {redirectURI},
		"scope":                      {"openid email profile offline_access"},
		"state":                      {state},
		"code_challenge":             {pkceCodes.CodeChallenge},
		"code_challenge_method":      {"S256"},
		"prompt":                     {"login"},
		"id_token_add_organizations": {"true"},
		"codex_cli_simplified_flow":  {"true"},
	}

	authURL := fmt.Sprintf("%s?%s", authURL, params.Encode())
	return authURL, nil
}

// ExchangeCodeForTokens exchanges an authorization code for access and refresh tokens.
// It performs an HTTP POST request to the OpenAI token endpoint with the provided
// authorization code and PKCE verifier.
func (o *Auth) ExchangeCodeForTokens(ctx context.Context, code string, pkceCodes *misc.PKCECodes) (
	*AuthBundle,
	error,
) {
	return o.ExchangeCodeForTokensWithRedirect(ctx, code, redirectURI, pkceCodes)
}

// ExchangeCodeForTokensWithRedirect exchanges an authorization code for tokens using
// a caller-provided redirect URI. This supports alternate auth flows such as device
// login while preserving the existing token parsing and storage behavior.
func (o *Auth) ExchangeCodeForTokensWithRedirect(
	ctx context.Context,
	code, redirectURI string,
	pkceCodes *misc.PKCECodes,
) (*AuthBundle, error) {
	if pkceCodes == nil {
		return nil, fmt.Errorf("PKCE codes are required for token exchange")
	}
	if strings.TrimSpace(redirectURI) == "" {
		return nil, fmt.Errorf("redirect URI is required for token exchange")
	}

	// Prepare token exchange request
	data := url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {ClientID},
		"code":          {code},
		"redirect_uri":  {strings.TrimSpace(redirectURI)},
		"code_verifier": {pkceCodes.CodeVerifier},
	}

	req, err := http.NewRequestWithContext(ctx, "POST", tokenURL, strings.NewReader(data.Encode()))
	if err != nil {
		return nil, fmt.Errorf("failed to create token request: %w", err)
	}

	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := o.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("token exchange request failed: %w", err)
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("failed to read token response: %w", err)
	}
	// log.Debugf("Token response: %s", string(body))

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("token exchange failed with status %d: %s", resp.StatusCode, string(body))
	}

	// Parse token response
	var tokenResp struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		IDToken      string `json:"id_token"`
		TokenType    string `json:"token_type"`
		ExpiresIn    int    `json:"expires_in"`
	}

	if err = json.Unmarshal(body, &tokenResp); err != nil {
		return nil, fmt.Errorf("failed to parse token response: %w", err)
	}
	if strings.TrimSpace(tokenResp.AccessToken) == "" {
		return nil, errMissingAccessToken
	}

	// Extract account ID from ID token
	claims, err := ParseJWTToken(tokenResp.IDToken)
	if err != nil {
		log.Warnf("Failed to parse ID token: %v", err)
	}

	accountID := ""
	email := ""
	if claims != nil {
		accountID = claims.GetAccountID()
		email = claims.getUserEmail()
	}

	// Create token data
	TokenData := TokenData{
		IDToken:      tokenResp.IDToken,
		AccessToken:  tokenResp.AccessToken,
		RefreshToken: tokenResp.RefreshToken,
		AccountID:    accountID,
		Email:        email,
		PlanType:     claims.GetPlanType(),
		Expire:       time.Now().Add(time.Duration(tokenResp.ExpiresIn) * time.Second).Format(time.RFC3339),
	}

	// Create auth bundle
	bundle := &AuthBundle{
		TokenData:   TokenData,
		LastRefresh: time.Now().Format(time.RFC3339),
	}

	return bundle, nil
}

// refreshTokens refreshes an access token using a refresh token.
// This method is called when an access token has expired. It makes a request to the
// token endpoint to obtain a new set of tokens.
func (o *Auth) refreshTokens(ctx context.Context, refreshToken string) (*TokenData, error) {
	refreshToken = strings.TrimSpace(refreshToken)
	if refreshToken == "" {
		return nil, fmt.Errorf("refresh token is required")
	}
	return renewGrant(
		ctx, ClientID, refreshToken, func(refreshCtx context.Context) (*TokenData, error) {
			return o.refreshTokensSingleFlight(refreshCtx, refreshToken)
		}, func(td *TokenData) (string, string) {
			return td.RefreshToken, td.Expire
		},
	)
}

// A code exchange, like a rotation, sends one-use material only to the issuer.
func (o *Auth) sendTokenForm(req *http.Request, readStage string) ([]byte, error) {
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := o.sendRefresh(req)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			log.WithError(err).Debug("close token response body")
		}
	}()

	const maxResponseSize = 1 << 20
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseSize+1))
	if err != nil || len(body) > maxResponseSize {
		return nil, &refreshOutcomeUnknownError{Stage: readStage, Cause: err}
	}
	if resp.StatusCode != http.StatusOK {
		return nil, refreshHTTPError(resp.StatusCode, body)
	}
	return body, nil
}

func (o *Auth) refreshTokensSingleFlight(ctx context.Context, refreshToken string) (*TokenData, error) {
	data := url.Values{
		"client_id":     {ClientID},
		"grant_type":    {"refresh_token"},
		"refresh_token": {refreshToken},
		"scope":         {"openid profile email"},
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(data.Encode()))
	if err != nil {
		return nil, &refreshPreSendError{Stage: "request", Cause: err}
	}

	body, err := o.sendTokenForm(req, "response-read")
	if err != nil {
		return nil, err
	}

	var tokenResp struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		IDToken      string `json:"id_token"`
		TokenType    string `json:"token_type"`
		ExpiresIn    int    `json:"expires_in"`
	}

	if err = json.Unmarshal(body, &tokenResp); err != nil {
		return nil, &refreshOutcomeUnknownError{Stage: "response-decode", Cause: err}
	}
	if strings.TrimSpace(tokenResp.AccessToken) == "" {
		return nil, &refreshOutcomeUnknownError{Stage: "missing-access-token", Cause: errMissingAccessToken}
	}
	expires, err := expiryFromSeconds(int64(tokenResp.ExpiresIn))
	if err != nil {
		return nil, &refreshOutcomeUnknownError{Stage: "invalid-expiry", Cause: err}
	}

	// Extract account ID from ID token
	claims, err := ParseJWTToken(tokenResp.IDToken)
	if err != nil {
		log.Warnf("Failed to parse refreshed ID token: %v", err)
	}

	accountID := ""
	email := ""
	if claims != nil {
		accountID = claims.GetAccountID()
		email = claims.Email
	}

	return &TokenData{
		IDToken:      tokenResp.IDToken,
		AccessToken:  tokenResp.AccessToken,
		RefreshToken: tokenResp.RefreshToken,
		AccountID:    accountID,
		Email:        email,
		PlanType:     claims.GetPlanType(),
		Expire:       expires,
	}, nil
}

func expiryFromSeconds(seconds int64) (string, error) {
	if seconds <= 0 || seconds > int64((1<<63-1)/time.Second) {
		return "", errors.New("invalid OAuth token expiration")
	}
	return time.Now().Add(time.Duration(seconds) * time.Second).Format(time.RFC3339Nano), nil
}

// CreateTokenStorage creates a new TokenStorage from an AuthBundle.
// It populates the storage struct with token data, user information, and timestamps.
func (o *Auth) CreateTokenStorage(bundle *AuthBundle) *TokenStorage {
	planType := strings.TrimSpace(bundle.TokenData.PlanType)
	if planType == "" {
		planType = DefaultPlanType
	}
	storage := &TokenStorage{
		IDToken:      bundle.TokenData.IDToken,
		AccessToken:  bundle.TokenData.AccessToken,
		RefreshToken: bundle.TokenData.RefreshToken,
		AccountID:    bundle.TokenData.AccountID,
		LastRefresh:  bundle.LastRefresh,
		Email:        bundle.TokenData.Email,
		PlanType:     planType,
		Expire:       bundle.TokenData.Expire,
	}

	return storage
}

// RefreshTokensWithRetry refreshes tokens with a built-in retry mechanism.
// It attempts to refresh the tokens up to a specified maximum number of retries,
// with an exponential backoff strategy to handle transient network errors.
func (o *Auth) RefreshTokensWithRetry(ctx context.Context, refreshToken string, maxRetries int) (
	*TokenData,
	error,
) {
	if ctx == nil {
		ctx = context.Background()
	}
	return auth.RefreshWithRetry(ctx, refreshToken, max(1, maxRetries), o.refreshTokens, isNonRetryableRefreshErr)
}

func isNonRetryableRefreshErr(err error) bool {
	return err != nil && (!IsRefreshPreSendError(err) || isRefreshReadinessError(err))
}
