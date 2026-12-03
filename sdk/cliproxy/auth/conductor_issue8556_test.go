package auth

import (
	"errors"
	"testing"
)

func TestRegisterWithExpectedAbsencePreservesPublishedCredential(t *testing.T) {
	manager := NewManager(nil, nil, nil)
	first := &Auth{ID: "fixture", Provider: "codex", Status: StatusActive, Label: "current"}
	if _, err := manager.Register(t.Context(), first); err != nil {
		t.Fatal(err)
	}
	ctx := WithExpectedAuthGeneration(t.Context(), 0)
	if _, err := manager.Register(ctx, &Auth{ID: first.ID, Provider: "codex", Label: "stale"}); !errors.Is(
		err,
		ErrAuthGenerationConflict,
	) {
		t.Fatalf("watcher register error = %v", err)
	}
	if current, ok := manager.GetByID(first.ID); !ok || current.Label != first.Label {
		t.Fatalf("registration replaced current auth: %v", current)
	}
	if added, err := manager.Register(ctx, &Auth{ID: "new-fixture", Provider: "codex"}); err != nil || added == nil {
		t.Fatalf("register absent credential = %v, %v", added, err)
	}
}
