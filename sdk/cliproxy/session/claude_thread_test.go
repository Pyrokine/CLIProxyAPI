package session

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"
)

func TestNativeClaudeThreadStoreBoundsAndExpiry(t *testing.T) {
	var store ClaudeThreadStore
	profile := ClaudeThreadProfile{AuthID: "owner", Betas: "fixture"}
	aliases := map[string]string{"alias": "tool"}
	if ok, err := store.Remember(t.Context(), "first", nil, profile, aliases); !ok || err != nil {
		t.Fatalf("remember = %t, %v", ok, err)
	}
	aliases["alias"] = "mutated"
	_, storedAliases, _ := store.Lookup("first", nil)
	if storedAliases["alias"] != "tool" {
		t.Fatal("caller mutated stored aliases")
	}
	storedAliases["alias"] = "mutated"
	_, storedAliases, _ = store.Lookup("first", nil)
	if storedAliases["alias"] != "tool" {
		t.Fatal("lookup leaked mutable alias state")
	}
	if ok, err := store.Remember(
		t.Context(), "first", nil, ClaudeThreadProfile{AuthID: "other"}, nil,
	); ok || err != nil {
		t.Fatalf("different owner replaced the same message ID: %t, %v", ok, err)
	}
	for i := range claudeThreadLimit {
		if ok, err := store.Remember(t.Context(), strconv.Itoa(i), nil, profile, nil); !ok || err != nil {
			t.Fatalf("remember %d = %t, %v", i, ok, err)
		}
	}
	if _, _, ok := store.Lookup("first", nil); ok || len(store.entries) != claudeThreadLimit {
		t.Fatalf("oldest record kept past bound: %t", ok)
	}
	entry := store.entries[claudeThreadCacheKey{id: "0"}]
	entry.expires = time.Now().Add(-time.Second)
	store.entries[claudeThreadCacheKey{id: "0"}] = entry
	if _, _, ok := store.Lookup("0", nil); ok {
		t.Fatal("expired owner was returned")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if ok, err := store.Remember(ctx, "canceled", nil, profile, nil); ok || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled remember = %t, %v", ok, err)
	}
}
