package executor

import (
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	codexauth "github.com/Pyrokine/CLIProxyAPI/v6/internal/auth/codex"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
)

func syntheticSIWCAuth(expire time.Time) *cliproxyauth.Auth {
	id := "e30." + base64.RawURLEncoding.EncodeToString(
		[]byte(`{"iss":"https://auth.openai.com","sub":"synthetic-subject"}`),
	) + ".synthetic"
	return &cliproxyauth.Auth{
		ID: "synthetic-codex", Provider: "codex",
		Attributes: map[string]string{cliproxyauth.AttributeSourceBackend: cliproxyauth.AuthSourceFile},
		Metadata: map[string]any{
			"access_token": "outer", "id_token": id, "refresh_token": "outer-refresh", "use_siwc": true,
			"siwc": codexauth.SIWCTokenData{
				AccessToken: "optional", IDToken: id, RefreshToken: "optional-refresh", ClientID: "oaiapp_fixture",
				Resource: codexauth.SIWCResource, Scope: "chatgpt.tokens.use.direct",
				Expire: expire.Format(time.RFC3339Nano),
			}.Metadata(),
		},
	}
}

func TestCodexSIWCConfigurationUpdatesUseSelectedModelEffort(t *testing.T) {
	const model = "gpt-6.1-sol"
	for _, withOverride := range []bool{false, true} {
		cfg := &config.Config{CodexSIWCClientID: "oaiapp_fixture"}
		if withOverride {
			cfg.Payload.Override = []config.PayloadRule{
				{
					Models: []config.PayloadModelRule{{Name: model, Protocol: "codex"}},
					Params: map[string]any{"reasoning.effort": "none"},
				},
			}
		}
		calls := 0
		ctx := util.WithRoundTripper(
			t.Context(), devinTestRoundTripper(
				func(r *http.Request) (*http.Response, error) {
					calls++
					body, err := io.ReadAll(r.Body)
					if err != nil {
						return nil, err
					}
					want := "low"
					if withOverride {
						want = "none"
					}
					if got := gjson.GetBytes(body, "reasoning.effort").Str; got != want ||
						gjson.GetBytes(body, `input.#(type=="configuration_update")`).Exists() {
						t.Errorf("effort = %q, want %q with collapsed configuration: %s", got, want, body)
					}
					return &http.Response{
						Request: r, StatusCode: http.StatusOK,
						Header: http.Header{"Content-Type": {"text/event-stream"}},
						Body:   io.NopCloser(strings.NewReader("data: " + runtimeCodexCompleted + "\n\n")),
					}, nil
				},
			),
		)
		_, err := newCodexExecutor(cfg).Execute(
			ctx, syntheticSIWCAuth(time.Now().Add(time.Hour)), cliproxyexecutor.Request{
				Model: model,
				Payload: []byte(`{"reasoning":{"effort":"high"},"input":[{"type":"configuration_update",` +
					`"reasoning":{"effort":"none"}},{"role":"user","content":"synthetic"}]}`),
			}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse},
		)
		if err != nil || calls != 1 {
			t.Fatalf("calls=%d err=%v", calls, err)
		}
	}
}

func TestCodexSIWCTransportRespectsCredentialPartition(t *testing.T) {
	for _, tc := range []struct {
		name                             string
		clientID                         string
		native, stream, compact, expired bool
		wantURL, wantToken               string
	}{
		{name: "unconfigured", wantURL: "chatgpt.com/backend-api/codex/responses", wantToken: "outer"},
		{
			name: "native", clientID: "oaiapp_fixture", native: true,
			wantURL: "chatgpt.com/backend-api/codex/responses", wantToken: "outer",
		},
		{name: "regular", clientID: "oaiapp_fixture", wantURL: "api.openai.com/v1/responses", wantToken: "optional"},
		{
			name: "stream", clientID: "oaiapp_fixture", stream: true, wantURL: "api.openai.com/v1/responses",
			wantToken: "optional",
		},
		{
			name: "compact", clientID: "oaiapp_fixture", compact: true, wantURL: "api.openai.com/v1/responses/compact",
			wantToken: "optional",
		},
		{name: "expired", clientID: "oaiapp_fixture", expired: true},
		{name: "changed-app", clientID: "oaiapp_other"},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				expiry := time.Now().Add(time.Hour)
				if tc.expired {
					expiry = time.Now().Add(-time.Hour)
				}
				auth := syntheticSIWCAuth(expiry)
				opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse}
				if tc.native {
					opts.SourceFormat = sdktranslator.FormatCodex
				}
				if tc.compact {
					opts.Alt = "responses/compact"
				}
				calls := 0
				ctx := util.WithRoundTripper(
					t.Context(), proxyTestRoundTripper(
						func(r *http.Request) (*http.Response, error) {
							calls++
							if r.URL.String() != "https://"+tc.wantURL ||
								r.Header.Get("Authorization") != "Bearer "+tc.wantToken {
								t.Errorf("wrong destination or bearer for %s", tc.name)
							}
							if tc.wantToken == "optional" {
								if r.Header.Get("User-Agent") != "CLIProxyAPI" || r.Header.Get("Originator") != "" ||
									r.Header.Get("ChatGPT-Account-ID") != "" {
									t.Error("SIWC retained outer client identity")
								}
								if s, _ := io.ReadAll(r.Body); tc.compact && gjson.GetBytes(s, "stream").Exists() {
									t.Error("compact SIWC payload enabled streaming")
								}
							}
							return &http.Response{
								StatusCode: http.StatusUnauthorized, Header: http.Header{}, Request: r,
								Body: io.NopCloser(strings.NewReader(`{"error":{"message":"synthetic denial"}}`)),
							}, nil
						},
					),
				)
				exec := newCodexExecutor(&config.Config{CodexSIWCClientID: tc.clientID})
				request := cliproxyexecutor.Request{
					Model: "gpt-5.5", Payload: []byte(`{"model":"gpt-5.5","input":"synthetic"}`),
				}
				var err error
				if tc.stream {
					_, err = exec.ExecuteStream(ctx, auth, request, opts)
				} else {
					_, err = exec.Execute(ctx, auth, request, opts)
				}
				if err == nil {
					t.Fatal("an unaccepted request returned success")
				}
				if tc.wantURL == "" && calls != 0 || tc.wantURL != "" && calls != 1 {
					t.Fatalf("upstream calls for %s = %d", tc.name, calls)
				}
				if tc.wantToken != "outer" {
					var classified cliproxyexecutor.ExecutionDispositionError
					if !errors.As(
						err, &classified,
					) || classified.ExecutionDisposition().RetryDirective != cliproxyexecutor.RetryDirectiveNoRetry ||
						classified.ExecutionDisposition().EffectScope != cliproxyexecutor.StateEffectScopeRequest {
						t.Fatalf("optional authorization rejection affected outer state: %v", err)
					}
				}
			},
		)
	}
}

func TestCodexResponsesIncludesFollowActualEndpoint(t *testing.T) {
	for _, tt := range []struct {
		name, baseURL, want string
		siwc, override      bool
	}{
		{
			name: "official Codex",
			want: `["reasoning.encrypted_content","web_search_call.action.sources","web_search_call.results"]`,
		},
		{
			name: "platform API", baseURL: codexauth.SIWCResource,
			want: `["reasoning.encrypted_content","file_search_call.results","web_search_call.action.sources",` +
				`"web_search_call.results","message.output_text.logprobs"]`,
		},
		{
			name: "SIWC", siwc: true,
			want: `["reasoning.encrypted_content","file_search_call.results","web_search_call.action.sources",` +
				`"web_search_call.results","message.output_text.logprobs"]`,
		},
		{
			name: "custom endpoint", baseURL: "https://synthetic.invalid/v1",
			want: `["reasoning.encrypted_content","web_search_call.action.sources"]`,
		},
		{name: "operator override", override: true, want: `["reasoning.encrypted_content"]`},
	} {
		t.Run(
			tt.name, func(t *testing.T) {
				cfg := &config.Config{DisableImageGeneration: config.DisableImageGenerationAll}
				auth := &cliproxyauth.Auth{
					Provider: "codex", Attributes: map[string]string{"api_key": "synthetic", "base_url": tt.baseURL},
				}
				if tt.siwc {
					cfg.CodexSIWCClientID = "oaiapp_fixture"
					auth = syntheticSIWCAuth(time.Now().Add(time.Hour))
				}
				if tt.override {
					cfg.Payload.Override = []config.PayloadRule{
						{
							Models: []config.PayloadModelRule{{Name: "*"}},
							Params: map[string]any{"include": []string{"reasoning.encrypted_content"}},
						},
					}
				}
				var calls int
				ctx := util.WithRoundTripper(
					t.Context(), proxyTestRoundTripper(
						func(r *http.Request) (*http.Response, error) {
							calls++
							body, err := io.ReadAll(r.Body)
							if err != nil {
								return nil, err
							}
							if actual := gjson.GetBytes(body, "include").Raw; actual != tt.want {
								t.Errorf("upstream includes %s, want %s", actual, tt.want)
							}
							wantUnique := tt.siwc || tt.baseURL != ""
							if actual := gjson.GetBytes(
								body, "tools.0.parameters.properties.values.uniqueItems",
							).Exists(); actual != wantUnique {
								t.Errorf("uniqueItems presence is %t, want %t for actual backend", actual, wantUnique)
							}
							return &http.Response{
								Request: r, StatusCode: http.StatusTeapot,
								Body: io.NopCloser(strings.NewReader(`{"error":{"message":"synthetic response"}}`)),
							}, nil
						},
					),
				)
				req := cliproxyexecutor.Request{
					Model: "gpt-5.5", Payload: []byte(`{"input":"synthetic","include":[` +
						(`"file_search_call.results","web_search_call.action.sources","web_search_call.results",` +
							`"unsupported",`) +
						(`"message.output_text.logprobs",1,"file_search_call.results"],"tools":[{` +
							`"type":"function","name":"lookup",`) +
						(`"parameters":{"type":"object","properties":{"values":{"type":"array",` +
							`"uniqueItems":true,"items":{"type":"string"}}}}}]}`)),
				}
				_, err := newCodexExecutor(cfg).Execute(
					ctx, auth, req, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse},
				)
				if statusErrCode(err) != http.StatusTeapot || calls != 1 {
					t.Fatalf("expected one synthetic response, got calls=%d, err=%v", calls, err)
				}
			},
		)
	}
}

func TestCodexSIWCWebsocketUsesIndependentGrantIdentity(t *testing.T) {
	exec := newCodexWebsocketsExecutor(&config.Config{CodexSIWCClientID: "oaiapp_fixture"})
	auth := syntheticSIWCAuth(time.Now().Add(time.Hour))
	req := cliproxyexecutor.Request{Model: "gpt-5.5", Payload: []byte(`{"stream":true,"background":true}`)}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse}
	ctx, _, token, dest, err := exec.codexResponsesRoute(t.Context(), auth, req, opts)
	if err != nil || dest != codexauth.SIWCResource || token != "optional" {
		t.Fatalf("unexpected optional socket selection: %v", err)
	}
	body, header, identity, _ := exec.websocketRequestData(ctx, auth, token, req, opts, req.Payload, req.Payload, false)
	if header.Get("Authorization") != "Bearer optional" || header.Get("Originator") != "" || identity.enabled ||
		gjson.GetBytes(body, "stream").Exists() || gjson.GetBytes(body, "background").Exists() {
		t.Fatal("optional socket used outer identity or retained HTTP-only fields")
	}
	original := codexWebsocketCredentialHash(ctx, auth)
	if missing := codexWebsocketCredentialHash(ctx, nil); missing != "" {
		t.Fatal("missing credential received a websocket identity")
	}
	changed := auth.Clone()
	changedGrant := codexauth.SIWCFromMetadata(changed.Metadata)
	changedGrant.AccessToken = "new-grant"
	changed.Metadata["siwc"] = changedGrant.Metadata()
	if original == codexWebsocketCredentialHash(ctx, changed) || original == codexWebsocketCredentialHash(
		t.Context(), auth,
	) {
		t.Fatal("socket identity was reused across authorization partitions or rotations")
	}
	request, _ := http.NewRequest(http.MethodPost, "https://chatgpt.com/backend-api/alpha/search", nil)
	if err = exec.PrepareRequest(request, auth); err != nil || request.Header.Get("Authorization") != "Bearer outer" {
		t.Fatal("Alpha Search raw transport used the optional grant")
	}
}
