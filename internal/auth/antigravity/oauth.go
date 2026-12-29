package antigravity

import (
	"errors"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/misc"
)

const oauthClientIDEnv = "CPA_ANTIGRAVITY_OAUTH_CLIENT_ID"

func accountTrack(metadata map[string]any) string {
	kind, _ := metadata["oauth_client"].(string)
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "legacy", "consumer":
		return ""
	case "unified", "enterprise", "gcp":
	default:
		id, _ := metadata["client_id"].(string)
		id = strings.TrimSpace(id)
		if metadata["unified"] != true &&
			(id == "" || id == ClientID || id != strings.TrimSpace(os.Getenv(oauthClientIDEnv))) {
			return ""
		}
	}
	if track, _ := metadata["account_track"].(string); strings.EqualFold(strings.TrimSpace(track), "business") {
		return "business"
	}
	return "consumer"
}

// A new login can use the operator's registered public client. Existing grants stay bound to their issuer.
func oauthClient(metadata map[string]any) (string, error) {
	configured := strings.TrimSpace(os.Getenv(oauthClientIDEnv))
	bound, _ := metadata["client_id"].(string)
	bound = strings.TrimSpace(bound)
	if metadata != nil && accountTrack(metadata) == "" || metadata == nil && configured == "" {
		if bound != "" && bound != ClientID {
			return "", errors.New("antigravity: existing OAuth client does not match the legacy grant")
		}
		return ClientID, nil
	}
	if configured == "" || configured == ClientID || len(configured) > 256 ||
		strings.ContainsAny(configured, " \t\r\n") {
		return "", errors.New("antigravity: configure the authorized public OAuth client ID")
	}
	if bound != "" && bound != configured {
		return "", errors.New("antigravity: configured OAuth client does not match the existing grant")
	}
	return configured, nil
}

// NewLogin binds the consent request and code exchange to one interactive attempt.
func NewLogin(cfg *config.Config, existing map[string]any) (*Auth, error) {
	id, err := oauthClient(existing)
	if err != nil {
		return nil, err
	}
	codes, err := misc.GeneratePKCECodes()
	if err != nil {
		return nil, err
	}
	login := NewAuth(cfg, nil)
	login.httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	login.pkce = codes
	if id != ClientID {
		login.publicClientID = id
		login.track = accountTrack(existing)
		if login.track == "" {
			login.track = "consumer"
		}
	}
	return login, nil
}

// RefreshForm reuses the granted scope. The token endpoint decides whether a grant can be renewed.
func RefreshForm(metadata map[string]any, refreshToken string) (url.Values, error) {
	id, err := oauthClient(metadata)
	if err != nil {
		return nil, err
	}
	form := url.Values{"client_id": {id}, "grant_type": {"refresh_token"}, "refresh_token": {refreshToken}}
	if id == ClientID {
		form.Set("client_secret", ClientSecret)
	} else {
		if bound, _ := metadata["client_id"].(string); strings.TrimSpace(bound) != id {
			return nil, errors.New("antigravity: sign in to bind the OAuth client before renewal")
		}
		scope, _ := metadata["scope"].(string)
		if err := checkLoginScope(scope); err != nil {
			return nil, err
		}
		granted := strings.Fields(scope)
		var requested []string
		for _, allowed := range scopes {
			if slices.Contains(granted, allowed) {
				requested = append(requested, allowed)
			}
		}
		form.Set("scope", strings.Join(requested, " "))
	}
	return form, nil
}

var errLoginScope = errors.New("antigravity: authorize cloud-platform and userinfo.email to finish sign-in")

func LoginErrorMessage(err error) string {
	if errors.Is(err, errLoginScope) {
		return errLoginScope.Error()
	}
	if status, ok := errors.AsType[*HTTPStatusError](err); ok && status.StatusCode() == http.StatusForbidden {
		return "Antigravity authorization was denied"
	}
	return "Failed to exchange token"
}

func checkLoginScope(scope string) error {
	granted := strings.Fields(scope)
	if !slices.Contains(granted, "https://www.googleapis.com/auth/cloud-platform") ||
		!slices.Contains(granted, "https://www.googleapis.com/auth/userinfo.email") {
		return errLoginScope
	}
	return nil
}

// ValidateRefreshScope checks explicit scope reductions before publishing the renewed credential.
func ValidateRefreshScope(metadata map[string]any, scope string) error {
	if accountTrack(metadata) != "" && strings.TrimSpace(scope) != "" {
		return checkLoginScope(scope)
	}
	return nil
}

func ApplyAccountTrack(req *http.Request, metadata map[string]any) {
	applyTrack(req, accountTrack(metadata))
}

func applyTrack(req *http.Request, track string) {
	if track == "" || req == nil || req.URL == nil || req.URL.Scheme != "https" ||
		!strings.HasPrefix(req.URL.Path, "/v1internal:") {
		return
	}
	switch strings.ToLower(req.URL.Host) {
	case "cloudcode-pa.googleapis.com", "daily-cloudcode-pa.googleapis.com",
		"daily-cloudcode-pa.sandbox.googleapis.com":
		req.Header.Set("X-Aicode-Account-Track", track)
	}
}
