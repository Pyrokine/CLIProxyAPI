package auth

import (
	"fmt"
	"net/http"
	"testing"

	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
)

func TestWeightedFusionDirectSelectorSharesBindingCredits(t *testing.T) {
	selector := &WeightedRoundRobinSelector{}
	sticky := NewSessionAffinitySelector(selector)
	t.Cleanup(sticky.Stop)
	a := &Auth{ID: "a"}
	b := &Auth{ID: "b"}
	auths := []*Auth{a, b}
	opts := cliproxyexecutor.Options{Headers: http.Header{"X-Session-Id": {"synthetic-affinity"}}}
	sticky.Remember("claude", opts, a)
	assertPick := func(call Selector, provider, model string, opts cliproxyexecutor.Options, want string) {
		t.Helper()
		selected, err := call.Pick(t.Context(), provider, model, opts, auths)
		if err != nil || selected == nil || selected.ID != want {
			t.Fatalf("%s/%s selection = %v, %v, want %s", provider, model, selected, err, want)
		}
	}
	assertPick(sticky, "claude", "model(high)", opts, "a")
	pin := cliproxyexecutor.Options{Metadata: map[string]any{cliproxyexecutor.PinnedAuthMetadataKey: a.ID}}
	assertPick(selector, "claude", "model", pin, "a")
	assertPick(selector, "claude", "independent-model", cliproxyexecutor.Options{}, "a")
	assertPick(selector, "gemini", "model", cliproxyexecutor.Options{}, "a")
	assertPick(selector, "CLAUDE", " Model(low) ", cliproxyexecutor.Options{}, "b")
	assertPick(selector, "claude", "model", cliproxyexecutor.Options{}, "b")
	assertPick(selector, "claude", "model", cliproxyexecutor.Options{}, "a")
}

func TestWeightedFusionDirectLargePoolRetainedCapacity(t *testing.T) {
	const size = maxSmoothWeightedStateEntries + 16
	selector := &WeightedRoundRobinSelector{}
	auths := weightedSyntheticPool(size, "claude")
	pick := func(candidates []*Auth) {
		t.Helper()
		if _, err := selector.Pick(t.Context(), "claude", "model", cliproxyexecutor.Options{}, candidates); err != nil {
			t.Fatal(err)
		}
	}
	pick(auths)
	pick(auths[1:])
	for _, state := range selector.states {
		if state.current[auths[0].ID] != 1-size {
			t.Fatalf("temporarily missing credential lost its credit: %d", state.current[auths[0].ID])
		}
	}
	for i := range size * 3 {
		pick([]*Auth{{ID: fmt.Sprintf("churn-%04d", i)}})
	}
	for _, state := range selector.states {
		if len(state.weights) > size*2 || len(state.current) > size*2 || len(state.generations) > size*2 {
			t.Fatalf(
				"retained state exceeded %d: weights=%d current=%d generations=%d",
				size*2, len(state.weights), len(state.current), len(state.generations),
			)
		}
	}
}

func TestWeightedFusionBindingOverloadReturnsToFairness(t *testing.T) {
	selector := &WeightedRoundRobinSelector{}
	auths := []*Auth{{ID: "a"}, {ID: "b"}}
	pinned := cliproxyexecutor.Options{Metadata: map[string]any{cliproxyexecutor.PinnedAuthMetadataKey: "a"}}
	for range 500 {
		picked, err := selector.Pick(t.Context(), "claude", "model", pinned, auths)
		if err != nil || picked.ID != "a" {
			t.Fatalf("binding lost during overload: %v, %v", picked, err)
		}
	}
	counts := make(map[string]int)
	for i := range 160 {
		picked, err := selector.Pick(t.Context(), "claude", "model", cliproxyexecutor.Options{}, auths)
		if err != nil {
			t.Fatal(err)
		}
		if i >= 80 {
			counts[picked.ID]++
		}
	}
	if counts["a"] != 40 || counts["b"] != 40 {
		t.Fatalf("unbound steady traffic = %#v, want equal distribution", counts)
	}
}
