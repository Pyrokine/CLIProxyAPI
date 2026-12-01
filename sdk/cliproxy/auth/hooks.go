package auth

import (
	"context"
	"maps"
	"slices"
	"sync"
	"sync/atomic"

	log "github.com/sirupsen/logrus"
)

type lifecycleSubscription struct{ observer Hook }

type lifecycleHooks struct {
	primary Hook
	mu      sync.Mutex
	active  atomic.Pointer[[]*lifecycleSubscription]
}

// AddHook subscribes a trusted SDK observer without replacing the constructor hook.
// Callbacks are synchronous and may change subscriptions. Treat their inputs as
// read-only, including shared extension objects. The returned function is idempotent;
// notifications already in progress may still reach a removed observer.
func (m *Manager) AddHook(observer Hook) func() {
	if m == nil || observer == nil || m.hook.primary == nil {
		return func() {}
	}
	hooks := &m.hook
	subscription := &lifecycleSubscription{observer: observer}
	hooks.mu.Lock()
	var next []*lifecycleSubscription
	if current := hooks.active.Load(); current != nil {
		next = slices.Clone(*current)
	}
	next = append(next, subscription)
	hooks.active.Store(&next)
	hooks.mu.Unlock()

	return func() {
		hooks.mu.Lock()
		defer hooks.mu.Unlock()
		current := hooks.active.Load()
		if current == nil {
			return
		}
		index := slices.Index(*current, subscription)
		if index < 0 {
			return
		}
		if len(*current) == 1 {
			hooks.active.Store(nil)
			return
		}
		next := slices.Delete(slices.Clone(*current), index, index+1)
		hooks.active.Store(&next)
	}
}

func (h *lifecycleHooks) OnAuthRegistered(ctx context.Context, auth *Auth) {
	h.publishAuth(ctx, auth, "registration", Hook.OnAuthRegistered)
}

func (h *lifecycleHooks) OnAuthUpdated(ctx context.Context, auth *Auth) {
	h.publishAuth(ctx, auth, "update", Hook.OnAuthUpdated)
}

func (h *lifecycleHooks) publishAuth(
	ctx context.Context,
	auth *Auth,
	event string,
	publish func(Hook, context.Context, *Auth),
) {
	observers := h.active.Load()
	if observers == nil {
		publish(h.primary, ctx, auth)
		return
	}
	snapshot := cloneLifecycleAuth(auth)
	publish(h.primary, ctx, auth)
	for _, subscription := range *observers {
		notifyLifecycleObserver(
			subscription.observer, event, func(observer Hook) {
				publish(observer, ctx, cloneLifecycleAuth(snapshot))
			},
		)
	}
}

func (h *lifecycleHooks) OnResult(ctx context.Context, result Result) {
	observers := h.active.Load()
	if observers == nil {
		h.primary.OnResult(ctx, result)
		return
	}
	snapshot := cloneLifecycleResult(result)
	h.primary.OnResult(ctx, result)
	for _, subscription := range *observers {
		notifyLifecycleObserver(
			subscription.observer, "result", func(observer Hook) {
				observer.OnResult(ctx, cloneLifecycleResult(snapshot))
			},
		)
	}
}

func notifyLifecycleObserver(observer Hook, event string, notify func(Hook)) {
	defer func() {
		if recover() != nil {
			log.Warnf("auth lifecycle observer panicked during %s", event)
		}
	}()
	notify(observer)
}

func cloneLifecycleAuth(auth *Auth) *Auth {
	snapshot := auth.Clone()
	for current := snapshot; current != nil; current = current.RefreshPersistence {
		current.Metadata = clonePersistenceMetadata(current.Metadata)
		current.LastError = current.LastError.Clone()
	}
	return snapshot
}

func cloneLifecycleResult(result Result) Result {
	result.Error = result.Error.Clone()
	if result.RetryAfter != nil {
		duration := *result.RetryAfter
		result.RetryAfter = &duration
	}
	result.Options.Headers = result.Options.Headers.Clone()
	result.Options.Query = maps.Clone(result.Options.Query)
	for key, values := range result.Options.Query {
		result.Options.Query[key] = slices.Clone(values)
	}
	result.Options.OriginalRequest = slices.Clone(result.Options.OriginalRequest)
	result.Options.Metadata = clonePersistenceMetadata(result.Options.Metadata)
	return result
}
