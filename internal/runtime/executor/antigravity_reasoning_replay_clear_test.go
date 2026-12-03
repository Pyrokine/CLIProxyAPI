package executor

import (
	"context"
	"net/http"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/cache"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
)

func TestAntigravityCompactionFailureKeepsReplayState(t *testing.T) {
	ctx := context.WithValue(
		t.Context(),
		antigravityCompactionContextKey{},
		antigravityCompactionRequestContext{summary: true},
	)
	const model = "gemini-3-flash-agent"
	payload := []byte(
		`{"request":{"sessionId":"summary-read-only","contents":[{"role":"user","parts":[{"text":"hello"}]}]}}`,
	)
	req := cliproxyexecutor.Request{Payload: payload}
	opts := cliproxyexecutor.Options{}
	scope := antigravityReasoningReplayScopeFromRequest(ctx, model, req, opts, payload)
	item := []byte(
		`{"type":"thought_signature","contentIndex":0,"partIndex":0,"thoughtSignature":` +
			`"synthetic-signature-123456789"}`,
	)
	if !cache.AntigravityReasoningReplayItems(model, scope.sessionKey, [][]byte{item}) {
		t.Fatal("failed to seed synthetic replay state")
	}
	_, snapshot, found, err := cache.GetAntigravityReasoningReplayItemsWithSnapshotRequired(
		ctx,
		model,
		scope.sessionKey,
	)
	if err != nil || !found {
		t.Fatalf("failed to read seeded replay state: %v", err)
	}
	t.Cleanup(
		func() {
			_, _ = cache.DeleteAntigravityReasoningReplayItemsIfUnchanged(
				context.WithoutCancel(ctx),
				model,
				scope.sessionKey,
				snapshot,
			)
		},
	)
	_, readonly, _, err := applyAntigravityReasoningReplayCache(ctx, model, req, opts, payload)
	if err != nil || !readonly.readOnly || readonly.sessionKey != scope.sessionKey {
		t.Fatalf("compaction did not select read-only replay in the same session: %v", err)
	}
	readonly.cacheSnapshot = snapshot
	if err := clearAntigravityReasoningReplayOnInvalidSignature(
		ctx, readonly,
		http.StatusBadRequest, []byte(`{"error":"invalid thoughtSignature"}`),
	); err != nil {
		t.Fatal(err)
	}
	(&antigravityReasoningReplayAccumulator{scope: readonly, terminal: true}).commit(ctx)
	if items, ok := cache.GetAntigravityReasoningReplayItems(model, scope.sessionKey); !ok || len(items) != 1 {
		t.Fatal("read-only compaction changed the existing replay state")
	}
}
