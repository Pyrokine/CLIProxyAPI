package cache

import (
	"bytes"
	"testing"
)

func TestAntigravityReplayRejectsMixedChainAndKeepsOwnersSeparate(t *testing.T) {
	valid := []byte(`{"type":"function_call_part","name":"lookup","args":{}}`)
	for _, bad := range [][]byte{
		[]byte(`{`), []byte(`{"type":"unknown"}`),
		[]byte(`{"type":"thought_signature","thought_signature":"gemini#context_engineering_is_the_way_to_go"}`),
	} {
		if got, ok := normalizeAntigravityReasoningReplayItems([][]byte{valid, bad}); ok || len(got) > 0 {
			t.Fatalf("partial replay: %q", got)
		}
	}
	ctx := WithSignatureCacheScope(t.Context(), "owner-one", false)
	other := WithSignatureCacheScope(t.Context(), "owner-two", false)
	if AntigravityReplaySession(RequireSignatureCacheScope(t.Context()), "session") != "" {
		t.Fatal("request without a selected owner used the legacy session")
	}
	first := AntigravityReplaySession(ctx, "session")
	second := AntigravityReplaySession(other, "session")
	if first == second || first == "session" {
		t.Fatal("session identity not scoped")
	}
	if !CacheAntigravityReasoningReplayItems(t.Name(), first, [][]byte{valid}) {
		t.Fatal("cache write failed")
	}
	t.Cleanup(func() { DeleteAntigravityReasoningReplayItem(t.Name(), first) })
	if _, ok := GetAntigravityReasoningReplayItems(t.Name(), second); ok {
		t.Fatal("foreign replay")
	}
	if got, ok := GetAntigravityReasoningReplayItems(t.Name(), first); !ok || len(got) != 1 ||
		!bytes.Contains(got[0], []byte("lookup")) {
		t.Fatalf("chain missing %q", got)
	}
}
