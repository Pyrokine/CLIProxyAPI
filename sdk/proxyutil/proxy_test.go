package proxyutil

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestParse(t *testing.T) {
	t.Parallel()

	//goland:noinspection HttpUrlsUsage
	tests := []struct {
		name    string
		input   string
		want    Mode
		wantErr bool
	}{
		{name: "inherit", input: "", want: ModeInherit},
		{name: "direct", input: "direct", want: ModeDirect},
		{name: "none", input: "none", want: ModeDirect},
		{name: "http", input: "http://proxy.example.com:8080", want: ModeProxy},
		{name: "https", input: "https://proxy.example.com:8443", want: ModeProxy},
		{name: "socks5", input: "socks5://proxy.example.com:1080", want: ModeProxy},
		{name: "socks5h", input: "socks5h://proxy.example.com:1080", want: ModeProxy},
		{name: "invalid", input: "bad-value", want: ModeInvalid, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(
			tt.name, func(t *testing.T) {
				t.Parallel()

				setting, errParse := Parse(tt.input)
				if tt.wantErr && errParse == nil {
					t.Fatal("expected error, got nil")
				}
				if !tt.wantErr && errParse != nil {
					t.Fatalf("unexpected error: %v", errParse)
				}
				if setting.Mode != tt.want {
					t.Fatalf("mode = %d, want %d", setting.Mode, tt.want)
				}
			},
		)
	}
}

func TestValidateProxyURL(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		input   string
		wantErr bool
	}{
		{name: "direct", input: "direct"},
		{name: "public", input: "http://8.8.8.8:8080"},
		{name: "loopback", input: "http://127.0.0.1:8080"},
		{name: "private", input: "socks5://10.0.0.1:1080"},
		{name: "documentation", input: "http://203.0.113.1:8080"},
		{name: "unsupported", input: "file:///tmp/socket", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(
			tt.name, func(t *testing.T) {
				t.Parallel()
				errValidate := ValidateProxyURL(tt.input)
				if tt.wantErr && errValidate == nil {
					t.Fatal("expected validation error, got nil")
				}
				if !tt.wantErr && errValidate != nil {
					t.Fatalf("unexpected validation error: %v", errValidate)
				}
			},
		)
	}
}

func TestValidateHTTPURL(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		input   string
		wantErr bool
	}{
		{name: "public http", input: "http://8.8.8.8/v1"},
		{name: "public https", input: "https://example.com/v1"},
		{name: "loopback", input: "http://127.0.0.1:8080"},
		{name: "link local", input: "http://169.254.169.254/latest/meta-data/"},
		{name: "missing host", input: "https://", wantErr: true},
		{name: "unsupported scheme", input: "file:///tmp/socket", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(
			tt.name, func(t *testing.T) {
				t.Parallel()
				errValidate := ValidateHTTPURL(tt.input)
				if tt.wantErr && errValidate == nil {
					t.Fatal("expected validation error, got nil")
				}
				if !tt.wantErr && errValidate != nil {
					t.Fatalf("unexpected validation error: %v", errValidate)
				}
			},
		)
	}
}

func TestValidatePublicHTTPURL(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		input   string
		wantErr bool
	}{
		{name: "public http", input: "http://8.8.8.8/v1"},
		{name: "public https", input: "https://8.8.8.8/v1"},
		{name: "missing host", input: "https://", wantErr: true},
		{name: "unsupported scheme", input: "file:///tmp/socket", wantErr: true},
		{name: "loopback", input: "http://127.0.0.1:8080", wantErr: true},
		{name: "link local", input: "http://169.254.169.254/latest/meta-data/", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(
			tt.name, func(t *testing.T) {
				t.Parallel()
				errValidate := ValidatePublicHTTPURL(tt.input)
				if tt.wantErr && errValidate == nil {
					t.Fatal("expected validation error, got nil")
				}
				if !tt.wantErr && errValidate != nil {
					t.Fatalf("unexpected validation error: %v", errValidate)
				}
			},
		)
	}
}

func TestBuildHTTPTransportDirectBypassesProxy(t *testing.T) {
	t.Parallel()

	transport, mode, errBuild := BuildHTTPTransport("direct")
	if errBuild != nil {
		t.Fatalf("BuildHTTPTransport returned error: %v", errBuild)
	}
	if mode != ModeDirect {
		t.Fatalf("mode = %d, want %d", mode, ModeDirect)
	}
	if transport == nil {
		t.Fatal("expected transport, got nil")
	}
	if transport.Proxy != nil {
		t.Fatal("expected direct transport to disable proxy function")
	}
}

func TestBuildHTTPTransportHTTPProxy(t *testing.T) {
	t.Parallel()

	//goland:noinspection HttpUrlsUsage
	transport, mode, errBuild := BuildHTTPTransport("http://proxy.example.com:8080")
	if errBuild != nil {
		t.Fatalf("BuildHTTPTransport returned error: %v", errBuild)
	}
	if mode != ModeProxy {
		t.Fatalf("mode = %d, want %d", mode, ModeProxy)
	}
	if transport == nil {
		t.Fatal("expected transport, got nil")
	}

	req, errRequest := http.NewRequest(http.MethodGet, "https://example.com", nil)
	if errRequest != nil {
		t.Fatalf("http.NewRequest returned error: %v", errRequest)
	}

	proxyURL, errProxy := transport.Proxy(req)
	if errProxy != nil {
		t.Fatalf("transport.Proxy returned error: %v", errProxy)
	}
	//goland:noinspection HttpUrlsUsage
	if proxyURL == nil || proxyURL.String() != "http://proxy.example.com:8080" {
		//goland:noinspection HttpUrlsUsage
		t.Fatalf("proxy URL = %v, want http://proxy.example.com:8080", proxyURL)
	}
}

func TestBuildHTTPTransportHTTPSProxyUsesHTTP1TLS(t *testing.T) {
	supportedProtos := make(chan []string, 1)
	proxy := httptest.NewUnstartedServer(
		http.HandlerFunc(
			func(writer http.ResponseWriter, request *http.Request) {
				if request.URL.String() != "http://example.test/releases" {
					t.Errorf("proxy request URL = %q, want target URL", request.URL)
				}
				writer.WriteHeader(http.StatusNoContent)
			},
		),
	)
	proxy.TLS = &tls.Config{
		NextProtos: []string{"http/1.1"},
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			supportedProtos <- append([]string(nil), hello.SupportedProtos...)
			return nil, nil
		},
	}
	proxy.StartTLS()
	defer proxy.Close()

	transport, mode, errBuild := BuildHTTPTransport(proxy.URL)
	if errBuild != nil || mode != ModeProxy {
		t.Fatalf("BuildHTTPTransport mode=%d error=%v", mode, errBuild)
	}
	if transport.DialTLSContext == nil {
		t.Fatal("HTTPS proxy transport does not configure DialTLSContext")
	}
	proxyTransport, ok := proxy.Client().Transport.(*http.Transport)
	if !ok || proxyTransport.TLSClientConfig == nil {
		t.Fatal("test proxy does not expose a TLS client config")
	}
	transport.TLSClientConfig = proxyTransport.TLSClientConfig.Clone()

	response, errDo := (&http.Client{Transport: transport}).Get("http://example.test/releases")
	if errDo != nil {
		t.Fatalf("request through HTTPS proxy: %v", errDo)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusNoContent {
		t.Fatalf("response status = %d, want %d", response.StatusCode, http.StatusNoContent)
	}

	select {
	case protos := <-supportedProtos:
		if len(protos) != 1 || protos[0] != "http/1.1" {
			t.Fatalf("proxy ALPN protocols = %q, want [http/1.1]", protos)
		}
	case <-time.After(time.Second):
		t.Fatal("HTTPS proxy did not receive a TLS client hello")
	}
}

func TestBuildHTTPTransportHTTPSProxyHandshakeTimeoutClosesConnection(t *testing.T) {
	listener, errListen := net.Listen("tcp", "127.0.0.1:0")
	if errListen != nil {
		t.Fatalf("listen failed: %v", errListen)
	}
	defer func() { _ = listener.Close() }()

	clientHelloRead := make(chan struct{})
	serverDone := make(chan error, 1)
	go func() {
		connection, errAccept := listener.Accept()
		if errAccept != nil {
			serverDone <- errAccept
			return
		}
		defer func() { _ = connection.Close() }()
		var header [5]byte
		if _, errRead := io.ReadFull(connection, header[:]); errRead != nil {
			serverDone <- errRead
			return
		}
		length := int(header[3])<<8 | int(header[4])
		payload := make([]byte, length)
		if _, errRead := io.ReadFull(connection, payload); errRead != nil {
			serverDone <- errRead
			return
		}
		close(clientHelloRead)
		if errDeadline := connection.SetReadDeadline(time.Now().Add(time.Second)); errDeadline != nil {
			serverDone <- errDeadline
			return
		}
		var buffer [1]byte
		_, errRead := connection.Read(buffer[:])
		serverDone <- errRead
	}()

	transport, mode, errBuild := BuildHTTPTransport("https://" + listener.Addr().String())
	if errBuild != nil || mode != ModeProxy {
		t.Fatalf("BuildHTTPTransport mode=%d error=%v", mode, errBuild)
	}
	transport.TLSHandshakeTimeout = 25 * time.Millisecond
	dialDone := make(chan error, 1)
	go func() {
		connection, errDial := transport.DialTLSContext(context.Background(), "tcp", listener.Addr().String())
		if connection != nil {
			_ = connection.Close()
		}
		dialDone <- errDial
	}()

	select {
	case <-clientHelloRead:
	case <-time.After(time.Second):
		t.Fatal("HTTPS proxy did not receive a TLS client hello")
	}
	select {
	case errDial := <-dialDone:
		if !errors.Is(errDial, context.DeadlineExceeded) {
			t.Fatalf("TLS handshake error = %v, want context deadline exceeded", errDial)
		}
	case <-time.After(time.Second):
		t.Fatal("HTTPS proxy TLS handshake did not honor the handshake timeout")
	}
	select {
	case errServer := <-serverDone:
		if errServer == nil {
			t.Fatal("HTTPS proxy connection stayed open after TLS handshake timeout")
		}
	case <-time.After(time.Second):
		t.Fatal("HTTPS proxy connection was not closed after TLS handshake timeout")
	}
}

func TestBuildHTTPTransportSOCKS5hProxy(t *testing.T) {
	t.Parallel()

	transport, mode, errBuild := BuildHTTPTransport("socks5h://proxy.example.com:1080")
	if errBuild != nil {
		t.Fatalf("BuildHTTPTransport returned error: %v", errBuild)
	}
	if mode != ModeProxy {
		t.Fatalf("mode = %d, want %d", mode, ModeProxy)
	}
	if transport == nil || transport.DialContext == nil {
		t.Fatalf("expected transport with SOCKS DialContext, got %#v", transport)
	}
	if transport.Proxy != nil {
		t.Fatal("SOCKS transport must not use http.ProxyURL")
	}
}

func TestSOCKSTransportCancellationAndReuse(t *testing.T) {
	for _, scheme := range []string{"socks5", "socks5h"} {
		t.Run(
			scheme, func(t *testing.T) {
				listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(
					func() {
						if err := listener.Close(); err != nil {
							t.Errorf("close SOCKS listener: %v", err)
						}
					},
				)
				deadline := time.Now().Add(5 * time.Second)
				if err := listener.SetDeadline(deadline); err != nil {
					t.Fatal(err)
				}
				transport, _, err := BuildHTTPTransport(scheme + "://" + listener.Addr().String())
				if err != nil {
					t.Fatal(err)
				}
				defer transport.CloseIdleConnections()
				client := &http.Client{Transport: transport, Timeout: 5 * time.Second}
				dialCtx, stop := context.WithDeadline(t.Context(), deadline)
				defer stop()
				const host = "localhost"
				target := fmt.Sprintf("%s:%d", host, listener.Addr().(*net.TCPAddr).Port)
				acceptGreeting := func() net.Conn {
					t.Helper()
					peer, err := listener.Accept()
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = peer.Close() })
					if err := peer.SetDeadline(deadline); err != nil {
						t.Fatal(err)
					}
					var greeting [3]byte
					if _, err := io.ReadFull(peer, greeting[:]); err != nil || greeting != [3]byte{5, 1, 0} {
						t.Fatalf("SOCKS greeting = %v, error = %v", greeting, err)
					}
					return peer
				}
				assertClosed := func(peer net.Conn) {
					t.Helper()
					var b [1]byte
					if _, err := peer.Read(b[:]); !errors.Is(err, io.EOF) && !errors.Is(err, syscall.ECONNRESET) {
						t.Fatalf("proxy connection read = %v, want peer close", err)
					}
				}
				cause := errors.New("synthetic dial cancellation")
				canceled, cancel := context.WithCancelCause(dialCtx)
				defer cancel(nil)
				dial := func(ctx context.Context) <-chan error {
					result := make(chan error, 1)
					go func() {
						conn, err := transport.DialContext(ctx, "tcp", target)
						if conn != nil {
							_ = conn.Close()
						}
						result <- err
					}()
					return result
				}
				dialResult := dial(canceled)
				peer := acceptGreeting()
				cancel(cause)
				select {
				case err := <-dialResult:
					var opErr *net.OpError
					if !errors.Is(err, context.Canceled) || !errors.Is(err, cause) || !errors.As(err, &opErr) {
						t.Fatalf("dial error = %v, want cancellation and original dial causes", err)
					}
				case <-dialCtx.Done():
					t.Fatal("canceled SOCKS dial did not return")
				}
				assertClosed(peer)
				timed, expire := context.WithTimeout(dialCtx, 350*time.Millisecond)
				defer expire()
				dialResult = dial(timed)
				peer = acceptGreeting()
				select {
				case err := <-dialResult:
					var netErr net.Error
					if !errors.Is(err, context.DeadlineExceeded) && (!errors.As(err, &netErr) || !netErr.Timeout()) {
						t.Fatalf("stalled SOCKS dial error = %v, want deadline exceeded", err)
					}
				case <-dialCtx.Done():
					t.Fatal("SOCKS dial did not honor deadline")
				}
				assertClosed(peer)
				<-timed.Done()
				if err := <-dial(timed); !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("dial with expired context = %v", err)
				}

				requestResult := make(chan error, 1)
				requestCtx, cancelRequest := context.WithCancelCause(dialCtx)
				defer cancelRequest(nil)
				go func() {
					req, err := http.NewRequestWithContext(requestCtx, http.MethodGet, "http://"+target, nil)
					if err != nil {
						requestResult <- err
						return
					}
					resp, err := client.Do(req)
					if resp != nil {
						_ = resp.Body.Close()
					}
					requestResult <- err
				}()
				peer = acceptGreeting()
				cancelRequest(cause)
				if err := <-requestResult; !errors.Is(err, cause) {
					t.Fatalf("request error = %v, want request cancellation cause", err)
				}
				// net/http can reuse an in-flight dial; closing idle connections also cancels an abandoned dial.
				transport.CloseIdleConnections()
				assertClosed(peer)

				healthy := make(chan string, 1)
				go func() {
					resp, err := client.Get("http://" + target + "/health")
					if err != nil {
						healthy <- err.Error()
						return
					}
					body, err := io.ReadAll(resp.Body)
					if err := errors.Join(err, resp.Body.Close()); err != nil {
						healthy <- err.Error()
						return
					}
					healthy <- string(body)
				}()
				peer = acceptGreeting()
				if _, err := peer.Write([]byte{5, 0}); err != nil {
					t.Fatal(err)
				}
				connect := make([]byte, 7+len(host))
				if _, err := io.ReadFull(
					peer, connect,
				); err != nil || connect[3] != 3 || string(connect[5:len(connect)-2]) != host {
					t.Fatalf("SOCKS connect request = %v, error = %v", connect, err)
				}
				if _, err := peer.Write([]byte{5, 0, 0, 1, 127, 0, 0, 1, 0, 0}); err != nil {
					t.Fatal(err)
				}
				req, err := http.ReadRequest(bufio.NewReader(peer))
				if err != nil || req.URL.Path != "/health" {
					t.Fatalf("HTTP through SOCKS: request=%v error=%v", req, err)
				}
				if _, err := io.WriteString(peer, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok"); err != nil {
					t.Fatal(err)
				}
				if result := <-healthy; result != "ok" {
					t.Fatalf("request after cancellation = %q", result)
				}
			},
		)
	}
}

func TestBuildDialerHTTPConnectProxy(t *testing.T) {
	listener, errListen := net.Listen("tcp", "127.0.0.1:0")
	if errListen != nil {
		t.Fatalf("listen failed: %v", errListen)
	}
	defer func() { _ = listener.Close() }()

	requests := make(chan string, 1)
	serverDone := make(chan error, 1)
	go func() {
		connection, errAccept := listener.Accept()
		if errAccept != nil {
			serverDone <- errAccept
			return
		}
		defer func() { _ = connection.Close() }()
		request, errRequest := http.ReadRequest(bufio.NewReader(connection))
		if errRequest != nil {
			serverDone <- errRequest
			return
		}
		requests <- fmt.Sprintf("%s %s %s", request.Method, request.Host, request.Header.Get("Proxy-Authorization"))
		if _, errWrite := connection.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\nok")); errWrite != nil {
			serverDone <- errWrite
			return
		}
		payload := make([]byte, len("ping"))
		if _, errRead := io.ReadFull(connection, payload); errRead != nil {
			serverDone <- errRead
			return
		}
		if string(payload) != "ping" {
			serverDone <- fmt.Errorf("tunneled payload = %q, want ping", payload)
			return
		}
		serverDone <- nil
	}()

	//goland:noinspection HttpUrlsUsage
	dialer, mode, errBuild := BuildDialer("http://user:pass@" + listener.Addr().String())
	if errBuild != nil {
		t.Fatalf("BuildDialer returned error: %v", errBuild)
	}
	if mode != ModeProxy {
		t.Fatalf("mode = %d, want %d", mode, ModeProxy)
	}
	connection, errDial := dialer.Dial("tcp", "example.com:443")
	if errDial != nil {
		t.Fatalf("Dial returned error: %v", errDial)
	}
	defer func() { _ = connection.Close() }()

	got := <-requests
	if !strings.HasPrefix(got, "CONNECT example.com:443 Basic ") {
		t.Fatalf("proxy request = %q", got)
	}
	buffered := make([]byte, len("ok"))
	if _, errRead := io.ReadFull(connection, buffered); errRead != nil {
		t.Fatalf("read buffered tunnel payload: %v", errRead)
	}
	if string(buffered) != "ok" {
		t.Fatalf("buffered tunnel payload = %q, want ok", buffered)
	}
	if _, errWrite := connection.Write([]byte("ping")); errWrite != nil {
		t.Fatalf("write tunneled payload: %v", errWrite)
	}
	if errServer := <-serverDone; errServer != nil {
		t.Fatalf("proxy server returned error: %v", errServer)
	}
}

func TestBuildDialerHTTPSProxyUsesHTTP1TLS(t *testing.T) {
	supportedProtos := make(chan []string, 1)
	proxy := httptest.NewUnstartedServer(http.NotFoundHandler())
	proxy.TLS = &tls.Config{
		NextProtos: []string{"http/1.1"},
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			supportedProtos <- append([]string(nil), hello.SupportedProtos...)
			return nil, nil
		},
	}
	proxy.StartTLS()
	defer proxy.Close()

	dialer, mode, errBuild := BuildDialer(proxy.URL)
	if errBuild != nil || mode != ModeProxy {
		t.Fatalf("BuildDialer mode=%d error=%v", mode, errBuild)
	}
	connection, errDial := dialer.Dial("tcp", "example.com:443")
	if connection != nil {
		_ = connection.Close()
	}
	if errDial == nil {
		t.Fatal("HTTPS proxy dial unexpectedly succeeded with an untrusted test certificate")
	}

	select {
	case protos := <-supportedProtos:
		if len(protos) != 1 || protos[0] != "http/1.1" {
			t.Fatalf("proxy ALPN protocols = %q, want [http/1.1]", protos)
		}
	case <-time.After(time.Second):
		t.Fatal("HTTPS CONNECT proxy did not receive a TLS client hello")
	}
}

func TestBuildDialerHTTPSProxyHandshakeTimeoutClosesConnection(t *testing.T) {
	listener, errListen := net.Listen("tcp", "127.0.0.1:0")
	if errListen != nil {
		t.Fatalf("listen failed: %v", errListen)
	}
	defer func() { _ = listener.Close() }()

	clientHelloRead := make(chan struct{})
	serverDone := make(chan error, 1)
	go func() {
		connection, errAccept := listener.Accept()
		if errAccept != nil {
			serverDone <- errAccept
			return
		}
		defer func() { _ = connection.Close() }()
		var header [5]byte
		if _, errRead := io.ReadFull(connection, header[:]); errRead != nil {
			serverDone <- errRead
			return
		}
		length := int(header[3])<<8 | int(header[4])
		payload := make([]byte, length)
		if _, errRead := io.ReadFull(connection, payload); errRead != nil {
			serverDone <- errRead
			return
		}
		close(clientHelloRead)
		if errDeadline := connection.SetReadDeadline(time.Now().Add(time.Second)); errDeadline != nil {
			serverDone <- errDeadline
			return
		}
		var buffer [1]byte
		_, errRead := connection.Read(buffer[:])
		serverDone <- errRead
	}()

	dialer, mode, errBuild := BuildDialer("https://" + listener.Addr().String())
	if errBuild != nil || mode != ModeProxy {
		t.Fatalf("BuildDialer mode=%d error=%v", mode, errBuild)
	}
	httpsDialer, ok := dialer.(*httpConnectDialer)
	if !ok {
		t.Fatalf("HTTPS dialer = %T, want *httpConnectDialer", dialer)
	}
	httpsDialer.tlsHandshakeTimeout = 25 * time.Millisecond
	dialDone := make(chan error, 1)
	go func() {
		connection, errDial := httpsDialer.DialContext(context.Background(), "tcp", "example.com:443")
		if connection != nil {
			_ = connection.Close()
		}
		dialDone <- errDial
	}()

	select {
	case <-clientHelloRead:
	case <-time.After(time.Second):
		t.Fatal("HTTPS CONNECT proxy did not receive a TLS client hello")
	}
	select {
	case errDial := <-dialDone:
		if !errors.Is(errDial, context.DeadlineExceeded) {
			t.Fatalf("TLS handshake error = %v, want context deadline exceeded", errDial)
		}
	case <-time.After(time.Second):
		t.Fatal("HTTPS CONNECT proxy TLS handshake did not honor the handshake timeout")
	}
	select {
	case errServer := <-serverDone:
		if errServer == nil {
			t.Fatal("HTTPS CONNECT proxy connection stayed open after TLS handshake timeout")
		}
	case <-time.After(time.Second):
		t.Fatal("HTTPS CONNECT proxy connection was not closed after TLS handshake timeout")
	}
}

func TestBuildDialerHTTPProxyCONNECTCancellation(t *testing.T) {
	listener, errListen := net.Listen("tcp", "127.0.0.1:0")
	if errListen != nil {
		t.Fatalf("listen failed: %v", errListen)
	}
	defer func() { _ = listener.Close() }()

	requestRead := make(chan struct{})
	serverDone := make(chan error, 1)
	go func() {
		connection, errAccept := listener.Accept()
		if errAccept != nil {
			serverDone <- errAccept
			return
		}
		defer func() { _ = connection.Close() }()
		if _, errRead := http.ReadRequest(bufio.NewReader(connection)); errRead != nil {
			serverDone <- errRead
			return
		}
		close(requestRead)
		if errDeadline := connection.SetReadDeadline(time.Now().Add(5 * time.Second)); errDeadline != nil {
			serverDone <- errDeadline
			return
		}
		var buffer [1]byte
		_, errRead := connection.Read(buffer[:])
		serverDone <- errRead
	}()

	//goland:noinspection HttpUrlsUsage
	dialer, mode, errBuild := BuildDialer("http://" + listener.Addr().String())
	if errBuild != nil || mode != ModeProxy {
		t.Fatalf("BuildDialer mode=%d error=%v", mode, errBuild)
	}
	contextDialer, ok := dialer.(interface {
		DialContext(context.Context, string, string) (net.Conn, error)
	})
	if !ok {
		t.Fatal("HTTP CONNECT dialer does not support context cancellation")
	}
	ctx, cancel := context.WithCancel(context.Background())
	dialDone := make(chan error, 1)
	go func() {
		connection, errDial := contextDialer.DialContext(ctx, "tcp", "20.42.0.20:443")
		if connection != nil {
			_ = connection.Close()
		}
		dialDone <- errDial
	}()
	select {
	case <-requestRead:
	case <-time.After(time.Second):
		t.Fatal("proxy did not receive CONNECT request")
	}
	cancel()
	select {
	case errDial := <-dialDone:
		if errDial == nil {
			t.Fatal("canceled CONNECT dial returned nil error")
		}
	case <-time.After(time.Second):
		t.Fatal("canceled CONNECT dial did not return")
	}
	select {
	case errServer := <-serverDone:
		if errServer == nil {
			t.Fatal("proxy connection stayed open after cancellation")
		}
	case <-time.After(time.Second):
		t.Fatal("proxy connection was not closed after cancellation")
	}
}
