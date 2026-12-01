package handlers

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/httptransport"
	"github.com/gin-gonic/gin"
)

func TestGetContextWithCancelInheritsTrustedHTTPDecorator(t *testing.T) {
	for _, spec := range []struct {
		name    string
		request bool
		parent  string
		want    string
	}{
		{name: "trusted request context", request: true, want: "request"},
		{name: "caller context wins", request: true, parent: "explicit", want: "caller"},
		{name: "caller can suppress inheritance", request: true, parent: "suppressed"},
		{name: "client header does not install a decorator"},
	} {
		t.Run(
			spec.name, func(t *testing.T) {
				transport := &http.Transport{}
				client := &http.Client{Transport: transport}
				var used string
				newDecorator := func(name string) httptransport.Decorator {
					return func(next http.RoundTripper) http.RoundTripper {
						if next != transport || used != "" {
							t.Fatal("decorator did not receive the selected transport exactly once")
						}
						used = name
						return &struct{ http.RoundTripper }{next}
					}
				}
				parent := t.Context()
				switch spec.parent {
				case "explicit":
					parent = httptransport.WithDecorator(parent, newDecorator("caller"))
				case "suppressed":
					parent = httptransport.WithoutDecorator(parent)
				}
				request := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
				request.Header.Set("X-Transport-Decorator", "untrusted-client-value")
				if spec.request {
					request = request.WithContext(
						httptransport.WithDecorator(
							request.Context(), newDecorator("request"),
						),
					)
				}
				c, _ := gin.CreateTestContext(httptest.NewRecorder())
				c.Request = request
				ctx, finish := NewBaseAPIHandlers(nil, nil).GetContextWithCancel(nil, c, parent)
				decorated := httptransport.Decorate(ctx, client)
				finish()
				if used != spec.want || (decorated == client) != (spec.want == "") || client.Transport != transport {
					t.Fatalf("decorator=%q, want %q; original client transport must stay intact", used, spec.want)
				}
				finish()
				if !errors.Is(ctx.Err(), context.Canceled) {
					t.Fatal("request cancellation did not reach the decorated execution context")
				}
			},
		)
	}
}
