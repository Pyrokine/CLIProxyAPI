package cache

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	homekv "github.com/Pyrokine/CLIProxyAPI/v6/internal/home"
	"github.com/tidwall/gjson"
)

type fakeAntigravityReasoningReplayKVClient struct {
	mu          sync.Mutex
	values      map[string][]byte
	getCount    int
	expireCount int
	expireTTL   time.Duration
	setOptions  homekv.KVSetOptions
	getErr      error
	casErr      error
}

func newFakeAntigravityReasoningReplayKVClient() *fakeAntigravityReasoningReplayKVClient {
	return &fakeAntigravityReasoningReplayKVClient{values: make(map[string][]byte)}
}

func (c *fakeAntigravityReasoningReplayKVClient) Enabled() bool {
	return true
}

func (c *fakeAntigravityReasoningReplayKVClient) HeartbeatOK() bool {
	return true
}

func (c *fakeAntigravityReasoningReplayKVClient) KVGet(_ context.Context, key string) ([]byte, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.getCount++
	if c.getErr != nil {
		return nil, false, c.getErr
	}
	value, ok := c.values[key]
	return append([]byte(nil), value...), ok, nil
}

func (c *fakeAntigravityReasoningReplayKVClient) KVSet(
	_ context.Context,
	key string,
	value []byte,
	opts homekv.KVSetOptions,
) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.setOptions = opts
	c.values[key] = append([]byte(nil), value...)
	return true, nil
}

func (c *fakeAntigravityReasoningReplayKVClient) KVCompareAndSwap(
	_ context.Context,
	key string,
	expected []byte,
	expectedExists bool,
	value []byte,
	_ time.Duration,
) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.casErr != nil {
		return false, c.casErr
	}
	current, exists := c.values[key]
	if exists != expectedExists || (exists && !bytes.Equal(current, expected)) {
		return false, nil
	}
	c.values[key] = append([]byte(nil), value...)
	return true, nil
}

func (c *fakeAntigravityReasoningReplayKVClient) KVDel(_ context.Context, keys ...string) (int64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var deleted int64
	for _, key := range keys {
		if _, ok := c.values[key]; ok {
			delete(c.values, key)
			deleted++
		}
	}
	return deleted, nil
}

func (c *fakeAntigravityReasoningReplayKVClient) KVExpire(
	_ context.Context,
	_ string,
	ttl time.Duration,
) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.expireCount++
	c.expireTTL = ttl
	return true, nil
}

func useFakeAntigravityReasoningReplayKVClient(
	t *testing.T,
	client *fakeAntigravityReasoningReplayKVClient,
	homeMode bool,
) {
	t.Helper()
	previous := currentAntigravityReasoningReplayKVClient
	currentAntigravityReasoningReplayKVClient = func() (antigravityReasoningReplayKVClient, bool, error) {
		return client, homeMode, nil
	}
	t.Cleanup(
		func() {
			currentAntigravityReasoningReplayKVClient = previous
		},
	)
}

func antigravityReplayTestItem(signature string) []byte {
	return []byte(`{"type":"thought_signature","contentIndex":1,"partIndex":0,"thoughtSignature":"` + signature + `"}`)
}

func rawReasoningReplayHomeFixture(items ...[]byte) []byte {
	raw := append([]byte("[\n"), bytes.Join(items, []byte(",\n"))...)
	return append(raw, '\n', ']')
}

func TestAntigravityReasoningReplayReadOnlyMissDoesNotReserve(t *testing.T) {
	const model, session = "gemini-3.6-flash-high", "readonly-miss"
	client := newFakeAntigravityReasoningReplayKVClient()
	homeCtx := homekv.WithClientScope(t.Context(), homekv.ClientScope{Client: client, ID: t.Name(), Enabled: true})
	localCtx := homekv.WithClientScope(t.Context(), homekv.ClientScope{ID: t.Name()})
	for _, ctx := range []context.Context{homeCtx, localCtx} {
		if items, found, err := GetAntigravityReasoningReplayItemsRequired(ctx, model, session); err != nil ||
			found || items != nil {
			t.Fatalf("read-only miss got items=%q, found=%v, err=%v", items, found, err)
		}
	}
	localKey := antigravityReasoningReplayLocalCacheKey(t.Name(), antigravityReasoningReplayCacheKey(model, session))
	antigravityReasoningReplayMu.Lock()
	_, reserved := antigravityReasoningReplayEntries[localKey]
	antigravityReasoningReplayMu.Unlock()
	if reserved || len(client.values) != 0 || client.expireCount != 0 {
		t.Fatal("read-only miss changed replay state")
	}
}

func TestAntigravityReasoningReplayConditionalMutationRejectsStaleLocalSnapshot(t *testing.T) {
	ClearAntigravityReasoningReplayCache()
	t.Cleanup(ClearAntigravityReasoningReplayCache)
	const model, session = "gemini-3.6-flash-high", "stale-local"
	oldItem := antigravityReplayTestItem("old-local-signature-123456")
	newItem := antigravityReplayTestItem("new-local-signature-123456")
	staleItem := antigravityReplayTestItem("stale-local-signature-123456")
	if !AntigravityReasoningReplayItems(model, session, [][]byte{oldItem}) {
		t.Fatal("initial cache write failed")
	}
	_, snapshot, found, errGet := GetAntigravityReasoningReplayItemsWithSnapshotRequired(
		context.Background(), model, session,
	)
	if errGet != nil || !found {
		t.Fatalf("snapshot read failed: found=%v err=%v", found, errGet)
	}
	if !AntigravityReasoningReplayItems(model, session, [][]byte{newItem}) {
		t.Fatal("newer cache write failed")
	}
	if swapped, errSwap := ReplaceAntigravityReasoningReplayItemsIfUnchanged(
		context.Background(), model, session, snapshot, [][]byte{staleItem},
	); errSwap != nil || swapped {
		t.Fatalf("stale replace = %v, %v; want false, nil", swapped, errSwap)
	}
	if deleted, errDelete := DeleteAntigravityReasoningReplayItemsIfUnchanged(
		context.Background(), model, session, snapshot,
	); errDelete != nil || deleted {
		t.Fatalf("stale delete = %v, %v; want false, nil", deleted, errDelete)
	}
	items, ok := GetAntigravityReasoningReplayItems(model, session)
	if !ok || len(items) != 1 || !bytes.Contains(items[0], []byte("new-local-signature")) {
		t.Fatalf("newer state was lost: %q, found=%v", items, ok)
	}
}

func TestAntigravityReasoningReplayNonPrefixReplaceRotatesLocalBranch(t *testing.T) {
	ClearAntigravityReasoningReplayCache()
	t.Cleanup(ClearAntigravityReasoningReplayCache)
	const model, session = "gemini-3.6-flash-high", "non-prefix-local"
	oldItem := antigravityReplayTestItem("non-prefix-old-signature-123456")
	newItem := antigravityReplayTestItem("non-prefix-new-signature-123456")
	latestItem := antigravityReplayTestItem("non-prefix-latest-signature-123456")
	if !AntigravityReasoningReplayItems(model, session, [][]byte{oldItem}) {
		t.Fatal("old local write failed")
	}
	_, firstSnapshot, _, errFirstGet := GetAntigravityReasoningReplayItemsWithSnapshotRequired(
		context.Background(), model, session,
	)
	_, staleSnapshot, _, errStaleGet := GetAntigravityReasoningReplayItemsWithSnapshotRequired(
		context.Background(), model, session,
	)
	if errFirstGet != nil || errStaleGet != nil {
		t.Fatalf("snapshot reads failed: %v, %v", errFirstGet, errStaleGet)
	}
	if swapped, errSwap := ReplaceAntigravityReasoningReplayItemsIfUnchanged(
		context.Background(), model, session, firstSnapshot, [][]byte{newItem},
	); errSwap != nil || !swapped {
		t.Fatalf("non-prefix local replace = %v, %v", swapped, errSwap)
	}
	if swapped, errSwap := ReplaceAntigravityReasoningReplayItemsIfUnchanged(
		context.Background(), model, session, staleSnapshot, [][]byte{newItem, latestItem},
	); errSwap != nil || swapped {
		t.Fatalf("stale local descendant crossed non-prefix reset: swapped=%v err=%v", swapped, errSwap)
	}
}

func TestAntigravityReasoningReplayConditionalReplaceAcceptsDescendantLocalChain(t *testing.T) {
	ClearAntigravityReasoningReplayCache()
	t.Cleanup(ClearAntigravityReasoningReplayCache)
	const model, session = "gemini-3.6-flash-high", "descendant-local"
	prefix := antigravityReplayTestItem("descendant-prefix-signature-123456")
	middle := antigravityReplayTestItem("descendant-middle-signature-123456")
	latest := antigravityReplayTestItem("descendant-latest-signature-123456")
	if !AntigravityReasoningReplayItems(model, session, [][]byte{prefix}) {
		t.Fatal("prefix write failed")
	}
	_, staleSnapshot, found, errGet := GetAntigravityReasoningReplayItemsWithSnapshotRequired(
		context.Background(), model, session,
	)
	if errGet != nil || !found {
		t.Fatalf("prefix snapshot failed: found=%v err=%v", found, errGet)
	}
	_, firstSnapshot, _, errFirstGet := GetAntigravityReasoningReplayItemsWithSnapshotRequired(
		context.Background(), model, session,
	)
	if errFirstGet != nil {
		t.Fatal(errFirstGet)
	}
	if swapped, errSwap := ReplaceAntigravityReasoningReplayItemsIfUnchanged(
		context.Background(), model, session, firstSnapshot, [][]byte{prefix, middle},
	); errSwap != nil || !swapped {
		t.Fatalf("middle conditional write = %v, %v", swapped, errSwap)
	}
	if swapped, errSwap := ReplaceAntigravityReasoningReplayItemsIfUnchanged(
		context.Background(), model, session, staleSnapshot, [][]byte{prefix, middle, latest},
	); errSwap != nil || !swapped {
		t.Fatalf("descendant local replace = %v, %v; want true, nil", swapped, errSwap)
	}
	items, ok := GetAntigravityReasoningReplayItems(model, session)
	if !ok || len(items) != 3 {
		t.Fatalf("descendant local chain = %d items, found=%v", len(items), ok)
	}
}

func TestAntigravityReasoningReplayDescendantMergeRejectsResetBranchABA(t *testing.T) {
	ClearAntigravityReasoningReplayCache()
	t.Cleanup(ClearAntigravityReasoningReplayCache)
	const model, session = "gemini-3.6-flash-high", "descendant-reset-aba"
	prefix := antigravityReplayTestItem("reset-prefix-signature-123456")
	middle := antigravityReplayTestItem("reset-middle-signature-123456")
	staleLatest := antigravityReplayTestItem("reset-stale-signature-123456")
	if !AntigravityReasoningReplayItems(model, session, [][]byte{prefix}) {
		t.Fatal("prefix write failed")
	}
	_, staleSnapshot, _, errStaleGet := GetAntigravityReasoningReplayItemsWithSnapshotRequired(
		context.Background(), model, session,
	)
	_, firstSnapshot, _, errFirstGet := GetAntigravityReasoningReplayItemsWithSnapshotRequired(
		context.Background(), model, session,
	)
	if errStaleGet != nil || errFirstGet != nil {
		t.Fatalf("snapshot reads failed: %v, %v", errStaleGet, errFirstGet)
	}
	if swapped, errSwap := ReplaceAntigravityReasoningReplayItemsIfUnchanged(
		context.Background(), model, session, firstSnapshot, [][]byte{prefix, middle},
	); errSwap != nil || !swapped {
		t.Fatalf("middle write = %v, %v", swapped, errSwap)
	}
	_, currentSnapshot, _, errCurrentGet := GetAntigravityReasoningReplayItemsWithSnapshotRequired(
		context.Background(), model, session,
	)
	if errCurrentGet != nil {
		t.Fatal(errCurrentGet)
	}
	if deleted, errDelete := DeleteAntigravityReasoningReplayItemsIfUnchanged(
		context.Background(), model, session, currentSnapshot,
	); errDelete != nil || !deleted {
		t.Fatalf("branch reset = %v, %v", deleted, errDelete)
	}
	_, resetSnapshot, _, errResetGet := GetAntigravityReasoningReplayItemsWithSnapshotRequired(
		context.Background(), model, session,
	)
	if errResetGet != nil {
		t.Fatal(errResetGet)
	}
	if swapped, errSwap := ReplaceAntigravityReasoningReplayItemsIfUnchanged(
		context.Background(), model, session, resetSnapshot, [][]byte{prefix},
	); errSwap != nil || !swapped {
		t.Fatalf("new branch prefix write = %v, %v", swapped, errSwap)
	}
	if swapped, errSwap := ReplaceAntigravityReasoningReplayItemsIfUnchanged(
		context.Background(), model, session, staleSnapshot, [][]byte{prefix, staleLatest},
	); errSwap != nil || swapped {
		t.Fatalf("stale descendant crossed reset branch: swapped=%v err=%v", swapped, errSwap)
	}
}

func TestAntigravityReasoningReplayConditionalDeleteTombstoneBlocksStaleFirstWriter(t *testing.T) {
	ClearAntigravityReasoningReplayCache()
	t.Cleanup(ClearAntigravityReasoningReplayCache)
	const model, session = "gemini-3.6-flash-high", "stale-first-writer"
	_, staleSnapshot, found, errGet := GetAntigravityReasoningReplayItemsWithSnapshotRequired(
		context.Background(), model, session,
	)
	if errGet != nil || found {
		t.Fatalf("initial absent snapshot = found %v, err %v", found, errGet)
	}
	_, clearSnapshot, _, errClearGet := GetAntigravityReasoningReplayItemsWithSnapshotRequired(
		context.Background(), model, session,
	)
	if errClearGet != nil {
		t.Fatal(errClearGet)
	}
	if deleted, errDelete := DeleteAntigravityReasoningReplayItemsIfUnchanged(
		context.Background(), model, session, clearSnapshot,
	); errDelete != nil || !deleted {
		t.Fatalf("conditional empty clear = %v, %v; want true, nil", deleted, errDelete)
	}
	staleItem := antigravityReplayTestItem("stale-first-writer-signature-123456")
	if swapped, errSwap := ReplaceAntigravityReasoningReplayItemsIfUnchanged(
		context.Background(), model, session, staleSnapshot, [][]byte{staleItem},
	); errSwap != nil || swapped {
		t.Fatalf("stale first write = %v, %v; want false, nil", swapped, errSwap)
	}
}

func TestAntigravityReasoningReplayEvictedTombstoneStillBlocksStaleFirstWriter(t *testing.T) {
	ClearAntigravityReasoningReplayCache()
	t.Cleanup(ClearAntigravityReasoningReplayCache)
	const model, session = "gemini-3.6-flash-high", "evicted-stale-first-writer"
	_, staleSnapshot, found, errGet := GetAntigravityReasoningReplayItemsWithSnapshotRequired(
		context.Background(), model, session,
	)
	if errGet != nil || found {
		t.Fatalf("initial absent snapshot = found %v, err %v", found, errGet)
	}
	_, clearSnapshot, _, errClearGet := GetAntigravityReasoningReplayItemsWithSnapshotRequired(
		context.Background(), model, session,
	)
	if errClearGet != nil {
		t.Fatal(errClearGet)
	}
	if deleted, errDelete := DeleteAntigravityReasoningReplayItemsIfUnchanged(
		context.Background(), model, session, clearSnapshot,
	); errDelete != nil || !deleted {
		t.Fatalf("conditional clear = %v, %v", deleted, errDelete)
	}
	antigravityReasoningReplayMu.Lock()
	evictOldestAntigravityReasoningReplayEntries(1)
	antigravityReasoningReplayMu.Unlock()
	staleItem := antigravityReplayTestItem("evicted-stale-first-writer-signature-123456")
	if swapped, errSwap := ReplaceAntigravityReasoningReplayItemsIfUnchanged(
		context.Background(), model, session, staleSnapshot, [][]byte{staleItem},
	); errSwap != nil || swapped {
		t.Fatalf("stale first writer crossed tombstone eviction: swapped=%v err=%v", swapped, errSwap)
	}
}

func TestAntigravityReasoningReplayUnrelatedEvictionDoesNotBlockAbsentSnapshot(t *testing.T) {
	ClearAntigravityReasoningReplayCache()
	t.Cleanup(ClearAntigravityReasoningReplayCache)
	const model = "gemini-3.6-flash-high"
	liveItem := antigravityReplayTestItem("evicted-live-signature-123456")
	if !AntigravityReasoningReplayItems(model, "older-live-entry", [][]byte{liveItem}) {
		t.Fatal("live entry write failed")
	}
	_, snapshot, found, errGet := GetAntigravityReasoningReplayItemsWithSnapshotRequired(
		context.Background(), model, "untouched-absent-session",
	)
	if errGet != nil || found {
		t.Fatalf("initial absent snapshot = found %v, err %v", found, errGet)
	}
	antigravityReasoningReplayMu.Lock()
	evictOldestAntigravityReasoningReplayEntries(1)
	antigravityReasoningReplayMu.Unlock()
	firstItem := antigravityReplayTestItem("first-write-after-unrelated-eviction-123456")
	if swapped, errSwap := ReplaceAntigravityReasoningReplayItemsIfUnchanged(
		context.Background(), model, "untouched-absent-session", snapshot, [][]byte{firstItem},
	); errSwap != nil || !swapped {
		t.Fatalf("unrelated eviction blocked first write: swapped=%v err=%v", swapped, errSwap)
	}
}

func TestAntigravityReasoningReplayHomeAbsentSnapshotIsFenced(t *testing.T) {
	client := newFakeAntigravityReasoningReplayKVClient()
	useFakeAntigravityReasoningReplayKVClient(t, client, true)
	const model, session = "gemini-3.6-flash-high", "home-absent-fence"
	_, snapshot, found, errGet := GetAntigravityReasoningReplayItemsWithSnapshotRequired(
		context.Background(), model, session,
	)
	if errGet != nil {
		t.Fatalf("fenced Home miss error = %v", errGet)
	}
	if found || !snapshot.found || len(snapshot.raw) == 0 {
		t.Fatalf(
			"fenced Home miss = found %v snapshotFound %v raw %d", found, snapshot.found, len(snapshot.raw),
		)
	}
	key := antigravityReasoningReplayKVKey(model, session)
	client.mu.Lock()
	client.values[key] = []byte(`[[123]]`)
	delete(client.values, key)
	client.mu.Unlock()
	item := antigravityReplayTestItem("home-absent-stale-signature-123456")
	if swapped, errSwap := ReplaceAntigravityReasoningReplayItemsIfUnchanged(
		context.Background(), model, session, snapshot, [][]byte{item},
	); errSwap != nil || swapped {
		t.Fatalf("stale Home absent snapshot crossed value expiry: swapped=%v err=%v", swapped, errSwap)
	}
}

func TestAntigravityReasoningReplayConditionalMutationRejectsStaleHomeSnapshot(t *testing.T) {
	client := newFakeAntigravityReasoningReplayKVClient()
	useFakeAntigravityReasoningReplayKVClient(t, client, true)
	const model, session = "gemini-3.6-flash-high", "stale-home"
	oldItem := antigravityReplayTestItem("old-home-signature-123456")
	newItem := antigravityReplayTestItem("new-home-signature-123456")
	staleItem := antigravityReplayTestItem("stale-home-signature-123456")
	if !AntigravityReasoningReplayItems(model, session, [][]byte{oldItem}) {
		t.Fatal("initial Home write failed")
	}
	_, snapshot, found, errGet := GetAntigravityReasoningReplayItemsWithSnapshotRequired(
		context.Background(), model, session,
	)
	if errGet != nil || !found {
		t.Fatalf("Home snapshot read failed: found=%v err=%v", found, errGet)
	}
	if !AntigravityReasoningReplayItems(model, session, [][]byte{newItem}) {
		t.Fatal("newer Home write failed")
	}
	if swapped, errSwap := ReplaceAntigravityReasoningReplayItemsIfUnchanged(
		context.Background(), model, session, snapshot, [][]byte{staleItem},
	); errSwap != nil || swapped {
		t.Fatalf("stale Home replace = %v, %v; want false, nil", swapped, errSwap)
	}
	if deleted, errDelete := DeleteAntigravityReasoningReplayItemsIfUnchanged(
		context.Background(), model, session, snapshot,
	); errDelete != nil || deleted {
		t.Fatalf("stale Home delete = %v, %v; want false, nil", deleted, errDelete)
	}
	items, ok := GetAntigravityReasoningReplayItems(model, session)
	if !ok || len(items) != 1 || !bytes.Contains(items[0], []byte("new-home-signature")) {
		t.Fatalf("newer Home state was lost: %q, found=%v", items, ok)
	}
}

func TestAntigravityReasoningReplayNonPrefixReplaceRotatesHomeBranch(t *testing.T) {
	client := newFakeAntigravityReasoningReplayKVClient()
	useFakeAntigravityReasoningReplayKVClient(t, client, true)
	const model, session = "gemini-3.6-flash-high", "non-prefix-home"
	oldItem := antigravityReplayTestItem("non-prefix-home-old-123456")
	newItem := antigravityReplayTestItem("non-prefix-home-new-123456")
	latestItem := antigravityReplayTestItem("non-prefix-home-latest-123456")
	if !AntigravityReasoningReplayItems(model, session, [][]byte{oldItem}) {
		t.Fatal("old Home write failed")
	}
	_, firstSnapshot, _, errFirstGet := GetAntigravityReasoningReplayItemsWithSnapshotRequired(
		context.Background(), model, session,
	)
	_, staleSnapshot, _, errStaleGet := GetAntigravityReasoningReplayItemsWithSnapshotRequired(
		context.Background(), model, session,
	)
	if errFirstGet != nil || errStaleGet != nil {
		t.Fatalf("Home snapshot reads failed: %v, %v", errFirstGet, errStaleGet)
	}
	if swapped, errSwap := ReplaceAntigravityReasoningReplayItemsIfUnchanged(
		context.Background(), model, session, firstSnapshot, [][]byte{newItem},
	); errSwap != nil || !swapped {
		t.Fatalf("non-prefix Home replace = %v, %v", swapped, errSwap)
	}
	if swapped, errSwap := ReplaceAntigravityReasoningReplayItemsIfUnchanged(
		context.Background(), model, session, staleSnapshot, [][]byte{newItem, latestItem},
	); errSwap != nil || swapped {
		t.Fatalf("stale Home descendant crossed non-prefix reset: swapped=%v err=%v", swapped, errSwap)
	}
}

func TestAntigravityReasoningReplayConditionalReplaceAcceptsDescendantHomeChain(t *testing.T) {
	client := newFakeAntigravityReasoningReplayKVClient()
	useFakeAntigravityReasoningReplayKVClient(t, client, true)
	const model, session = "gemini-3.6-flash-high", "descendant-home"
	prefix := antigravityReplayTestItem("home-descendant-prefix-123456")
	middle := antigravityReplayTestItem("home-descendant-middle-123456")
	latest := antigravityReplayTestItem("home-descendant-latest-123456")
	if !AntigravityReasoningReplayItems(model, session, [][]byte{prefix}) {
		t.Fatal("Home prefix write failed")
	}
	_, staleSnapshot, found, errGet := GetAntigravityReasoningReplayItemsWithSnapshotRequired(
		context.Background(), model, session,
	)
	if errGet != nil || !found {
		t.Fatalf("Home prefix snapshot failed: found=%v err=%v", found, errGet)
	}
	_, firstSnapshot, _, errFirstGet := GetAntigravityReasoningReplayItemsWithSnapshotRequired(
		context.Background(), model, session,
	)
	if errFirstGet != nil {
		t.Fatal(errFirstGet)
	}
	if swapped, errSwap := ReplaceAntigravityReasoningReplayItemsIfUnchanged(
		context.Background(), model, session, firstSnapshot, [][]byte{prefix, middle},
	); errSwap != nil || !swapped {
		t.Fatalf("Home middle conditional write = %v, %v", swapped, errSwap)
	}
	if swapped, errSwap := ReplaceAntigravityReasoningReplayItemsIfUnchanged(
		context.Background(), model, session, staleSnapshot, [][]byte{prefix, middle, latest},
	); errSwap != nil || !swapped {
		t.Fatalf("descendant Home replace = %v, %v; want true, nil", swapped, errSwap)
	}
	items, ok := GetAntigravityReasoningReplayItems(model, session)
	if !ok || len(items) != 3 {
		t.Fatalf("descendant Home chain = %d items, found=%v", len(items), ok)
	}
}

func TestAntigravityReasoningReplayHomeGenerationRejectsSuccessfulValueABA(t *testing.T) {
	client := newFakeAntigravityReasoningReplayKVClient()
	useFakeAntigravityReasoningReplayKVClient(t, client, true)
	const model, session = "gemini-3.6-flash-high", "home-aba"
	itemA := antigravityReplayTestItem("home-aba-signature-a-123456")
	itemB := antigravityReplayTestItem("home-aba-signature-b-123456")
	if !AntigravityReasoningReplayItems(model, session, [][]byte{itemA}) {
		t.Fatal("initial A write failed")
	}
	_, staleSnapshot, found, errGet := GetAntigravityReasoningReplayItemsWithSnapshotRequired(
		context.Background(), model, session,
	)
	if errGet != nil || !found {
		t.Fatalf("A snapshot read failed: found=%v err=%v", found, errGet)
	}
	if !AntigravityReasoningReplayItems(
		model, session, [][]byte{itemB},
	) || !AntigravityReasoningReplayItems(model, session, [][]byte{itemA}) {
		t.Fatal("B to A rewrite failed")
	}
	if swapped, errSwap := ReplaceAntigravityReasoningReplayItemsIfUnchanged(
		context.Background(), model, session, staleSnapshot, [][]byte{itemB},
	); errSwap != nil || swapped {
		t.Fatalf("stale A snapshot passed Home ABA guard: swapped=%v err=%v", swapped, errSwap)
	}
}

// noinspection GoDirectComparisonOfErrors
func TestAntigravityReasoningReplayHomeReadFailurePreservesNewerState(t *testing.T) {
	client := newFakeAntigravityReasoningReplayKVClient()
	ctx := homekv.WithClientScope(t.Context(), homekv.ClientScope{Client: client, ID: t.Name(), Enabled: true})
	const model, session = "gemini-3.6-flash-high", "home-read-recovery"
	failure := fmt.Errorf("synthetic Home read failure")
	client.getErr = failure
	_, snapshot, found, err := GetAntigravityReasoningReplayItemsWithSnapshotRequired(ctx, model, session)
	if err != failure || found {
		t.Fatalf("failed Home read: found=%v err=%v", found, err)
	}
	client.mu.Lock()
	client.getErr = nil
	client.mu.Unlock()
	latest := antigravityReplayTestItem("newer-home-recovery-signature-123456")
	if !CacheAntigravityReasoningReplayItemsBestEffort(ctx, model, session, [][]byte{latest}) {
		t.Fatal("newer Home write failed")
	}
	key := antigravityReasoningReplayKVKey(model, session)
	before, exists, err := client.KVGet(ctx, key)
	if err != nil || !exists {
		t.Fatalf("newer Home value missing: exists=%v err=%v", exists, err)
	}
	stale := antigravityReplayTestItem("stale-home-recovery-signature-123456")
	if replaced, err := ReplaceAntigravityReasoningReplayItemsIfUnchanged(
		ctx, model, session, snapshot, [][]byte{stale},
	); err != nil || replaced {
		t.Fatalf("failed-read snapshot replaced newer state: replaced=%v err=%v", replaced, err)
	}
	if deleted, err := DeleteAntigravityReasoningReplayItemsIfUnchanged(ctx, model, session, snapshot); err != nil ||
		deleted {
		t.Fatalf("failed-read snapshot deleted newer state: deleted=%v err=%v", deleted, err)
	}
	after, exists, err := client.KVGet(ctx, key)
	if err != nil || !exists || !bytes.Equal(after, before) {
		t.Fatalf("failed-read mutation changed the stored value: exists=%v err=%v", exists, err)
	}
	items, _, found, err := GetAntigravityReasoningReplayItemsWithSnapshotRequired(ctx, model, session)
	if err != nil || !found || len(items) != 1 ||
		gjson.GetBytes(items[0], "thoughtSignature").String() != gjson.GetBytes(latest, "thoughtSignature").String() {
		t.Fatalf("newer Home state changed: items=%q found=%v err=%v", items, found, err)
	}
}

func TestAntigravityReasoningReplayHomeReportsCASErrors(t *testing.T) {
	client := newFakeAntigravityReasoningReplayKVClient()
	client.casErr = fmt.Errorf("ERR unknown command 'cas'")
	useFakeAntigravityReasoningReplayKVClient(t, client, true)
	const model, session = "gemini-3.6-flash-high", "home-cas-error"

	_, _, found, errGet := GetAntigravityReasoningReplayItemsWithSnapshotRequired(context.Background(), model, session)
	if errGet == nil || found {
		t.Fatalf("Home CAS read reservation = found %v, err %v; want false and error", found, errGet)
	}

	snapshot := AntigravityReasoningReplaySnapshot{loaded: true}
	if _, errReplace := ReplaceAntigravityReasoningReplayItemsIfUnchanged(
		context.Background(), model, session, snapshot,
		[][]byte{antigravityReplayTestItem("home-cas-error-sig-1")},
	); errReplace == nil {
		t.Fatal("Home CAS replace error = nil")
	}
	if _, errDelete := DeleteAntigravityReasoningReplayItemsIfUnchanged(
		context.Background(), model, session, snapshot,
	); errDelete == nil {
		t.Fatal("Home CAS delete error = nil")
	}
}

func TestAntigravityReasoningReplayHomeCASRetryReadsDirectArray(t *testing.T) {
	const model, session = "gemini-3.6-flash-high", "home-mixed-version-cas"
	client := newFakeAntigravityReasoningReplayKVClient()
	ctx := homekv.WithClientScope(t.Context(), homekv.ClientScope{Client: client, ID: t.Name(), Enabled: true})
	first := antigravityReplayTestItem("prefix-signature-123456")
	second := antigravityReplayTestItem("descendant-signature-123456")
	third := antigravityReplayTestItem("next-signature-123456")
	if !CacheAntigravityReasoningReplayItemsBestEffort(ctx, model, session, [][]byte{first}) {
		t.Fatal("initial Home write failed")
	}
	_, snapshot, found, err := GetAntigravityReasoningReplayItemsWithSnapshotRequired(ctx, model, session)
	if err != nil || !found {
		t.Fatalf("initial read: found=%v, err=%v", found, err)
	}
	key := antigravityReasoningReplayKVKey(model, session)
	marker := []byte(fmt.Sprintf(
		`{"type":%q,"generation":"descendant","branch":%q}`,
		antigravityReasoningReplayGenerationItemType, snapshot.branch,
	))
	client.values[key] = rawReasoningReplayHomeFixture(marker, first, second)
	updated, err := ReplaceAntigravityReasoningReplayItemsIfUnchanged(
		ctx, model, session, snapshot,
		[][]byte{first, second, third},
	)
	if err != nil || !updated {
		t.Fatalf("append after cross-format CAS conflict = %v, %v", updated, err)
	}
	var legacy [][]byte
	if err := json.Unmarshal(client.values[key], &legacy); err != nil || len(legacy) != 4 {
		t.Fatalf("legacy reader of CAS value got %d items, err=%v", len(legacy), err)
	}
	if gjson.GetBytes(legacy[0], "branch").String() != snapshot.branch ||
		gjson.GetBytes(legacy[3], "thoughtSignature").String() != "next-signature-123456" {
		t.Fatal("descendant CAS discarded the branch or the appended item")
	}
}

func TestAntigravityReasoningReplayHomeCASRetryRejectsOversizedValue(t *testing.T) {
	client := newFakeAntigravityReasoningReplayKVClient()
	useFakeAntigravityReasoningReplayKVClient(t, client, true)
	const model, session = "gemini-3.6-flash-high", "oversized-home-cas"
	prefix := antigravityReplayTestItem("oversized-home-prefix-123456")
	latest := antigravityReplayTestItem("oversized-home-latest-123456")
	if !AntigravityReasoningReplayItems(model, session, [][]byte{prefix}) {
		t.Fatal("Home prefix write failed")
	}
	_, snapshot, found, errGet := GetAntigravityReasoningReplayItemsWithSnapshotRequired(
		context.Background(), model, session,
	)
	if errGet != nil || !found {
		t.Fatalf("Home snapshot read failed: found=%v err=%v", found, errGet)
	}
	oversized, errMarshal := marshalAntigravityReasoningReplayHomeValue([][]byte{prefix}, snapshot.branch)
	if errMarshal != nil {
		t.Fatal(errMarshal)
	}
	oversized = append(
		oversized, bytes.Repeat([]byte(" "), antigravityReasoningReplayCacheMaxSerializedBytes-len(oversized)+1)...,
	)
	key := antigravityReasoningReplayKVKey(model, session)
	client.values[key] = oversized
	if swapped, errSwap := ReplaceAntigravityReasoningReplayItemsIfUnchanged(
		context.Background(), model, session, snapshot, [][]byte{prefix, latest},
	); errSwap != nil || swapped {
		t.Fatalf("oversized Home CAS retry = swapped %v, err %v; want false, nil", swapped, errSwap)
	}
	if got := len(client.values[key]); got <= antigravityReasoningReplayCacheMaxSerializedBytes {
		t.Fatalf("oversized value was unexpectedly replaced: %d", got)
	}
}

func TestAntigravityReasoningReplayLocalTombstonesStayWithinEntryBound(t *testing.T) {
	ClearAntigravityReasoningReplayCache()
	t.Cleanup(ClearAntigravityReasoningReplayCache)
	for index := 0; index <= antigravityReasoningReplayCacheMaxEntries; index++ {
		if errDelete := DeleteAntigravityReasoningReplayItemRequired(
			context.Background(), "gemini-3.6-flash-high", fmt.Sprintf("tombstone-%d", index),
		); errDelete != nil {
			t.Fatal(errDelete)
		}
	}
	antigravityReasoningReplayMu.Lock()
	entryCount := len(antigravityReasoningReplayEntries)
	antigravityReasoningReplayMu.Unlock()
	if entryCount > antigravityReasoningReplayCacheMaxEntries {
		t.Fatalf("local tombstone count = %d, max %d", entryCount, antigravityReasoningReplayCacheMaxEntries)
	}
}

func TestAntigravityReasoningReplayLocalAbsenceReservationsStayWithinEntryBound(t *testing.T) {
	ClearAntigravityReasoningReplayCache()
	t.Cleanup(ClearAntigravityReasoningReplayCache)
	const model = "gemini-3.6-flash-high"
	latestSession := ""
	for index := 0; index <= antigravityReasoningReplayCacheMaxEntries; index++ {
		latestSession = fmt.Sprintf("absent-reservation-%d", index)
		if _, _, found, errGet := GetAntigravityReasoningReplayItemsWithSnapshotRequired(
			context.Background(), model, latestSession,
		); errGet != nil || found {
			t.Fatalf("absence reservation %d = found %v, err %v", index, found, errGet)
		}
	}
	latestKey := antigravityReasoningReplayCacheKey(model, latestSession)
	antigravityReasoningReplayMu.Lock()
	entryCount := len(antigravityReasoningReplayEntries)
	latestEntry, latestFound := antigravityReasoningReplayEntries[latestKey]
	antigravityReasoningReplayMu.Unlock()
	if entryCount > antigravityReasoningReplayCacheMaxEntries {
		t.Fatalf("local absence reservation count = %d, max %d", entryCount, antigravityReasoningReplayCacheMaxEntries)
	}
	if !latestFound || !latestEntry.Deleted {
		t.Fatal("latest local absence reservation was evicted")
	}
}

func TestAntigravityReasoningReplayHomeWritesRemainLegacyArrayReadable(t *testing.T) {
	client := newFakeAntigravityReasoningReplayKVClient()
	useFakeAntigravityReasoningReplayKVClient(t, client, true)
	const model, session = "gemini-3.6-flash-high", "home-legacy-readable"
	item := antigravityReplayTestItem("legacy-readable-signature-123456")
	if !AntigravityReasoningReplayItems(model, session, [][]byte{item}) {
		t.Fatal("Home write failed")
	}
	raw := client.values[antigravityReasoningReplayKVKey(model, session)]
	var legacyItems [][]byte
	if errUnmarshal := json.Unmarshal(raw, &legacyItems); errUnmarshal != nil {
		t.Fatalf("new Home value is not readable as legacy [][]byte: %v", errUnmarshal)
	}
	if len(legacyItems) != 2 || gjson.GetBytes(
		legacyItems[0], "type",
	).String() != antigravityReasoningReplayGenerationItemType || !bytes.Contains(
		legacyItems[1], []byte("legacy-readable-signature"),
	) {
		t.Fatalf("legacy-readable Home array malformed: %q", legacyItems)
	}
}

func TestAntigravityReasoningReplayLocalStateIsolatedByServiceScope(t *testing.T) {
	ClearAntigravityReasoningReplayCache()
	t.Cleanup(ClearAntigravityReasoningReplayCache)

	ctxA := homekv.WithClientScope(context.Background(), homekv.ClientScope{ID: "service-a"})
	ctxB := homekv.WithClientScope(context.Background(), homekv.ClientScope{ID: "service-b"})
	itemA := antigravityReplayTestItem("service-a-signature-123456")
	itemB := antigravityReplayTestItem("service-b-signature-123456")
	if !CacheAntigravityReasoningReplayItemsBestEffort(
		ctxA,
		"gemini-3.6-flash-high",
		"shared-session",
		[][]byte{itemA},
	) {
		t.Fatal("service A local store failed")
	}
	if !CacheAntigravityReasoningReplayItemsBestEffort(
		ctxB,
		"gemini-3.6-flash-high",
		"shared-session",
		[][]byte{itemB},
	) {
		t.Fatal("service B local store failed")
	}

	itemsA, _, foundA, errA := GetAntigravityReasoningReplayItemsWithSnapshotRequired(
		ctxA,
		"gemini-3.6-flash-high",
		"shared-session",
	)
	itemsB, _, foundB, errB := GetAntigravityReasoningReplayItemsWithSnapshotRequired(
		ctxB,
		"gemini-3.6-flash-high",
		"shared-session",
	)
	if errA != nil || !foundA || len(itemsA) != 1 || !bytes.Contains(itemsA[0], []byte("service-a-signature")) {
		t.Fatalf("service A replay = %q, found=%v err=%v", itemsA, foundA, errA)
	}
	if errB != nil || !foundB || len(itemsB) != 1 || !bytes.Contains(itemsB[0], []byte("service-b-signature")) {
		t.Fatalf("service B replay = %q, found=%v err=%v", itemsB, foundB, errB)
	}
}

func TestAntigravityReasoningReplayUsesRequestScopedHomeClient(t *testing.T) {
	clientA := newFakeAntigravityReasoningReplayKVClient()
	clientB := newFakeAntigravityReasoningReplayKVClient()
	ctxA := homekv.WithClientScope(
		context.Background(), homekv.ClientScope{
			Client:  clientA,
			ID:      "service-a",
			Enabled: true,
		},
	)
	ctxB := homekv.WithClientScope(
		context.Background(), homekv.ClientScope{
			Client:  clientB,
			ID:      "service-b",
			Enabled: true,
		},
	)
	item := antigravityReplayTestItem("request-scoped-home-signature-123456")
	if !CacheAntigravityReasoningReplayItemsBestEffort(
		ctxA,
		"gemini-3.6-flash-high",
		"shared-session",
		[][]byte{item},
	) {
		t.Fatal("service A Home store failed")
	}
	if _, _, foundB, errB := GetAntigravityReasoningReplayItemsWithSnapshotRequired(
		ctxB,
		"gemini-3.6-flash-high",
		"shared-session",
	); errB != nil || foundB {
		t.Fatalf("service B replay found=%v err=%v, want isolated miss", foundB, errB)
	}
	itemsA, _, foundA, errA := GetAntigravityReasoningReplayItemsWithSnapshotRequired(
		ctxA,
		"gemini-3.6-flash-high",
		"shared-session",
	)
	if errA != nil || !foundA || len(itemsA) != 1 {
		t.Fatalf("service A replay = %q, found=%v err=%v", itemsA, foundA, errA)
	}
}

func TestAntigravityReasoningReplayHomeDirectArrayPreservesBytesAndRejectsInvalidChain(t *testing.T) {
	const model, session = "gemini-3.6-flash-high", "home-direct-array"
	key := antigravityReasoningReplayKVKey(model, session)
	client := newFakeAntigravityReasoningReplayKVClient()
	ctx := homekv.WithClientScope(t.Context(), homekv.ClientScope{Client: client, ID: t.Name(), Enabled: true})
	marker := []byte(`{"type":"cpa_antigravity_replay_generation","generation":"direct-gen","branch":"direct-branch"}`)
	const args = `{"b": 2, "a": 1}`
	item := []byte(`{"type":"function_call_part","name":"run","args":` + args + `,"targetOccurrence":1}`)
	raw := rawReasoningReplayHomeFixture(marker, item)
	client.values[key] = bytes.Clone(raw)
	items, snapshot, found, err := GetAntigravityReasoningReplayItemsWithSnapshotRequired(ctx, model, session)
	if err != nil || !found || len(items) != 1 || gjson.GetBytes(items[0], "args").Raw != args {
		t.Fatalf("direct read = %q, %v, %v; want original args", items, found, err)
	}
	if snapshot.branch != "direct-branch" || !bytes.Equal(snapshot.raw, raw) ||
		!bytes.Equal(client.values[key], raw) || client.expireCount != 1 ||
		client.expireTTL != antigravityReasoningReplayCacheTTL {
		t.Fatal("direct read did not preserve the stored bytes, branch, or TTL")
	}
	for _, unreadable := range [][]byte{
		[]byte(`{"version":2,"items":[]}`),
		rawReasoningReplayHomeFixture(marker, item, []byte(`{"type":"unknown"}`)),
	} {
		client.values[key] = bytes.Clone(unreadable)
		_, invalid, found, err := GetAntigravityReasoningReplayItemsWithSnapshotRequired(ctx, model, session)
		if err != nil || found {
			t.Fatalf("invalid Home read: found=%v, err=%v", found, err)
		}
		if _, deleted, err := DeleteAntigravityReasoningReplayItemsIfUnchangedWithSnapshot(
			ctx, model, session, invalid,
		); err != nil || deleted {
			t.Fatalf("invalid snapshot delete = %v, %v; want no mutation", deleted, err)
		}
		if replaced, err := ReplaceAntigravityReasoningReplayItemsIfUnchanged(
			ctx, model, session, invalid, [][]byte{item},
		); err != nil || replaced {
			t.Fatalf("invalid snapshot replace = %v, %v; want no mutation", replaced, err)
		}
		if client.expireCount != 1 || !bytes.Equal(client.values[key], unreadable) {
			t.Fatal("invalid read changed the stored value or refreshed its TTL")
		}
	}

	tombstoneMarker := []byte(`{"type":"` + antigravityReasoningReplayGenerationItemType +
		`","generation":"direct-gen","branch":"direct-branch","deleted":true}`)
	client.values[key] = rawReasoningReplayHomeFixture(tombstoneMarker)
	if items, deleted, found, err := GetAntigravityReasoningReplayItemsWithSnapshotRequired(
		ctx, model, session,
	); err != nil || found || items != nil || !bytes.Equal(deleted.raw, client.values[key]) || client.expireCount != 1 {
		t.Fatalf("direct tombstone read: items=%q, found=%v, err=%v", items, found, err)
	}
}

func TestAntigravityReasoningReplayConditionalDeleteReturnsCommittedSnapshot(t *testing.T) {
	for _, mode := range []string{"local", "home"} {
		t.Run(
			mode, func(t *testing.T) {
				const model, session = "gemini-3.6-flash-high", "conditional-delete"
				var client *fakeAntigravityReasoningReplayKVClient
				scope := homekv.ClientScope{ID: t.Name()}
				if mode == "home" {
					client = newFakeAntigravityReasoningReplayKVClient()
					scope.Client, scope.Enabled = client, true
				}
				ctx := homekv.WithClientScope(t.Context(), scope)
				if client == nil {
					t.Cleanup(ClearAntigravityReasoningReplayCache)
				}
				first := antigravityReplayTestItem("initial-signature-123456")
				fresh := antigravityReplayTestItem("fresh-signature-123456")
				competing := antigravityReplayTestItem("concurrent-signature-123456")
				for _, resume := range []bool{true, false} {
					if !CacheAntigravityReasoningReplayItemsBestEffort(ctx, model, session, [][]byte{first}) {
						t.Fatal("cache write failed")
					}
					_, initial, found, err := GetAntigravityReasoningReplayItemsWithSnapshotRequired(
						ctx, model, session,
					)
					if err != nil || !found {
						t.Fatalf("read before delete = %v, %v", found, err)
					}
					getCount := 0
					if client != nil {
						getCount = client.getCount
					}
					tombstone, deleted, err := DeleteAntigravityReasoningReplayItemsIfUnchangedWithSnapshot(
						ctx, model, session, initial,
					)
					if err != nil || !deleted || !tombstone.loaded || !tombstone.found ||
						tombstone.branch == initial.branch {
						t.Fatalf(
							"conditional delete = deleted %v, err %v; want a committed tombstone version", deleted, err,
						)
					}
					if client != nil {
						raw := client.values[antigravityReasoningReplayKVKey(model, session)]
						var legacy [][]byte
						if err := json.Unmarshal(raw, &legacy); err != nil || len(legacy) != 1 ||
							!gjson.GetBytes(legacy[0], "deleted").Bool() || !bytes.Equal(tombstone.raw, raw) {
							t.Fatal("returned bytes differ from the committed legacy tombstone")
						}
						if client.getCount != getCount {
							t.Fatal("conditional delete re-read Home state")
						}
					}
					for _, invalid := range []AntigravityReasoningReplaySnapshot{initial, {}} {
						miss, deleted, err := DeleteAntigravityReasoningReplayItemsIfUnchangedWithSnapshot(
							ctx, model, session, invalid,
						)
						if err != nil || deleted || miss.branch != "" || len(miss.raw) != 0 || miss.revision != 0 {
							t.Fatalf("stale or missing snapshot delete = %v, %v; want no new version", deleted, err)
						}
						if replaced, err := ReplaceAntigravityReasoningReplayItemsIfUnchanged(
							ctx, model, session, miss, [][]byte{competing},
						); err != nil || replaced {
							t.Fatalf("replace after failed delete = %v, %v; want no mutation", replaced, err)
						}
					}
					want := fresh
					if !resume {
						if !CacheAntigravityReasoningReplayItemsBestEffort(ctx, model, session, [][]byte{competing}) {
							t.Fatal("concurrent write failed")
						}
						want = competing
					}
					if replaced, err := ReplaceAntigravityReasoningReplayItemsIfUnchanged(
						ctx, model, session, tombstone, [][]byte{fresh},
					); err != nil || replaced != resume {
						t.Fatalf("replace from returned snapshot = %v, %v; want %v", replaced, err, resume)
					}
					items, found, err := GetAntigravityReasoningReplayItemsRequired(ctx, model, session)
					wantSignature := gjson.GetBytes(want, "thoughtSignature").String()
					if err != nil || !found || len(items) != 1 ||
						gjson.GetBytes(items[0], "thoughtSignature").String() != wantSignature {
						t.Fatalf("read after replace = %q, %v, %v; want %q", items, found, err, want)
					}
				}
			},
		)
	}
}

func TestAntigravityReasoningReplayHomeReadNormalizesAndRejectsMixedInvalidChain(t *testing.T) {
	client := newFakeAntigravityReasoningReplayKVClient()
	useFakeAntigravityReasoningReplayKVClient(t, client, true)
	const model, session = "gemini-3.6-flash-high", "home-validation"
	key := antigravityReasoningReplayKVKey(model, session)
	valid := []byte((`{"type":"function_call_part","name":"run","args":{"b":2,"a":1},"target` +
		`Occurrence":1,"thoughtSignature":"valid-home-signature-123456"}`))
	raw, errMarshal := json.Marshal([][]byte{valid})
	if errMarshal != nil {
		t.Fatal(errMarshal)
	}
	client.values[key] = raw
	items, _, found, errGet := GetAntigravityReasoningReplayItemsWithSnapshotRequired(
		context.Background(), model, session,
	)
	if errGet != nil || !found || len(items) != 1 {
		t.Fatalf("valid Home read = %q, found=%v err=%v", items, found, errGet)
	}
	if !bytes.Contains(items[0], []byte(`"targetOccurrence":1`)) {
		t.Fatalf("target occurrence was not normalized: %s", items[0])
	}
	if client.expireCount != 1 {
		t.Fatalf("valid Home read expire count = %d, want 1", client.expireCount)
	}

	invalidRaw, errInvalidMarshal := json.Marshal([][]byte{valid, []byte(`{"type":"unknown"}`)})
	if errInvalidMarshal != nil {
		t.Fatal(errInvalidMarshal)
	}
	client.values[key] = invalidRaw
	if _, _, foundInvalid, errInvalid := GetAntigravityReasoningReplayItemsWithSnapshotRequired(
		context.Background(), model, session,
	); errInvalid != nil || foundInvalid {
		t.Fatalf("mixed invalid Home chain = found %v, err %v; want false, nil", foundInvalid, errInvalid)
	}
	if client.expireCount != 1 {
		t.Fatalf("invalid Home read refreshed TTL: count=%d", client.expireCount)
	}
}
