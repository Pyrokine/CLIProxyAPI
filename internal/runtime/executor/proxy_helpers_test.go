package executor

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor/helps"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/httptransport"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
)

type proxyTestRoundTripper func(*http.Request) (*http.Response, error)

type baseTransportGetter interface {
	BaseTransport() http.RoundTripper
}

func (f proxyTestRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func unwrapPublicHostTransport(rt http.RoundTripper) http.RoundTripper {
	if getter, ok := rt.(baseTransportGetter); ok {
		return getter.BaseTransport()
	}
	return rt
}

func TestProviderHTTPDecoratorWrapsSelectedTransportOnce(t *testing.T) {
	clients := map[string]func(context.Context, *config.Config, *cliproxyauth.Auth, time.Duration) *http.Client{
		"proxy-aware": NewProxyAwareHTTPClient,
		"devin":       newDevinHTTPClient,
		"claude":      newClaudeUtlsHTTPClient,
		"antigravity": newAntigravityHTTPClient,
	}
	for name, newClient := range clients {
		t.Run(
			name, func(t *testing.T) {
				t.Parallel()
				decorations, observed, forwarded := 0, 0, 0
				ctx := util.WithRoundTripper(
					t.Context(), proxyTestRoundTripper(
						func(req *http.Request) (*http.Response, error) {
							forwarded++
							if name == "devin" && req.Header.Get("Accept-Encoding") != "identity" {
								t.Errorf("Devin did not preserve Connect framing: %v", req.Header)
							}
							return &http.Response{
								StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("synthetic response")),
								Request: req,
							}, nil
						},
					),
				)
				ctx = httptransport.WithDecorator(
					ctx, func(next http.RoundTripper) http.RoundTripper {
						decorations++
						return proxyTestRoundTripper(
							func(req *http.Request) (*http.Response, error) {
								observed++
								if req.URL.Path != "/synthetic" {
									t.Errorf("unexpected request: %s", req.URL.Path)
								}
								return next.RoundTrip(req)
							},
						)
					},
				)
				client := newClient(ctx, nil, nil, time.Second)
				if name == "claude" && client.CheckRedirect == nil || client.Timeout != time.Second {
					t.Fatalf("decorator changed redirect or timeout policy: %#v", client)
				}
				req, err := http.NewRequestWithContext(
					ctx, http.MethodGet, "https://provider.fixture.invalid/synthetic", nil,
				)
				if err != nil {
					t.Fatal(err)
				}
				resp, err := client.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = resp.Body.Close() }()
				body, err := io.ReadAll(resp.Body)
				if err != nil || string(body) != "synthetic response" || decorations != 1 || observed != 1 ||
					forwarded != 1 {
					t.Fatalf(
						"body=%q err=%v decorated=%d observed=%d forwarded=%d", body, err, decorations, observed,
						forwarded,
					)
				}
				if name != "claude" {
					client = newClient(ctx, nil, &cliproxyauth.Auth{ProxyURL: "://invalid"}, time.Second)
					if _, err := client.Do(req); err == nil || forwarded != 1 || decorations != 2 || observed != 2 {
						t.Fatalf(
							"invalid proxy: err=%v decorated=%d observed=%d forwarded=%d", err, decorations, observed,
							forwarded,
						)
					}
				}
			},
		)
	}
}

func TestProviderHTTPClientsKeepRedirectsOnConfiguredOrigin(t *testing.T) {
	clients := map[string]func(context.Context) *http.Client{
		"openai-compatible": func(ctx context.Context) *http.Client {
			return newOriginBoundHTTPClient(ctx, &config.Config{}, nil)
		},
		"claude-codex": func(ctx context.Context) *http.Client {
			return newProtectedUtlsHTTPClient(ctx, &config.Config{}, nil, 0)
		},
	}
	for name, newClient := range clients {
		for _, scenario := range []struct {
			name, location string
			allowed        bool
		}{
			{"relative", "/inference", true},
			{"explicit-default-port", "https://provider.fixture.invalid:443/inference", true},
			{"different-host", "https://other.fixture.invalid/inference", false},
			{"different-port", "https://provider.fixture.invalid:8443/inference", false},
			{"different-scheme", "http://provider.fixture.invalid/inference", false},
		} {
			t.Run(
				name+"/"+scenario.name, func(t *testing.T) {
					requests := 0
					ctx := util.WithRoundTripper(
						t.Context(), proxyTestRoundTripper(
							func(req *http.Request) (*http.Response, error) {
								requests++
								response := &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Request: req}
								if requests == 1 {
									response.StatusCode = http.StatusTemporaryRedirect
									response.Header = http.Header{"Location": {scenario.location}}
								}
								return response, nil
							},
						),
					)
					ctx = httptransport.WithDecorator(
						ctx, func(next http.RoundTripper) http.RoundTripper {
							return proxyTestRoundTripper(next.RoundTrip)
						},
					)
					request, err := http.NewRequestWithContext(
						ctx, http.MethodPost, "https://provider.fixture.invalid/configured",
						strings.NewReader("fixture"),
					)
					if err != nil {
						t.Fatal(err)
					}
					response, err := newClient(ctx).Do(request)
					if err == nil {
						defer func() { _ = response.Body.Close() }()
					}
					if scenario.allowed {
						if err != nil || response.StatusCode != http.StatusOK || requests != 2 {
							t.Fatalf("configured origin redirect: requests=%d, error=%v", requests, err)
						}
					} else if err == nil || requests != 1 {
						t.Fatalf("unexpected redirect dispatch: requests=%d, error=%v", requests, err)
					}
				},
			)
		}
	}
}

func TestNewProxyAwareHTTPClientDirectBypassesGlobalProxy(t *testing.T) {
	t.Parallel()

	client := newProxyAwareHTTPClient(
		context.Background(),
		&config.Config{ProxyURL: "http://8.8.4.4:8080"},
		&cliproxyauth.Auth{ProxyURL: "direct"},
		0,
	)

	transport, ok := unwrapPublicHostTransport(client.Transport).(*http.Transport)
	if !ok {
		t.Fatalf("transport type = %T, want *http.Transport", client.Transport)
	}
	if transport.Proxy != nil {
		t.Fatal("direct transport must disable proxy function")
	}
}

func TestNewProxyAwareHTTPClientHTTPProxySetsTransport(t *testing.T) {
	t.Parallel()

	client := newProxyAwareHTTPClient(
		context.Background(),
		&config.Config{},
		&cliproxyauth.Auth{ProxyURL: "http://8.8.8.8:3128"},
		0,
	)

	transport, ok := unwrapPublicHostTransport(client.Transport).(*http.Transport)
	if !ok {
		t.Fatalf("transport type = %T, want *http.Transport", client.Transport)
	}
	if transport.Proxy == nil {
		t.Fatal("expected proxy function to be set for HTTP proxy URL")
	}
}

func TestNewProxyAwareHTTPClientGlobalProxyFallback(t *testing.T) {
	t.Parallel()

	client := newProxyAwareHTTPClient(
		context.Background(),
		&config.Config{ProxyURL: "http://8.8.4.4:8080"},
		&cliproxyauth.Auth{},
		0,
	)

	transport, ok := unwrapPublicHostTransport(client.Transport).(*http.Transport)
	if !ok {
		t.Fatalf("transport type = %T, want *http.Transport", client.Transport)
	}
	if transport.Proxy == nil {
		t.Fatal("expected proxy function from global config")
	}
}

func TestNewProxyAwareHTTPClientDefaultLeavesTransportUnset(t *testing.T) {
	t.Parallel()

	client := newProxyAwareHTTPClient(context.Background(), &config.Config{}, &cliproxyauth.Auth{}, 0)
	if client.Transport != nil {
		t.Fatalf("transport type = %T, want nil default transport", client.Transport)
	}
}

func TestNewProxyAwareHTTPClientUsesContextTransportForLocalTarget(t *testing.T) {
	t.Parallel()

	called := false
	ctx := util.WithRoundTripper(
		context.Background(),
		proxyTestRoundTripper(
			func(req *http.Request) (*http.Response, error) {
				called = true
				if req.URL.Hostname() != "localhost" {
					t.Fatalf("hostname = %q, want localhost", req.URL.Hostname())
				}
				return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody, Request: req}, nil
			},
		),
	)
	client := newProxyAwareHTTPClient(ctx, &config.Config{}, &cliproxyauth.Auth{}, 0)
	req, errRequest := http.NewRequest(http.MethodGet, "http://localhost:11434/v1/models", nil)
	if errRequest != nil {
		t.Fatalf("NewRequest returned error: %v", errRequest)
	}
	resp, errRoundTrip := client.Do(req)
	if errRoundTrip != nil {
		t.Fatalf("local target request returned error: %v", errRoundTrip)
	}
	_ = resp.Body.Close()
	if !called {
		t.Fatal("expected context transport to be called")
	}
}

func TestNewProxyAwareHTTPClientInvalidProxyDoesNotFallback(t *testing.T) {
	t.Parallel()

	called := false
	ctx := util.WithRoundTripper(
		context.Background(),
		proxyTestRoundTripper(
			func(*http.Request) (*http.Response, error) {
				called = true
				return nil, nil
			},
		),
	)
	client := newProxyAwareHTTPClient(
		ctx,
		&config.Config{},
		&cliproxyauth.Auth{ProxyURL: "file:///tmp/socket"},
		0,
	)
	if client.Transport == nil {
		t.Fatal("expected rejecting transport")
	}
	req, err := http.NewRequest(http.MethodGet, "https://8.8.8.8", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	_, err = client.Transport.RoundTrip(req)
	if err == nil {
		t.Fatal("expected invalid proxy to reject request")
	}
	if called {
		t.Fatal("context transport should not be called when proxy URL is invalid")
	}
}

func TestNewProxyAwareHTTPClientRequestOverride(t *testing.T) {
	ctx := util.WithRoundTripper(
		context.Background(), proxyTestRoundTripper(
			func(*http.Request) (*http.Response, error) {
				t.Fatal("injected transport must not override the execution proxy")
				return nil, nil
			},
		),
	)
	ctx = cliproxyexecutor.WithRequestProxyURL(ctx, "http://request-proxy.example:8081")
	client := newProxyAwareHTTPClient(
		ctx,
		&config.Config{ProxyURL: "http://global-proxy.example:8082"},
		&cliproxyauth.Auth{ProxyURL: "http://auth-proxy.example:8080"},
		0,
	)
	transport, ok := unwrapPublicHostTransport(client.Transport).(*http.Transport)
	if !ok || transport.Proxy == nil {
		t.Fatalf("transport = %T, want HTTP proxy transport", client.Transport)
	}
	req, err := http.NewRequest(http.MethodGet, "http://target.example", nil)
	if err != nil {
		t.Fatal(err)
	}
	proxy, err := transport.Proxy(req)
	if err != nil || proxy == nil || proxy.String() != "http://request-proxy.example:8081" {
		t.Fatalf("proxy = %v, err = %v; want request override", proxy, err)
	}

	refreshClient := newProxyAwareHTTPClient(
		cliproxyexecutor.WithoutRequestProxyURL(ctx), nil,
		&cliproxyauth.Auth{ProxyURL: "http://auth-proxy.example:8080"}, 0,
	)
	refreshTransport, ok := unwrapPublicHostTransport(refreshClient.Transport).(*http.Transport)
	if !ok || refreshTransport.Proxy == nil {
		t.Fatalf("refresh transport = %T, want auth proxy", refreshClient.Transport)
	}
	refreshProxy, err := refreshTransport.Proxy(req)
	if err != nil || refreshProxy == nil || refreshProxy.String() != "http://auth-proxy.example:8080" {
		t.Fatalf("refresh proxy = %v, err = %v; want auth proxy", refreshProxy, err)
	}
}

func TestNewDevinHTTPClientRequestOverride(t *testing.T) {
	ctx := util.WithRoundTripper(
		context.Background(), proxyTestRoundTripper(
			func(*http.Request) (*http.Response, error) {
				t.Fatal("Devin request override must bypass injected transport")
				return nil, nil
			},
		),
	)
	ctx = cliproxyexecutor.WithRequestProxyURL(ctx, "http://devin-request.example:8081")
	client := newDevinHTTPClient(
		ctx,
		&config.Config{ProxyURL: "direct"},
		&cliproxyauth.Auth{ProxyURL: "direct"},
		0,
	)
	transport, ok := client.Transport.(*helps.CachedTransport)
	if !ok || transport.Proxy == nil || !transport.DisableCompression {
		t.Fatalf("Devin transport = %T, want no-gzip proxy transport", client.Transport)
	}
	req, err := http.NewRequest(http.MethodGet, "http://target.example", nil)
	if err != nil {
		t.Fatal(err)
	}
	proxy, err := transport.Proxy(req)
	if err != nil || proxy == nil || proxy.String() != "http://devin-request.example:8081" {
		t.Fatalf("Devin proxy = %v, err = %v; want request override", proxy, err)
	}
}

func (f proxyTestRoundTripper) RoundTripperFor(*cliproxyauth.Auth) http.RoundTripper { return f }

func TestManagerRoundTripperReachesActualExecutor(t *testing.T) {
	for _, useContext := range []bool{false, true} {
		t.Run(
			fmt.Sprint(useContext), func(t *testing.T) {
				calls := 0
				transport := proxyTestRoundTripper(
					func(req *http.Request) (*http.Response, error) {
						calls++
						return &http.Response{
							StatusCode: http.StatusOK, Request: req,
							Header: http.Header{"Content-Type": {"application/json"}},
							Body: io.NopCloser(
								strings.NewReader(
									`{"id":"memory","object":"chat.completion","choices":[{"index":0,"` +
										`message":{"role":"assistant","content":"memory"},"finish_reason":"` +
										`stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"` +
										`total_tokens":2}}`,
								),
							),
						}, nil
					},
				)
				executor := NewOpenAICompatExecutor("transport-contract", &config.Config{})
				manager := cliproxyauth.NewManager(nil, nil, nil)
				manager.SetRetryConfig(0, 0, 1)
				manager.RegisterExecutor(executor)
				manager.SetRoundTripperProvider(transport)
				auth := &cliproxyauth.Auth{
					ID: t.Name(), Provider: executor.Identifier(), Status: cliproxyauth.StatusActive,
					Attributes: map[string]string{
						"base_url": "http://127.0.0.1:1/v1", "api_key": "synthetic-transport-key",
					},
				}
				if _, err := manager.Register(context.Background(), auth); err != nil {
					t.Fatal(err)
				}
				const model = "transport-contract-model"
				registry.GetGlobalRegistry().
					RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: model}})
				t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })
				ctx := context.Background()
				if useContext {
					ctx = util.WithRoundTripper(ctx, transport)
				}
				response, err := manager.Execute(
					ctx, []string{auth.Provider}, cliproxyexecutor.Request{
						Model: model,
						Payload: []byte(
							`{"model":"transport-contract-model","messages":[{"role":"user",` +
								`"content":"same synthetic ` +
								`payload"}]}`,
						),
					}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FromString("openai")},
				)
				if err != nil || calls != 1 || !strings.Contains(string(response.Payload), "memory") {
					t.Fatalf("Execute() = %s, %v, transport calls = %d", response.Payload, err, calls)
				}
			},
		)
	}
}
