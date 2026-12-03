package api

import (
	"bufio"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestAcceptMuxNotBlockedByIdleConnection(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to listen: %v", err)
	}
	defer func() { _ = listener.Close() }()

	var routed atomic.Int32
	handler := http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			if r.TLS != nil {
				t.Error("plain HTTP connection reported TLS state")
			}
			routed.Add(1)
			w.WriteHeader(http.StatusOK)
		},
	)
	srv := httptest.NewUnstartedServer(handler)
	defer srv.Close()
	if err = srv.Listener.Close(); err != nil {
		t.Fatalf("close initial test listener: %v", err)
	}
	muxListener := newMuxListener(listener.Addr(), 1024)
	srv.Listener = muxListener
	srv.Start()

	server := &Server{}
	errCh := make(chan error, 1)
	go func() {
		errCh <- server.acceptMuxConnections(listener, muxListener)
	}()
	defer func() {
		_ = listener.Close()
		select {
		case errAccept := <-errCh:
			if !errors.Is(errAccept, net.ErrClosed) {
				t.Errorf("accept loop exit error = %v, want net.ErrClosed", errAccept)
			}
		case <-time.After(3 * time.Second):
			t.Error("accept loop did not stop after listener close")
		}
	}()

	idleConn, err := net.DialTimeout("tcp", listener.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatalf("failed to dial idle connection: %v", err)
	}
	defer func() { _ = idleConn.Close() }()
	time.Sleep(50 * time.Millisecond)

	client := &http.Client{Transport: &http.Transport{}, Timeout: 3 * time.Second}
	defer client.CloseIdleConnections()
	//goland:noinspection HttpUrlsUsage
	response, err := client.Get("http://" + listener.Addr().String() + "/")
	if err != nil {
		t.Fatalf("HTTP request failed while the idle connection remained open: %v", err)
	}
	if err = response.Body.Close(); err != nil {
		t.Fatalf("close response body: %v", err)
	}
	if response.StatusCode != http.StatusOK {
		t.Errorf("response status = %d, want %d", response.StatusCode, http.StatusOK)
	}
	if routed.Load() == 0 {
		t.Error("expected at least one request to be routed")
	}
}

const fixtureMuxHTTPRequest = "GET /status HTTP/1.1\r\nHost: localhost\r\n\r\n"

type scriptedMuxListener struct {
	net.Listener
	accept func() (net.Conn, error)
}

func (l scriptedMuxListener) Accept() (net.Conn, error) { return l.accept() }

type temporaryMuxAcceptError struct{ error }

func (temporaryMuxAcceptError) Temporary() bool { return true }
func (temporaryMuxAcceptError) Timeout() bool   { return false }

func TestAcceptMuxRecoversFromTemporaryErrors(t *testing.T) {
	synctest.Test(
		t, func(t *testing.T) {
			conn, peer := net.Pipe()
			defer func() {
				_ = peer.Close()
				_ = conn.Close()
			}()
			listener := newMuxListener(conn.LocalAddr(), 1)
			defer func() { _ = listener.Close() }()
			temporary := temporaryMuxAcceptError{errors.New("temporary accept fixture")}
			permanent := errors.New("permanent accept fixture")
			start := time.Now()
			var acceptTimes []time.Duration
			base := scriptedMuxListener{
				Listener: listener, accept: func() (net.Conn, error) {
					acceptTimes = append(acceptTimes, time.Since(start))
					switch len(acceptTimes) {
					case 1, 2, 4:
						return nil, temporary
					case 3:
						return conn, nil
					default:
						return nil, permanent
					}
				},
			}
			written := make(chan error, 1)
			go func() {
				_, err := io.WriteString(peer, fixtureMuxHTTPRequest)
				written <- err
			}()
			if err := (&Server{}).acceptMuxConnections(base, listener); !errors.Is(err, permanent) {
				t.Fatalf("accept loop returned %v, want permanent error", err)
			}
			want := []time.Duration{
				0, 5 * time.Millisecond, 15 * time.Millisecond, 15 * time.Millisecond, 20 * time.Millisecond,
			}
			if !slices.Equal(acceptTimes, want) {
				t.Fatalf("accept attempts at %v, want %v", acceptTimes, want)
			}
			httpConn, err := listener.Accept()
			if err != nil {
				t.Fatal(err)
			}
			req, err := http.ReadRequest(bufio.NewReader(httpConn))
			if err != nil || req.URL.Path != "/status" {
				t.Fatalf("routed HTTP request = %v, %v", req, err)
			}
			if err := <-written; err != nil {
				t.Fatal(err)
			}
		},
	)
}

func TestMuxRouteClosesConnectionAtDeliveryTimeout(t *testing.T) {
	synctest.Test(
		t, func(t *testing.T) {
			queued, queuedPeer := net.Pipe()
			defer func() {
				_ = queuedPeer.Close()
				_ = queued.Close()
			}()
			listener := newMuxListener(queued.LocalAddr(), 1)
			defer func() { _ = listener.Close() }()
			if err := listener.put(queued); err != nil {
				t.Fatal(err)
			}
			pending, peer := net.Pipe()
			defer func() {
				_ = peer.Close()
				_ = pending.Close()
			}()
			written := make(chan error, 1)
			go func() {
				_, err := io.WriteString(peer, fixtureMuxHTTPRequest)
				written <- err
			}()
			start := time.Now()
			(&Server{}).routeMuxConnection(pending, listener)
			if elapsed := time.Since(start); elapsed != muxDeliveryTimeout {
				t.Fatalf("route returned after %s, want %s", elapsed, muxDeliveryTimeout)
			}
			if err := <-written; err != nil {
				t.Fatal(err)
			}
			if got, err := listener.Accept(); err != nil || got != queued {
				t.Fatalf("connection already queued was not kept: %v, %v", got, err)
			}
			if _, err := peer.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
				t.Fatalf("client read after queue timeout returned %v, want EOF", err)
			}
		},
	)
}
