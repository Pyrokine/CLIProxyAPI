package executor

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
)

func TestVertexOAuthOpenAPIAliasAndSettingPrecedence(t *testing.T) {
	const native = "gemini-2.5-flash"
	cfg := &config.Config{
		OAuthModelAlias: map[string][]config.OAuthModelAlias{
			"vertex": {
				{Name: native, Alias: "open", OpenAPI: new(true)},
				{Name: native, Alias: "shadowed", OpenAPI: new(true)},
				{Name: native, Alias: "suffix", OpenAPI: new(false)},
				{Name: native, Alias: "suffix(high)", OpenAPI: new(true)},
			},
		},
		OAuthSettings: map[string][]config.OAuthModelSetting{
			"vertex": {
				{Name: native, OpenAPI: new(false)},
				{Name: native, Alias: "configured", OpenAPI: new(true)},
				{Name: native, Alias: "configured(high)", OpenAPI: new(false)},
				{Name: native, Alias: "open", OpenAPI: new(false)},
				{Name: "imagen-4.0-generate-001", OpenAPI: new(true)},
			},
		},
	}
	auth := &cliproxyauth.Auth{
		Provider: "vertex", Prefix: "team", Attributes: map[string]string{"auth_kind": "oauth"},
		Metadata: map[string]any{"service_account": map[string]any{"type": "service_account"}},
	}
	if err := cliproxyauth.SetOAuthModelAliasesAttribute(
		auth, []config.OAuthModelAlias{
			{Name: native, Alias: "shadowed"}, {Name: native, Alias: "local", OpenAPI: new(true)},
		},
	); err != nil {
		t.Fatal(err)
	}
	key := &cliproxyauth.Auth{Provider: "vertex", Prefix: "team", Attributes: map[string]string{"api_key": "fixture"}}
	for _, tc := range []struct {
		name, requested, upstream string
		credential                *cliproxyauth.Auth
		openAPI                   bool
	}{
		{"global alias before settings", "team/OPEN", native, auth, true},
		{"local alias overrides", "team/local", native, auth, true},
		{"unset local shadows global", "team/shadowed", native, auth, false},
		{"no setting leak to sibling", "team/sibling", native, auth, false},
		{"setting applies to selected alias", "team/configured", native, auth, true},
		{"exact alias setting beats base", "team/configured(high)", native + "(high)", auth, false},
		{"different upstream does not inherit", "team/configured", "gemini-2.5-pro", auth, false},
		{"exact alias beats base", "team/suffix(high)", native + "(high)", auth, true},
		{"base alias matches decorated request", "team/suffix(low)", native + "(low)", auth, false},
		{"API key ignores OAuth alias", "team/open", native, key, false},
		{"Imagen keeps predict route", "team/open", "imagen-4.0-generate-001", auth, false},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				opts := cliproxyexecutor.Options{
					Metadata: map[string]any{cliproxyexecutor.RequestedModelMetadataKey: tc.requested},
				}
				model, openAPI, err := VertexModelRoute(
					cfg, tc.credential, cliproxyexecutor.Request{Model: tc.upstream}, opts,
				)
				want := tc.upstream
				if tc.openAPI {
					want = "google/" + want
				}
				if err != nil || openAPI != tc.openAPI || model != want {
					t.Fatalf(
						"route = %q, OpenAPI %t, err %v; want %q, OpenAPI %t", model, openAPI, err, want, tc.openAPI,
					)
				}
			},
		)
	}
	opts := cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FromString(openAICompatImageHandlerType),
		Metadata:     map[string]any{cliproxyexecutor.RequestedModelMetadataKey: "team/open"},
	}
	if _, _, err := VertexModelRoute(cfg, auth, cliproxyexecutor.Request{Model: native}, opts); err == nil {
		t.Fatal("explicit OpenAPI route silently fell back on an unsupported image request")
	}
	cfg.Home.Enabled = true
	opts.SourceFormat = sdktranslator.FormatOpenAI
	if _, enabled, err := VertexModelRoute(
		cfg, auth, cliproxyexecutor.Request{Model: native}, opts,
	); enabled || err != nil {
		t.Fatalf("local option affected a Home route: OpenAPI %t, %v", enabled, err)
	}
}

func TestVertexOAuthOpenAPIExecutesSelectedRoute(t *testing.T) {
	const model = "publishers/partner/models/exact-version-001"
	const native = "publishers/google/models/gemini-2.5-flash"
	cfg := &config.Config{
		OAuthModelAlias: map[string][]config.OAuthModelAlias{
			"vertex": {
				{
					Name: model, Alias: "partner", OpenAPI: new(true),
				},
			},
		},
		OAuthSettings: map[string][]config.OAuthModelSetting{"vertex": {{Name: native, OpenAPI: new(false)}}},
	}
	auth := &cliproxyauth.Auth{
		ID: "vertex-oauth-fixture", Provider: "vertex", Prefix: "tenant",
		Attributes: map[string]string{"auth_kind": "oauth"}, Metadata: map[string]any{
			"service_account": googleImagenServiceAccount(t), "project_id": "fixture-project",
			"location":         "europe-west1",
			"openapi_location": "eu",
		},
	}
	exec := NewGeminiVertexExecutor(cfg)
	const reply = ((`{"id":"fixture","model":"partner/exact-version-001","choices":[{` +
		`"index":0,"message":{"role":"assistant",`) +
		`"content":"openapi reply"},"finish_reason":"stop"}]}`)
	const chunk = ((`{"id":"fixture","object":"chat.completion.chunk","model":"partner/` +
		`exact-version-001","choices":[{"index":0,`) +
		`"delta":{"role":"assistant","content":"openapi stream"},"finish_reason":"stop"}]}`)
	const nativeReply = (`{"candidates":[{"content":{"role":"model","parts":[{"text":"native ` +
		`reply"}]},"finishReason":"STOP"}]}`)
	for _, kind := range []string{"execute", "stream", "count", "native"} {
		t.Run(
			kind, func(t *testing.T) {
				calls := 0
				ctx := util.WithRoundTripper(
					t.Context(), googlePayloadTransport(
						func(req *http.Request) (*http.Response, error) {
							calls++
							if calls == 1 && req.URL.String() == testVertexTokenURL {
								return googlePayloadResponse(
									req, `{"access_token":"fixture-oauth-token","expires_in":3600}`,
								), nil
							}
							if req.Header.Get("Authorization") != "Bearer fixture-oauth-token" ||
								req.Header.Get("X-Goog-Api-Key") != "" {
								t.Errorf("Vertex request did not keep service account authentication")
							}
							if kind == "native" {
								want := ("https://europe-west1-aiplatform.googleapis.com/v1/projects/fixture-project/" +
									"locations/europe-west1/publishers/google/models/" +
									"gemini-2.5-flash:generateContent")
								if req.URL.String() != want {
									t.Errorf("native destination = %s, want %s", req.URL, want)
								}
								return googlePayloadResponse(req, nativeReply), nil
							}
							want := (("https://aiplatform.eu.rep.googleapis.com/v1/projects/" +
								"fixture-project/locations/eu/") +
								"endpoints/openapi/chat/completions")
							if req.URL.String() != want {
								t.Errorf("OpenAPI destination = %s, want %s", req.URL, want)
							}
							body, err := io.ReadAll(req.Body)
							if err != nil || gjson.GetBytes(body, "model").String() != "partner/exact-version-001" {
								t.Errorf("OpenAPI body did not use the selected model: %s, %v", body, err)
							}
							if kind == "stream" {
								resp := googlePayloadResponse(req, "data: "+chunk+"\n\ndata: [DONE]\n\n")
								resp.Header.Set("Content-Type", "text/event-stream")
								return resp, nil
							}
							return googlePayloadResponse(req, reply), nil
						},
					),
				)
				req := cliproxyexecutor.Request{
					Model: model, Payload: []byte(`{"messages":[{"role":"user","content":"hello"}]}`),
				}
				opts := cliproxyexecutor.Options{
					SourceFormat: sdktranslator.FormatOpenAI, Metadata: map[string]any{
						cliproxyexecutor.RequestedModelMetadataKey: "tenant/partner",
					},
				}
				switch kind {
				case "count":
					resp, err := exec.CountTokens(ctx, auth, req, opts)
					if err != nil || gjson.GetBytes(resp.Payload, "usage.total_tokens").Int() <= 0 || calls != 0 {
						t.Fatalf("local count: %s, error %v, transport calls %d", resp.Payload, err, calls)
					}
					return
				case "stream":
					opts.Stream = true
					result, err := exec.ExecuteStream(ctx, auth, req, opts)
					if err != nil {
						t.Fatal(err)
					}
					output, err := collectOpenAICompatFusionStream(t, result)
					if err != nil || !strings.Contains(output, "openapi stream") {
						t.Fatalf("stream = %s; %v", output, err)
					}
				case "native", "execute":
					want := "openapi reply"
					if kind == "native" {
						req.Model = native
						opts.Metadata[cliproxyexecutor.RequestedModelMetadataKey] = "tenant/" + native
						want = "native reply"
					}
					resp, err := exec.Execute(ctx, auth, req, opts)
					if err != nil || gjson.GetBytes(resp.Payload, "choices.0.message.content").String() != want {
						t.Fatalf("reply = %s, error = %v, want %q", resp.Payload, err, want)
					}
				}
				if calls != 2 || auth.Attributes["api_key"] != "" || auth.AuthKind() != cliproxyauth.AuthKindOAuth {
					t.Fatalf("transport calls = %d; selected auth kind = %s", calls, auth.AuthKind())
				}
			},
		)
	}
}

func TestVertexOAuthOpenAPIRejectsUnavailableRouteBeforeDispatch(t *testing.T) {
	const partner = "partner/exact-version-001"
	serviceAccount := googleImagenServiceAccount(t)
	for _, tc := range []struct {
		name, upstream, baseURL, reason string
		serviceAccount                  map[string]any
		enabled                         bool
	}{
		{"disabled partner", partner, "", "disabled", serviceAccount, false},
		{
			"invalid exact model", "publishers/partner/models/../invalid", "", "invalid Vertex model", serviceAccount,
			true,
		},
		{"bearer-only OAuth", partner, "", "service account", nil, true},
		{"untrusted destination", partner, "https://relay.invalid/v1", "trusted Google Vertex", serviceAccount, true},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				cfg := &config.Config{
					OAuthSettings: map[string][]config.OAuthModelSetting{
						"vertex": {
							{Name: tc.upstream, OpenAPI: &tc.enabled},
						},
					},
				}
				metadata := map[string]any{
					"project_id": "fixture-project", "location": "global", "base_url": tc.baseURL,
				}
				if tc.serviceAccount == nil {
					metadata["access_token"] = "fixture-user-token"
				} else {
					metadata["service_account"] = tc.serviceAccount
				}
				auth := &cliproxyauth.Auth{Provider: "vertex", Metadata: metadata}
				ctx := util.WithRoundTripper(
					t.Context(), googlePayloadTransport(
						func(r *http.Request) (*http.Response, error) {
							t.Errorf("unexpected request to %s", r.URL)
							return nil, errors.New("unexpected transport call")
						},
					),
				)
				exec := NewGeminiVertexExecutor(cfg)
				req := cliproxyexecutor.Request{Model: tc.upstream, Payload: []byte(`{"messages":[]}`)}
				opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI}
				_, execErr := exec.Execute(ctx, auth, req, opts)
				_, streamErr := exec.ExecuteStream(ctx, auth, req, opts)
				errs := []error{execErr, streamErr}
				if tc.baseURL == "" {
					_, countErr := exec.CountTokens(ctx, auth, req, opts)
					errs = append(errs, countErr)
				}
				for _, err := range errs {
					var rejected statusErr
					if !errors.As(
						err, &rejected,
					) || rejected.StatusCode() != http.StatusBadRequest || !strings.Contains(err.Error(), tc.reason) {
						t.Fatalf("error = %v, want bad request containing %q", err, tc.reason)
					}
					if tc.baseURL == "" &&
						rejected.ExecutionDisposition().RetryDirective != cliproxyexecutor.RetryDirectiveNoRetry {
						t.Fatal("rejected OAuth route allowed redispatch")
					}
				}
			},
		)
	}
}
