package home

import (
	"context"
	"errors"
	"os"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/redis/go-redis/v9"
)

type homeSubscriptionResult struct {
	event any
	err   error
}

type fakeHomeSubscription struct {
	results   []homeSubscriptionResult
	pingError error
	pingCalls int
}

func (s *fakeHomeSubscription) ReceiveTimeout(context.Context, time.Duration) (any, error) {
	if len(s.results) == 0 {
		return nil, errors.New("no subscription result")
	}
	result := s.results[0]
	s.results = s.results[1:]
	return result.event, result.err
}

func (s *fakeHomeSubscription) Ping(context.Context, ...string) error {
	s.pingCalls++
	return s.pingError
}

type homeSubscriptionTimeoutError struct{}

func (homeSubscriptionTimeoutError) Error() string   { return "i/o timeout" }
func (homeSubscriptionTimeoutError) Timeout() bool   { return true }
func (homeSubscriptionTimeoutError) Temporary() bool { return true }

func TestReceiveHomeSubscriptionEventKeepsSilentConnectionHealthy(t *testing.T) {
	subscription := &fakeHomeSubscription{
		results: []homeSubscriptionResult{
			{err: homeSubscriptionTimeoutError{}},
			{event: &redis.Pong{}},
		},
	}

	event, err := receiveHomeSubscriptionEvent(context.Background(), subscription)
	if err != nil {
		t.Fatalf("receiveHomeSubscriptionEvent() error = %v", err)
	}
	if _, ok := event.(*redis.Pong); !ok {
		t.Fatalf("event = %T, want *redis.Pong", event)
	}
	if subscription.pingCalls != 1 {
		t.Fatalf("ping calls = %d, want 1", subscription.pingCalls)
	}
}

func TestFusionHomeHeartbeatOnlyEmptyPongExtendsDeadline(t *testing.T) {
	for _, sample := range []struct {
		label       string
		pong        *redis.Pong
		wantConfigs int
	}{
		{"configuration activity", nil, 2},
		{"unrelated pong payload", &redis.Pong{Payload: "probe"}, 1},
		{"persisted empty pong", &redis.Pong{}, 2},
	} {
		t.Run(
			sample.label, func(t *testing.T) {
				synctest.Test(
					t, func(t *testing.T) {
						client := New(config.HomeConfig{Enabled: true})
						client.testOperationTimeout = 10 * time.Millisecond
						message := &redis.Message{Channel: "config", Payload: "{}"}
						first := any(message)
						if sample.pong != nil {
							first = sample.pong
						}
						sub := &timedHomeSubscription{events: []any{first, message, message}}
						messages := make(chan *redis.Message, len(sub.events))
						timeout := client.testOperationTimeout
						heartbeat := &subscriptionHeartbeat{
							timeout: timeout, deadline: time.Now().Add(timeout), watchdog: time.NewTimer(timeout),
						}
						defer heartbeat.watchdog.Stop()
						err := client.consumeConfigSubscription(t.Context(), sub, heartbeat, messages)
						count := len(messages)
						if !errors.Is(err, os.ErrDeadlineExceeded) || count != sample.wantConfigs {
							t.Fatalf("subscription error=%v configs=%d, want %d", err, count, sample.wantConfigs)
						}
					},
				)
			},
		)
	}
}

type timedHomeSubscription struct {
	fakeHomeSubscription
	events []any
}

func (s *timedHomeSubscription) ReceiveTimeout(_ context.Context, remaining time.Duration) (any, error) {
	delay := 4 * time.Millisecond
	if remaining <= delay || len(s.events) == 0 {
		time.Sleep(remaining)
		return nil, os.ErrDeadlineExceeded
	}
	time.Sleep(delay)
	if len(s.events) == 3 {
		time.Sleep(time.Millisecond)
	}
	event := s.events[0]
	s.events = s.events[1:]
	return event, nil
}
