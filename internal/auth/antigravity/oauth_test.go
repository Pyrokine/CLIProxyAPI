package antigravity

import (
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func TestInteractiveOAuthBindsPublicClientAndConsent(t *testing.T) {
	const client = "synthetic.apps.example.invalid"
	t.Setenv(oauthClientIDEnv, client)
	login, err := NewLogin(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	const redirect = "http://localhost:12345/oauth-callback"
	start, err := url.Parse(login.BuildAuthURL("fixture-state", redirect))
	if err != nil {
		t.Fatal(err)
	}
	params := start.Query()
	if params.Get("client_id") != client || params.Get("state") != "fixture-state" ||
		params.Get("code_challenge_method") != "S256" || params.Has("code_verifier") || params.Has("client_secret") ||
		params.Get("redirect_uri") != redirect || params.Get("scope") != strings.Join(scopes, " ") {
		t.Fatal("unexpected consent request")
	}
	calls := 0
	login.httpClient.Transport = roundTripperFunc(
		func(req *http.Request) (*http.Response, error) {
			calls++
			var body string
			switch calls {
			case 1:
				if err := req.ParseForm(); err != nil {
					t.Fatal(err)
				}
				digest := sha256.Sum256([]byte(req.PostForm.Get("code_verifier")))
				if req.URL.String() != TokenEndpoint || req.PostForm.Get("client_id") != client ||
					req.PostForm.Has("client_secret") || req.PostForm.Get("redirect_uri") != redirect ||
					params.Get("code_challenge") != base64.RawURLEncoding.EncodeToString(digest[:]) {
					t.Fatal("code exchange does not match consent")
				}
				body = `{"access_token":"synthetic","refresh_token":"synthetic-renewal","expires_in":3600}`
			case 2:
				if req.Header.Get("X-Aicode-Account-Track") != "consumer" {
					t.Fatal("missing unified account track on project lookup")
				}
				body = `{"cloudaicompanionProject":"example-project"}`
			default:
				t.Fatal("unexpected request")
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
		},
	)
	token, err := login.ExchangeCodeForTokens(t.Context(), "fixture-code", redirect)
	if err != nil {
		t.Fatal(err)
	}
	project, err := login.FetchProjectID(t.Context(), token.AccessToken)
	if err != nil || calls != 2 {
		t.Fatalf("project discovery: %v, calls=%d", err, calls)
	}
	metadata := BuildMetadata(token, "fixture@example.invalid", project)
	if metadata["oauth_client"] != "unified" || metadata["client_id"] != client || metadata["client_secret"] != nil {
		t.Fatal("credential lost its OAuth client binding")
	}
	form, err := RefreshForm(metadata, "synthetic-renewal")
	if err != nil || form.Get("client_id") != client || form.Has("client_secret") ||
		form.Get("scope") != params.Get("scope") || ValidateRefreshScope(metadata, "unrelated") == nil {
		t.Fatalf("unexpected refresh contract: %v", err)
	}
	t.Setenv(oauthClientIDEnv, "different-client")
	if _, err := RefreshForm(metadata, "synthetic-renewal"); err == nil {
		t.Fatal("permitted renewal through a different OAuth client")
	}
}

func TestInteractiveOAuthRejectsInsufficientConsent(t *testing.T) {
	t.Setenv(oauthClientIDEnv, "synthetic.apps.example.invalid")
	login, err := NewLogin(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	login.httpClient.Transport = roundTripperFunc(
		func(*http.Request) (*http.Response, error) {
			calls++
			return &http.Response{
				StatusCode: 200, Body: io.NopCloser(
					strings.NewReader(
						`{"access_token":"fixture","refresh_token":"fixture","expires_in":3600,"scope":"openid"}`,
					),
				),
			}, nil
		},
	)
	token, err := login.ExchangeCodeForTokens(t.Context(), "fixture-code", "http://localhost/callback")
	if token != nil || !errors.Is(err, errLoginScope) || calls != 1 {
		t.Fatalf("incomplete authorization: %v, calls=%d", err, calls)
	}
}

func TestInteractiveOAuthKeepsLegacyAndBusinessGrantsSeparate(t *testing.T) {
	t.Setenv(oauthClientIDEnv, "synthetic.apps.example.invalid")
	for _, legacy := range []map[string]any{{}, {"oauth_client": "legacy", "unified": true}} {
		login, err := NewLogin(nil, legacy)
		if err != nil || login.publicClientID != "" || login.pkce == nil || login.track != "" {
			t.Fatalf("legacy login binding: %v", err)
		}
		form, err := RefreshForm(legacy, "fixture-refresh")
		if err != nil || form.Get("client_id") != ClientID || form.Has("scope") {
			t.Fatalf("legacy refresh changed: %v", err)
		}
	}
	business := map[string]any{
		"oauth_client": "enterprise", "account_track": "business", "scope": strings.Join(scopes, " "),
	}
	if _, err := RefreshForm(business, "fixture-refresh"); err == nil {
		t.Fatal("a grant with no client binding was sent for renewal")
	}
	business["client_id"] = "synthetic.apps.example.invalid"
	business["scope"] = scopes[0] + " " + scopes[1] + " unrelated"
	form, err := RefreshForm(business, "fixture-refresh")
	if err != nil || form.Get("scope") != scopes[0]+" "+scopes[1] {
		t.Fatalf("renewal requested a different scope: %v", err)
	}
	for _, target := range []string{
		"https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist",
		"https://cloudcode-pa.googleapis.com.example.invalid/v1internal:loadCodeAssist",
		"https://cloudcode-pa.googleapis.com/other",
	} {
		req, err := http.NewRequest(http.MethodPost, target, nil)
		if err != nil {
			t.Fatal(err)
		}
		ApplyAccountTrack(req, business)
		got := req.Header.Get("X-Aicode-Account-Track")
		if (got == "business") != strings.HasPrefix(target, "https://daily-") {
			t.Fatalf("track %q for %s", got, target)
		}
	}
	t.Setenv(oauthClientIDEnv, "")
	if _, err := NewLogin(nil, business); err == nil {
		t.Fatal("unified login silently used a legacy client")
	}
}
