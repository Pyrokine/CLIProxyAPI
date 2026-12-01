package executor

import (
	"context"
	stdtls "crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/proxyutil"
	utls "github.com/refraction-networking/utls"
)

func TestUpstreamTLSHandshakeTimeoutKeepsUTLSSessionAndResponse(t *testing.T) {
	resumed := make(chan bool, 2)
	drain := make(chan struct{})
	server := httptest.NewUnstartedServer(
		http.HandlerFunc(
			func(w http.ResponseWriter, r *http.Request) {
				resumed <- r.TLS.DidResume
				w.(http.Flusher).Flush()
				select {
				case <-drain:
					_, _ = io.WriteString(w, "fixture response")
				case <-r.Context().Done():
				}
			},
		),
	)
	server.TLS = &stdtls.Config{MinVersion: stdtls.VersionTLS13}
	server.StartTLS()
	defer server.Close()

	roots := server.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
	cache := utls.NewLRUClientSessionCache(claudeCodeSessionCacheCapacity)
	const tlsTimeout = time.Second
	transport := &http.Transport{
		DisableKeepAlives: true,
		DialTLSContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, _, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			conn, err := (&net.Dialer{}).DialContext(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			cfg := newClaudeCodeTLSConfig(host, cache)
			cfg.RootCAs = roots
			client := utls.UClient(conn, cfg, utls.HelloCustom)
			if err := client.ApplyPreset(claudeCodeTLSClientHelloSpec()); err != nil {
				_ = conn.Close()
				return nil, err
			}
			if err := proxyutil.HandshakeWithTimeout(ctx, tlsTimeout, client.HandshakeContext); err != nil {
				_ = conn.Close()
				return nil, err
			}
			return &utlsHTTPConn{UConn: client}, nil
		},
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 5 * time.Second}
	for index, wantResumed := range []bool{false, true} {
		resp, err := client.Get(server.URL)
		if err != nil {
			t.Fatal(err)
		}
		if index == 0 {
			<-time.After(tlsTimeout + 100*time.Millisecond)
			close(drain)
		}
		body, readErr := io.ReadAll(resp.Body)
		closeErr := resp.Body.Close()
		if readErr != nil || closeErr != nil || string(body) != "fixture response" || <-resumed != wantResumed {
			t.Fatalf(
				"response or resumed handshake failed for resumed=%t: %q (%v, %v)", wantResumed, body, readErr,
				closeErr,
			)
		}
	}
}
