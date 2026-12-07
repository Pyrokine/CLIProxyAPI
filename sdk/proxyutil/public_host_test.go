package proxyutil

import (
	"net"
	"net/http"
	"net/url"
	"testing"
)

type publicHostTestRoundTripper func(*http.Request) (*http.Response, error)

type customPublicHostRoundTripper struct{}

func (f publicHostTestRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func (*customPublicHostRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, nil
}

func TestIsRestrictedCustomHeader(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		want bool
	}{
		{name: "Authorization", want: true},
		{name: " authorization ", want: true},
		{name: "Cookie", want: true},
		{name: "Host", want: true},
		{name: "X-API-Key", want: true},
		{name: "X-Custom", want: false},
	}
	for _, tt := range tests {
		t.Run(
			tt.name, func(t *testing.T) {
				t.Parallel()
				if got := IsRestrictedCustomHeader(tt.name); got != tt.want {
					t.Fatalf("IsRestrictedCustomHeader(%q) = %v, want %v", tt.name, got, tt.want)
				}
			},
		)
	}
}

func TestPublicHostTransportBlocksPrivateHost(t *testing.T) {
	t.Parallel()

	called := false
	transport := PublicHostTransport(
		publicHostTestRoundTripper(
			func(*http.Request) (*http.Response, error) {
				called = true
				return nil, nil
			},
		),
	)
	req, errRequest := http.NewRequest(http.MethodGet, "http://127.0.0.1/", nil)
	if errRequest != nil {
		t.Fatalf("NewRequest returned error: %v", errRequest)
	}
	_, errRoundTrip := transport.RoundTrip(req)
	if errRoundTrip == nil {
		t.Fatal("expected private host error")
	}
	if called {
		t.Fatal("base transport should not be called")
	}
}

func TestPublicHostValidationClassifiesZonedAddresses(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		host    string
		private bool
	}{
		{host: "8.8.8.8"},
		{host: "2606:4700:4700::1111"},
		{host: "2606:4700:4700::1111%eth0"},
		{host: "::ffff:8.8.8.8"},
		{host: "::ffff:8.8.8.8%eth0"},
		{host: "127.0.0.1", private: true},
		{host: "::1", private: true},
		{host: "::1%lo", private: true},
		{host: "::%lo", private: true},
		{host: "ff02::1%eth0", private: true},
		{host: "fd00::1%eth0", private: true},
		{host: "fe80::1%eth0", private: true},
		{host: "::ffff:127.0.0.1%lo", private: true},
		{host: "::ffff:169.254.169.254%eth0", private: true},
		{host: "::ffff:10.1.2.3%eth0", private: true},
		{host: "2001:db8::1%eth0", private: true},
	} {
		t.Run(
			tt.host, func(t *testing.T) {
				t.Parallel()
				pinnedAddr, private := ResolvePublicHost(tt.host)
				wantAddr := tt.host
				if tt.private {
					wantAddr = ""
				}
				if private != tt.private || pinnedAddr != wantAddr {
					t.Errorf(
						"ResolvePublicHost(%q) = (%q, %t), want (%q, %t)", tt.host, pinnedAddr, private, wantAddr,
						tt.private,
					)
				}
				target := (&url.URL{Scheme: "http", Host: net.JoinHostPort(tt.host, "80")}).String()
				if err := ValidatePublicHTTPURL(target); (err != nil) != tt.private {
					t.Errorf("ValidatePublicHTTPURL(%q) = %v, want private=%t", target, err, tt.private)
				}
				called := false
				transport := PublicHostTransport(
					publicHostTestRoundTripper(
						func(*http.Request) (*http.Response, error) {
							called = true
							return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
						},
					),
				)
				request, err := http.NewRequest(http.MethodGet, target, nil)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := transport.RoundTrip(request); (err != nil) != tt.private || called == tt.private {
					t.Errorf("RoundTrip(%q): error=%v called=%t, want private=%t", target, err, called, tt.private)
				}
			},
		)
	}
}

func TestPinnedTransportNonTransport(t *testing.T) {
	t.Parallel()

	base := &customPublicHostRoundTripper{}
	got := PinnedTransport(base, "example.com", "1.2.3.4")
	if got != base {
		t.Fatal("non-transport base should be returned unchanged")
	}
}
