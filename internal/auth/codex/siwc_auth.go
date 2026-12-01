package codex

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/auth"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/misc"
)

const (
	siwcRedirectURI  = "http://127.0.0.1:1455/auth/callback"
	SIWCResource     = "https://api.openai.com/v1"
	siwcIssuer       = "https://auth.openai.com"
	siwcAuthorizeURL = siwcIssuer + "/api/accounts/authorize"
	siwcTokenURL     = siwcIssuer + "/api/accounts/oauth/token"
	siwcDirectScope  = "chatgpt.tokens.use.direct"
	siwcScope        = "openid profile email offline_access resource.invoke " + siwcDirectScope
	siwcRefreshLead  = 5 * time.Minute
)

// SIWCTokenData is a distinct, opt-in grant. Outer credentials and plan data live outside this record.
type SIWCTokenData struct {
	AccessToken       string `json:"access_token"`
	RefreshToken      string `json:"refresh_token"`
	IDToken           string `json:"id_token,omitempty"`
	ClientID          string `json:"client_id"`
	Scope             string `json:"scope"`
	Resource          string `json:"resource"`
	DeviceID          string `json:"device_id"`
	Expire            string `json:"expired"`
	EarliestRefreshAt string `json:"earliest_refresh_at,omitempty"`
	LastRefresh       string `json:"last_refresh"`
}

func SIWCEnabled(metadata map[string]any) bool {
	switch enabled := metadata["use_siwc"].(type) {
	case bool:
		return enabled
	case string:
		return strings.EqualFold(strings.TrimSpace(enabled), "true")
	default:
		return false
	}
}

func SIWCFromMetadata(metadata map[string]any) SIWCTokenData {
	record, _ := metadata["siwc"].(map[string]any)
	value := func(key string) string {
		s, _ := record[key].(string)
		return s
	}
	earliest, err := siwcRefreshWindow(record["earliest_refresh_at"])
	if err != nil {
		earliest = "invalid"
	}
	expiry := value("expires_at")
	if expiry == "" {
		expiry = value("expired")
	}
	return SIWCTokenData{
		AccessToken: value("access_token"), RefreshToken: value("refresh_token"), IDToken: value("id_token"),
		ClientID: value("client_id"), Scope: value("scope"), Resource: value("resource"), DeviceID: value("device_id"),
		Expire: expiry, EarliestRefreshAt: earliest, LastRefresh: value("last_refresh"),
	}
}

func (d SIWCTokenData) Metadata() map[string]any {
	m := map[string]any{
		"access_token": d.AccessToken, "refresh_token": d.RefreshToken, "id_token": d.IDToken,
		"client_id": d.ClientID, "scope": d.Scope, "resource": d.Resource, "device_id": d.DeviceID,
		"expired": d.Expire, "expires_at": d.Expire, "last_refresh": d.LastRefresh,
	}
	if d.EarliestRefreshAt != "" {
		m["earliest_refresh_at"] = d.EarliestRefreshAt
	}
	return m
}

func (d SIWCTokenData) hasDirectGrant() bool {
	return ValidSIWCClientID(d.ClientID) && d.Resource == SIWCResource && slices.Contains(
		strings.Fields(d.Scope), siwcDirectScope,
	)
}

func (d SIWCTokenData) Usable(now time.Time) bool {
	expiry, err := time.Parse(time.RFC3339Nano, d.Expire)
	return err == nil && now.Before(expiry) && strings.TrimSpace(d.AccessToken) != "" && d.hasDirectGrant()
}

func (d SIWCTokenData) ShouldRefresh(now time.Time) bool {
	if strings.TrimSpace(d.RefreshToken) == "" || !d.hasDirectGrant() {
		return false
	}
	if d.EarliestRefreshAt != "" {
		earliest, err := time.Parse(time.RFC3339Nano, d.EarliestRefreshAt)
		if err != nil || now.Before(earliest) {
			return false
		}
	}
	expiry, err := time.Parse(time.RFC3339Nano, d.Expire)
	return err != nil || !now.Add(siwcRefreshLead).Before(expiry)
}

func ValidSIWCClientID(clientID string) bool {
	return config.ValidSIWCClientID(clientID)
}

func (o *Auth) GenerateSIWCAuthURL(state, nonce, issuedClientID string, pkce *misc.PKCECodes) (string, error) {
	if !ValidSIWCClientID(issuedClientID) || state == "" || nonce == "" || pkce == nil || pkce.CodeChallenge == "" {
		return "", errors.New("SIWC authorization requires a provider-issued client ID, state, nonce, and PKCE")
	}
	params := url.Values{
		"client_id": {issuedClientID}, "response_type": {"code"}, "redirect_uri": {siwcRedirectURI},
		"resource": {SIWCResource},
		"scope":    {siwcScope}, "state": {state}, "nonce": {nonce}, "code_challenge": {pkce.CodeChallenge},
		"code_challenge_method": {"S256"},
	}
	return siwcAuthorizeURL + "?" + params.Encode(), nil
}

func (o *Auth) ExchangeSIWCCodeForTokens(
	ctx context.Context,
	code, clientID, nonce string,
	pkce *misc.PKCECodes,
) (*SIWCTokenData, error) {
	if !ValidSIWCClientID(clientID) || code == "" || nonce == "" || pkce == nil || pkce.CodeVerifier == "" {
		return nil, errors.New("incomplete SIWC authorization callback")
	}
	form := url.Values{
		"grant_type": {"authorization_code"}, "client_id": {clientID}, "code": {code},
		"redirect_uri": {siwcRedirectURI}, "code_verifier": {pkce.CodeVerifier}, "resource": {SIWCResource},
	}
	return o.requestSIWCToken(ctx, form, SIWCTokenData{ClientID: clientID, Scope: siwcScope}, nonce)
}

func (o *Auth) RefreshSIWCTokensWithRetry(ctx context.Context, prior SIWCTokenData, retries int) (
	*SIWCTokenData,
	error,
) {
	if strings.TrimSpace(prior.RefreshToken) == "" || !prior.hasDirectGrant() {
		return nil, errors.New("SIWC authorization is incomplete; rebind the credential")
	}
	if prior.EarliestRefreshAt != "" {
		earliest, err := time.Parse(time.RFC3339Nano, prior.EarliestRefreshAt)
		if err != nil || time.Now().Before(earliest) {
			return nil, &refreshPreSendError{Stage: "siwc-renewal-window", Cause: err}
		}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return auth.RefreshWithRetry(
		ctx, prior.RefreshToken, max(1, retries), func(ctx context.Context, grant string) (*SIWCTokenData, error) {
			return renewGrant(
				ctx, prior.ClientID, grant, func(refreshCtx context.Context) (*SIWCTokenData, error) {
					form := url.Values{
						"grant_type": {"refresh_token"}, "client_id": {prior.ClientID}, "refresh_token": {grant},
						"resource": {SIWCResource},
					}
					return o.requestSIWCToken(refreshCtx, form, prior, "")
				}, func(d *SIWCTokenData) (string, string) { return d.RefreshToken, d.Expire },
			)
		}, isNonRetryableRefreshErr,
	)
}

func (o *Auth) requestSIWCToken(
	ctx context.Context,
	form url.Values,
	prior SIWCTokenData,
	nonce string,
) (*SIWCTokenData, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, siwcTokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, &refreshPreSendError{Stage: "siwc-request", Cause: err}
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	// A code exchange, like a rotation, sends one-use material only to the issuer.
	resp, err := o.sendRefresh(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	const maxResponseSize = 1 << 20
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseSize+1))
	if err != nil || len(raw) > maxResponseSize {
		return nil, &refreshOutcomeUnknownError{Stage: "siwc-response-read", Cause: err}
	}
	if resp.StatusCode != http.StatusOK {
		return nil, refreshHTTPError(resp.StatusCode, raw)
	}
	data, err := decodeSIWCResponse(raw, prior, nonce)
	if err != nil {
		return nil, &refreshOutcomeUnknownError{Stage: "siwc-response-validation", Cause: err}
	}
	return data, nil
}

func decodeSIWCResponse(raw []byte, prior SIWCTokenData, nonce string) (*SIWCTokenData, error) {
	var response struct {
		AccessToken       string      `json:"access_token"`
		RefreshToken      string      `json:"refresh_token"`
		IDToken           string      `json:"id_token"`
		ClientID          string      `json:"client_id"`
		Resource          string      `json:"resource"`
		Scope             *string     `json:"scope"`
		TokenType         string      `json:"token_type"`
		ExpiresIn         json.Number `json:"expires_in"`
		EarliestRefreshAt any         `json:"earliest_refresh_at"`
	}
	if err := json.Unmarshal(raw, &response); err != nil {
		return nil, err
	}
	if response.AccessToken == "" || strings.ContainsAny(response.AccessToken, " \t\r\n") ||
		response.TokenType != "" && !strings.EqualFold(response.TokenType, "Bearer") ||
		response.Resource != "" && response.Resource != SIWCResource ||
		response.ClientID != "" && response.ClientID != prior.ClientID {
		return nil, errors.New("invalid SIWC token or resource")
	}
	if response.Scope != nil {
		prior.Scope = *response.Scope
	}
	if !slices.Contains(strings.Fields(prior.Scope), siwcDirectScope) {
		return nil, errors.New("SIWC consent is missing the direct token scope")
	}
	if response.RefreshToken != "" {
		prior.RefreshToken = response.RefreshToken
	}
	if nonce != "" && (response.IDToken == "" || prior.RefreshToken == "") {
		return nil, errors.New("SIWC exchange is missing the identity or refresh grant")
	}
	if response.IDToken != "" {
		if err := validateSIWCIdentity(response.IDToken, prior.ClientID, nonce); err != nil {
			return nil, err
		}
		if nonce == "" && prior.IDToken != "" && !sameSIWCSubject(prior.IDToken, response.IDToken) {
			return nil, errors.New("SIWC renewal changed the authorized subject")
		}
		prior.IDToken = response.IDToken
	}
	seconds, err := response.ExpiresIn.Int64()
	if err != nil {
		return nil, errors.New("invalid SIWC expires_in")
	}
	expiry, err := expiryFromSeconds(seconds)
	if err != nil {
		return nil, err
	}
	window, err := siwcRefreshWindow(response.EarliestRefreshAt)
	if err != nil {
		return nil, err
	}
	if window != "" {
		prior.EarliestRefreshAt = window
	}
	prior.AccessToken = response.AccessToken
	prior.Expire = expiry
	prior.Resource = SIWCResource
	prior.LastRefresh = time.Now().Format(time.RFC3339Nano)
	return &prior, nil
}

func siwcRefreshWindow(value any) (string, error) {
	if value == nil || value == "" {
		return "", nil
	}
	var raw string
	switch v := value.(type) {
	case string:
		raw = v
	case float64:
		raw = strconv.FormatFloat(v, 'f', -1, 64)
	case json.Number:
		raw = v.String()
	default:
		return "", errors.New("invalid SIWC renewal window")
	}
	if stamp, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return stamp.Format(time.RFC3339Nano), nil
	}
	if unix, err := strconv.ParseInt(raw, 10, 64); err == nil && unix > 0 && unix <= 253402300799 {
		return time.Unix(unix, 0).UTC().Format(time.RFC3339Nano), nil
	}
	return "", errors.New("invalid SIWC renewal window")
}

// Claims come directly from the issuer's TLS token endpoint, never from browser input.
func validateSIWCIdentity(token, clientID, nonce string) error {
	parts := strings.Split(token, ".")
	if len(parts) != 3 || parts[0] == "" || parts[2] == "" {
		return errors.New("invalid SIWC identity token")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return errors.New("invalid SIWC identity token")
	}
	var claims struct {
		Issuer string          `json:"iss"`
		Sub    string          `json:"sub"`
		Aud    json.RawMessage `json:"aud"`
		AZP    string          `json:"azp"`
		Exp    int64           `json:"exp"`
		Nonce  string          `json:"nonce"`
	}
	if json.Unmarshal(payload, &claims) != nil || strings.TrimSuffix(claims.Issuer, "/") != siwcIssuer ||
		claims.Sub == "" || claims.Exp <= time.Now().Unix() || nonce != "" && claims.Nonce != nonce {
		return errors.New("SIWC identity claims do not match the authorization")
	}
	var audiences []string
	if json.Unmarshal(claims.Aud, &audiences) != nil {
		var one string
		if json.Unmarshal(claims.Aud, &one) == nil {
			audiences = []string{one}
		}
	}
	if !slices.Contains(audiences, clientID) || (len(audiences) > 1 || claims.AZP != "") && claims.AZP != clientID {
		return errors.New("SIWC identity audience does not match the issued client")
	}
	return nil
}

func siwcIdentity(token string) (subject, account string) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return "", ""
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", ""
	}
	var claims struct {
		Issuer string   `json:"iss"`
		Sub    string   `json:"sub"`
		Auth   AuthInfo `json:"https://api.openai.com/auth"`
	}
	if json.Unmarshal(payload, &claims) != nil || strings.TrimSuffix(claims.Issuer, "/") != siwcIssuer {
		return "", ""
	}
	return claims.Sub, claims.Auth.ChatgptAccountID
}

func HasSIWCOuterIdentity(idToken string) bool {
	subject, account := siwcIdentity(idToken)
	return subject != "" || account != ""
}

func sameSIWCSubject(left, right string) bool {
	leftSub, leftAccount := siwcIdentity(left)
	rightSub, rightAccount := siwcIdentity(right)
	if leftAccount != "" && rightAccount != "" {
		return leftAccount == rightAccount
	}
	return leftSub != "" && leftSub == rightSub
}

func ValidateSIWCAccount(outerIDToken string, grant SIWCTokenData) error {
	if !sameSIWCSubject(outerIDToken, grant.IDToken) {
		return errors.New("SIWC authorization belongs to a different or unknown Codex account")
	}
	return nil
}
