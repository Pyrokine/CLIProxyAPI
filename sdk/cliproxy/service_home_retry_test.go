package cliproxy

import (
	"context"
	"testing"
	"time"
)

func TestHomeSubscriberRetryResetsOnlyAfterStableLifetime(t *testing.T) {
	var delay time.Duration
	for _, want := range []time.Duration{1, 2, 4, 8, 16, 30, 30} {
		delay = nextHomeSubscriberRetry(delay, time.Second)
		if delay != want*time.Second {
			t.Fatalf("short-lived subscription retry = %v, want %v", delay, want*time.Second)
		}
	}
	if delay = nextHomeSubscriberRetry(delay, homeSubscriberStablePeriod); delay != time.Second {
		t.Fatalf("stable subscription retry = %v, want %v", delay, time.Second)
	}
}

func TestHomeSubscriberRetryWaitStopsOnCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if waitForHomeSubscriberRetry(ctx, homeSubscriberMaxRetry) {
		t.Fatal("retry proceeded after cancellation")
	}
}
