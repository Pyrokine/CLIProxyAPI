package proxyutil

import (
	"context"
	"errors"
	"time"
)

// TLSHandshakeTimeoutError reports expiry of an explicitly configured handshake limit.
// It has no request context error in its chain, so callers can distinguish the two deadlines.
type TLSHandshakeTimeoutError struct{}

func (TLSHandshakeTimeoutError) Error() string   { return "TLS handshake timeout" }
func (TLSHandshakeTimeoutError) Timeout() bool   { return true }
func (TLSHandshakeTimeoutError) Temporary() bool { return true }

// HandshakeWithTimeout scopes a configured limit to a single TLS handshake.
func HandshakeWithTimeout(ctx context.Context, timeout time.Duration, handshake func(context.Context) error) error {
	return tlsHandshake(ctx, timeout, true, handshake)
}

func tlsHandshake(
	ctx context.Context,
	timeout time.Duration,
	configured bool,
	handshake func(context.Context) error,
) error {
	if timeout <= 0 {
		return handshake(ctx)
	}
	var cause error
	if configured {
		cause = TLSHandshakeTimeoutError{}
	}
	stage, cancel := context.WithTimeoutCause(ctx, timeout, cause)
	defer cancel()
	err := handshake(stage)
	if cause != nil && context.Cause(stage) == cause && errors.Is(err, context.DeadlineExceeded) {
		if callerErr := ctx.Err(); callerErr != nil {
			return callerErr
		}
		return cause
	}
	return err
}
