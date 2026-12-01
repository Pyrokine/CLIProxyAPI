package executor

import (
	"context"
	"crypto/tls"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor/helps"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/httptransport"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
)

type antigravityForeignRoundTripper struct{}

func (antigravityForeignRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: http.StatusNoContent,
		Header:     make(http.Header),
		Body:       http.NoBody,
	}, nil
}

func resetAntigravityTransportTestCache(t *testing.T) {
	t.Helper()
	ResetAntigravityTransports()
	t.Cleanup(ResetAntigravityTransports)
}

func TestAntigravityDecoratorReceivesCredentialHTTP11Pool(t *testing.T) {
	resetAntigravityTransportTestCache(t)
	for _, proxy := range []string{"", "direct"} {
		name := "fallback"
		if proxy != "" {
			name = "explicit-transport"
		}
		t.Run(
			name, func(t *testing.T) {
				var selected []http.RoundTripper
				ctx := httptransport.WithDecorator(
					t.Context(), func(next http.RoundTripper) http.RoundTripper {
						selected = append(selected, next)
						return proxyTestRoundTripper(next.RoundTrip)
					},
				)
				first := &cliproxyauth.Auth{ID: "decorator-a", ProxyURL: proxy}
				second := &cliproxyauth.Auth{ID: "decorator-b", ProxyURL: proxy}
				for _, auth := range []*cliproxyauth.Auth{first, first, second} {
					client := newAntigravityHTTPClient(ctx, nil, auth, time.Second)
					if _, ok := client.Transport.(interface{ CloseIdleConnections() }); !ok ||
						client.Timeout != time.Second {
						t.Fatalf("wrapped client lost pool lifecycle or timeout: %#v", client)
					}
				}
				if len(selected) != 3 || selected[0] != selected[1] || selected[0] == selected[2] {
					t.Fatalf("wrapper invocations or credential pool reuse: %v", selected)
				}
				if transport, ok := selected[0].(*helps.CachedTransport); !ok || transport.ForceAttemptHTTP2 ||
					transport.TLSNextProto == nil || len(transport.TLSNextProto) != 0 ||
					transport.TLSClientConfig == nil || len(transport.TLSClientConfig.NextProtos) != 0 {
					t.Fatalf("wrapper did not receive final cached HTTP/1.1 transport: %T", selected[0])
				}
			},
		)
	}
}

func TestAntigravityTransportReuseAndIsolation(t *testing.T) {
	resetAntigravityTransportTestCache(t)

	firstAuth := &cliproxyauth.Auth{ID: "credential-a"}
	secondAuth := &cliproxyauth.Auth{ID: "credential-b"}
	firstBase := http.DefaultTransport.(*http.Transport).Clone()
	secondBase := http.DefaultTransport.(*http.Transport).Clone()

	first := antigravityHTTP11Transport(firstAuth, firstBase)
	if reused := antigravityHTTP11Transport(firstAuth, firstBase); reused != first {
		t.Fatalf("same credential/base transport was not reused: first=%p reused=%p", first, reused)
	}
	if isolated := antigravityHTTP11Transport(secondAuth, firstBase); isolated == first {
		t.Fatal("different credentials shared a transport")
	}
	if isolated := antigravityHTTP11Transport(firstAuth, secondBase); isolated == first {
		t.Fatal("different base transports shared a transport")
	}

	firstProxy := antigravityProxiedHTTP11Transport(firstAuth, "http://127.0.0.1:18080")
	if firstProxy == nil {
		t.Fatal("valid proxy URL produced no transport")
	}
	if reused := antigravityProxiedHTTP11Transport(firstAuth, "http://127.0.0.1:18080"); reused != firstProxy {
		t.Fatal("same credential/proxy transport was not reused")
	}
	if isolated := antigravityProxiedHTTP11Transport(firstAuth, "http://127.0.0.1:18081"); isolated == firstProxy {
		t.Fatal("different proxy URLs shared a transport")
	}
	if isolated := antigravityProxiedHTTP11Transport(secondAuth, "http://127.0.0.1:18080"); isolated == firstProxy {
		t.Fatal("different credentials shared a proxy transport")
	}
}

func TestAntigravityTransportScopeDoesNotExposeTokens(t *testing.T) {
	accessToken := "raw-access-token-value"
	refreshToken := "raw-refresh-token-value"

	accessScope := antigravityTransportScope(&cliproxyauth.Auth{Metadata: map[string]any{"access_token": accessToken}})
	if !strings.HasPrefix(accessScope, "token:") || len(strings.TrimPrefix(accessScope, "token:")) != 16 {
		t.Fatalf("access token scope = %q, want truncated digest", accessScope)
	}
	if strings.Contains(accessScope, accessToken) {
		t.Fatalf("access token scope exposes raw token: %q", accessScope)
	}

	refreshScope := antigravityTransportScope(
		&cliproxyauth.Auth{
			Metadata: map[string]any{
				"access_token":  accessToken,
				"refresh_token": refreshToken,
			},
		},
	)
	if !strings.HasPrefix(refreshScope, "refresh:") || len(strings.TrimPrefix(refreshScope, "refresh:")) != 16 {
		t.Fatalf("refresh token scope = %q, want truncated digest", refreshScope)
	}
	if strings.Contains(refreshScope, refreshToken) || strings.Contains(refreshScope, accessToken) {
		t.Fatalf("refresh token scope exposes raw token: %q", refreshScope)
	}
	if refreshScope == accessScope {
		t.Fatal("refresh and access token scopes collided")
	}
}

func TestAntigravityHTTP11TransportSuppressesHTTP2AndUsesShortMode(t *testing.T) {
	resetAntigravityTransportTestCache(t)

	base := http.DefaultTransport.(*http.Transport).Clone()
	base.ForceAttemptHTTP2 = true
	base.TLSClientConfig = &tls.Config{
		InsecureSkipVerify: true, // Test server uses an ephemeral certificate.
		NextProtos:         []string{"h2", "http/1.1"},
	}
	clone := cloneTransportWithHTTP11(base, &config.Config{})
	if clone == nil {
		t.Fatal("cloneTransportWithHTTP11 returned nil")
	}
	if clone == base {
		t.Fatal("cloneTransportWithHTTP11 returned the base transport")
	}
	if clone.ForceAttemptHTTP2 {
		t.Fatal("ForceAttemptHTTP2 = true, want false")
	}
	if clone.TLSNextProto == nil || len(clone.TLSNextProto) != 0 {
		t.Fatalf("TLSNextProto = %#v, want non-nil empty map", clone.TLSNextProto)
	}
	if clone.TLSClientConfig == nil || clone.TLSClientConfig.NextProtos != nil {
		t.Fatalf("TLS NextProtos = %#v, want nil", clone.TLSClientConfig)
	}
	if clone.MaxIdleConnsPerHost != -1 || clone.DisableKeepAlives || clone.IdleConnTimeout != 0 {
		t.Fatalf(
			"short-mode settings = MaxIdleConnsPerHost:%d DisableKeepAlives:%t IdleConnTimeout:%s",
			clone.MaxIdleConnsPerHost, clone.DisableKeepAlives, clone.IdleConnTimeout,
		)
	}
	if !base.ForceAttemptHTTP2 || len(base.TLSClientConfig.NextProtos) != 2 {
		t.Fatal("base transport was mutated")
	}

	type requestObservation struct {
		protocol   string
		remoteAddr string
	}
	observations := make(chan requestObservation, 2)
	server := httptest.NewUnstartedServer(
		http.HandlerFunc(
			func(w http.ResponseWriter, r *http.Request) {
				observations <- requestObservation{protocol: r.Proto, remoteAddr: r.RemoteAddr}
				_, _ = io.WriteString(w, "ok")
			},
		),
	)
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	defer clone.CloseIdleConnections()

	client := &http.Client{Transport: clone}
	for requestIndex := range 2 {
		response, err := client.Get(server.URL)
		if err != nil {
			t.Fatalf("HTTP/1.1 request %d: %v", requestIndex, err)
		}
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
	}
	got := make([]requestObservation, 0, 2)
	for len(got) < 2 {
		select {
		case observation := <-observations:
			got = append(got, observation)
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for request observations")
		}
	}
	for _, observation := range got {
		if observation.protocol != "HTTP/1.1" {
			t.Fatalf("request protocol = %q, want HTTP/1.1", observation.protocol)
		}
	}
	if got[0].remoteAddr == got[1].remoteAddr {
		t.Fatalf("short-connection mode reused socket %q", got[0].remoteAddr)
	}
}

func TestAntigravityHTTP11TransportReusesSocketWhenPoolEnabled(t *testing.T) {
	enabled := true
	cfg := &config.Config{
		Antigravity: config.AntigravityConfig{
			ConnectionPool: config.AntigravityConnectionPoolConfig{
				Enabled: &enabled,
			},
		},
	}
	base := http.DefaultTransport.(*http.Transport).Clone()
	base.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} // Test server uses an ephemeral certificate.
	transport := cloneTransportWithHTTP11(base, cfg)
	defer transport.CloseIdleConnections()

	remoteAddresses := make(chan string, 2)
	server := httptest.NewUnstartedServer(
		http.HandlerFunc(
			func(w http.ResponseWriter, r *http.Request) {
				remoteAddresses <- r.RemoteAddr
				_, _ = io.WriteString(w, "ok")
			},
		),
	)
	server.StartTLS()
	defer server.Close()

	client := &http.Client{Transport: transport}
	for requestIndex := range 2 {
		response, err := client.Get(server.URL)
		if err != nil {
			t.Fatalf("pooled request %d: %v", requestIndex, err)
		}
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
	}
	first := <-remoteAddresses
	second := <-remoteAddresses
	if first != second {
		t.Fatalf("pooled transport did not reuse socket: %q then %q", first, second)
	}
}

func TestResolveAntigravityPoolSettings(t *testing.T) {
	enabled := true
	disabled := false
	zero := 0
	negative := -1
	overLimit := 101
	tests := []struct {
		name        string
		cfg         *config.Config
		shortMode   bool
		timeout     time.Duration
		maxIdleHost int
	}{
		{name: "nil config", shortMode: true, maxIdleHost: -1},
		{
			name: "disabled",
			cfg: &config.Config{
				Antigravity: config.AntigravityConfig{
					ConnectionPool: config.AntigravityConnectionPoolConfig{Enabled: &disabled},
				},
			},
			shortMode:   true,
			maxIdleHost: -1,
		},
		{
			name: "defaults",
			cfg: &config.Config{
				Antigravity: config.AntigravityConfig{
					ConnectionPool: config.AntigravityConnectionPoolConfig{Enabled: &enabled},
				},
			},
			timeout:     antigravityDefaultIdleConnTimeout,
			maxIdleHost: antigravityDefaultMaxIdleConnsPerHost,
		},
		{
			name: "explicit zero keeps Go default",
			cfg: &config.Config{
				Antigravity: config.AntigravityConfig{
					ConnectionPool: config.AntigravityConnectionPoolConfig{
						Enabled: &enabled, MaxIdleConnsPerHost: &zero,
					},
				},
			},
			timeout: antigravityDefaultIdleConnTimeout,
		},
		{
			name: "invalid timeout uses default",
			cfg: &config.Config{
				Antigravity: config.AntigravityConfig{
					ConnectionPool: config.AntigravityConnectionPoolConfig{
						Enabled: &enabled, IdleConnTimeout: "invalid",
					},
				},
			},
			timeout:     antigravityDefaultIdleConnTimeout,
			maxIdleHost: antigravityDefaultMaxIdleConnsPerHost,
		},
		{
			name: "non-positive timeout returns short mode",
			cfg: &config.Config{
				Antigravity: config.AntigravityConfig{
					ConnectionPool: config.AntigravityConnectionPoolConfig{
						Enabled: &enabled, IdleConnTimeout: "0s",
					},
				},
			},
			shortMode:   true,
			maxIdleHost: -1,
		},
		{
			name: "negative idle count returns short mode",
			cfg: &config.Config{
				Antigravity: config.AntigravityConfig{
					ConnectionPool: config.AntigravityConnectionPoolConfig{
						Enabled: &enabled, MaxIdleConnsPerHost: &negative,
					},
				},
			},
			shortMode:   true,
			maxIdleHost: -1,
		},
		{
			name: "limits are capped",
			cfg: &config.Config{
				Antigravity: config.AntigravityConfig{
					ConnectionPool: config.AntigravityConnectionPoolConfig{
						Enabled: &enabled, IdleConnTimeout: "5m", MaxIdleConnsPerHost: &overLimit,
					},
				},
			},
			timeout:     antigravityMaxAllowedIdleConnTimeout,
			maxIdleHost: antigravityMaxAllowedIdleConnsPerHost,
		},
	}
	for _, test := range tests {
		t.Run(
			test.name, func(t *testing.T) {
				settings := resolveAntigravityPoolSettings(test.cfg)
				if settings.shortMode != test.shortMode || settings.idleConnTimeout != test.timeout ||
					settings.maxIdleConnsPerHost != test.maxIdleHost {
					t.Fatalf(
						"settings = %#v, want short=%t timeout=%s max=%d", settings, test.shortMode, test.timeout,
						test.maxIdleHost,
					)
				}
			},
		)
	}
}

func TestApplyAntigravityPoolLimitsHonorsBaseTransport(t *testing.T) {
	enabled := true
	maxIdle := 8
	cfg := &config.Config{
		Antigravity: config.AntigravityConfig{
			ConnectionPool: config.AntigravityConnectionPoolConfig{
				Enabled: &enabled, MaxIdleConnsPerHost: &maxIdle,
			},
		},
	}
	transport := &http.Transport{MaxIdleConns: 2, IdleConnTimeout: 90 * time.Second}
	applyAntigravityPoolLimits(transport, cfg)
	if transport.MaxIdleConnsPerHost != maxIdle || transport.MaxIdleConns != maxIdle ||
		transport.IdleConnTimeout != antigravityDefaultIdleConnTimeout {
		t.Fatalf("pooled transport = %#v", transport)
	}

	disabledBase := &http.Transport{MaxIdleConnsPerHost: -1, IdleConnTimeout: time.Minute}
	applyAntigravityPoolLimits(disabledBase, cfg)
	if disabledBase.MaxIdleConnsPerHost != -1 || disabledBase.IdleConnTimeout != time.Minute {
		t.Fatalf("explicitly disabled base transport changed: %#v", disabledBase)
	}
}

func TestAntigravitySmallExplicitPoolLimitsDoNotReuseImplicitPool(t *testing.T) {
	resetAntigravityTransportTestCache(t)
	const baseMaxIdle = 8
	base := &http.Transport{MaxIdleConnsPerHost: baseMaxIdle, IdleConnTimeout: time.Minute}
	implicitCfg := &config.Config{}
	implicitCfg.Antigravity.ConnectionPool.Enabled = new(true)
	configuredCfg := &config.Config{}
	configuredCfg.Antigravity.ConnectionPool.Enabled = new(true)
	configuredCfg.Antigravity.ConnectionPool.MaxIdleConnsPerHost = new(antigravityDefaultMaxIdleConnsPerHost)
	configuredCfg.Antigravity.ConnectionPool.IdleConnTimeout = antigravityDefaultIdleConnTimeout.String()

	auth := &cliproxyauth.Auth{ID: "fixture-pool-settings"}
	implicit := antigravityHTTP11Transport(auth, base, implicitCfg).(*helps.CachedTransport)
	explicit := antigravityHTTP11Transport(auth, base, configuredCfg).(*helps.CachedTransport)
	if implicit == explicit || implicit.MaxIdleConnsPerHost != baseMaxIdle || implicit.IdleConnTimeout != time.Minute {
		t.Fatal("implicit pool settings did not preserve the existing base")
	}
	if explicit.MaxIdleConnsPerHost != antigravityDefaultMaxIdleConnsPerHost ||
		explicit.IdleConnTimeout != antigravityDefaultIdleConnTimeout {
		t.Fatalf(
			"explicit pool limits were not applied: max=%d timeout=%s",
			explicit.MaxIdleConnsPerHost,
			explicit.IdleConnTimeout,
		)
	}
}

func TestAntigravityHTTPRequestRestrictsRedirectsWithoutMutatingCaller(t *testing.T) {
	const destination = "https://upstream-fixture.test/v1/operation"
	for _, test := range []struct {
		name, location string
		allowed        bool
	}{
		{name: "same origin", location: "https://upstream-fixture.test:443/final", allowed: true},
		{name: "other host", location: "https://other-fixture.test/final"},
		{name: "other port", location: "https://upstream-fixture.test:8443/final"},
		{name: "other scheme", location: "http://upstream-fixture.test/final"},
	} {
		t.Run(
			test.name, func(t *testing.T) {
				calls := 0
				ctx := util.WithRoundTripper(
					t.Context(), antigravityRoundTripFunc(
						func(req *http.Request) (*http.Response, error) {
							calls++
							if req.Header.Get("Authorization") != "Bearer test-token" ||
								req.Header.Get("X-Caller-Only") != "" ||
								req.Header.Get("Content-Type") != "application/json" {
								t.Fatal("unexpected upstream headers")
							}
							resp := &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody, Request: req}
							if calls == 1 {
								resp.StatusCode = http.StatusTemporaryRedirect
								resp.Header = http.Header{"Location": {test.location}}
							} else if req.URL.String() != test.location {
								t.Fatalf("unexpected redirect location: %s", req.URL)
							}
							return resp, nil
						},
					),
				)
				req, err := http.NewRequestWithContext(ctx, http.MethodGet, destination, nil)
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("X-Caller-Only", "fixture-header")
				req.Header.Set("Content-Type", "application/json")
				response, err := NewAntigravityExecutor(&config.Config{}).HttpRequest(
					ctx, antigravityCountTokensAuth(destination, t.Name()), req,
				)
				if test.allowed {
					if err != nil || response == nil || calls != 2 || response.StatusCode != http.StatusNoContent {
						t.Fatalf("same-origin redirect: response=%v, error=%v, calls=%d", response, err, calls)
					}
					_ = response.Body.Close()
				} else if err == nil || response != nil || calls != 1 {
					t.Fatalf("cross-origin redirect: response=%v, error=%v, calls=%d", response, err, calls)
				}
				if req.Header.Get("Authorization") != "" || req.Header.Get("X-Caller-Only") != "fixture-header" {
					t.Fatal("caller request headers changed")
				}
			},
		)
	}
}

func TestNewAntigravityHTTPClientHandlesTypedNilAndPreservesForeignTransport(t *testing.T) {
	resetAntigravityTransportTestCache(t)

	var typedNil *http.Transport
	typedNilContext := util.WithRoundTripper(context.Background(), typedNil)
	client := newAntigravityHTTPClient(
		typedNilContext, &config.Config{}, &cliproxyauth.Auth{ID: "typed-nil"}, time.Second,
	)
	transport, ok := client.Transport.(*helps.CachedTransport)
	if !ok || transport == nil {
		t.Fatalf("typed-nil context transport resolved to %T, want non-nil cached transport", client.Transport)
	}
	if transport.Transport == antigravityBaseTransport {
		t.Fatal("typed-nil context reused mutable base transport directly")
	}

	foreign := antigravityForeignRoundTripper{}
	foreignContext := util.WithRoundTripper(context.Background(), foreign)
	foreignClient := newAntigravityHTTPClient(
		foreignContext, &config.Config{}, &cliproxyauth.Auth{ID: "foreign"}, time.Second,
	)
	if _, ok := foreignClient.Transport.(antigravityForeignRoundTripper); !ok {
		t.Fatalf("foreign RoundTripper replaced with %T", foreignClient.Transport)
	}
}

func TestAntigravityGeneration429ClosesOnlyCredentialTransports(t *testing.T) {
	resetAntigravityTransportTestCache(t)

	firstAuth := antigravityCountTokensAuth("https://antigravity.test", "generation-429-first")
	secondAuth := antigravityCountTokensAuth("", "generation-429-second")
	firstBase := http.DefaultTransport.(*http.Transport).Clone()
	secondBase := http.DefaultTransport.(*http.Transport).Clone()
	firstTransport := antigravityHTTP11Transport(firstAuth, firstBase)
	_ = antigravityHTTP11Transport(firstAuth, secondBase)
	secondTransport := antigravityHTTP11Transport(secondAuth, firstBase)

	roundTripper := antigravityRoundTripFunc(
		func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusTooManyRequests,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"error":"rate limited"}`)),
				Request:    req,
			}, nil
		},
	)
	_, err := NewAntigravityExecutor(&config.Config{}).Execute(
		util.WithRoundTripper(context.Background(), roundTripper),
		firstAuth,
		cliproxyexecutor.Request{
			Model:   "gemini-2.5-flash",
			Payload: []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}}`),
		},
		cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatAntigravity},
	)
	if err == nil {
		t.Fatal("Execute returned nil error for 429")
	}
	if AntigravityTransportsLen() != 1 {
		t.Fatalf("transport cache length = %d, want only second credential", AntigravityTransportsLen())
	}
	if rebuilt := antigravityHTTP11Transport(firstAuth, firstBase); rebuilt == firstTransport {
		t.Fatal("429 retained the matching credential transport")
	}
	if reused := antigravityHTTP11Transport(secondAuth, firstBase); reused != secondTransport {
		t.Fatal("429 removed another credential's transport")
	}
}

func TestAntigravityTransportSeparatesReplacedCredentialBehindSameID(t *testing.T) {
	for _, tc := range []struct{ name, proxy string }{{"default", ""}, {"proxy", "http://proxy.invalid:3128"}} {
		t.Run(
			tc.name, func(t *testing.T) {
				resetAntigravityTransportTestCache(t)
				old := &cliproxyauth.Auth{
					ID: "same-id", ProxyURL: tc.proxy, Generation: 1,
					Metadata: map[string]any{"refresh_token": "first-fixture", "access_token": "old-fixture"},
				}
				rotated := old.Clone()
				rotated.Generation = 2
				rotated.Metadata["access_token"] = "rotated-fixture"
				replacement := rotated.Clone()
				replacement.Generation = 3
				replacement.Metadata["refresh_token"] = "replacement-fixture"
				transport := func(credential *cliproxyauth.Auth) http.RoundTripper {
					return newAntigravityHTTPClient(t.Context(), &config.Config{}, credential, time.Second).Transport
				}
				first := transport(old)
				if next := transport(rotated); next != first {
					t.Fatal("access token rotation discarded the same authorization's transport")
				}
				current := transport(replacement)
				if current == first || AntigravityTransportsLen() != 2 {
					t.Fatal("replacement reused the previous authorization's transport")
				}
				CloseAntigravityAuthIdleTransports(old)
				if AntigravityTransportsLen() != 1 || transport(replacement) != current {
					t.Fatal("cleanup of the previous authorization retired the replacement's pool")
				}
			},
		)
	}
}

func TestCloseAntigravityAuthIdleTransportsIsCredentialScoped(t *testing.T) {
	resetAntigravityTransportTestCache(t)

	firstAuth := &cliproxyauth.Auth{ID: "credential-a"}
	secondAuth := &cliproxyauth.Auth{ID: "credential-b"}
	baseA := http.DefaultTransport.(*http.Transport).Clone()
	baseB := http.DefaultTransport.(*http.Transport).Clone()

	firstA := antigravityHTTP11Transport(firstAuth, baseA)
	firstB := antigravityHTTP11Transport(firstAuth, baseB)
	second := antigravityHTTP11Transport(secondAuth, baseA)
	if AntigravityTransportsLen() != 3 {
		t.Fatalf("transport cache length = %d, want 3", AntigravityTransportsLen())
	}

	CloseAntigravityAuthIdleTransports(firstAuth)
	if AntigravityTransportsLen() != 1 {
		t.Fatalf("transport cache length after credential cleanup = %d, want 1", AntigravityTransportsLen())
	}
	if reused := antigravityHTTP11Transport(secondAuth, baseA); reused != second {
		t.Fatal("credential cleanup removed another credential's transport")
	}
	if rebuilt := antigravityHTTP11Transport(firstAuth, baseA); rebuilt == firstA {
		t.Fatal("credential cleanup retained first matching transport")
	}
	if rebuilt := antigravityHTTP11Transport(firstAuth, baseB); rebuilt == firstB {
		t.Fatal("credential cleanup retained second matching transport")
	}
}
