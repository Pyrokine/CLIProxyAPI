package proxyutil

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestConfiguredTLSHandshakeDeadlineIdentity(t *testing.T) {
	for _, cancelCaller := range []bool{false, true} {
		ctx, cancel := context.WithCancel(t.Context())
		err := HandshakeWithTimeout(
			ctx, time.Nanosecond, func(stage context.Context) error {
				<-stage.Done()
				if cancelCaller {
					cancel()
				}
				return stage.Err()
			},
		)
		cancel()
		var want error = TLSHandshakeTimeoutError{}
		if cancelCaller {
			want = context.Canceled
		}
		if !errors.Is(err, want) || errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("caller canceled=%t: handshake error = %v, want %v", cancelCaller, err, want)
		}
	}
}
