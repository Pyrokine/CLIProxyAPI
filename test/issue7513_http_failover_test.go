package test

import (
	"io"
	"net/http"
	"strings"

	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
)

type cpaFixtureRoundTripper func(*http.Request) (*http.Response, error)

func (f cpaFixtureRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func (f cpaFixtureRoundTripper) RoundTripperFor(*auth.Auth) http.RoundTripper { return f }

func fixtureHTTPResponse(r *http.Request, status int, contentType, body string) *http.Response {
	return &http.Response{
		StatusCode: status, Request: r, Header: http.Header{"Content-Type": {contentType}},
		Body: io.NopCloser(strings.NewReader(body)),
	}
}
