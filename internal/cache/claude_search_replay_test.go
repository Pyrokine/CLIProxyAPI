package cache

import (
	"crypto/sha256"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestClaudeSearchReplayScopesAndBounds(t *testing.T) {
	cache := NewClaudeSearchReplayCache(2, time.Minute)
	scope := sha256.Sum256([]byte("fixture-a"))
	other := sha256.Sum256([]byte("fixture-b"))
	cache.Remember(scope, "first", "[]")
	cache.Remember(scope, "second", `[{"id":2}]`)
	cache.Remember(scope, "first", `[{"id":3}]`)
	cache.Remember(other, "second", `[{"id":4}]`)
	cache.Remember(scope, "oversized", strings.Repeat("x", MaxClaudeSearchReplayResultBytes+1))
	if got, ok := cache.Result(scope, "first"); !ok || got != "[]" {
		t.Fatal("cache lost the first owner's result")
	}
	if _, ok := cache.Result(scope, "second"); ok {
		t.Fatal("an evicted result from another scope was returned")
	}
	if got, ok := cache.Result(other, "second"); !ok || got != `[{"id":4}]` {
		t.Fatal("cache returned the wrong scope's result")
	}
	if _, ok := cache.Result(scope, "oversized"); ok || cache.entries.Len() != 2 {
		t.Fatal("cache exceeded its entry or result size bound")
	}
}

func TestClaudeSearchReplayExpiresWithoutExtendingOnRead(t *testing.T) {
	synctest.Test(
		t, func(t *testing.T) {
			cache := NewClaudeSearchReplayCache(1, time.Minute)
			scope := sha256.Sum256([]byte("fixture-expiry"))
			cache.Remember(scope, "tool-result", `[{}]`)
			time.Sleep(30 * time.Second)
			if _, found := cache.Result(scope, "tool-result"); !found {
				t.Fatal("result expired before its configured lifetime")
			}
			time.Sleep(30 * time.Second)
			synctest.Wait()
			if _, found := cache.Result(scope, "tool-result"); found || cache.entries.Len() != 0 {
				t.Fatal("a read extended the retained result lifetime")
			}
		},
	)
}
