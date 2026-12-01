package executor

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor/helps"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/httptransport"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/proxyutil"
	log "github.com/sirupsen/logrus"
)

// newProxyAwareHTTPClient creates an HTTP client with proper proxy configuration priority:
// 1. Use the execution-scoped proxy override when present
// 2. Use auth.ProxyURL, then cfg.ProxyURL
// 3. Use RoundTripper from context when no proxy is configured
//
// Parameters:
//   - ctx: The context containing optional RoundTripper
//   - cfg: The application configuration
//   - auth: The authentication information
//   - timeout: The client timeout (0 means no timeout)
//
// Returns:
//   - *http.Client: An HTTP client with configured proxy or transport
func newProxyAwareHTTPClient(
	ctx context.Context,
	cfg *config.Config,
	auth *cliproxyauth.Auth,
	timeout time.Duration,
) *http.Client {
	return NewProxyAwareHTTPClient(ctx, cfg, auth, timeout)
}

func newOriginBoundHTTPClient(ctx context.Context, cfg *config.Config, auth *cliproxyauth.Auth) *http.Client {
	client := newProxyAwareHTTPClient(ctx, cfg, auth, 0)
	client.CheckRedirect = checkUpstreamRedirect
	return client
}

func checkUpstreamRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 upstream redirects")
	}
	if !sameHTTPOrigin(req.URL, via[0].URL) {
		return errors.New("upstream redirected outside the configured origin; use its final Base URL")
	}
	return nil
}

func sameHTTPOrigin(left, right *url.URL) bool {
	return left != nil && right != nil && strings.EqualFold(left.Scheme, right.Scheme) &&
		strings.EqualFold(left.Hostname(), right.Hostname()) && effectiveHTTPPort(left) == effectiveHTTPPort(right)
}

func effectiveHTTPPort(value *url.URL) string {
	if port := value.Port(); port != "" {
		return port
	}
	switch strings.ToLower(value.Scheme) {
	case "http":
		return "80"
	case "https":
		return "443"
	default:
		return ""
	}
}

type proxyErrorTransport struct {
	err error
}

func (t proxyErrorTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, t.err
}

func NewProxyAwareHTTPClient(
	ctx context.Context,
	cfg *config.Config,
	auth *cliproxyauth.Auth,
	timeout time.Duration,
) *http.Client {
	httpClient := &http.Client{}
	if timeout > 0 {
		httpClient.Timeout = timeout
	}

	base, _ := http.DefaultTransport.(*http.Transport)
	httpClient.Transport = proxyAwareHTTPTransport(ctx, cfg, auth, base)
	if handshakeTimeout := cfg.TLSHandshakeTimeout(); httpClient.Transport == nil && base != nil &&
		handshakeTimeout > 0 {
		transport, err := standardTLSTransports.Get(
			standardTLSTransportKey{base: base, timeout: handshakeTimeout},
			func() (*http.Transport, error) { return withTLSHandshakeTimeout(base.Clone(), handshakeTimeout), nil },
		)
		if err != nil {
			httpClient.Transport = proxyErrorTransport{err: err}
		} else {
			httpClient.Transport = transport
		}
	}
	return httptransport.Decorate(ctx, httpClient)
}

type standardTLSTransportKey struct {
	base    *http.Transport
	timeout time.Duration
}

var standardTLSTransports = helps.NewTransportCache[standardTLSTransportKey](helps.DefaultTransportCacheCapacity)

func proxyAwareHTTPTransport(
	ctx context.Context, cfg *config.Config, auth *cliproxyauth.Auth, base *http.Transport,
) http.RoundTripper {
	proxyURL := effectiveProxyURL(ctx, cfg, auth)
	handshakeTimeout := cfg.TLSHandshakeTimeout()
	if proxyURL != "" {
		transport := credentialHTTPTransport(
			cfg, auth, proxyURL, "standard", base,
			func() (*http.Transport, error) {
				built, _, err := proxyutil.BuildHTTPTransportWithTLSHandshakeTimeout(proxyURL, handshakeTimeout)
				return built, err
			},
		)
		if transport == nil {
			return buildProxyTransport(proxyURL, handshakeTimeout)
		}
		return transport
	}
	if rt, ok := util.RoundTripperValue(ctx).(http.RoundTripper); ok && rt != nil {
		return rt
	}
	if base == nil {
		return nil
	}
	return credentialHTTPTransport(
		cfg, auth, "", "standard", base,
		func() (*http.Transport, error) { return withTLSHandshakeTimeout(base.Clone(), handshakeTimeout), nil },
	)
}

func withTLSHandshakeTimeout(transport *http.Transport, timeout time.Duration) *http.Transport {
	if timeout > 0 {
		transport.TLSHandshakeTimeout = timeout
	}
	return transport
}

func credentialHTTPTransport(
	cfg *config.Config, auth *cliproxyauth.Auth, proxyURL, wire string, base *http.Transport,
	build func() (*http.Transport, error),
) http.RoundTripper {
	transport, err := helps.CredentialPoolTransport(cfg, auth, proxyURL, wire, base, build)
	if err != nil {
		return proxyErrorTransport{err: err}
	}
	return transport
}

type devinTransportKey struct {
	proxyURL      string
	baseTransport *http.Transport
	tlsTimeout    time.Duration
}

var devinTransports = helps.NewTransportCache[devinTransportKey](helps.DefaultTransportCacheCapacity)

// newDevinHTTPClient preserves Connect-RPC framing by disabling automatic gzip
// while reusing a bounded transport pool across Devin requests.
func newDevinHTTPClient(
	ctx context.Context,
	cfg *config.Config,
	auth *cliproxyauth.Auth,
	timeout time.Duration,
) *http.Client {
	proxyURL := effectiveProxyURL(ctx, cfg, auth)
	if ctx != nil && proxyURL == "" {
		if roundTripper, ok := util.RoundTripperValue(ctx).(http.RoundTripper); ok && roundTripper != nil {
			if transport, isTransport := roundTripper.(*http.Transport); isTransport {
				key := devinTransportKey{baseTransport: transport}
				cloned, err := devinTransports.Get(
					key, func() (*http.Transport, error) {
						copyTransport := transport.Clone()
						copyTransport.DisableCompression = true
						return copyTransport, nil
					},
				)
				if err == nil {
					return httptransport.Decorate(ctx, &http.Client{Transport: cloned, Timeout: timeout})
				}
			}
			return httptransport.Decorate(
				ctx, &http.Client{
					Transport: devinNoGzipRoundTripper{base: roundTripper},
					Timeout:   timeout,
				},
			)
		}
	}

	key := devinTransportKey{proxyURL: proxyURL, tlsTimeout: cfg.TLSHandshakeTimeout()}
	transport, err := devinTransports.Get(
		key, func() (*http.Transport, error) {
			if proxyURL != "" {
				if errValidate := proxyutil.ValidateProxyURL(proxyURL); errValidate != nil {
					return nil, errValidate
				}
				built, _, errBuild := proxyutil.BuildHTTPTransportWithTLSHandshakeTimeout(proxyURL, key.tlsTimeout)
				if errBuild != nil {
					return nil, errBuild
				}
				built.DisableCompression = true
				return built, nil
			}
			var built http.Transport
			transport := &built
			if defaultTransport, ok := http.DefaultTransport.(*http.Transport); ok && defaultTransport != nil {
				transport = defaultTransport.Clone()
			}
			transport.DisableCompression = true
			return withTLSHandshakeTimeout(transport, key.tlsTimeout), nil
		},
	)
	client := &http.Client{Timeout: timeout}
	if err != nil {
		client.Transport = proxyErrorTransport{err: err}
	} else {
		client.Transport = transport
	}
	return httptransport.Decorate(ctx, client)
}

type devinNoGzipRoundTripper struct {
	base http.RoundTripper
}

func (r devinNoGzipRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Header.Get("Accept-Encoding") == "" {
		req = req.Clone(req.Context())
		if req.Header == nil {
			req.Header = make(http.Header)
		}
		req.Header.Set("Accept-Encoding", "identity")
	}
	return r.base.RoundTrip(req)
}

func effectiveProxyURL(ctx context.Context, cfg *config.Config, auth *cliproxyauth.Auth) string {
	if override := cliproxyexecutor.RequestProxyURL(ctx); override != "" {
		return override
	}
	if auth != nil && strings.TrimSpace(auth.ProxyURL) != "" {
		return strings.TrimSpace(auth.ProxyURL)
	}
	if cfg != nil {
		return strings.TrimSpace(cfg.ProxyURL)
	}
	return ""
}

// buildProxyTransport creates an HTTP transport configured for the given proxy URL.
// It supports SOCKS5, HTTP, and HTTPS proxy protocols.
//
// Parameters:
//   - proxyURL: The proxy URL string (e.g., "socks5://user:pass@host:port", "http://host:port")
//   - tlsTimeout: An optional timeout for each TLS handshake
//
// Returns:
//   - http.RoundTripper: A configured transport, or a rejecting transport if the proxy URL is invalid
func buildProxyTransport(proxyURL string, tlsTimeout time.Duration) http.RoundTripper {
	if errValidate := proxyutil.ValidateProxyURL(proxyURL); errValidate != nil {
		log.Errorf("proxy URL rejected: %v", errValidate)
		return proxyErrorTransport{err: errValidate}
	}
	transport, _, errBuild := proxyutil.BuildHTTPTransportWithTLSHandshakeTimeout(proxyURL, tlsTimeout)
	if errBuild != nil {
		log.Errorf("build proxy transport failed: %v", errBuild)
		return proxyErrorTransport{err: errBuild}
	}
	return transport
}
