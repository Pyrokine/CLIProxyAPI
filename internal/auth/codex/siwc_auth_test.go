package codex

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/misc"
)

func TestSIWCRegisteredClientAndIdentity(t *testing.T) {
	const issued = "oaiapp_synthetic"
	pkce := &misc.PKCECodes{CodeChallenge: "challenge", CodeVerifier: "verifier"}
	client := NewAuth(nil)
	for _, clientID := range []string{"", ClientID, "dynamic_agent_client"} {
		if _, err := client.GenerateSIWCAuthURL("state", "nonce", clientID, pkce); err == nil {
			t.Fatalf("unregistered client was accepted: %q", clientID)
		}
	}
	authURL, err := client.GenerateSIWCAuthURL("state", "nonce", issued, pkce)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := url.Parse(authURL)
	if err != nil || parsed.Host != "auth.openai.com" || parsed.Query().Get("client_id") != issued ||
		parsed.Query().Get("code_challenge_method") != "S256" || parsed.Query().Get("resource") != SIWCResource {
		t.Fatalf("unexpected authorization URL: %q, %v", authURL, err)
	}
	for _, tc := range []struct {
		nonce, audience, subject string
		want                     bool
	}{
		{"nonce", issued, "subject", true}, {"other-nonce", issued, "subject", false},
		{"nonce", "oaiapp_other", "subject", false},
	} {
		t.Run(
			tc.audience+"/"+tc.nonce, func(t *testing.T) {
				now := time.Now()
				claims, err := json.Marshal(
					map[string]any{
						"iss": siwcIssuer, "aud": tc.audience, "sub": tc.subject, "exp": now.Add(time.Hour).Unix(),
						"nonce": tc.nonce,
					},
				)
				if err != nil {
					t.Fatal(err)
				}
				id := "e30." + base64.RawURLEncoding.EncodeToString(claims) + ".synthetic"
				httpClient := &http.Client{
					Transport: roundTripFunc(
						func(req *http.Request) (*http.Response, error) {
							if err := req.ParseForm(); err != nil {
								return nil, err
							}
							if req.URL.String() != siwcTokenURL || req.Form.Get("client_id") != issued ||
								req.Form.Get("code_verifier") != "verifier" {
								t.Error("token exchange used the wrong issuer, registered client, or PKCE verifier")
							}
							return &http.Response{
								StatusCode: http.StatusOK, Header: http.Header{}, Request: req,
								Body: io.NopCloser(
									strings.NewReader(
										fmt.Sprintf(
											(`{"access_token":"grant-access","refresh_token":"grant-refresh",` +
												`"id_token":%q,"scope":"%s","expires_in":3600}`),
											id,
											siwcDirectScope,
										),
									),
								),
							}, nil
						},
					),
				}
				grant, err := NewAuth(nil, httpClient).ExchangeSIWCCodeForTokens(
					t.Context(), "code", issued, "nonce", pkce,
				)
				if tc.want {
					if err != nil || grant == nil || !grant.Usable(now) || ValidateSIWCAccount(id, *grant) != nil {
						t.Fatalf("issuer grant was not accepted: %v", err)
					}
					if ValidateSIWCAccount("invalid-outer-id", *grant) == nil {
						t.Fatal("accepted the grant for a missing outer identity")
					}
				} else if !IsRefreshOutcomeUnknown(err) || grant != nil {
					t.Fatalf("invalid identity: grant=%t error=%v", grant != nil, err)
				}
			},
		)
	}
}

func TestSIWCRefreshEligibilityRequiresSameGrantContract(t *testing.T) {
	now := time.Now()
	valid := SIWCTokenData{
		ClientID: "oaiapp_fixture", AccessToken: "fixture-access", RefreshToken: "fixture-grant",
		Scope: siwcDirectScope, Resource: SIWCResource, Expire: now.Add(time.Minute).Format(time.RFC3339Nano),
	}
	if !valid.Usable(now) || !valid.ShouldRefresh(now) {
		t.Fatal("a valid direct grant approaching expiration should be eligible")
	}
	client := NewAuth(
		nil, &http.Client{
			Transport: roundTripFunc(
				func(*http.Request) (*http.Response, error) {
					t.Fatal("ineligible grant was sent to the OAuth endpoint")
					return nil, nil
				},
			),
		},
	)
	for _, alter := range []func(*SIWCTokenData){
		func(d *SIWCTokenData) { d.Scope = "openid profile" },
		func(d *SIWCTokenData) { d.Resource = "https://fixture.invalid" },
		func(d *SIWCTokenData) { d.ClientID = "unregistered-fixture" },
		func(d *SIWCTokenData) { d.RefreshToken = " " },
	} {
		invalid := valid
		alter(&invalid)
		if invalid.ShouldRefresh(now) {
			t.Fatal("scheduler accepted a grant the client would reject")
		}
		if _, err := client.RefreshSIWCTokensWithRetry(t.Context(), invalid, 1); err == nil {
			t.Fatal("refresh accepted an incomplete grant")
		}
	}
	valid.RefreshToken = ""
	if !valid.Usable(now) || valid.ShouldRefresh(now) {
		t.Fatal("absence of a refresh grant should not invalidate an unexpired access token")
	}
}

func TestSIWCRenewalWindowAndReceiptRemainIndependent(t *testing.T) {
	now := time.Now()
	prior := SIWCTokenData{
		ClientID: "oaiapp_synthetic", RefreshToken: "independent-grant", Scope: siwcDirectScope, Resource: SIWCResource,
		Expire:            now.Add(time.Minute).Format(time.RFC3339Nano),
		EarliestRefreshAt: now.Add(time.Minute).Format(time.RFC3339Nano),
	}
	calls := 0
	client := NewAuth(
		nil, &http.Client{
			Transport: roundTripFunc(
				func(req *http.Request) (*http.Response, error) {
					calls++
					if req.URL.String() != siwcTokenURL {
						t.Fatal("SIWC used the outer issuer token route")
					}
					return &http.Response{
						StatusCode: http.StatusOK, Header: http.Header{}, Request: req,
						Body: io.NopCloser(
							strings.NewReader(
								fmt.Sprintf(
									(`{"access_token":"new","refresh_token":"new-independent-grant",` +
										`"expires_in":3600,"earliest_refresh_at":%d}`),
									now.Add(time.Hour).Unix(),
								),
							),
						),
					}, nil
				},
			),
		},
	)
	ctx := WithRefreshJournal(t.Context(), FileRefreshJournal{Dir: t.TempDir()})
	if prior.ShouldRefresh(now) {
		t.Fatal("scheduler ignored the server's renewal window")
	}
	if _, err := client.RefreshSIWCTokensWithRetry(ctx, prior, 3); !IsRefreshPreSendError(err) || calls != 0 {
		t.Fatalf("early renewal: calls=%d, error=%v", calls, err)
	}
	prior.EarliestRefreshAt = ""
	for range 2 {
		next, err := client.RefreshSIWCTokensWithRetry(ctx, prior, 3)
		if err != nil || next.Scope != prior.Scope ||
			next.EarliestRefreshAt != now.Add(time.Hour).UTC().Format(time.RFC3339) {
			t.Fatalf("renewed grant lost scope or server renewal window: %v", err)
		}
	}
	if calls != 1 {
		t.Fatalf("rotating grant submission count = %d, want 1", calls)
	}
}
