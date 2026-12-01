package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/pluginapi"
)

func TestWeightedFusionRetainsLargePoolCredits(t *testing.T) {
	const provider = "weighted-synthetic"
	auths := weightedSyntheticPool(maxSmoothWeightedStateEntries+16, provider)
	scheduler := newSchedulerForTest(&WeightedRoundRobinSelector{}, auths...)
	counts := make(map[string]int)
	opts := cliproxyexecutor.Options{}
	for i := range len(auths) + 1 {
		var tried map[string]struct{}
		if i == 1 {
			tried = map[string]struct{}{auths[2].ID: {}}
		}
		if i == 2 {
			cooling := auths[3].Clone()
			cooling.Unavailable = true
			cooling.NextRetryAfter = time.Now().Add(time.Hour)
			scheduler.upsertAuth(cooling)
		} else if i == 3 {
			scheduler.upsertAuth(auths[3])
		}
		picked, err := scheduler.pickSingle(t.Context(), provider, "", opts, tried)
		if err != nil || picked == nil {
			t.Fatalf("pick %d = %v, %v", i, picked, err)
		}
		counts[picked.ID]++
		if i == 0 || i == 1 || i == 2 {
			want := auths[[]int{0, 1, 4}[i]].ID
			if picked.ID != want {
				t.Fatalf("pick %d = %s, want %s", i, picked.ID, want)
			}
		}
		if i == 2 || i == 3 {
			state := scheduler.providers[provider].modelShards[""].readyByPriority[0].all.weightedState
			for _, test := range []struct {
				index  int
				credit int64
			}{{2, int64(i)}, {3, int64(i)}} {
				id := auths[test.index].ID
				if state.current[id] != test.credit {
					t.Fatalf("pick %d: %s credit = %d, want %d", i, id, state.current[id], test.credit)
				}
			}
		}
	}
	if len(counts) != len(auths) {
		t.Fatalf("served %d eligible credentials, want %d", len(counts), len(auths))
	}
}

func TestWeightedFusionSettlementAndGeneration(t *testing.T) {
	a := &Auth{ID: "a", Provider: "gemini", Generation: 1}
	b := &Auth{ID: "b", Provider: "claude", Generation: 1}
	providers := []string{a.Provider, b.Provider}
	scheduler := newSchedulerForTest(&WeightedRoundRobinSelector{}, a, b)
	reserve := func(ctx context.Context, want string) (*Auth, *weightedSelection) {
		t.Helper()
		pickCtx, settlement := withWeightedSelection(ctx)
		picked, _, err := scheduler.pickMixed(pickCtx, providers, "", cliproxyexecutor.Options{}, nil)
		if err != nil || picked == nil || picked.ID != want {
			t.Fatalf("pick = %v, %v, want %s", picked, err, want)
		}
		return picked, settlement
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	first, released := reserve(ctx, "a")
	second, committed := reserve(t.Context(), "b")
	if !committed.finish(second) {
		t.Fatal("selection was not committed")
	}
	if !committed.finish(second) {
		t.Fatal("committed selection was not acknowledged idempotently")
	}
	cancel()
	if released.finish(first) {
		t.Fatal("canceled selection was charged")
	}
	pending, stale := reserve(t.Context(), "a")
	newB := b.Clone()
	newB.Generation = 2
	scheduler.upsertAuth(newB)
	picked, fresh := reserve(t.Context(), "a")
	if stale.finish(pending) {
		t.Fatal("stale reservation crossed the pool generation after the peer changed")
	}
	_, competing := reserve(t.Context(), "b")
	competing.finish(nil)
	if !fresh.finish(picked) {
		t.Fatal("new generation was not charged")
	}
	for _, state := range scheduler.mixedWeightedStates {
		if len(state.pending) != 0 || state.current["a"] != 0 || state.current["b"] != 1 {
			t.Fatalf("settled balances = %#v, pending = %#v", state.current, state.pending)
		}
	}
}

func TestWeightedFusionManagerPinAndAffinity(t *testing.T) {
	for _, mixed := range []bool{false, true} {
		for _, affinity := range []bool{false, true} {
			t.Run(
				fmt.Sprintf("mixed=%v/affinity=%v", mixed, affinity), func(t *testing.T) {
					var selector Selector = &WeightedRoundRobinSelector{}
					provider := "gemini"
					providers := []string{provider}
					if mixed {
						provider = "mixed"
						providers = append(providers, "claude")
					}
					if affinity {
						sticky := NewSessionAffinitySelector(selector)
						selector = sticky
						t.Cleanup(sticky.Stop)
					}
					manager := NewManager(nil, selector, nil)
					for _, p := range providers {
						manager.RegisterExecutor(&replaceAwareExecutor{id: p})
					}
					a, err := manager.Register(t.Context(), &Auth{ID: "a", Provider: providers[0]})
					if err != nil {
						t.Fatal(err)
					}
					if _, err := manager.Register(
						t.Context(), &Auth{ID: "b", Provider: providers[len(providers)-1]},
					); err != nil {
						t.Fatal(err)
					}
					pick := func(ctx context.Context, opts cliproxyexecutor.Options) (*Auth, error) {
						if mixed {
							selected, _, _, err := manager.pickNextMixed(ctx, providers, "", opts, nil)
							return selected, err
						}
						selected, _, err := manager.PickNext(ctx, provider, "", opts, nil)
						return selected, err
					}
					assertPick := func(opts cliproxyexecutor.Options, want string) {
						t.Helper()
						selected, err := pick(t.Context(), opts)
						if err != nil || selected == nil || selected.ID != want {
							t.Fatalf("selection = %v, %v, want %s", selected, err, want)
						}
					}
					opts := cliproxyexecutor.Options{
						Metadata: map[string]any{cliproxyexecutor.PinnedAuthMetadataKey: a.ID},
					}
					if affinity {
						opts = cliproxyexecutor.Options{Headers: http.Header{"X-Session-Id": {"synthetic-affinity"}}}
						selector.(*SessionAffinitySelector).Remember(provider, opts, a)
					}
					assertPick(opts, "a")
					assertPick(opts, "a")
					manager.SetPluginScheduler(
						&fakePluginScheduler{
							handled: true,
							resp:    pluginapi.SchedulerPickResponse{Handled: true, Reject: true},
						},
					)
					if selected, err := pick(t.Context(), opts); err == nil || selected != nil {
						t.Fatalf("plugin rejection selected %v, error = %v", selected, err)
					}
					manager.SetPluginScheduler(nil)
					ctx, cancel := context.WithCancel(t.Context())
					cancel()
					if selected, err := pick(ctx, opts); !errors.Is(err, context.Canceled) || selected != nil {
						t.Fatalf("canceled selection = %v, %v", selected, err)
					}
					assertPick(cliproxyexecutor.Options{}, "b")
					assertPick(cliproxyexecutor.Options{}, "b")
					assertPick(cliproxyexecutor.Options{}, "a")
				},
			)
		}
	}
}

func TestWeightedFusionPinRespectsPriorityTransportAndCooldown(t *testing.T) {
	auths := []*Auth{
		{ID: "a", Provider: "codex", Attributes: map[string]string{"websockets": "true", "priority": "1"}},
		{ID: "b", Provider: "codex", Attributes: map[string]string{"websockets": "true", "priority": "1"}},
		{ID: "http-a", Provider: "codex", Attributes: map[string]string{"priority": "1"}},
		{ID: "http-b", Provider: "codex", Attributes: map[string]string{"priority": "1"}},
		{ID: "low", Provider: "codex"},
	}
	scheduler := newSchedulerForTest(&WeightedRoundRobinSelector{}, auths...)
	websocket := cliproxyexecutor.WithDownstreamWebsocket(t.Context())
	pin := func(id string) cliproxyexecutor.Options {
		return cliproxyexecutor.Options{Metadata: map[string]any{cliproxyexecutor.PinnedAuthMetadataKey: id}}
	}
	assertPick := func(ctx context.Context, opts cliproxyexecutor.Options, want string) {
		t.Helper()
		got, err := scheduler.pickSingle(ctx, "codex", "", opts, nil)
		if err != nil || got == nil || got.ID != want {
			t.Fatalf("selection = %v, %v, want %s", got, err, want)
		}
	}
	assertPick(websocket, pin("http-a"), "http-a")
	assertPick(websocket, cliproxyexecutor.Options{}, "a")
	assertPick(websocket, pin("low"), "low")
	assertPick(websocket, cliproxyexecutor.Options{}, "b")
	assertPick(t.Context(), cliproxyexecutor.Options{}, "http-b")

	cooling := auths[2].Clone()
	cooling.Unavailable = true
	cooling.Quota = QuotaState{Exceeded: true, NextRecoverAt: time.Now().Add(time.Hour)}
	cooling.NextRetryAfter = cooling.Quota.NextRecoverAt
	scheduler.upsertAuth(cooling)
	if got, err := scheduler.pickSingle(websocket, "codex", "", pin(cooling.ID), nil); got != nil || err == nil {
		t.Fatalf("cooled pin selection = %v, %v", got, err)
	}
}

func TestWeightedFusionSelectorReloadKeepsMixedProgress(t *testing.T) {
	a := &Auth{ID: "a", Provider: "gemini"}
	b := &Auth{ID: "b", Provider: "claude"}
	providers := []string{b.Provider, a.Provider}
	scheduler := newSchedulerForTest(&WeightedRoundRobinSelector{}, a, b)
	opts := cliproxyexecutor.Options{}
	picked, _, err := scheduler.pickMixed(t.Context(), providers, "", opts, nil)
	if err != nil || picked == nil || picked.ID != a.ID {
		t.Fatalf("first pick = %v, %v, want %s", picked, err, a.ID)
	}
	wrapped := NewSessionAffinitySelector(&WeightedRoundRobinSelector{})
	t.Cleanup(wrapped.Stop)
	scheduler.setSelector(wrapped)
	scheduler.rebuild([]*Auth{a, b})
	picked, _, err = scheduler.pickMixed(t.Context(), providers, "", opts, nil)
	if err != nil || picked == nil || picked.ID != b.ID {
		t.Fatalf("same-strategy reload pick = %v, %v, want %s", picked, err, b.ID)
	}
}

func TestWeightedFusionRestoresLegacyMixedCheckpoint(t *testing.T) {
	a := &Auth{ID: "a", Provider: "gemini"}
	b := &Auth{ID: "b", Provider: "claude"}
	low := &Auth{ID: "low", Provider: "claude", Attributes: map[string]string{"priority": "-1"}}
	providers := []string{a.Provider, b.Provider}
	key := mixedSchedulerCursorKey(providers, "")
	data, err := encodeSchedulerCheckpoint(
		schedulerState{
			strategy: schedulerStrategyWeightedRoundRobin,
			mixedWeightedStates: map[string]smoothWeightedState{
				key: {
					lastPicked: a.ID, current: map[string]int64{"a": -1, "b": 1, "low": 20},
					weights: map[string]int64{"a": 1, "b": 1, "low": 1},
				},
			},
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	state, err := decodeSchedulerCheckpoint(data)
	if err != nil {
		t.Fatal(err)
	}
	scheduler := newSchedulerForTest(&WeightedRoundRobinSelector{}, a, b, low)
	scheduler.restoreStateLocked(state, time.Now())
	selected, _, err := scheduler.pickMixed(t.Context(), providers, "", cliproxyexecutor.Options{}, nil)
	if err != nil || selected == nil || selected.ID != b.ID {
		t.Fatalf("restored mixed pick = %v, %v, want %s", selected, err, b.ID)
	}
	if _, retained := scheduler.mixedWeightedStates[key]; retained {
		t.Fatal("unscoped checkpoint state was not migrated")
	}
	for _, state := range scheduler.mixedWeightedStates {
		if _, retained := state.current[low.ID]; retained {
			t.Fatal("legacy balance crossed priority tiers")
		}
	}
}

func weightedSyntheticPool(size int, provider string) []*Auth {
	auths := make([]*Auth, size)
	for i := range auths {
		auths[i] = &Auth{ID: fmt.Sprintf("synthetic-%04d", i), Provider: provider}
	}
	return auths
}

func BenchmarkWeightedFusionDynamicPool(b *testing.B) {
	const provider = "weighted-synthetic-benchmark"
	auths := weightedSyntheticPool(1080, provider)
	scheduler := newSchedulerForTest(&WeightedRoundRobinSelector{}, auths...)
	opts := cliproxyexecutor.Options{}
	if _, err := scheduler.pickSingle(b.Context(), provider, "", opts, nil); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for i := 0; b.Loop(); i++ {
		tried := map[string]struct{}{auths[i%len(auths)].ID: {}}
		ctx, settlement := withWeightedSelection(b.Context())
		picked, err := scheduler.pickSingle(ctx, provider, "", opts, tried)
		if err != nil || !settlement.finish(picked) {
			b.Fatalf("pick %d: %v", i, err)
		}
	}
}
