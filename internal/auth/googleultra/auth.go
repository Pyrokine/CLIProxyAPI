// Package googleultra handles Google AI Ultra per-user OAuth grants.
package googleultra

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/constant"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/misc"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/proxyutil"
	log "github.com/sirupsen/logrus"
	"golang.org/x/oauth2"
)

const (
	CallbackPort  = 8787
	CallbackPath  = "/oauth2callback"
	SignInTimeout = 5 * time.Minute
	TokenTimeout  = 30 * time.Second
	planScope     = "https://www.googleapis.com/auth/generative-language.peruserquota"
	authURL       = "https://accounts.google.com/o/oauth2/v2/auth"
	tokenURL      = "https://oauth2.googleapis.com/token"
)

var (
	ErrNotConfigured = errors.New("google-ultra: configure client-id, client-secret and client-version")
	ErrConsent       = errors.New("google-ultra: sign in again and grant offline access to your Gemini quota")
)

func validVersion(version string) bool {
	return strings.TrimSpace(version) != "" && !strings.ContainsFunc(
		version, func(r rune) bool {
			return r < 32 || r == 127
		},
	)
}

func IsConfigured(cfg *config.Config) bool {
	return cfg != nil && validVersion(cfg.GoogleUltra.ClientVersion) &&
		strings.TrimSpace(cfg.GoogleUltra.ClientID) != "" && strings.TrimSpace(cfg.GoogleUltra.ClientSecret) != ""
}

// ExecutionConfigured requires only the client version in Home mode, where the control plane exchanges tokens.
func ExecutionConfigured(cfg *config.Config) bool {
	if cfg != nil && cfg.Home.Enabled {
		return validVersion(cfg.GoogleUltra.ClientVersion)
	}
	return IsConfigured(cfg)
}

type Login struct {
	State, URL                string
	settings                  config.GoogleUltraConfig
	client                    *http.Client
	redirect, verifier, nonce string
	expires                   time.Time
	used                      atomic.Bool
}

func Begin(cfg *config.Config, port int) (*Login, error) {
	if !IsConfigured(cfg) || cfg.Home.Enabled {
		return nil, ErrNotConfigured
	}
	if port <= 0 || port > 65535 {
		return nil, errors.New("google-ultra: invalid callback port")
	}
	transport, _, err := proxyutil.BuildHTTPTransportWithTLSHandshakeTimeout(cfg.ProxyURL, cfg.TLSHandshakeTimeout())
	if err != nil {
		return nil, errors.New("google-ultra: invalid login proxy")
	}
	state, err := misc.GenerateRandomState()
	if err != nil {
		return nil, err
	}
	l := &Login{
		State: state, settings: cfg.GoogleUltra, client: &http.Client{Timeout: TokenTimeout},
		redirect: fmt.Sprintf("http://127.0.0.1:%d%s", port, CallbackPath),
		verifier: oauth2.GenerateVerifier(), nonce: rand.Text(), expires: time.Now().Add(SignInTimeout),
	}
	if transport != nil {
		l.client.Transport = transport
	}
	l.settings.ClientID = strings.TrimSpace(l.settings.ClientID)
	client := oauth2.Config{
		ClientID: l.settings.ClientID, RedirectURL: l.redirect, Scopes: []string{"openid", planScope},
		Endpoint: oauth2.Endpoint{AuthURL: authURL},
	}
	l.URL = client.AuthCodeURL(
		state, oauth2.AccessTypeOffline, oauth2.S256ChallengeOption(l.verifier),
		oauth2.SetAuthURLParam("nonce", l.nonce), oauth2.SetAuthURLParam("prompt", "consent"),
	)
	return l, nil
}

// Exchange consumes the verifier once. The ID token and sign-in nonce never enter the credential store.
func (l *Login) Exchange(ctx context.Context, state, code string) (map[string]any, error) {
	code = strings.TrimSpace(code)
	if l == nil || l.State == "" || state != l.State || code == "" || !time.Now().Before(l.expires) ||
		!l.used.CompareAndSwap(false, true) {
		return nil, errors.New("google-ultra: invalid or expired callback")
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	form := url.Values{
		"grant_type": {"authorization_code"}, "code": {code}, "code_verifier": {l.verifier},
		"redirect_uri": {l.redirect},
	}
	ctx, cancel := context.WithTimeout(ctx, TokenTimeout)
	defer cancel()
	token, err := exchange(ctx, l.client, l.settings, form, key, "")
	if err != nil {
		return nil, err
	}
	if token.Refresh == "" || !hasPlanScope(token.Scope) {
		return nil, ErrConsent
	}
	subject, err := l.verifyIdentity(ctx, token.ID)
	if err != nil {
		return nil, err
	}
	pub, err := publicJWK(key)
	if err != nil {
		return nil, err
	}
	private, err := key.Bytes()
	if err != nil {
		return nil, err
	}
	pub["d"] = urlEncoding.EncodeToString(private)
	meta := map[string]any{
		"type": constant.GoogleUltra, "account_id": subject, "subscription_type": "google-ai-ultra",
		"dpop": map[string]any{"jwk": pub},
	}
	token.apply(meta)
	return meta, nil
}

func Refresh(
	ctx context.Context, cfg *config.Config, client *http.Client, meta map[string]any,
) (map[string]any, error) {
	if !IsConfigured(cfg) || cfg.Home.Enabled || client == nil {
		return nil, ErrNotConfigured
	}
	refresh, _ := meta["refresh_token"].(string)
	if strings.TrimSpace(refresh) == "" {
		return nil, ErrConsent
	}
	binding, _ := meta["dpop"].(map[string]any)
	key, err := deviceKey(binding)
	if err != nil {
		return nil, err
	}
	nonce, _ := binding["nonce"].(string)
	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}}
	ctx, cancel := context.WithTimeout(ctx, TokenTimeout)
	defer cancel()
	token, err := exchange(ctx, client, cfg.GoogleUltra, form, key, nonce)
	if err != nil {
		return nil, err
	}
	if token.Scope != "" && !hasPlanScope(token.Scope) {
		return nil, ErrConsent
	}
	next := maps.Clone(meta)
	token.apply(next)
	device := maps.Clone(binding)
	if token.nonce != "" {
		device["nonce"] = token.nonce
	}
	next["dpop"] = device
	return next, nil
}

func hasPlanScope(scope string) bool {
	return slices.Contains(strings.Fields(scope), planScope)
}

type tokenResponse struct {
	Access         string `json:"access_token"`
	Refresh        string `json:"refresh_token"`
	ID             string `json:"id_token"`
	Type           string `json:"token_type"`
	Expires        int64  `json:"expires_in"`
	RefreshExpires int64  `json:"refresh_token_expires_in"`
	Scope          string `json:"scope"`
	Error          string `json:"error"`
	nonce          string
}

func (t tokenResponse) apply(meta map[string]any) {
	now := time.Now().UTC()
	meta["access_token"], meta["token_type"] = t.Access, "Bearer"
	meta["timestamp"], meta["expires_in"] = now.UnixMilli(), t.Expires
	meta["expired"] = now.Add(time.Duration(t.Expires) * time.Second).Format(time.RFC3339)
	meta["last_refresh"] = now.Format(time.RFC3339)
	if t.Scope != "" {
		meta["scope"] = t.Scope
	}
	if t.Refresh != "" {
		meta["refresh_token"] = t.Refresh
	}
	if t.RefreshExpires > 0 {
		meta["refresh_expires_at"] = now.Add(time.Duration(t.RefreshExpires) * time.Second).UnixMilli()
	}
}

type grantError struct{ status int }

func (e grantError) StatusCode() int                { return e.status }
func (grantError) OAuthRefreshTerminalCode() string { return "invalid_grant" }
func (grantError) Error() string                    { return "google-ultra: invalid_grant; sign in again" }

func exchange(
	ctx context.Context, client *http.Client, settings config.GoogleUltraConfig, form url.Values,
	key *ecdsa.PrivateKey, nonce string,
) (tokenResponse, error) {
	form.Set("client_id", strings.TrimSpace(settings.ClientID))
	form.Set("client_secret", strings.TrimSpace(settings.ClientSecret))
	refreshing := form.Get("grant_type") == "refresh_token"
	issued := time.Now()
	for attempt := 0; ; attempt++ {
		jti := digest(form.Get("code"))
		if refreshing {
			jti = rand.Text()
		}
		signed, err := proof(key, jti, nonce, issued)
		if err != nil {
			return tokenResponse{}, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(form.Encode()))
		if err != nil {
			return tokenResponse{}, err
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("DPoP", signed)
		var t tokenResponse
		status, headers, err := requestJSON(client, req, &t)
		if err != nil {
			return tokenResponse{}, err
		}
		next := strings.TrimSpace(headers.Get("DPoP-Nonce"))
		if refreshing && attempt == 0 && status == http.StatusBadRequest {
			if t.Error == "use_dpop_nonce" && next != "" {
				nonce = next
				continue
			}
			if server, err := http.ParseTime(headers.Get("Date")); t.Error == "invalid_dpop_proof" && err == nil {
				issued = server
				continue
			}
		}
		if refreshing && (status == 400 || status == 401) && t.Error == "invalid_grant" {
			return tokenResponse{}, grantError{status}
		}
		if status != http.StatusOK || t.Error != "" {
			return tokenResponse{}, fmt.Errorf("google-ultra: token exchange rejected (HTTP %d)", status)
		}
		const maxSeconds = math.MaxInt64 / int64(time.Second)
		t.Access, t.Refresh = strings.TrimSpace(t.Access), strings.TrimSpace(t.Refresh)
		if t.Access == "" || t.Expires <= 0 || t.Expires > maxSeconds || t.RefreshExpires < 0 ||
			t.RefreshExpires > maxSeconds || (t.Type != "" && !strings.EqualFold(t.Type, "Bearer")) {
			return tokenResponse{}, errors.New("google-ultra: invalid Bearer token response")
		}
		t.nonce = next
		if next == "" {
			t.nonce = nonce
		}
		return t, nil
	}
}

func requestJSON(client *http.Client, req *http.Request, target any) (int, http.Header, error) {
	safe := *client
	safe.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	req.Header.Set("Accept", "application/json")
	resp, err := safe.Do(req)
	if err != nil {
		if req.Context().Err() != nil {
			return 0, nil, req.Context().Err()
		}
		return 0, nil, errors.New("google-ultra: OAuth request failed")
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			log.Warn("google-ultra: OAuth response body close failed")
		}
	}()
	const limit = 256 << 10
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || len(body) > limit || json.Unmarshal(body, target) != nil {
		return 0, nil, errors.New("google-ultra: invalid OAuth response")
	}
	return resp.StatusCode, resp.Header, nil
}
