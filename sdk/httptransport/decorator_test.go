package httptransport_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/cookiejar"
	"strings"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/httptransport"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

type testTransport struct {
	http.RoundTripper
	closed int
}

func (t *testTransport) CloseIdleConnections() { t.closed++ }

func TestDecorateKeepsSelectedTransportAndClientPolicy(t *testing.T) {
	var observed, sent int
	transportErr := errors.New("synthetic selected transport failure")
	redirectErr := errors.New("synthetic origin restriction")
	base := &testTransport{
		RoundTripper: roundTripFunc(
			func(req *http.Request) (*http.Response, error) {
				sent++
				switch req.URL.Path {
				case "/fail":
					return nil, transportErr
				case "/redirect":
					return &http.Response{
						StatusCode: http.StatusFound, Header: http.Header{"Location": {"https://other.invalid/"}},
						Body: http.NoBody,
					}, nil
				default:
					return &http.Response{
						StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("response")),
					}, nil
				}
			},
		),
	}
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{
		Transport: base, Jar: jar, Timeout: time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return redirectErr },
	}
	ctx := httptransport.WithDecorator(
		t.Context(), func(next http.RoundTripper) http.RoundTripper {
			if next != base {
				t.Fatalf("decorator received %T, want selected transport", next)
			}
			return roundTripFunc(
				func(req *http.Request) (*http.Response, error) {
					observed++
					return next.RoundTrip(req)
				},
			)
		},
	)
	decorated := httptransport.Decorate(ctx, client)
	if decorated == client || client.Transport != base || decorated.Jar != jar || decorated.Timeout != client.Timeout {
		t.Fatal("decoration changed the base client or its policy")
	}
	resp, err := decorated.Get("https://fixture.invalid/ok")
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(body) != "response" || err != nil {
		t.Fatalf("body = %q, error = %v", body, err)
	}
	for path, want := range map[string]error{"/redirect": redirectErr, "/fail": transportErr} {
		if _, err := decorated.Get("https://fixture.invalid" + path); !errors.Is(err, want) {
			t.Fatalf("%s error = %v, want %v", path, err, want)
		}
	}
	decorated.CloseIdleConnections()
	if observed != 3 || sent != 3 || base.closed != 1 {
		t.Fatalf("observed=%d sent=%d idle closes=%d", observed, sent, base.closed)
	}
}

func TestDecoratorContextPrecedence(t *testing.T) {
	var fallbackCalls, explicitCalls int
	fallback := httptransport.WithDecorator(
		//lint:ignore SA1012 WithDecorator accepts a nil base context.
		nil, func(next http.RoundTripper) http.RoundTripper {
			if next != http.DefaultTransport {
				t.Fatalf("default transport = %T", next)
			}
			fallbackCalls++
			return next
		},
	)
	explicit := httptransport.WithDecorator(
		t.Context(), func(http.RoundTripper) http.RoundTripper {
			explicitCalls++
			return nil
		},
	)
	client := &http.Client{}
	for _, ctx := range []context.Context{
		nil, t.Context(), httptransport.InheritDecorator(explicit, fallback),
		httptransport.InheritDecorator(httptransport.WithoutDecorator(t.Context()), fallback),
	} {
		if httptransport.Decorate(ctx, client) != client {
			t.Fatal("a context without a usable decorator changed the client")
		}
	}
	cancelable, cancel := context.WithCancel(t.Context())
	inherited := httptransport.InheritDecorator(cancelable, fallback)
	cancel()
	if !errors.Is(inherited.Err(), context.Canceled) || httptransport.Decorate(inherited, client) == client ||
		fallbackCalls != 1 || explicitCalls != 1 || client.Transport != nil {
		t.Fatalf("inherited err=%v fallback calls=%d explicit calls=%d", inherited.Err(), fallbackCalls, explicitCalls)
	}
}
