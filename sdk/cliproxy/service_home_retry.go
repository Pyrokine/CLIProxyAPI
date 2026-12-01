package cliproxy

import (
	"context"
	"time"
)

const (
	homeSubscriberInitialRetry = time.Second
	homeSubscriberMaxRetry     = 30 * time.Second
	homeSubscriberStablePeriod = 30 * time.Second
)

func nextHomeSubscriberRetry(previous, healthyFor time.Duration) time.Duration {
	if previous == 0 || healthyFor >= homeSubscriberStablePeriod {
		return homeSubscriberInitialRetry
	}
	return min(previous*2, homeSubscriberMaxRetry)
}

func waitForHomeSubscriberRetry(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
