package auth

import (
	"context"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"

	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
)

type lifecycleProbe struct {
	onRegistered func(*Auth)
	onUpdated    func(*Auth)
	onResult     func(Result)
}

func (p lifecycleProbe) OnAuthRegistered(_ context.Context, auth *Auth) {
	if p.onRegistered != nil {
		p.onRegistered(auth)
	}
}

func (p lifecycleProbe) OnAuthUpdated(_ context.Context, auth *Auth) {
	if p.onUpdated != nil {
		p.onUpdated(auth)
	}
}

func (p lifecycleProbe) OnResult(_ context.Context, result Result) {
	if p.onResult != nil {
		p.onResult(result)
	}
}

func TestManagerAddHookObservesPublishedLifecycle(t *testing.T) {
	ctx := context.Background()
	var primary, observer [3]int
	m := NewManager(
		nil, nil, lifecycleProbe{
			onRegistered: func(*Auth) { primary[0]++ },
			onUpdated:    func(*Auth) { primary[1]++ },
			onResult:     func(Result) { primary[2]++ },
		},
	)
	t.Cleanup(func() { m.deferredAuthCancel() })
	mutateAuth := func(a *Auth) {
		a.Metadata["example"].(map[string]any)["name"] = "changed"
	}
	t.Cleanup(
		m.AddHook(
			lifecycleProbe{
				onRegistered: mutateAuth,
				onUpdated:    mutateAuth,
				onResult: func(r Result) {
					r.Options.Headers["X-Example"][0] = "changed"
					r.Options.OriginalRequest[0] = 'x'
					panic("synthetic observer failure")
				},
			},
		),
	)
	checkAuth := func(a *Auth) {
		current, ok := m.GetByID(a.ID)
		if !ok || current.Generation != a.Generation || current.Label != a.Label {
			t.Fatalf("observer did not receive the published credential version: %d", a.Generation)
		}
		if name := a.Metadata["example"].(map[string]any)["name"]; name != "original" {
			t.Fatalf("observer metadata = %v", name)
		}
	}
	stop := m.AddHook(
		lifecycleProbe{
			onRegistered: func(a *Auth) { observer[0]++; checkAuth(a) },
			onUpdated:    func(a *Auth) { observer[1]++; checkAuth(a) },
			onResult: func(r Result) {
				observer[2]++
				if !r.Success || r.Options.Headers.Get("X-Example") != "original" ||
					string(r.Options.OriginalRequest) != "{}" {
					t.Fatal("result observer changed another observer's event")
				}
			},
		},
	)
	t.Cleanup(stop)
	auth, err := m.Register(
		ctx, &Auth{
			ID: t.Name(), Provider: "example", Label: "before",
			Metadata: map[string]any{"example": map[string]any{"name": "original"}},
		},
	)
	if err != nil || auth == nil {
		t.Fatalf("Register: %v", err)
	}
	auth.Label = "after"
	auth, err = m.Update(ctx, auth)
	if err != nil || auth == nil {
		t.Fatalf("Update: %v", err)
	}
	options := cliproxyexecutor.Options{
		Headers: http.Header{"X-Example": {"original"}}, OriginalRequest: []byte("{}"),
	}
	result := Result{AuthID: auth.ID, Provider: auth.Provider, Success: true, Options: options}
	m.MarkResult(ctx, result)
	if s := options.Headers.Get("X-Example"); s != "original" || string(options.OriginalRequest) != "{}" {
		t.Fatal("observer mutated the original request data")
	}
	if primary != [3]int{1, 1, 1} || observer != primary {
		t.Fatalf("unexpected publication counts: constructor=%v, observer=%v", primary, observer)
	}
	stop()
	stop()
	m.MarkResult(ctx, result)
	if primary != [3]int{1, 1, 2} || observer != [3]int{1, 1, 1} {
		t.Fatalf("unsubscribe changed remaining callbacks: constructor=%v, observer=%v", primary, observer)
	}
}

func TestManagerAddHookAllowsIndependentConcurrentRemoval(t *testing.T) {
	ctx := context.Background()
	var primary atomic.Int64
	m := NewManager(nil, nil, lifecycleProbe{onResult: func(Result) { primary.Add(1) }})
	t.Cleanup(func() { m.deferredAuthCancel() })
	result := Result{AuthID: t.Name(), RuntimeOnly: true, Success: true}
	var remove func()
	var remaining int
	remove = m.AddHook(lifecycleProbe{onResult: func(Result) { remaining++; remove() }})
	var duplicate int
	count := lifecycleProbe{onResult: func(Result) { duplicate++ }}
	removeDuplicate := m.AddHook(count)
	stop := m.AddHook(count)
	removeDuplicate()
	m.MarkResult(ctx, result)
	m.MarkResult(ctx, result)
	stop()
	if remaining != 1 || duplicate != 2 {
		t.Fatalf("unexpected callback removal: self=%d, duplicate=%d", remaining, duplicate)
	}

	var wg sync.WaitGroup
	for range 6 {
		wg.Go(
			func() {
				for range 30 {
					stop := m.AddHook(NoopHook{})
					m.MarkResult(ctx, result)
					stop()
				}
			},
		)
	}
	wg.Wait()
	if got := primary.Load(); got != 182 {
		t.Fatalf("constructor result callbacks = %d, want 182", got)
	}
}
