// Package httptransport lets trusted Go SDK callers observe HTTP exchanges on
// transports selected by CPA.
package httptransport

import (
	"context"
	"net/http"
)

type decoratorKey struct{}

// Decorator wraps the selected transport. It must forward requests to next
// unchanged, leave response bodies readable, and avoid retaining credentials.
// If the wrapper supports CloseIdleConnections, it must forward that call to
// next. The callback and wrapper must be safe for concurrent use.
// The hook does not observe WebSocket messages after an upgrade.
type Decorator func(next http.RoundTripper) http.RoundTripper

// WithDecorator sets the HTTP transport decorator for an execution context.
// A nil decorator explicitly suppresses inheritance.
func WithDecorator(ctx context.Context, decorator Decorator) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, decoratorKey{}, decorator)
}

// WithoutDecorator suppresses decoration while selecting a base transport.
func WithoutDecorator(ctx context.Context) context.Context {
	return WithDecorator(ctx, nil)
}

// InheritDecorator copies the fallback decorator when ctx has no explicit
// decorator or suppression. Cancellation and other values stay with ctx.
func InheritDecorator(ctx, fallback context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, set := ctx.Value(decoratorKey{}).(Decorator); !set && fallback != nil {
		if decorator, _ := fallback.Value(decoratorKey{}).(Decorator); decorator != nil {
			return WithDecorator(ctx, decorator)
		}
	}
	return ctx
}

// Decorate wraps a client after transport selection. The returned client keeps
// the original policy and uses the selected transport's connection pool.
// Without a wrapper, Decorate returns the original client.
func Decorate(ctx context.Context, client *http.Client) *http.Client {
	if client == nil || ctx == nil {
		return client
	}
	decorator, _ := ctx.Value(decoratorKey{}).(Decorator)
	if decorator == nil {
		return client
	}
	transport := client.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	wrapped := decorator(transport)
	if wrapped == nil {
		return client
	}
	if _, closesIdle := wrapped.(interface{ CloseIdleConnections() }); !closesIdle {
		if base, ok := transport.(interface{ CloseIdleConnections() }); ok {
			wrapped = idleClosingTransport{RoundTripper: wrapped, closeIdle: base.CloseIdleConnections}
		}
	}
	decorated := *client
	decorated.Transport = wrapped
	return &decorated
}

type idleClosingTransport struct {
	http.RoundTripper
	closeIdle func()
}

func (t idleClosingTransport) CloseIdleConnections() {
	t.closeIdle()
}
