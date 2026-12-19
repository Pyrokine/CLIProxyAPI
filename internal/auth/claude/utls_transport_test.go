package claude

import (
	"context"
	"crypto/md5"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	sdkconfig "github.com/Pyrokine/CLIProxyAPI/v6/sdk/config"
	tls "github.com/refraction-networking/utls"
)

type claudeTestDialer struct {
	conn net.Conn
}

func (d claudeTestDialer) Dial(_, _ string) (net.Conn, error) {
	return d.conn, nil
}

func TestUtlsRoundTripperBoundsTLSHandshake(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	defer func() {
		if errClose := serverConn.Close(); errClose != nil && !errors.Is(errClose, net.ErrClosed) {
			t.Errorf("server connection close returned error: %v", errClose)
		}
	}()

	transport := &utlsRoundTripper{
		dialer:       claudeTestDialer{conn: clientConn},
		sessionCache: tls.NewLRUClientSessionCache(claudeOAuthSessionCacheCapacity),
	}
	ctx := context.WithValue(
		context.Background(),
		claudeRefreshHandshakeTimeoutContextKey{},
		20*time.Millisecond,
	)
	startedAt := time.Now()
	_, errDial := transport.dialTLSContext(ctx, "tcp", "example.com:443")
	if errDial == nil {
		t.Fatal("expected TLS handshake timeout")
	}
	var netErr net.Error
	if !errors.As(errDial, &netErr) || !netErr.Timeout() {
		t.Fatalf("error = %v, want timeout error", errDial)
	}
	if elapsed := time.Since(startedAt); elapsed > time.Second {
		t.Fatalf("TLS handshake took %s, want less than one second", elapsed)
	}
}

func TestClaudeOAuthTLSClientHelloSpecMatchesNative220Capture(t *testing.T) {
	t.Parallel()

	const wantJA3 = "771,4865-4866-4867-49199-49195-49200-49196-49191-52393-52392-" +
		"49161-49171-49162-49172-156-157-47-53," +
		"0-23-65281-10-11-35-13-51-45-43,4588-29-23-24,0"
	const wantJA3MD5 = "5355e3851d76d069ab8a98fdb51cf1b4"
	wantCipherSuites := []uint16{
		4865, 4866, 4867, 49199, 49195, 49200, 49196, 49191, 52393, 52392, 49161, 49171, 49162, 49172, 156, 157, 47, 53,
	}
	wantExtensions := []uint16{0, 23, 65281, 10, 11, 35, 13, 51, 45, 43}

	spec := claudeOAuthTLSClientHelloSpec()
	if !reflect.DeepEqual(spec.CipherSuites, wantCipherSuites) {
		t.Fatalf("cipher suites = %v, want %v", spec.CipherSuites, wantCipherSuites)
	}
	extensionTypes := claudeOAuthExtensionTypes(t, spec.Extensions)
	if !reflect.DeepEqual(extensionTypes, wantExtensions) {
		t.Fatalf("extension types = %v, want %v", extensionTypes, wantExtensions)
	}
	curves := spec.Extensions[3].(*tls.SupportedCurvesExtension).Curves
	points := spec.Extensions[4].(*tls.SupportedPointsExtension).SupportedPoints
	actualJA3 := "771," + joinClaudeOAuthUint16(spec.CipherSuites) + "," +
		joinClaudeOAuthUint16(extensionTypes) + "," + joinClaudeOAuthCurves(curves) + "," +
		joinClaudeOAuthUint8(points)
	if actualJA3 != wantJA3 {
		t.Fatalf("JA3 = %q, want %q", actualJA3, wantJA3)
	}
	if strings.Contains(actualJA3, "-16-") {
		t.Fatal("OAuth JA3 unexpectedly contains ALPN extension 16")
	}
	hash := md5.Sum([]byte(actualJA3)) // #nosec G401 -- JA3 requires MD5.
	if got := hex.EncodeToString(hash[:]); got != wantJA3MD5 {
		t.Fatalf("JA3 MD5 = %s, want %s", got, wantJA3MD5)
	}

	record := captureClaudeOAuthClientHello(t)
	if got := len(record) - 9; got != 1473 {
		t.Fatalf("ClientHello length = %d, want 1473", got)
	}
}

func TestClaudeOAuthTLSResumptionIsWireSafe(t *testing.T) {
	t.Parallel()

	spec := claudeOAuthTLSClientHelloSpec()
	last := spec.Extensions[len(spec.Extensions)-1]
	if _, ok := last.(*tls.UtlsPreSharedKeyExtension); !ok {
		t.Fatalf("last OAuth extension = %T, want *tls.UtlsPreSharedKeyExtension", last)
	}

	cfg := newClaudeOAuthTLSConfig(
		"api.anthropic.com",
		tls.NewLRUClientSessionCache(claudeOAuthSessionCacheCapacity),
	)
	if cfg.ServerName != "api.anthropic.com" {
		t.Fatalf("ServerName = %q, want api.anthropic.com", cfg.ServerName)
	}
	if cfg.ClientSessionCache == nil {
		t.Fatal("ClientSessionCache = nil, want a session cache")
	}
	if !cfg.OmitEmptyPsk {
		t.Fatal("OmitEmptyPsk = false, want true")
	}
	if !cfg.PreferSkipResumptionOnNilExtension {
		t.Fatal("PreferSkipResumptionOnNilExtension = false, want true")
	}

	first := newUtlsRoundTripper(&sdkconfig.SDKConfig{ProxyURL: "http://127.0.0.1:29001"})
	second := newUtlsRoundTripper(&sdkconfig.SDKConfig{ProxyURL: "http://127.0.0.1:29001"})
	if first.sessionCache == nil || second.sessionCache == nil {
		t.Fatal("round tripper session cache = nil")
	}
	if first.sessionCache != second.sessionCache {
		t.Fatal("same-proxy transports have different session caches")
	}
	other := newUtlsRoundTripper(&sdkconfig.SDKConfig{ProxyURL: "http://127.0.0.1:29002"})
	if first.sessionCache == other.sessionCache {
		t.Fatal("different proxies share a session cache")
	}
}

func TestClaudeOAuthSessionCacheBoundsProxyCardinality(t *testing.T) {
	firstProxy := "http://127.0.0.1:31000"
	first := claudeOAuthSessionCache(firstProxy)
	for index := 1; index <= claudeOAuthProxySessionCacheCapacity; index++ {
		claudeOAuthSessionCache("http://127.0.0.1:" + strconv.Itoa(31000+index))
	}
	if got := claudeOAuthSessionCaches.Len(); got > claudeOAuthProxySessionCacheCapacity {
		t.Fatalf("OAuth session caches = %d, want at most %d", got, claudeOAuthProxySessionCacheCapacity)
	}
	if recreated := claudeOAuthSessionCache(firstProxy); recreated == first {
		t.Fatal("least recently used OAuth proxy session cache was not evicted")
	}
}

func TestClaudeOAuthRequestHeaderOrderMatchesNative220Capture(t *testing.T) {
	t.Parallel()

	wantRefresh := []string{
		"Accept", "Content-Type", "User-Agent", "Content-Length", "Accept-Encoding", "Host", "Connection",
	}
	wantProfile := []string{
		"Accept", "Content-Type", "Authorization", "Cache-Control", "User-Agent", "Accept-Encoding", "Host",
		"Connection",
	}
	if got := claudeOAuthRequestHeaderOrder(http.MethodPost, "/v1/oauth/token"); !reflect.DeepEqual(got, wantRefresh) {
		t.Fatalf("refresh header order = %v, want %v", got, wantRefresh)
	}
	if got := claudeOAuthRequestHeaderOrder(http.MethodGet, "/api/oauth/profile"); !reflect.DeepEqual(
		got, wantProfile,
	) {
		t.Fatalf("profile header order = %v, want %v", got, wantProfile)
	}
	if got := claudeOAuthRequestHeaderOrder(http.MethodGet, "/api/oauth/claude_cli/roles"); !reflect.DeepEqual(
		got, wantProfile,
	) {
		t.Fatalf("roles header order = %v, want %v", got, wantProfile)
	}
	if got := claudeOAuthRequestHeaderOrder(http.MethodPost, "/api/oauth/profile"); !reflect.DeepEqual(
		got, wantRefresh,
	) {
		t.Fatalf("non-GET profile target header order = %v, want %v", got, wantRefresh)
	}
}

func claudeOAuthExtensionTypes(t *testing.T, extensions []tls.TLSExtension) []uint16 {
	t.Helper()
	result := make([]uint16, 0, len(extensions))
	for _, extension := range extensions {
		switch extension.(type) {
		case *tls.SNIExtension:
			result = append(result, 0)
		case *tls.ExtendedMasterSecretExtension:
			result = append(result, 23)
		case *tls.RenegotiationInfoExtension:
			result = append(result, 65281)
		case *tls.SupportedCurvesExtension:
			result = append(result, 10)
		case *tls.SupportedPointsExtension:
			result = append(result, 11)
		case *tls.SessionTicketExtension:
			result = append(result, 35)
		case *tls.SignatureAlgorithmsExtension:
			result = append(result, 13)
		case *tls.KeyShareExtension:
			result = append(result, 51)
		case *tls.PSKKeyExchangeModesExtension:
			result = append(result, 45)
		case *tls.SupportedVersionsExtension:
			result = append(result, 43)
		case *tls.UtlsPreSharedKeyExtension:
			continue
		default:
			t.Fatalf("unexpected OAuth TLS extension %T", extension)
		}
	}
	return result
}

func joinClaudeOAuthUint16(values []uint16) string {
	parts := make([]string, len(values))
	for index, value := range values {
		parts[index] = strconv.Itoa(int(value))
	}
	return strings.Join(parts, "-")
}

func joinClaudeOAuthCurves(values []tls.CurveID) string {
	parts := make([]string, len(values))
	for index, value := range values {
		parts[index] = strconv.Itoa(int(value))
	}
	return strings.Join(parts, "-")
}

func joinClaudeOAuthUint8(values []uint8) string {
	parts := make([]string, len(values))
	for index, value := range values {
		parts[index] = strconv.Itoa(int(value))
	}
	return strings.Join(parts, "-")
}

func captureClaudeOAuthClientHello(t *testing.T) []byte {
	t.Helper()
	clientConn, serverConn := net.Pipe()
	t.Cleanup(
		func() {
			if errClose := clientConn.Close(); errClose != nil && !errors.Is(errClose, net.ErrClosed) {
				t.Errorf("close client connection: %v", errClose)
			}
			if errClose := serverConn.Close(); errClose != nil && !errors.Is(errClose, net.ErrClosed) {
				t.Errorf("close server connection: %v", errClose)
			}
		},
	)
	cfg := newClaudeOAuthTLSConfig(
		"api.anthropic.com",
		tls.NewLRUClientSessionCache(claudeOAuthSessionCacheCapacity),
	)
	tlsConn := tls.UClient(clientConn, cfg, tls.HelloCustom)
	if errPreset := tlsConn.ApplyPreset(claudeOAuthTLSClientHelloSpec()); errPreset != nil {
		t.Fatal(errPreset)
	}
	if err := tlsConn.BuildHandshakeState(); err != nil {
		t.Fatal(err)
	}
	shares := tlsConn.HandshakeState.Hello.KeyShares
	if len(shares) != 2 || len(shares[0].Data) != 1216 || len(shares[1].Data) != 32 || reflect.DeepEqual(
		shares[0].Data[1184:], shares[1].Data,
	) {
		t.Fatal("hybrid and standalone X25519 key shares must carry independent public keys")
	}
	handshakeDone := make(chan error, 1)
	go func() { handshakeDone <- tlsConn.Handshake() }()
	if errDeadline := serverConn.SetReadDeadline(time.Now().Add(5 * time.Second)); errDeadline != nil {
		t.Fatal(errDeadline)
	}
	header := make([]byte, 5)
	if _, errRead := io.ReadFull(serverConn, header); errRead != nil {
		t.Fatal(errRead)
	}
	payload := make([]byte, int(binary.BigEndian.Uint16(header[3:5])))
	if _, errRead := io.ReadFull(serverConn, payload); errRead != nil {
		t.Fatal(errRead)
	}
	if errClose := serverConn.Close(); errClose != nil {
		t.Fatal(errClose)
	}
	select {
	case <-handshakeDone:
	case <-time.After(5 * time.Second):
		t.Fatal("OAuth uTLS handshake did not exit")
	}
	return append(header, payload...)
}
