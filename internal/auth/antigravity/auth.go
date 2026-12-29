// Package antigravity provides OAuth2 authentication functionality for the Antigravity provider.
package antigravity

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/misc"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
)

// TokenResponse represents OAuth token response from Google
type TokenResponse struct {
	AccessToken    string `json:"access_token"`
	RefreshToken   string `json:"refresh_token"`
	ExpiresIn      int64  `json:"expires_in"`
	TokenType      string `json:"token_type"`
	Scope          string `json:"scope"`
	publicClientID string
	track          string
}

// BuildMetadata constructs the standard metadata map for an antigravity token response.
func BuildMetadata(tokenResp *TokenResponse, email, projectID string) map[string]any {
	now := time.Now()
	metadata := map[string]any{
		"type":          "antigravity",
		"access_token":  tokenResp.AccessToken,
		"refresh_token": tokenResp.RefreshToken,
		"expires_in":    tokenResp.ExpiresIn,
		"timestamp":     now.UnixMilli(),
		"expired":       now.Add(time.Duration(tokenResp.ExpiresIn) * time.Second).Format(time.RFC3339),
	}
	if tokenResp.publicClientID != "" {
		metadata["oauth_client"] = "unified"
		metadata["client_id"] = tokenResp.publicClientID
		metadata["account_track"] = tokenResp.track
	} else {
		metadata["oauth_client"] = "consumer"
	}
	if scope := strings.TrimSpace(tokenResp.Scope); scope != "" {
		metadata["scope"] = scope
	}
	if email != "" {
		metadata["email"] = email
	}
	if projectID != "" {
		metadata["project_id"] = projectID
	}
	return metadata
}

// userInfo represents Google user profile
type userInfo struct {
	Email    string `json:"email"`
	Verified *bool  `json:"verified_email"`
}

const (
	antigravityAuthResponseLimit = 1 << 20
	antigravityAuthErrorLimit    = 64 << 10
	antigravityProjectTimeout    = 30 * time.Second
)

// errProjectIDNotFound identifies a completed discovery with no project ID.
var errProjectIDNotFound = errors.New("antigravity: project id not found")

// HTTPStatusError preserves the upstream HTTP response status.
type HTTPStatusError struct {
	StatusCodeValue int
	Message         string
	retryAfter      *time.Duration
	accountAction   string
}

func (e *HTTPStatusError) Error() string {
	if e == nil {
		return ""
	}
	return e.Message
}

func (e *HTTPStatusError) StatusCode() int {
	if e == nil {
		return 0
	}
	return e.StatusCodeValue
}

func (e *HTTPStatusError) RetryAfter() *time.Duration {
	if e == nil || e.retryAfter == nil {
		return nil
	}
	delay := *e.retryAfter
	return &delay
}

// AccountActionReason returns a recognized account-level reason supplied by the issuer.
func (e *HTTPStatusError) AccountActionReason() string {
	if e == nil {
		return ""
	}
	return e.accountAction
}

// RPCError selects the first non-placeholder error in a Google RPC response.
func RPCError(payload []byte) gjson.Result {
	root := gjson.ParseBytes(payload)
	items := []gjson.Result{root}
	if root.IsArray() {
		items = root.Array()
	}
	for _, item := range items {
		if !item.IsObject() || !gjson.Valid(item.Raw) {
			continue
		}
		for _, value := range []gjson.Result{item.Get("error"), item.Get("response.error"), item} {
			if value.Type == gjson.String && strings.TrimSpace(value.Str) != "" {
				return value
			}
			if !value.IsObject() {
				continue
			}
			code, coded := util.GJSONInt64(value.Get("code"))
			status := strings.ToUpper(strings.TrimSpace(value.Get("status").Str))
			if coded && code != 0 || status != "" && status != "OK" && status != "0" ||
				strings.TrimSpace(value.Get("message").Str) != "" || len(value.Get("details").Array()) > 0 {
				return value
			}
		}
	}
	return gjson.Result{}
}

// AccountActionReason identifies documented actions and whether a typed issuer detail supplied them.
func AccountActionReason(payload []byte) (reason string, trusted bool) {
	if !gjson.ValidBytes(payload) {
		return "", false
	}
	root := gjson.ParseBytes(payload)
	items := []gjson.Result{root}
	if root.IsArray() {
		items = root.Array()
	}
	for _, item := range items {
		if !item.IsObject() {
			continue
		}
		for _, path := range []string{"error.details", "response.error.details", "details"} {
			for _, detail := range item.Get(path).Array() {
				if !detail.IsObject() {
					continue
				}
				typed := detail.Get("@type").Str == "type.googleapis.com/google.rpc.ErrorInfo"
				switch strings.ToUpper(strings.TrimSpace(detail.Get("reason").Str)) {
				case "TOS_VIOLATION", "TOS_VIOLATION_CONTACT_SUPPORT", "WORKSPACE_TOS_VIOLATION_CONTACT_SUPPORT":
					if typed {
						return "TOS_VIOLATION", true
					}
					if !trusted {
						reason = "TOS_VIOLATION"
					}
				case "VALIDATION_REQUIRED":
					if typed || reason == "" {
						reason, trusted = "VALIDATION_REQUIRED", typed
					}
				}
			}
		}
	}
	return reason, trusted
}

func (e *HTTPStatusError) setAccountAction(payload []byte) {
	if e.StatusCodeValue == http.StatusForbidden {
		if reason, trusted := AccountActionReason(payload); trusted {
			e.accountAction = reason
			e.Message += ": " + reason
		}
	}
}

func antigravityProjectHTTPError(operation string, resp *http.Response) *HTTPStatusError {
	failure := antigravityAuthHTTPError(operation, resp.StatusCode, resp.Header)
	if resp.StatusCode == http.StatusForbidden {
		body, err := io.ReadAll(io.LimitReader(resp.Body, antigravityAuthErrorLimit+1))
		if err != nil || len(body) > antigravityAuthErrorLimit {
			failure.Message += " (error details unavailable)"
			return failure
		}
		failure.setAccountAction(body)
	}
	return failure
}

func antigravityAuthHTTPError(operation string, code int, headers http.Header) *HTTPStatusError {
	err := &HTTPStatusError{
		StatusCodeValue: code,
		Message:         fmt.Sprintf("antigravity %s: request failed: status %d", operation, code),
	}
	raw := strings.TrimSpace(headers.Get("Retry-After"))
	if seconds, parseErr := strconv.ParseInt(raw, 10, 64); parseErr == nil {
		if seconds >= 0 && seconds <= math.MaxInt64/int64(time.Second) {
			delay := time.Duration(seconds) * time.Second
			err.retryAfter = &delay
		}
	} else if deadline, timeErr := http.ParseTime(raw); timeErr == nil {
		if delay := time.Until(deadline); delay > 0 {
			err.retryAfter = &delay
		}
	}
	return err
}

func readAntigravityAuthResponse(body io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(body, antigravityAuthResponseLimit+1))
	if err != nil {
		return nil, err
	}
	if len(data) > antigravityAuthResponseLimit {
		return nil, fmt.Errorf("antigravity authentication response exceeds %d bytes", antigravityAuthResponseLimit)
	}
	return data, nil
}

func antigravityProjectOperationError(value any, headers http.Header) error {
	if value == nil {
		return nil
	}
	if object, ok := value.(map[string]any); ok {
		if len(object) == 0 {
			return nil
		}
		code, _ := object["code"].(float64)
		status, _ := object["status"].(string)
		status = strings.ToUpper(strings.TrimSpace(status))
		var httpCode int
		switch {
		case code == 7 || code == http.StatusForbidden || status == "PERMISSION_DENIED":
			httpCode = http.StatusForbidden
		case code == 8 || code == http.StatusTooManyRequests || status == "RESOURCE_EXHAUSTED":
			httpCode = http.StatusTooManyRequests
		case code == 16 || code == http.StatusUnauthorized || status == "UNAUTHENTICATED":
			httpCode = http.StatusUnauthorized
		case code == 1 || status == "CANCELLED":
			return context.Canceled
		case code == 4 || status == "DEADLINE_EXCEEDED":
			return context.DeadlineExceeded
		}
		if httpCode != 0 {
			failure := antigravityAuthHTTPError("project discovery", httpCode, headers)
			if raw, err := json.Marshal(object); err == nil {
				failure.setAccountAction(raw)
			}
			return failure
		}
	}
	if value == "" {
		return nil
	}
	return fmt.Errorf("antigravity project discovery: upstream operation returned an error")
}

// Auth handles Antigravity OAuth authentication
type Auth struct {
	httpClient     *http.Client
	pkce           *misc.PKCECodes
	publicClientID string
	track          string
}

// NewAuth creates a new Antigravity auth service.
func NewAuth(cfg *config.Config, httpClient *http.Client) *Auth {
	if httpClient != nil {
		return &Auth{httpClient: httpClient}
	}
	if cfg == nil {
		cfg = &config.Config{}
	}
	return &Auth{
		httpClient: util.SetProxy(&cfg.SDKConfig, &http.Client{}),
	}
}

func extractCloudaicompanionProject(data map[string]any) string {
	if data == nil {
		return ""
	}
	for _, key := range []string{"cloudaicompanionProject", "projectId", "project"} {
		switch value := data[key].(type) {
		case string:
			if trimmed := strings.TrimSpace(value); trimmed != "" {
				return trimmed
			}
		case map[string]any:
			if id, ok := value["id"].(string); ok {
				if trimmed := strings.TrimSpace(id); trimmed != "" {
					return trimmed
				}
			}
		}
	}
	return ""
}

func defaultAntigravityTierID(loadResp map[string]any) string {
	if tiers, okTiers := loadResp["allowedTiers"].([]any); okTiers {
		for _, rawTier := range tiers {
			tier, okTier := rawTier.(map[string]any)
			if !okTier {
				continue
			}
			if isDefault, okDefault := tier["isDefault"].(bool); !okDefault || !isDefault {
				continue
			}
			if id, okID := tier["id"].(string); okID {
				if trimmed := strings.TrimSpace(id); trimmed != "" {
					return trimmed
				}
			}
		}
	}
	if currentTier, okTier := loadResp["currentTier"].(map[string]any); okTier {
		if id, okID := currentTier["id"].(string); okID {
			if trimmed := strings.TrimSpace(id); trimmed != "" {
				return trimmed
			}
		}
	}
	return "free-tier"
}

// BuildAuthURL generates the OAuth authorization URL.
func (o *Auth) shortUserAgent() string {
	return misc.AntigravityRequestUserAgent("")
}

func (o *Auth) nodeUserAgent() string {
	return misc.AntigravityOnboardUserUserAgent("")
}

func (o *Auth) BuildAuthURL(state, redirectURI string) string {
	if strings.TrimSpace(redirectURI) == "" {
		redirectURI = fmt.Sprintf("http://localhost:%d/oauth-callback", CallbackPort)
	}
	params := url.Values{}
	params.Set("access_type", "offline")
	params.Set("client_id", ClientID)
	if o.publicClientID != "" {
		params.Set("client_id", o.publicClientID)
	}
	if o.pkce != nil {
		params.Set("code_challenge", o.pkce.CodeChallenge)
		params.Set("code_challenge_method", "S256")
	}
	params.Set("prompt", "consent")
	params.Set("redirect_uri", redirectURI)
	params.Set("response_type", "code")
	params.Set("scope", strings.Join(scopes, " "))
	params.Set("state", state)
	return authEndpoint + "?" + params.Encode()
}

// ExchangeCodeForTokens exchanges authorization code for access and refresh tokens
func (o *Auth) ExchangeCodeForTokens(ctx context.Context, code, redirectURI string) (*TokenResponse, error) {
	data := url.Values{}
	data.Set("code", code)
	if o.publicClientID != "" {
		data.Set("client_id", o.publicClientID)
	} else {
		data.Set("client_id", ClientID)
		data.Set("client_secret", ClientSecret)
	}
	if o.pkce != nil {
		data.Set("code_verifier", o.pkce.CodeVerifier)
	}
	data.Set("redirect_uri", redirectURI)
	data.Set("grant_type", "authorization_code")

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, TokenEndpoint, strings.NewReader(data.Encode()))
	if err != nil {
		return nil, fmt.Errorf("antigravity token exchange: create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, errDo := o.httpClient.Do(req)
	if errDo != nil {
		return nil, fmt.Errorf("antigravity token exchange: execute request: %w", errDo)
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Errorf("antigravity token exchange: close body error: %v", errClose)
		}
	}()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return nil, antigravityAuthHTTPError("token exchange", resp.StatusCode, resp.Header)
	}

	dataBytes, errRead := readAntigravityAuthResponse(resp.Body)
	if errRead != nil {
		return nil, fmt.Errorf("antigravity token exchange: read response: %w", errRead)
	}
	var token TokenResponse
	if errDecode := json.Unmarshal(dataBytes, &token); errDecode != nil {
		return nil, fmt.Errorf("antigravity token exchange: decode response: %w", errDecode)
	}
	if o.publicClientID != "" {
		if strings.TrimSpace(token.RefreshToken) == "" || token.ExpiresIn <= 0 || token.ExpiresIn > 86400 {
			return nil, errors.New("antigravity: incomplete OAuth grant")
		}
		if !gjson.GetBytes(dataBytes, "scope").Exists() {
			token.Scope = strings.Join(scopes, " ")
		}
		if err := checkLoginScope(token.Scope); err != nil {
			return nil, err
		}
		token.publicClientID, token.track = o.publicClientID, o.track
	}
	return &token, nil
}

// FetchUserInfo retrieves user email from Google
func (o *Auth) FetchUserInfo(ctx context.Context, accessToken string) (string, error) {
	accessToken = strings.TrimSpace(accessToken)
	if accessToken == "" {
		return "", fmt.Errorf("antigravity userinfo: missing access token")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, userInfoEndpoint, nil)
	if err != nil {
		return "", fmt.Errorf("antigravity userinfo: create request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("User-Agent", o.shortUserAgent())

	resp, errDo := o.httpClient.Do(req)
	if errDo != nil {
		return "", fmt.Errorf("antigravity userinfo: execute request: %w", errDo)
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Errorf("antigravity userinfo: close body error: %v", errClose)
		}
	}()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return "", antigravityAuthHTTPError("userinfo", resp.StatusCode, resp.Header)
	}
	dataBytes, errRead := readAntigravityAuthResponse(resp.Body)
	if errRead != nil {
		return "", fmt.Errorf("antigravity userinfo: read response: %w", errRead)
	}
	var info userInfo
	if errDecode := json.Unmarshal(dataBytes, &info); errDecode != nil {
		return "", fmt.Errorf("antigravity userinfo: decode response: %w", errDecode)
	}
	email := strings.TrimSpace(info.Email)
	if email == "" {
		return "", fmt.Errorf("antigravity userinfo: response missing email")
	}
	if info.Verified != nil && !*info.Verified || o.publicClientID != "" && info.Verified == nil {
		return "", errors.New("antigravity userinfo: email is not verified")
	}
	if strings.ContainsAny(email, "/\\\r\n\x00") {
		return "", errors.New("antigravity userinfo: invalid email")
	}
	return email, nil
}

// FetchProjectID retrieves the project ID for the authenticated user via loadCodeAssist
func (o *Auth) FetchProjectID(ctx context.Context, accessToken string) (string, error) {
	if ctx == nil {
		return "", errors.New("create project discovery request: nil context")
	}
	userAgent := o.shortUserAgent()
	loadReqBody := map[string]any{
		"metadata": map[string]string{
			"ideType": "ANTIGRAVITY",
		},
	}

	rawBody, errMarshal := json.Marshal(loadReqBody)
	if errMarshal != nil {
		return "", fmt.Errorf("marshal request body: %w", errMarshal)
	}

	endpointURL := fmt.Sprintf("%s/%s:loadCodeAssist", aPIEndpoint, aPIVersion)
	requestCtx, cancel := context.WithTimeout(ctx, antigravityProjectTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(requestCtx, http.MethodPost, endpointURL, strings.NewReader(string(rawBody)))
	if err != nil {
		return "", fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	applyTrack(req, o.track)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "*/*")

	resp, errDo := o.httpClient.Do(req)
	if errDo != nil {
		return "", fmt.Errorf("execute request: %w", errDo)
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Errorf("antigravity loadCodeAssist: close body error: %v", errClose)
		}
	}()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return "", antigravityProjectHTTPError("project discovery", resp)
	}
	bodyBytes, errRead := readAntigravityAuthResponse(resp.Body)
	if errRead != nil {
		return "", fmt.Errorf("read response: %w", errRead)
	}
	loadResp, errDecode := decodeProjectResponse(bodyBytes, resp.Header)
	if errDecode != nil {
		return "", errDecode
	}

	projectID := extractCloudaicompanionProject(loadResp)
	if projectID == "" {
		projectID, err = o.onboardUser(ctx, accessToken, defaultAntigravityTierID(loadResp))
		if err != nil {
			return "", err
		}
		if projectID == "" {
			return "", errProjectIDNotFound
		}
		return projectID, nil
	}

	return projectID, nil
}

func decodeProjectResponse(body []byte, header http.Header) (map[string]any, error) {
	if rpc := RPCError(body); rpc.Exists() {
		if err := antigravityProjectOperationError(rpc.Value(), header); err != nil {
			return nil, err
		}
	}
	var data map[string]any
	if err := json.Unmarshal(body, &data); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	return data, nil
}

// onboardUser attempts to fetch the project ID via onboardUser by polling for completion
func (o *Auth) onboardUser(ctx context.Context, accessToken, tierID string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	log.Infof("Antigravity: onboarding user with tier: %s", tierID)
	userAgent := o.nodeUserAgent()
	requestBody := map[string]any{
		"tier_id": tierID,
		"metadata": map[string]string{
			"ide_type":    "ANTIGRAVITY",
			"ide_version": misc.AntigravityVersionFromUserAgent(userAgent),
			"ide_name":    "antigravity",
		},
	}

	rawBody, errMarshal := json.Marshal(requestBody)
	if errMarshal != nil {
		return "", fmt.Errorf("marshal request body: %w", errMarshal)
	}

	maxAttempts := 5
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		log.Debugf("Polling attempt %d/%d", attempt, maxAttempts)

		reqCtx, cancel := context.WithTimeout(ctx, antigravityProjectTimeout)

		endpointURL := fmt.Sprintf("%s/%s:onboardUser", dailyAPIEndpoint, aPIVersion)
		req, errRequest := http.NewRequestWithContext(
			reqCtx, http.MethodPost, endpointURL, strings.NewReader(string(rawBody)),
		)
		if errRequest != nil {
			cancel()
			return "", fmt.Errorf("create request: %w", errRequest)
		}
		req.Header.Set("Authorization", "Bearer "+accessToken)
		applyTrack(req, o.track)
		req.Header.Set("Accept", "*/*")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", userAgent)
		req.Header.Set("X-Goog-Api-Client", misc.AntigravityGoogAPIClientUA)

		resp, errDo := o.httpClient.Do(req)
		if errDo != nil {
			cancel()
			return "", fmt.Errorf("execute request: %w", errDo)
		}

		var bodyBytes []byte
		var errRead error
		var failure *HTTPStatusError
		if resp.StatusCode == http.StatusOK {
			bodyBytes, errRead = readAntigravityAuthResponse(resp.Body)
		} else {
			failure = antigravityProjectHTTPError("onboarding", resp)
		}
		if errClose := resp.Body.Close(); errClose != nil {
			log.Errorf("close body error: %v", errClose)
		}
		cancel()

		if failure != nil {
			return "", failure
		}
		if errRead != nil {
			return "", fmt.Errorf("read response: %w", errRead)
		}

		data, errDecode := decodeProjectResponse(bodyBytes, resp.Header)
		if errDecode != nil {
			return "", errDecode
		}
		if done, _ := data["done"].(bool); done {
			responseData, _ := data["response"].(map[string]any)
			if projectID := extractCloudaicompanionProject(responseData); projectID != "" {
				log.Infof("Successfully fetched project_id: %s", util.HideAPIKey(projectID))
				return projectID, nil
			}
			return "", errProjectIDNotFound
		}
		if attempt < maxAttempts {
			timer := time.NewTimer(2 * time.Second)
			select {
			case <-ctx.Done():
				timer.Stop()
				return "", ctx.Err()
			case <-timer.C:
			}
		}
	}

	return "", fmt.Errorf("onboard user did not complete after %d attempts", maxAttempts)
}
