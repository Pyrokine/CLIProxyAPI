package auth

import (
	"context"
	"strings"
	"sync"
	"time"
)

// InFlightSnapshot reports standalone requests by provider. The empty provider
// key counts requests still awaiting their first selection.
type InFlightSnapshot struct {
	Observable      bool             `json:"observable"`
	InFlight        int64            `json:"in_flight"`
	OldestStartedAt time.Time        `json:"oldest_started_at,omitzero"`
	ByProvider      map[string]int64 `json:"by_provider"`
}

type standaloneInFlight struct {
	mu      sync.Mutex
	pending map[*standaloneInFlightRequest]string
}

type standaloneInFlightRequest struct {
	owner     *standaloneInFlight
	startedAt time.Time
}

type standaloneInFlightKey struct{}

func standaloneInFlightFromContext(ctx context.Context) *standaloneInFlightRequest {
	if ctx == nil {
		return nil
	}
	request, _ := ctx.Value(standaloneInFlightKey{}).(*standaloneInFlightRequest)
	return request
}

func (m *Manager) beginStandaloneInFlight(ctx context.Context) (context.Context, *standaloneInFlightRequest) {
	if m.HomeEnabled() {
		// A nested Home execution must not inherit the caller's standalone scope.
		if standaloneInFlightFromContext(ctx) != nil {
			ctx = context.WithValue(ctx, standaloneInFlightKey{}, (*standaloneInFlightRequest)(nil))
		}
		return ctx, nil
	}
	t := &m.standaloneInFlight
	r := &standaloneInFlightRequest{owner: t, startedAt: time.Now()}
	t.mu.Lock()
	if t.pending == nil {
		t.pending = make(map[*standaloneInFlightRequest]string)
	}
	t.pending[r] = ""
	t.mu.Unlock()
	return context.WithValue(ctx, standaloneInFlightKey{}, r), r
}

func detachStandaloneInFlight(ctx context.Context) context.Context {
	if r := standaloneInFlightFromContext(ctx); r != nil {
		r.end()
		return context.WithValue(ctx, standaloneInFlightKey{}, (*standaloneInFlightRequest)(nil))
	}
	return ctx
}

func (r *standaloneInFlightRequest) setProvider(provider string) {
	if r == nil {
		return
	}
	// Internal provider keys can contain private compatibility names or plugin identifiers.
	switch provider {
	case "aistudio", "antigravity", "claude", "codex", "copilot", "devin", "gemini", "gemini-cli",
		"gemini-interactions", "google-ultra", "iflow", "kimi", "kimi-ai", "meta", "openai-compatibility",
		"qwen", "vertex", "xai":
	default:
		if strings.HasPrefix(provider, "openai-compatible-") {
			provider = "openai-compatibility"
		} else {
			provider = "other"
		}
	}
	t := r.owner
	t.mu.Lock()
	if _, active := t.pending[r]; active {
		t.pending[r] = provider
	}
	t.mu.Unlock()
}

func (r *standaloneInFlightRequest) end() {
	if r == nil {
		return
	}
	t := r.owner
	t.mu.Lock()
	delete(t.pending, r)
	t.mu.Unlock()
}

// InFlightSnapshot returns standalone counts. Home uses its execution registry.
func (m *Manager) InFlightSnapshot() InFlightSnapshot {
	snapshot := InFlightSnapshot{ByProvider: make(map[string]int64)}
	if m == nil || m.HomeEnabled() {
		return snapshot
	}
	snapshot.Observable = true
	t := &m.standaloneInFlight
	t.mu.Lock()
	snapshot.InFlight = int64(len(t.pending))
	for r, provider := range t.pending {
		snapshot.ByProvider[provider]++
		if snapshot.OldestStartedAt.IsZero() || r.startedAt.Before(snapshot.OldestStartedAt) {
			snapshot.OldestStartedAt = r.startedAt
		}
	}
	t.mu.Unlock()
	snapshot.OldestStartedAt = snapshot.OldestStartedAt.UTC()
	return snapshot
}
