package test

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	codexauth "github.com/Pyrokine/CLIProxyAPI/v6/internal/auth/codex"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	runtimeexecutor "github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	core "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
)

func TestCodexRecoveryKeepsRenewalPartitionsIndependent(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
		unknown    bool
	}{
		{"rejected", `{"error":"invalid_grant"}`, http.StatusBadRequest, false},
		{"unknown", `{"error":"fixture issuer unavailable"}`, http.StatusBadGateway, true},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				const clientID = "oaiapp_recovery_fixture"
				claims := []byte(`{"iss":"https://auth.openai.com","sub":"renewal-fixture"}`)
				identity := "e30." + base64.RawURLEncoding.EncodeToString(claims) + ".fixture"
				outerGrant, optionalGrant := t.Name()+"/outer", t.Name()+"/siwc"
				prior := codexauth.SIWCTokenData{
					ClientID: clientID, AccessToken: "fixture-supplemental", IDToken: identity,
					RefreshToken: optionalGrant, Scope: "chatgpt.tokens.use.direct", Resource: codexauth.SIWCResource,
					Expire: time.Now().Add(-time.Minute).Format(time.RFC3339Nano),
				}
				credential := &auth.Auth{
					ID: t.Name(), Provider: "codex", Status: auth.StatusActive,
					Attributes: map[string]string{auth.AttributeSourceBackend: auth.AuthSourceFile},
					Metadata: map[string]any{
						"access_token": "fixture-outer", "refresh_token": outerGrant,
						"id_token": identity, "use_siwc": true, "siwc": prior.Metadata(),
					},
				}
				var outerCalls, optionalCalls, nativeCalls int
				transport := cpaFixtureRoundTripper(
					func(r *http.Request) (*http.Response, error) {
						switch r.URL.Hostname() {
						case "auth.openai.com":
							if err := r.ParseForm(); err != nil {
								return nil, err
							}
							switch r.Form.Get("refresh_token") {
							case outerGrant:
								outerCalls++
								if r.URL.Path != "/oauth/token" || r.Form.Get("client_id") == clientID ||
									r.Form.Get("resource") == codexauth.SIWCResource {
									t.Error("outer renewal used the wrong issuer route, client, or resource")
								}
								body := fmt.Sprintf(
									`{"access_token":"fixture-outer-renewed","refresh_token":"fixture-outer-next",`+
										`"id_token":%q,"expires_in":3600}`, identity,
								)
								return fixtureHTTPResponse(r, http.StatusOK, "application/json", body), nil
							case optionalGrant:
								optionalCalls++
								if r.URL.Path != "/api/accounts/oauth/token" || r.Form.Get("client_id") != clientID ||
									r.Form.Get("resource") != codexauth.SIWCResource {
									t.Error("supplemental renewal used the wrong issuer route, client, or resource")
								}
								return fixtureHTTPResponse(r, tc.status, "application/json", tc.body), nil
							}
						case "chatgpt.com":
							nativeCalls++
							if r.Header.Get("Authorization") != "Bearer fixture-outer-renewed" {
								t.Error("native request did not use the renewed outer credential")
							}
							const terminal = (`{"type":"response.completed","response":{` +
								`"id":"resp_fixture","status":"completed",`) +
								`"output":[{"type":"message","role":"assistant",` +
								`"content":[{"type":"output_text","text":"native fixture delivered"}]}]}}`
							return fixtureHTTPResponse(
								r, http.StatusOK, "text/event-stream", "data: "+terminal+"\n\n",
							), nil
						}
						return nil, errors.New("unexpected fixture transport request")
					},
				)
				ctx := util.WithRoundTripper(t.Context(), transport)
				ctx = codexauth.WithRefreshJournal(ctx, codexauth.FileRefreshJournal{Dir: t.TempDir()})
				cfg := &config.Config{CodexSIWCClientID: clientID}
				exec := runtimeexecutor.NewCodexAutoExecutor(cfg)
				updated, err := exec.Refresh(ctx, credential)
				if err != nil || updated == nil {
					t.Fatalf("independent outer renewal failed: %v", err)
				}
				updatedIdentity, _ := updated.Metadata["id_token"].(string)
				if updated.Metadata["access_token"] != "fixture-outer-renewed" ||
					updated.Metadata["refresh_token"] != "fixture-outer-next" ||
					codexauth.SIWCFromMetadata(
						updated.Metadata,
					) != prior || credential.Metadata["refresh_token"] != outerGrant ||
					codexauth.ValidateSIWCAccount(updatedIdentity, prior) != nil {
					t.Fatal("renewal changed shared identity or mixed the credential partitions")
				}
				issuer := codexauth.NewAuth(cfg, &http.Client{Transport: transport})
				_, err = issuer.RefreshSIWCTokensWithRetry(ctx, prior, 3)
				if err == nil || codexauth.IsRefreshOutcomeUnknown(err) != tc.unknown ||
					(!tc.unknown && !strings.Contains(err.Error(), "invalid_grant")) {
					t.Fatalf("supplemental recovery disposition: %v", err)
				}
				req := core.Request{Model: "gpt-5.5", Payload: []byte(`{"input":"fixture"}`)}
				_, err = exec.Execute(ctx, updated, req, core.Options{SourceFormat: sdktranslator.FormatOpenAIResponse})
				var rejected core.ExecutionDispositionError
				if !errors.As(
					err, &rejected,
				) || rejected.ExecutionDisposition().RetryDirective != core.RetryDirectiveNoRetry ||
					nativeCalls != 0 {
					t.Fatalf("expired supplemental request reached another partition: %v", err)
				}
				resp, err := exec.Execute(ctx, updated, req, core.Options{SourceFormat: sdktranslator.FormatCodex})
				if err != nil || !strings.Contains(string(resp.Payload), "native fixture delivered") {
					t.Fatalf("native inference was not delivered: %v", err)
				}
				if outerCalls != 1 || optionalCalls != 1 || nativeCalls != 1 {
					t.Fatalf(
						"outer renewals=%d supplemental renewals=%d native requests=%d", outerCalls, optionalCalls,
						nativeCalls,
					)
				}
			},
		)
	}
}
