package executor

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
)

const testVertexTokenURL = "https://oauth2.googleapis.com/token"

func TestVertexAccessTokenUsesCredentialProxyNotRequestProxy(t *testing.T) {
	var requestHits atomic.Int32
	var authHits atomic.Int32
	var globalHits atomic.Int32
	requestProxy := httptest.NewServer(
		http.HandlerFunc(
			func(w http.ResponseWriter, _ *http.Request) {
				requestHits.Add(1)
				http.Error(w, "request proxy", http.StatusBadGateway)
			},
		),
	)
	defer requestProxy.Close()
	authProxy := httptest.NewServer(
		http.HandlerFunc(
			func(w http.ResponseWriter, _ *http.Request) {
				authHits.Add(1)
				http.Error(w, "auth proxy", http.StatusBadGateway)
			},
		),
	)
	defer authProxy.Close()
	globalProxy := httptest.NewServer(
		http.HandlerFunc(
			func(w http.ResponseWriter, _ *http.Request) {
				globalHits.Add(1)
				http.Error(w, "global proxy", http.StatusBadGateway)
			},
		),
	)
	defer globalProxy.Close()

	ctx, cancel := context.WithTimeout(
		cliproxyexecutor.WithRequestProxyURL(context.Background(), requestProxy.URL),
		3*time.Second,
	)
	defer cancel()
	_, _ = vertexAccessToken(
		ctx,
		&config.Config{ProxyURL: globalProxy.URL},
		&cliproxyauth.Auth{ProxyURL: authProxy.URL},
		testVertexServiceAccountJSON(t, testVertexTokenURL),
	)

	if requestHits.Load() != 0 {
		t.Fatalf("token exchange used request proxy %d times", requestHits.Load())
	}
	if authHits.Load() == 0 {
		t.Fatal("token exchange did not use the credential proxy")
	}
	if globalHits.Load() != 0 {
		t.Fatalf("token exchange used global proxy %d times", globalHits.Load())
	}
}

func TestVertexAccessTokenUsesTrustedEndpoint(t *testing.T) {
	serviceAccount := googleImagenServiceAccount(t)
	for _, tc := range []struct {
		name, tokenURL string
		redirect       bool
		wantCalls      int
	}{
		{name: "standard", tokenURL: testVertexTokenURL, wantCalls: 1},
		{name: "omitted", wantCalls: 1},
		{name: "unsupported", tokenURL: testVertexTokenURL + "/alternate"},
		{name: "no redirect", tokenURL: testVertexTokenURL, redirect: true, wantCalls: 1},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				delete(serviceAccount, "token_uri")
				if tc.tokenURL != "" {
					serviceAccount["token_uri"] = tc.tokenURL
				}
				raw, err := json.Marshal(serviceAccount)
				if err != nil {
					t.Fatal(err)
				}
				calls := 0
				ctx := util.WithRoundTripper(
					t.Context(), googlePayloadTransport(
						func(req *http.Request) (*http.Response, error) {
							calls++
							if req.URL.String() != testVertexTokenURL || req.Method != http.MethodPost {
								t.Fatalf("unexpected token request: %s %s", req.Method, req.URL)
							}
							resp := googlePayloadResponse(req, `{"access_token":"fixture-token","expires_in":3600}`)
							if tc.redirect {
								resp.StatusCode = http.StatusFound
								resp.Header.Set("Location", "/alternate")
							}
							return resp, nil
						},
					),
				)
				token, err := vertexAccessToken(ctx, nil, nil, raw)
				wantError := tc.wantCalls == 0 || tc.redirect
				if (err != nil) != wantError || calls != tc.wantCalls || !wantError && token != "fixture-token" {
					t.Fatalf("token exchange: error = %v, calls = %d, token received = %t", err, calls, token != "")
				}
			},
		)
	}
}

func TestVertexRejectsInvalidSavedLocation(t *testing.T) {
	ctx := util.WithRoundTripper(
		t.Context(), googlePayloadTransport(
			func(req *http.Request) (*http.Response, error) {
				t.Fatalf("request dispatched for invalid location: %s", req.URL)
				return nil, nil
			},
		),
	)
	auth := &cliproxyauth.Auth{
		Provider: "vertex", Metadata: map[string]any{
			"project_id": "fixture-project", "location": "regional", "service_account": googleImagenServiceAccount(t),
		},
	}
	exec := NewGeminiVertexExecutor(&config.Config{})
	req := cliproxyexecutor.Request{Model: "gemini-2.5-flash", Payload: []byte(`{"contents":[]}`)}
	opts := cliproxyexecutor.Options{}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://aiplatform.googleapis.com", nil)
	if err != nil {
		t.Fatal(err)
	}
	_, executeErr := exec.Execute(ctx, auth, req, opts)
	_, streamErr := exec.ExecuteStream(ctx, auth, req, opts)
	_, countErr := exec.CountTokens(ctx, auth, req, opts)
	for name, err := range map[string]error{
		"prepare": exec.PrepareRequest(httpReq, auth), "execute": executeErr, "stream": streamErr, "count": countErr,
	} {
		if err == nil || !strings.Contains(err.Error(), "location") {
			t.Errorf("%s error = %v, want invalid location", name, err)
		}
	}
}

func testVertexServiceAccountJSON(t *testing.T, tokenURI string) []byte {
	t.Helper()
	key, errKey := rsa.GenerateKey(rand.Reader, 2048)
	if errKey != nil {
		t.Fatalf("generate key: %v", errKey)
	}
	pkcs8, errMarshal := x509.MarshalPKCS8PrivateKey(key)
	if errMarshal != nil {
		t.Fatalf("marshal key: %v", errMarshal)
	}
	raw, errJSON := json.Marshal(
		map[string]any{
			"type":           "service_account",
			"project_id":     "proxy-test",
			"private_key_id": "kid",
			"private_key":    string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8})),
			"client_email":   "proxy-test@proxy-test.iam.gserviceaccount.com",
			"token_uri":      tokenURI,
		},
	)
	if errJSON != nil {
		t.Fatalf("marshal service account: %v", errJSON)
	}
	return raw
}

func TestVertexOpenAPILocationAndCredential(t *testing.T) {
	serviceAccount := googleImagenServiceAccount(t)
	for _, tc := range []struct {
		name, credential, override, location, host string
		defaulted                                  bool
	}{
		{"explicit regional", "europe-west12", "", "europe-west12", "europe-west12-aiplatform.googleapis.com", false},
		{"explicit legacy default", "us-central1", "", "us-central1", "us-central1-aiplatform.googleapis.com", false},
		{"explicit global", "global", "", "global", "aiplatform.googleapis.com", false},
		{"inferred import", "us-central1", "", "global", "aiplatform.googleapis.com", true},
		{"EU override", "us-central1", "EU", "eu", "aiplatform.eu.rep.googleapis.com", true},
		{"US multi-region", "us", "", "us", "aiplatform.us.rep.googleapis.com", false},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				calls := 0
				ctx := util.WithRoundTripper(
					t.Context(),
					googlePayloadTransport(
						func(req *http.Request) (*http.Response, error) {
							calls++
							if calls == 1 {
								if req.URL.String() != testVertexTokenURL || req.Header.Get("Authorization") != "" {
									t.Fatalf("wrong token exchange destination: %s", req.URL)
								}
								return googlePayloadResponse(
									req, `{"access_token":"fixture-token","expires_in":3600}`,
								), nil
							}
							wantPath := "/v1/projects/fixture-project/locations/" +
								tc.location + "/endpoints/openapi/chat/completions"
							if req.URL.Hostname() != tc.host || req.URL.Path != wantPath {
								t.Fatalf("destination = %s, want %s%s", req.URL, tc.host, wantPath)
							}
							if req.Header.Get("Authorization") != "Bearer fixture-token" ||
								req.Header.Get("X-Goog-Api-Key") != "" {
								t.Fatal("request did not use the service account token exclusively")
							}
							body, err := io.ReadAll(req.Body)
							if err != nil || gjson.GetBytes(body, "model").String() != "partner/example-1" {
								t.Fatalf("partner wire model = %q, %v", gjson.GetBytes(body, "model").String(), err)
							}
							return googlePayloadResponse(
								req,
								`{"id":"fixture","model":"partner/example-1","choices":[{"index":0,`+
									`"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`,
							), nil
						},
					),
				)
				auth := &cliproxyauth.Auth{
					ID: "fixture", Provider: "vertex", Metadata: map[string]any{
						"project_id": "fixture-project", "location": tc.credential, "service_account": serviceAccount,
						"openapi_location": tc.override, "location_defaulted": tc.defaulted,
					},
				}
				req := cliproxyexecutor.Request{
					Model:   "publishers/partner/models/example-1",
					Payload: []byte(`{"messages":[{"role":"user","content":"fixture"}]}`),
				}
				opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI}
				_, err := NewGeminiVertexExecutor(&config.Config{}).Execute(ctx, auth, req, opts)
				if err != nil || calls != 2 || auth.Attributes["api_key"] != "" {
					t.Fatalf("execution error = %v, upstream calls = %d", err, calls)
				}
			},
		)
	}
}

func TestVertexOpenAPIRejectsInvalidCredentialDestination(t *testing.T) {
	serviceAccount := googleImagenServiceAccount(t)
	for _, tc := range []struct {
		name, base, key string
		serviceAccount  bool
	}{
		{"service account to relay", "https://relay.test/v1", "", true},
		{"API key to Google", "https://aiplatform.us.rep.googleapis.com", "fixture-key", false},
		{"mixed credentials", "https://relay.test/v1", "fixture-key", true},
		{"URL user info", "https://fixture@relay.test/v1", "fixture-key", false},
		{"base query", "https://relay.test/v1?fixture=1", "fixture-key", false},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				auth := &cliproxyauth.Auth{
					Provider:   "vertex",
					Attributes: map[string]string{"base_url": tc.base, "api_key": tc.key},
					Metadata:   map[string]any{"project_id": "fixture-project"},
				}
				if tc.serviceAccount {
					auth.Metadata["service_account"] = serviceAccount
				}
				ctx := util.WithRoundTripper(
					t.Context(),
					googlePayloadTransport(
						func(req *http.Request) (*http.Response, error) {
							t.Fatalf("dispatched to %s", req.URL)
							return nil, nil
						},
					),
				)
				req := cliproxyexecutor.Request{Model: "partner/example", Payload: []byte(`{"messages":[]}`)}
				opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI}
				if _, err := NewGeminiVertexExecutor(&config.Config{}).Execute(ctx, auth, req, opts); err == nil {
					t.Fatal("invalid destination accepted")
				}
			},
		)
	}
}

func TestVertexOpenAPIModelRoutePrecedence(t *testing.T) {
	auth := &cliproxyauth.Auth{
		Prefix: "team", Attributes: map[string]string{
			"openapi": "false",
			"vertex_model_openapi": `[{"name":"gemini-2.5-flash","alias":"open","openapi":true},` +
				`{"name":"partner/example","openapi":true}]`,
		},
	}
	for _, tc := range []struct{ model, requested, want string }{
		{"gemini-2.5-flash(high)", "team/open(high)", "google/gemini-2.5-flash(high)"},
		{"gemini-2.5-flash", "team/other", ""},
		{"partner/example", "team/example", "partner/example"},
		{"partner/other", "team/other", ""},
		{"imagen-4.0-generate-001", "imagen-4.0-generate-001", ""},
		{"publishers/partner/models/../example", "other", ""},
	} {
		opts := cliproxyexecutor.Options{
			Metadata: map[string]any{cliproxyexecutor.RequestedModelMetadataKey: tc.requested},
		}
		got, openAPI, err := VertexModelRoute(nil, auth, cliproxyexecutor.Request{Model: tc.model}, opts)
		if err != nil || openAPI != (tc.want != "") || openAPI && got != tc.want || !openAPI && got != tc.model {
			t.Errorf(
				"model %q, requested %q: %q (OpenAPI %t, error %v), want OpenAPI model %q",
				tc.model, tc.requested, got, openAPI, err, tc.want,
			)
		}
	}
	if getVertexAction("imagen-4.0-generate-001", false) != "predict" ||
		getVertexAction("example-imagen-like", false) != "generateContent" {
		t.Fatal("Imagen action did not follow the exact Vertex model capability")
	}
}
