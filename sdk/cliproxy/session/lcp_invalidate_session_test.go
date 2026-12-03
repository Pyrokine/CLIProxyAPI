package session

import (
	"testing"
	"time"
)

func TestLCPUnbindKeepsLineageAndNewerBinding(t *testing.T) {
	matcher := NewMerklePrefixMatcher(time.Hour)
	const namespace = "provider::model::caller"
	turns := testTurns("one", "two", "three")
	first := matcher.BindWithResult(namespace, turns, "first")
	matcher.UnbindSessionBefore(namespace, first.SessionID, "first", first.AccessNumber)
	if ids, _, ok := matcher.LookupSession(first.SessionID); ok || len(ids) != 0 {
		t.Fatalf("lookup exposed unbound credential: %v", ids)
	}
	if match, ok := matcher.Match(namespace, turns); !ok || match.AuthID != "" || match.SessionID != first.SessionID {
		t.Fatalf("unbound lineage = %+v, %t", match, ok)
	}
	rebound := matcher.BindWithResult(namespace, turns, "second")
	if rebound.SessionID != first.SessionID {
		t.Fatalf("rebind changed lineage: %q, want %q", rebound.SessionID, first.SessionID)
	}
	matcher.UnbindSessionBefore(namespace, rebound.SessionID, "second", first.AccessNumber)
	if ids, _, ok := matcher.LookupSession(rebound.SessionID); !ok || len(ids) != 1 || ids[0] != "second" {
		t.Fatalf("late failure displaced current binding: %v, %t", ids, ok)
	}
}

func TestLCPCompactionIdentitySurvivesAppendBeforeBinding(t *testing.T) {
	matcher := NewMerklePrefixMatcher(time.Hour)
	const namespace = "provider::model::caller"
	parent := matcher.BindWithResult(namespace, testTurns("one", "two", "three", "four"), "auth")
	first, ok := matcher.Match(namespace, testTurns("summary", "three", "four", "five"))
	if !ok || !first.IsCompaction || first.ParentSessionID != parent.SessionID {
		t.Fatalf("initial compaction = %+v, %t", first, ok)
	}
	extended, ok := matcher.Match(namespace, testTurns("summary", "three", "four", "five", "six"))
	if !ok || !extended.IsCompaction || extended.SessionID != first.SessionID {
		t.Fatalf("extended compaction = %+v, %t, want %s", extended, ok, first.SessionID)
	}
}
