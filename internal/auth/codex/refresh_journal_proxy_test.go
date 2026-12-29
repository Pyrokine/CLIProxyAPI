package codex

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestRefreshProxyReadsFullResponseAndReleasesConnection(t *testing.T) {
	clientConn, proxy := net.Pipe()
	defer func() {
		if err := clientConn.Close(); err != nil {
			t.Error(err)
		}
	}()
	if err := proxy.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	var dials atomic.Int32
	base := &http.Transport{
		Proxy:             http.ProxyURL(&url.URL{Scheme: "http", Host: "proxy.invalid:3128"}),
		DisableKeepAlives: true,
		DialContext: func(_ context.Context, _, address string) (net.Conn, error) {
			if dials.Add(1) != 1 || address != "proxy.invalid:3128" {
				return nil, fmt.Errorf("unexpected dial to %s", address)
			}
			return clientConn, nil
		},
	}
	const body = `{"result":"complete"}`
	done := make(chan error, 1)
	go func() {
		in, err := http.ReadRequest(bufio.NewReader(proxy))
		if err == nil {
			_, err = io.Copy(io.Discard, in.Body)
			err = errors.Join(err, in.Body.Close())
		}
		if err == nil && (!in.URL.IsAbs() || in.Close) {
			err = errors.New("proxy would truncate a request asking to close the connection")
		}
		if err == nil {
			_, err = fmt.Fprintf(proxy, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n%s", len(body), body[:5])
		}
		if err == nil {
			_, err = io.WriteString(proxy, body[5:])
		}
		if err == nil {
			if _, readErr := proxy.Read(make([]byte, 1)); !errors.Is(readErr, io.EOF) {
				err = fmt.Errorf("expected connection release, got %v", readErr)
			}
		}
		done <- errors.Join(err, proxy.Close())
	}()
	req, err := http.NewRequestWithContext(
		t.Context(),
		http.MethodPost,
		"http://issuer.invalid/token",
		strings.NewReader("test"),
	)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := NewAuth(nil, &http.Client{Transport: base, Timeout: 5 * time.Second}).sendRefresh(req)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(resp.Body)
	closeErr := resp.Body.Close()
	if err != nil || closeErr != nil || string(got) != body {
		t.Fatalf("response = %q, read = %v, close = %v", got, err, closeErr)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if dials.Load() != 1 || !base.DisableKeepAlives || base.MaxIdleConnsPerHost != 0 {
		t.Fatal("refresh reused or mutated the shared transport")
	}
}
