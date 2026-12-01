package executor

import (
	"bufio"
	"context"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor/helps"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/proxyutil"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
)

func tlsTimeoutConfig(seconds int64) *config.Config {
	return &config.Config{TLSHandshakeTimeoutSeconds: seconds}
}

func stallTLSFixture(t *testing.T, tunnel string, connectDelay time.Duration) (string, <-chan struct{}, <-chan error) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	hello := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- func() error {
			conn, err := listener.Accept()
			if err != nil {
				return err
			}
			defer func() { _ = conn.Close() }()
			stop := context.AfterFunc(t.Context(), func() { _ = conn.Close() })
			defer stop()
			if err := conn.SetDeadline(time.Now().Add(6 * time.Second)); err != nil {
				return err
			}
			reader := bufio.NewReader(conn)
			switch tunnel {
			case "http":
				req, err := http.ReadRequest(reader)
				if err != nil {
					return err
				}
				if req.Method != http.MethodConnect ||
					req.Header.Get("Proxy-Authorization") != "Basic ZGVtbzpmaXh0dXJl" {
					return fmt.Errorf("unexpected CONNECT or missing fixture proxy auth: %s", req.Method)
				}
				if connectDelay > 0 {
					select {
					case <-time.After(connectDelay):
					case <-t.Context().Done():
						return t.Context().Err()
					}
				}
				if _, err := io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
					return err
				}
			case "socks5h":
				var greeting [3]byte
				if _, err := io.ReadFull(reader, greeting[:]); err != nil || greeting != [3]byte{5, 1, 0} {
					return fmt.Errorf("unexpected SOCKS greeting: %v (%v)", greeting, err)
				}
				if _, err := conn.Write([]byte{5, 0}); err != nil {
					return err
				}
				var connect [10]byte
				if _, err := io.ReadFull(reader, connect[:]); err != nil || connect != [10]byte{
					5, 1, 0, 1, 127, 0, 0, 1, 1, 187,
				} {
					return fmt.Errorf("unexpected SOCKS destination: %v (%v)", connect, err)
				}
				if _, err := conn.Write([]byte{5, 0, 0, 1, 127, 0, 0, 1, 0, 0}); err != nil {
					return err
				}
			}

			var header [5]byte
			if _, err := io.ReadFull(reader, header[:]); err != nil || header[0] != 22 {
				return fmt.Errorf("expected a TLS handshake record: %v (%v)", header, err)
			}
			if _, err := io.CopyN(io.Discard, reader, int64(binary.BigEndian.Uint16(header[3:]))); err != nil {
				return err
			}
			close(hello)
			if next, err := reader.ReadByte(); !errors.Is(err, io.EOF) {
				return fmt.Errorf("expected connection close after ClientHello, got %d (%v)", next, err)
			}
			return nil
		}()
	}()
	return listener.Addr().String(), hello, done
}

func TestUpstreamTLSHandshakeTimeoutStopsAtNewHandshake(t *testing.T) {
	for _, test := range []struct {
		name, proxy, target string
		make                func(context.Context, *config.Config, *cliproxyauth.Auth, time.Duration) *http.Client
		chrome, typed       bool
	}{
		{name: "standard", make: NewProxyAwareHTTPClient},
		{name: "HTTP CONNECT", proxy: "http", make: NewProxyAwareHTTPClient},
		{name: "SOCKS tunnel", proxy: "socks5h", make: NewProxyAwareHTTPClient},
		{name: "HTTPS proxy TLS", proxy: "https", make: NewProxyAwareHTTPClient},
		{name: "Antigravity", make: newAntigravityHTTPClient},
		{name: "Antigravity HTTPS proxy TLS", proxy: "https", make: newAntigravityHTTPClient},
		{name: "Devin", make: newDevinHTTPClient},
		{name: "protected fallback", make: newProtectedUtlsHTTPClient},
		{
			name: "Anthropic TLS", proxy: "http", target: "https://api.anthropic.com/v1/messages",
			make: newProtectedUtlsHTTPClient, typed: true,
		},
		{
			name: "Anthropic HTTPS proxy TLS", proxy: "https", target: "https://api.anthropic.com/v1/messages",
			make: newProtectedUtlsHTTPClient, typed: true,
		},
		{
			name: "Chrome TLS", proxy: "http", target: "https://8.8.8.8/responses", make: newProtectedUtlsHTTPClient,
			chrome: true,
		},
	} {
		t.Run(
			test.name, func(t *testing.T) {
				t.Parallel()
				var connectDelay time.Duration
				if test.proxy == "http" {
					connectDelay = 1100 * time.Millisecond
				}
				addr, hello, done := stallTLSFixture(t, test.proxy, connectDelay)
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				cfg := tlsTimeoutConfig(1)
				target := test.target
				if target == "" {
					target = "https://" + addr + "/fixture"
				}
				if test.proxy != "" {
					proxyURL := &url.URL{Scheme: test.proxy, Host: addr}
					if test.proxy == "http" {
						proxyURL.User = url.UserPassword("demo", "fixture")
					}
					cfg.ProxyURL = proxyURL.String()
					if test.target == "" {
						target = "https://127.0.0.1/fixture"
					}
				}
				client := test.make(ctx, cfg, nil, 0)
				if test.chrome {
					// Exercise the same factory-selected transport with a literal address to keep DNS offline.
					client.Transport = client.Transport.(*claudeFallbackRoundTripper).chrome
				}
				t.Cleanup(client.CloseIdleConnections)
				req, err := http.NewRequestWithContext(
					ctx, http.MethodPost, target, strings.NewReader("must not be sent"),
				)
				if err != nil {
					t.Fatal(err)
				}
				resp, err := client.Do(req)
				if resp != nil {
					_ = resp.Body.Close()
				}
				var netErr net.Error
				if resp != nil || ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded) ||
					(!errors.Is(err, proxyutil.TLSHandshakeTimeoutError{}) && (!errors.As(
						err, &netErr,
					) || !netErr.Timeout())) {
					t.Fatalf(
						"configured TLS limit did not end the handshake: response=%v error=%v parent=%v", resp, err,
						ctx.Err(),
					)
				}
				if test.typed {
					dispositionErr, ok := errors.AsType[cliproxyexecutor.ExecutionDispositionError](err)
					if !ok {
						t.Fatalf("handshake failure returned no execution disposition: %v", err)
					}
					disposition := dispositionErr.ExecutionDisposition()
					if disposition.DispatchPhase != cliproxyexecutor.DispatchPhaseNotSent ||
						disposition.RetryDirective != cliproxyexecutor.RetryDirectiveNextAuth ||
						disposition.EffectScope != cliproxyexecutor.StateEffectScopeRequest {
						t.Fatalf("handshake failure lost pre-send evidence: %v", err)
					}
				}
				select {
				case <-hello:
				default:
					t.Fatal("fixture did not receive a ClientHello")
				}
				if err := <-done; err != nil {
					t.Fatal(err)
				}
			},
		)
	}
}

func TestUpstreamTLSHandshakeTimeoutPreservesCallerDeadline(t *testing.T) {
	addr, hello, done := stallTLSFixture(t, "http", 0)
	cfg := tlsTimeoutConfig(3)
	cfg.ProxyURL = (&url.URL{Scheme: "http", User: url.UserPassword("demo", "fixture"), Host: addr}).String()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.anthropic.com/v1/messages", nil)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err = newProtectedUtlsHTTPClient(ctx, cfg, nil, 0).Do(req)
	if !errors.Is(err, context.DeadlineExceeded) || errors.Is(
		err, proxyutil.TLSHandshakeTimeoutError{},
	) || time.Since(start) >= 2*time.Second {
		t.Fatalf("parent deadline was replaced or delayed: %v (%s)", err, time.Since(start))
	}
	if _, typed := errors.AsType[cliproxyexecutor.ExecutionDispositionError](err); typed {
		t.Fatalf("caller deadline marked as safe for replay: %v", err)
	}
	select {
	case <-hello:
	default:
		t.Fatal("caller deadline fixture did not enter TLS")
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestUpstreamTLSHandshakeTimeoutChangesCredentialOnlyForOwnedDeadline(t *testing.T) {
	const model = "claude-opus-5-5"
	for _, callerExpires := range []bool{false, true} {
		t.Run(
			fmt.Sprint(callerExpires), func(t *testing.T) {
				addr, hello, done := stallTLSFixture(t, "http", 0)
				seconds, deadline := int64(1), 5*time.Second
				if callerExpires {
					seconds, deadline = 2, time.Second
				}
				ctx, cancel := context.WithTimeout(t.Context(), deadline)
				defer cancel()
				cfg := tlsTimeoutConfig(seconds)
				manager := cliproxyauth.NewManager(nil, &cliproxyauth.FillFirstSelector{}, nil)
				manager.SetHomeClientProvider(func() cliproxyauth.HomeClient { return nil })
				manager.SetConfig(cfg)
				manager.SetRetryConfig(0, 0, 2)
				manager.RegisterExecutor(NewClaudeExecutor(cfg))
				reg := registry.GetGlobalRegistry()
				firstID := t.Name() + "-a"
				for _, id := range []string{firstID, t.Name() + "-b"} {
					auth := &cliproxyauth.Auth{
						ID: id, Provider: "claude", Status: cliproxyauth.StatusActive,
						Attributes: map[string]string{
							"api_key": "fixture-key", "base_url": "https://api.anthropic.com",
						},
					}
					if id == firstID {
						auth.ProxyURL = (&url.URL{
							Scheme: "http",
							User:   url.UserPassword("demo", "fixture"),
							Host:   addr,
						}).String()
						auth.Attributes["priority"] = "100"
					}
					if _, err := manager.Register(cliproxyauth.WithSkipPersist(ctx), auth); err != nil {
						t.Fatal(err)
					}
					reg.RegisterClient(id, "claude", []*registry.ModelInfo{{ID: model}})
					t.Cleanup(func() { reg.UnregisterClient(id) })
					manager.RefreshSchedulerEntry(id)
				}
				calls := 0
				manager.SetRoundTripperProvider(
					proxyTestRoundTripper(
						func(req *http.Request) (*http.Response, error) {
							calls++
							const body = `{"id":"msg_fixture","model":"` +
								model + `","type":"message","role":"assistant",` +
								(`"content":[{"type":"text","text":"fixture second credential"}],` +
									`"stop_reason":"end_turn",`) +
								`"usage":{"input_tokens":1,"output_tokens":1}}`
							return &http.Response{
								StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}},
								Body: io.NopCloser(strings.NewReader(body)), Request: req,
							}, nil
						},
					),
				)
				var observedPreSend bool
				result, err := manager.Execute(
					ctx, []string{"claude"}, cliproxyexecutor.Request{
						Model: model,
						Payload: []byte(
							`{"model":"` +
								model + `","max_tokens":64,"messages":[{"role":"user","content":"fixture"}]}`,
						),
					}, cliproxyexecutor.Options{
						SourceFormat: sdktranslator.FormatClaude,
						Metadata: map[string]any{
							cliproxyexecutor.RouteTraceCallbackMetadataKey: func(
								event cliproxyexecutor.RouteTraceEvent,
							) {
								if event.Action == "attempt.failed" &&
									event.DispatchPhase == cliproxyexecutor.DispatchPhaseNotSent {
									observedPreSend = true
								}
							},
						},
					},
				)
				if callerExpires {
					if !errors.Is(err, context.DeadlineExceeded) || calls != 0 || observedPreSend {
						t.Fatalf(
							"caller deadline: error=%v second credential calls=%d pre-send=%t", err, calls,
							observedPreSend,
						)
					}
				} else if err != nil || calls != 1 || !observedPreSend || !strings.Contains(
					string(result.Payload), "fixture second credential",
				) {
					t.Fatalf(
						"configured deadline: error=%v second credential calls=%d pre-send=%t", err, calls,
						observedPreSend,
					)
				}
				first, _ := manager.GetByID(firstID)
				if state := first.ModelStates[model]; first.Unavailable || (state != nil && state.Unavailable) {
					t.Fatal("local handshake failure applied a credential or model cooldown")
				}
				select {
				case <-hello:
				default:
					t.Fatal("first credential did not reach the fixture TLS handshake")
				}
				if err := <-done; err != nil {
					t.Fatal(err)
				}
			},
		)
	}
}

func TestUpstreamTLSHandshakeTimeoutKeepsTrustVerification(t *testing.T) {
	server := httptest.NewTLSServer(
		http.HandlerFunc(
			func(http.ResponseWriter, *http.Request) {
				t.Error("untrusted TLS connection sent an HTTP request")
			},
		),
	)
	defer server.Close()
	client := NewProxyAwareHTTPClient(t.Context(), tlsTimeoutConfig(1), nil, 0)
	defer client.CloseIdleConnections()
	_, err := client.Get(server.URL)
	if _, untrusted := errors.AsType[x509.UnknownAuthorityError](err); !untrusted {
		t.Fatalf("untrusted TLS peer error = %v", err)
	}
}

func TestUpstreamTLSHandshakeTimeoutConfigReloadPreservesActiveStream(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()
	streamFinished := make(chan struct{})
	server := httptest.NewTLSServer(
		http.HandlerFunc(
			func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/stream" {
					w.WriteHeader(http.StatusNoContent)
					return
				}
				_, _ = io.WriteString(w, "initial\n")
				w.(http.Flusher).Flush()
				select {
				case <-streamFinished:
					_, _ = io.WriteString(w, "final\n")
				case <-r.Context().Done():
				case <-ctx.Done():
				}
			},
		),
	)
	defer server.Close()

	original := http.DefaultTransport
	http.DefaultTransport = server.Client().Transport
	defer func() { http.DefaultTransport = original }()
	auth := &cliproxyauth.Auth{
		ID: "fixture", Provider: "gemini", ProxyConnectionPool: &config.ProxyConnectionPoolConfig{},
		Attributes: map[string]string{
			cliproxyauth.AttributeAPIKey: "synthetic", cliproxyauth.AttributeSource: "config:gemini",
		},
	}
	var publisher helps.CredentialPoolPublisher
	defer publisher.Close()
	publish := func(seconds int64) *config.Config {
		cfg := tlsTimeoutConfig(seconds)
		publisher.Prepare(cfg, []*cliproxyauth.Auth{auth})
		publisher.Finish(cfg, true)
		return cfg
	}
	initial := publish(1)
	client := NewProxyAwareHTTPClient(ctx, initial, auth, 0)
	if got := NewProxyAwareHTTPClient(ctx, publish(1), auth, 0).Transport; got != client.Transport {
		t.Fatal("same timeout did not reuse the credential pool")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/stream", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	reader := bufio.NewReader(resp.Body)
	if line, err := reader.ReadString('\n'); err != nil || line != "initial\n" {
		t.Fatalf("read first stream item: %q %v", line, err)
	}

	reloaded := NewProxyAwareHTTPClient(ctx, publish(2), auth, 0)
	if reloaded.Transport == client.Transport ||
		reloaded.Transport.(*helps.CachedTransport).TLSHandshakeTimeout != 2*time.Second ||
		client.Transport.(*helps.CachedTransport).TLSHandshakeTimeout != time.Second {
		t.Fatal("new setting did not select an independent credential pool")
	}
	late := NewProxyAwareHTTPClient(ctx, initial, auth, 0).Transport
	if retired, ok := late.(*http.Transport); !ok || !retired.DisableKeepAlives ||
		retired.TLSHandshakeTimeout != time.Second {
		t.Fatal("a request with the old config reopened a retired pool or lost its limit")
	}
	select {
	case <-time.After(1100 * time.Millisecond):
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	close(streamFinished)
	if rest, err := io.ReadAll(reader); err != nil || string(rest) != "final\n" {
		t.Fatalf("stream was interrupted by TLS limit or pool reload: %q %v", rest, err)
	}
}

func TestUpstreamTLSHandshakeTimeoutProtectsReuseAndCustomTransports(t *testing.T) {
	for _, makeClient := range []func(context.Context, *config.Config, *cliproxyauth.Auth, time.Duration) *http.Client{
		NewProxyAwareHTTPClient, newAntigravityHTTPClient, newDevinHTTPClient,
	} {
		one := makeClient(t.Context(), tlsTimeoutConfig(1), nil, 0)
		two := makeClient(t.Context(), tlsTimeoutConfig(2), nil, 0)
		same := makeClient(t.Context(), tlsTimeoutConfig(1), nil, 0)
		if one.Transport == two.Transport || one.Transport != same.Transport {
			t.Fatal("built-in transport cache did not use the TLS setting")
		}
	}
	if cachedClaudeCodeRoundTripper("", time.Second) == cachedClaudeCodeRoundTripper("", 2*time.Second) ||
		cachedClaudeCodeRoundTripper("", time.Second) != cachedClaudeCodeRoundTripper("", time.Second) {
		t.Fatal("Claude Code transport did not preserve connection reuse per TLS configuration")
	}
	if transport := NewProxyAwareHTTPClient(t.Context(), tlsTimeoutConfig(0), nil, 0).Transport; transport != nil {
		t.Fatalf("zero timeout replaced the default transport: %T", transport)
	}
	if fallback := newProtectedUtlsHTTPClient(
		t.Context(), tlsTimeoutConfig(0), nil, 0,
	).Transport.(*claudeFallbackRoundTripper); fallback.trackTLS ||
		fallback.fallback.(*http.Transport).TLSHandshakeTimeout != 0 {
		t.Fatal("zero timeout changed built-in protected transport defaults")
	}

	custom := &http.Transport{TLSHandshakeTimeout: 77 * time.Second}
	ctx := util.WithRoundTripper(t.Context(), custom)
	for _, cfg := range []*config.Config{tlsTimeoutConfig(1), tlsTimeoutConfig(0)} {
		if got := NewProxyAwareHTTPClient(ctx, cfg, nil, 0).Transport; got != custom {
			t.Fatal("standard client replaced the caller-selected transport")
		}
		protected := newProtectedUtlsHTTPClient(ctx, cfg, nil, 0).Transport.(*claudeFallbackRoundTripper)
		if protected.trackTLS || protected.chrome != custom || protected.anthropic != custom ||
			protected.fallback != custom {
			t.Fatal("protected client reinterpreted the caller-selected transport")
		}
		for _, makeClient := range []func(
			context.Context,
			*config.Config,
			*cliproxyauth.Auth,
			time.Duration,
		) *http.Client{
			newAntigravityHTTPClient, newDevinHTTPClient,
		} {
			if got := makeClient(
				ctx, cfg, nil, 0,
			).Transport.(*helps.CachedTransport).TLSHandshakeTimeout; got != custom.TLSHandshakeTimeout {
				t.Fatalf("configured TLS limit overrode the caller's transport policy: %s", got)
			}
		}
		dialer, err := newProxyAwareWebsocketDialer(t.Context(), cfg, nil)
		if err != nil || dialer.HandshakeTimeout != codexResponsesWebsocketHandshakeTO ||
			dialer.NetDialTLSContext != nil {
			t.Fatalf("standard WebSocket handshake policy changed: %v", err)
		}
	}
}

func TestUpstreamTLSHandshakeTimeoutDoesNotMarkPossibleDeliveryNotSent(t *testing.T) {
	for _, test := range []string{"pooled connection", "redirect", "context joined"} {
		t.Run(
			test, func(t *testing.T) {
				rt := &claudeFallbackRoundTripper{
					trackTLS: true, fallback: proxyTestRoundTripper(
						func(req *http.Request) (*http.Response, error) {
							if test == "pooled connection" {
								httptrace.ContextClientTrace(req.Context()).GotConn(httptrace.GotConnInfo{Reused: true})
							}
							if test == "context joined" {
								return nil, errors.Join(proxyutil.TLSHandshakeTimeoutError{}, context.Canceled)
							}
							return nil, proxyutil.TLSHandshakeTimeoutError{}
						},
					),
				}
				req, err := http.NewRequestWithContext(
					t.Context(), http.MethodPost, "https://fixture.test/continued", nil,
				)
				if err != nil {
					t.Fatal(err)
				}
				if test == "redirect" {
					req.Response = &http.Response{StatusCode: http.StatusTemporaryRedirect}
				}
				_, err = rt.RoundTrip(req)
				if _, typed := errors.AsType[cliproxyexecutor.ExecutionDispositionError](err); typed {
					t.Fatalf("possibly delivered or canceled request was marked safe for redispatch: %v", err)
				}
			},
		)
	}
}
