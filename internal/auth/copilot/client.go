package copilot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	log "github.com/sirupsen/logrus"
)

const (
	Provider               = "copilot"
	OAuthClientIDEnv       = "CPA_COPILOT_OAUTH_CLIENT_ID"
	ChatEndpoint           = "/chat/completions"
	MessagesEndpoint       = "/v1/messages"
	ResponsesEndpoint      = "/responses"
	deviceVerificationURL  = "https://github.com/login/device"
	deviceCodeURL          = "https://github.com/login/device/code"
	deviceTokenURL         = "https://github.com/login/oauth/access_token"
	accountURL             = "https://api.github.com/user"
	inferenceCredentialURL = "https://api.github.com/copilot_internal/v2/token"
	quotaURL               = "https://api.github.com/copilot_internal/user"
	maxJSONBytes           = 8 << 20
)

var ErrOAuthNotConfigured = errors.New("the Copilot OAuth client ID is not configured")

func OAuthClientID() string {
	return strings.TrimSpace(os.Getenv(OAuthClientIDEnv))
}

type HTTPError struct{ Code int }

func (e HTTPError) Error() string   { return fmt.Sprintf("copilot: upstream HTTP %d", e.Code) }
func (e HTTPError) StatusCode() int { return e.Code }

type DeviceCode struct {
	UserCode        string `json:"user_code"`
	VerificationURI string `json:"verification_uri"`
	ExpiresIn       int    `json:"expires_in"`
	value           string
	clientID        string
	interval        time.Duration
	deadline        time.Time
}

type Account struct {
	ID    int64  `json:"id"`
	Login string `json:"login"`
}

type InferenceCredential struct {
	AccessToken string
	BaseURL     string
	ExpiresAt   time.Time
}

func StartDeviceFlow(ctx context.Context, client *http.Client, clientID string) (DeviceCode, error) {
	if clientID == "" {
		return DeviceCode{}, ErrOAuthNotConfigured
	}
	if len(clientID) > 128 || strings.ContainsAny(clientID, " \t\r\n") {
		return DeviceCode{}, errors.New("copilot: invalid OAuth client ID")
	}
	var wire struct {
		DeviceCode      string `json:"device_code"`
		UserCode        string `json:"user_code"`
		VerificationURI string `json:"verification_uri"`
		ExpiresIn       int    `json:"expires_in"`
		Interval        int    `json:"interval"`
	}
	form := url.Values{"client_id": {clientID}, "scope": {"read:user"}}
	if err := requestJSON(ctx, client, deviceCodeURL, "", form, &wire); err != nil {
		return DeviceCode{}, err
	}
	if !ValidCredential(wire.DeviceCode) || !ValidCredential(wire.UserCode) ||
		wire.VerificationURI != deviceVerificationURL || wire.ExpiresIn <= 0 || wire.ExpiresIn > 3600 ||
		wire.Interval < 0 || wire.Interval > wire.ExpiresIn {
		return DeviceCode{}, errors.New("copilot: invalid device authorization response")
	}
	if wire.Interval == 0 {
		wire.Interval = 5
	}
	return DeviceCode{
		UserCode: wire.UserCode, VerificationURI: wire.VerificationURI, ExpiresIn: wire.ExpiresIn,
		value: wire.DeviceCode, clientID: clientID, interval: time.Duration(wire.Interval) * time.Second,
		deadline: time.Now().Add(time.Duration(wire.ExpiresIn) * time.Second),
	}, nil
}

func PollDeviceFlow(ctx context.Context, client *http.Client, device DeviceCode) (string, error) {
	if device.value == "" || device.clientID == "" || device.interval <= 0 || device.deadline.IsZero() {
		return "", errors.New("copilot: invalid device authorization session")
	}
	ctx, cancel := context.WithDeadline(ctx, device.deadline)
	defer cancel()
	interval := device.interval
	timer := time.NewTimer(interval)
	defer timer.Stop()
	form := url.Values{
		"client_id": {device.clientID}, "device_code": {device.value},
		"grant_type": {"urn:ietf:params:oauth:grant-type:device_code"},
	}
	for {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-timer.C:
		}
		var wire struct {
			Token string `json:"access_token"`
			Error string `json:"error"`
		}
		if err := requestJSON(ctx, client, deviceTokenURL, "", form, &wire); err != nil {
			return "", err
		}
		switch wire.Error {
		case "authorization_pending":
		case "slow_down":
			interval += 5 * time.Second
		case "access_denied":
			return "", errors.New("copilot: GitHub device authorization denied")
		case "":
			if ValidCredential(wire.Token) {
				return wire.Token, nil
			}
			return "", errors.New("copilot: invalid GitHub authorization response")
		default:
			return "", errors.New("copilot: GitHub device authorization failed or expired")
		}
		timer.Reset(interval)
	}
}

func GetAccount(ctx context.Context, client *http.Client, githubToken string) (Account, error) {
	var account Account
	if err := getJSON(ctx, client, accountURL, githubToken, &account); err != nil {
		return Account{}, err
	}
	if account.ID <= 0 {
		return Account{}, errors.New("copilot: GitHub account ID is missing")
	}
	return account, nil
}

func Exchange(ctx context.Context, client *http.Client, githubToken string) (InferenceCredential, error) {
	var wire struct {
		Token     string `json:"token"`
		ExpiresAt int64  `json:"expires_at"`
		Endpoints struct {
			API string `json:"api"`
		} `json:"endpoints"`
	}
	if err := getJSON(ctx, client, inferenceCredentialURL, githubToken, &wire); err != nil {
		return InferenceCredential{}, err
	}
	if wire.Token == githubToken {
		return InferenceCredential{}, errors.New(
			"the Copilot token exchange did not issue a separate inference credential",
		)
	}
	expiresAt := time.Unix(wire.ExpiresAt, 0).UTC()
	if !ValidCredential(wire.Token) || !expiresAt.After(time.Now()) {
		return InferenceCredential{}, errors.New("copilot: invalid inference credential")
	}
	base := wire.Endpoints.API
	if base == "" {
		for field := range strings.SplitSeq(wire.Token, ";") {
			if suffix, ok := strings.CutPrefix(field, "proxy-ep=proxy."); ok {
				base = "https://api." + suffix
				break
			}
		}
	}
	if !TrustedAPI(base) {
		return InferenceCredential{}, errors.New("copilot: missing or untrusted inference origin")
	}
	return InferenceCredential{
		AccessToken: wire.Token, BaseURL: strings.TrimSuffix(base, "/"), ExpiresAt: expiresAt,
	}, nil
}

func FetchAccountQuota(ctx context.Context, client *http.Client, githubToken string) (json.RawMessage, error) {
	var body json.RawMessage
	err := getJSON(ctx, client, quotaURL, githubToken, &body)
	return body, err
}

func TrustedAPI(base string) bool {
	u, err := url.Parse(base)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Opaque != "" || u.Host != u.Hostname() ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawPath != "" || strings.Contains(base, "#") ||
		(u.Path != "" && u.Path != "/") {
		return false
	}
	switch u.Host {
	case "api.githubcopilot.com",
		"api.individual.githubcopilot.com",
		"api.business.githubcopilot.com",
		"api.enterprise.githubcopilot.com":
		return true
	default:
		return false
	}
}

func ValidCredential(value string) bool {
	return value != "" && strings.IndexFunc(value, func(r rune) bool { return r <= ' ' || r >= 0x7f }) == -1
}

func NewInferenceRequest(ctx context.Context, base, endpoint, token string, payload []byte, stream bool) (
	*http.Request,
	error,
) {
	if !TrustedAPI(base) || !ValidCredential(token) {
		return nil, errors.New("copilot: valid inference origin and credential are required")
	}
	switch endpoint {
	case ChatEndpoint, MessagesEndpoint, ResponsesEndpoint:
	default:
		return nil, errors.New("copilot: unsupported inference protocol")
	}
	req, err := http.NewRequestWithContext(
		ctx, http.MethodPost, strings.TrimSuffix(base, "/")+endpoint, bytes.NewReader(payload),
	)
	if err != nil {
		return nil, err
	}
	setHeaders(req, token)
	req.Header.Set("Content-Type", "application/json")
	if stream {
		req.Header.Set("Accept", "text/event-stream")
	}
	if endpoint == MessagesEndpoint {
		req.Header.Set("Anthropic-Version", "2023-06-01")
	}
	return req, nil
}

func Do(client *http.Client, request *http.Request) (*http.Response, error) {
	safe := *client
	safe.Jar = nil
	safe.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return safe.Do(request)
}

func setHeaders(req *http.Request, token string) {
	req.Header.Set("User-Agent", "CLIProxyAPI")
	req.Header.Set("Accept", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
}

func getJSON(ctx context.Context, client *http.Client, endpoint, bearer string, out any) error {
	if !ValidCredential(bearer) {
		return errors.New("copilot: valid authorization credential is required")
	}
	return requestJSON(ctx, client, endpoint, bearer, nil, out)
}

func requestJSON(ctx context.Context, client *http.Client, endpoint, bearer string, form url.Values, out any) error {
	method := http.MethodGet
	var body io.Reader
	if form != nil {
		method, body = http.MethodPost, strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return err
	}
	setHeaders(req, bearer)
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	resp, err := Do(client, req)
	if err != nil {
		if errCtx := ctx.Err(); errCtx != nil {
			return errCtx
		}
		return errors.New("copilot: upstream request failed")
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			log.Warn("copilot: response body close failed")
		}
	}()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return HTTPError{Code: resp.StatusCode}
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxJSONBytes+1))
	if err != nil {
		if errCtx := ctx.Err(); errCtx != nil {
			return errCtx
		}
		return errors.New("copilot: failed to read upstream JSON within the size limit")
	}
	if len(data) > maxJSONBytes {
		return errors.New("copilot: upstream JSON exceeds the size limit")
	}
	if err = json.Unmarshal(data, out); err != nil {
		return errors.New("copilot: invalid upstream JSON")
	}
	return nil
}
