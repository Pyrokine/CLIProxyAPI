package cache

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

const (
	// claudeThinkingReplayCacheTTL limits how long signed assistant turns stay replayable.
	claudeThinkingReplayCacheTTL = time.Hour

	// claudeThinkingReplayCacheMaxEntries bounds process memory used by replay continuity.
	claudeThinkingReplayCacheMaxEntries = 10240

	// claudeThinkingReplayCacheEvictBatchSize leaves headroom after reaching capacity.
	claudeThinkingReplayCacheEvictBatchSize = 128

	// claudeThinkingReplayCacheMaxBytesPerSession bounds all cached assistant turns for one session.
	claudeThinkingReplayCacheMaxBytesPerSession = 8 << 20

	// claudeThinkingReplayCacheMaxTurnsPerSession bounds assistant turns retained for one session.
	claudeThinkingReplayCacheMaxTurnsPerSession = 64

	// claudeThinkingReplayCacheMaxBlocksPerTurn prevents pathological content arrays.
	claudeThinkingReplayCacheMaxBlocksPerTurn = 512

	// claudeThinkingReplayCacheMaxTotalBytes bounds aggregate in-process replay content.
	claudeThinkingReplayCacheMaxTotalBytes = 256 << 20

	claudeThinkingReplayCacheMaxSerializedBytes = claudeThinkingReplayCacheMaxBytesPerSession + 1024
)

type claudeThinkingReplayEntry struct {
	Contents   [][]byte
	Timestamp  time.Time
	Generation string
	Deleted    bool
}

// ClaudeThinkingReplaySnapshot identifies the exact replay generation read for one request.
// Its fields are intentionally opaque outside this package.
type ClaudeThinkingReplaySnapshot = KimiThinkingReplaySnapshot

type claudeThinkingReplayHomeValue struct {
	Generation string            `json:"generation"`
	Deleted    bool              `json:"deleted,omitempty"`
	Contents   []json.RawMessage `json:"contents,omitempty"`
}

var (
	claudeThinkingReplayMu         sync.Mutex
	claudeThinkingReplayEntries    = make(map[string]claudeThinkingReplayEntry)
	claudeThinkingReplayTotalBytes int
)

// GetClaudeThinkingReplayWithSnapshotRequired retrieves all replayable turns and the exact cache state read.
func GetClaudeThinkingReplayWithSnapshotRequired(
	ctx context.Context,
	modelFamily,
	sessionKey string,
) ([][]byte, ClaudeThinkingReplaySnapshot, bool, error) {
	key := claudeThinkingReplayCacheKey(modelFamily, sessionKey)
	if key == "" {
		return nil, ClaudeThinkingReplaySnapshot{}, false, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	client, homeMode, scopeID, errClient := kimiThinkingReplayRuntime(ctx)
	if errClient != nil {
		return nil, ClaudeThinkingReplaySnapshot{}, false, errClient
	}
	if homeMode {
		kvKey := claudeThinkingReplayKVKey(modelFamily, sessionKey)
		raw, errRead := readOrReserveClaudeThinkingReplayHomeValue(ctx, client, kvKey)
		if errRead != nil {
			return nil, ClaudeThinkingReplaySnapshot{}, false, errRead
		}
		snapshot := ClaudeThinkingReplaySnapshot{
			raw:    append([]byte(nil), raw...),
			loaded: true,
			found:  true,
		}
		contents, generation, deleted, okDecode := decodeClaudeThinkingReplayHomeValue(raw)
		if !okDecode {
			return nil, ClaudeThinkingReplaySnapshot{}, false, fmt.Errorf("invalid Claude thinking replay content")
		}
		snapshot.generation = generation
		if err := refreshThinkingReplayTTL(ctx, client, kvKey, claudeThinkingReplayCacheTTL, "claude"); err != nil {
			return nil, ClaudeThinkingReplaySnapshot{}, false, err
		}
		if deleted {
			return nil, snapshot, false, nil
		}
		return cloneReplayItems(contents), snapshot, true, nil
	}

	key = kimiThinkingReplayLocalCacheKey(scopeID, key)
	cacheCleanupOnce.Do(startCacheCleanup)
	now := time.Now()
	claudeThinkingReplayMu.Lock()
	defer claudeThinkingReplayMu.Unlock()
	entry, ok := claudeThinkingReplayEntries[key]
	if !ok || now.Sub(entry.Timestamp) > claudeThinkingReplayCacheTTL {
		if ok {
			claudeThinkingReplayTotalBytes -= claudeThinkingReplayEntryBytes(entry.Contents)
			delete(claudeThinkingReplayEntries, key)
		}
		entry = reserveClaudeThinkingReplayLocalLocked(key, now)
	}
	entry.Timestamp = now
	claudeThinkingReplayEntries[key] = entry
	snapshot := ClaudeThinkingReplaySnapshot{
		generation: entry.Generation,
		loaded:     true,
		found:      true,
	}
	if entry.Deleted {
		return nil, snapshot, false, nil
	}
	return cloneReplayItems(entry.Contents), snapshot, true, nil
}

// ReplaceClaudeThinkingReplayIfUnchanged appends one completed assistant turn if the snapshot is current.
func ReplaceClaudeThinkingReplayIfUnchanged(
	ctx context.Context,
	modelFamily,
	sessionKey string,
	snapshot ClaudeThinkingReplaySnapshot,
	content []byte,
) (bool, error) {
	key := claudeThinkingReplayCacheKey(modelFamily, sessionKey)
	if key == "" {
		return false, nil
	}
	if !validClaudeThinkingReplayContent(content) {
		return false, fmt.Errorf("invalid Claude thinking replay content")
	}
	if !snapshot.loaded {
		return false, fmt.Errorf("claude thinking replay snapshot was not loaded")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	client, homeMode, scopeID, errClient := kimiThinkingReplayRuntime(ctx)
	if errClient != nil {
		return false, errClient
	}
	if homeMode {
		contents, _, deleted, okDecode := decodeClaudeThinkingReplayHomeValue(snapshot.raw)
		if !okDecode {
			return false, fmt.Errorf("invalid Claude thinking replay snapshot")
		}
		if deleted {
			contents = nil
		}
		contents = appendClaudeThinkingReplayContent(contents, content)
		raw, errMarshal := marshalClaudeThinkingReplayHomeValue(uuid.NewString(), false, contents)
		if errMarshal != nil {
			return false, errMarshal
		}
		return snapshot.compareAndSwap(
			ctx, client, claudeThinkingReplayKVKey(modelFamily, sessionKey), raw, claudeThinkingReplayCacheTTL,
		)
	}

	key = kimiThinkingReplayLocalCacheKey(scopeID, key)
	cacheCleanupOnce.Do(startCacheCleanup)
	claudeThinkingReplayMu.Lock()
	defer claudeThinkingReplayMu.Unlock()
	entry, found := claudeThinkingReplayEntries[key]
	if found != snapshot.found || (found && entry.Generation != snapshot.generation) {
		return false, nil
	}
	contents := entry.Contents
	if entry.Deleted {
		contents = nil
	}
	updated := appendClaudeThinkingReplayContent(contents, content)
	claudeThinkingReplayTotalBytes -= claudeThinkingReplayEntryBytes(entry.Contents)
	claudeThinkingReplayTotalBytes += claudeThinkingReplayEntryBytes(updated)
	claudeThinkingReplayEntries[key] = claudeThinkingReplayEntry{
		Contents:   updated,
		Timestamp:  time.Now(),
		Generation: uuid.NewString(),
	}
	enforceClaudeThinkingReplayLimitsLocked()
	return true, nil
}

// DeleteClaudeThinkingReplayIfUnchanged clears replay state only if the snapshot is current.
func DeleteClaudeThinkingReplayIfUnchanged(
	ctx context.Context,
	modelFamily,
	sessionKey string,
	snapshot ClaudeThinkingReplaySnapshot,
) (bool, error) {
	key := claudeThinkingReplayCacheKey(modelFamily, sessionKey)
	if key == "" {
		return false, nil
	}
	if !snapshot.loaded {
		return false, fmt.Errorf("claude thinking replay snapshot was not loaded")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	generation := uuid.NewString()
	client, homeMode, scopeID, errClient := kimiThinkingReplayRuntime(ctx)
	if errClient != nil {
		return false, errClient
	}
	if homeMode {
		tombstone, errMarshal := marshalClaudeThinkingReplayHomeValue(generation, true, nil)
		if errMarshal != nil {
			return false, errMarshal
		}
		return snapshot.compareAndSwap(
			ctx, client, claudeThinkingReplayKVKey(modelFamily, sessionKey), tombstone, claudeThinkingReplayCacheTTL,
		)
	}

	key = kimiThinkingReplayLocalCacheKey(scopeID, key)
	cacheCleanupOnce.Do(startCacheCleanup)
	claudeThinkingReplayMu.Lock()
	defer claudeThinkingReplayMu.Unlock()
	entry, found := claudeThinkingReplayEntries[key]
	if found != snapshot.found || (found && entry.Generation != snapshot.generation) {
		return false, nil
	}
	claudeThinkingReplayTotalBytes -= claudeThinkingReplayEntryBytes(entry.Contents)
	claudeThinkingReplayEntries[key] = claudeThinkingReplayEntry{
		Timestamp:  time.Now(),
		Generation: generation,
		Deleted:    true,
	}
	return true, nil
}

// ClearClaudeThinkingReplayCache clears all in-process Claude replay state.
func ClearClaudeThinkingReplayCache() {
	claudeThinkingReplayMu.Lock()
	claudeThinkingReplayEntries = make(map[string]claudeThinkingReplayEntry)
	claudeThinkingReplayTotalBytes = 0
	claudeThinkingReplayMu.Unlock()
}

func readOrReserveClaudeThinkingReplayHomeValue(
	ctx context.Context,
	client kimiThinkingReplayKVClient,
	key string,
) ([]byte, error) {
	for range 4 {
		raw, found, errGet := client.KVGet(ctx, key)
		if errGet != nil {
			return nil, errGet
		}
		if found {
			if len(raw) > claudeThinkingReplayCacheMaxSerializedBytes {
				return nil, fmt.Errorf("claude thinking replay value exceeds size limit")
			}
			return raw, nil
		}
		tombstone, errMarshal := marshalClaudeThinkingReplayHomeValue(uuid.NewString(), true, nil)
		if errMarshal != nil {
			return nil, errMarshal
		}
		swapped, errReserve := client.KVCompareAndSwap(
			ctx,
			key,
			nil,
			false,
			tombstone,
			claudeThinkingReplayCacheTTL,
		)
		if errReserve != nil {
			return nil, errReserve
		}
		if swapped {
			return tombstone, nil
		}
	}
	return nil, fmt.Errorf("could not reserve absent Claude thinking replay state")
}

func marshalClaudeThinkingReplayHomeValue(
	generation string,
	deleted bool,
	contents [][]byte,
) ([]byte, error) {
	value := claudeThinkingReplayHomeValue{Generation: generation, Deleted: deleted}
	if !deleted {
		value.Contents = make([]json.RawMessage, 0, len(contents))
		for _, content := range contents {
			value.Contents = append(value.Contents, append(json.RawMessage(nil), content...))
		}
	}
	return json.Marshal(value)
}

func decodeClaudeThinkingReplayHomeValue(raw []byte) ([][]byte, string, bool, bool) {
	var value claudeThinkingReplayHomeValue
	if !decodeThinkingReplayValue(raw, claudeThinkingReplayCacheMaxSerializedBytes, &value) ||
		strings.TrimSpace(value.Generation) == "" {
		return nil, "", false, false
	}
	if value.Deleted {
		return nil, value.Generation, true, true
	}
	contents := make([][]byte, 0, len(value.Contents))
	for _, content := range value.Contents {
		if !validClaudeThinkingReplayContent(content) {
			return nil, "", false, false
		}
		contents = append(contents, append([]byte(nil), content...))
	}
	if len(contents) == 0 || len(contents) > claudeThinkingReplayCacheMaxTurnsPerSession ||
		claudeThinkingReplayEntryBytes(contents) > claudeThinkingReplayCacheMaxBytesPerSession {
		return nil, "", false, false
	}
	return contents, value.Generation, false, true
}

func reserveClaudeThinkingReplayLocalLocked(key string, now time.Time) claudeThinkingReplayEntry {
	if len(claudeThinkingReplayEntries) >= claudeThinkingReplayCacheMaxEntries {
		evictOldestClaudeThinkingReplayEntriesLocked(claudeThinkingReplayCacheEvictBatchSize)
	}
	entry := claudeThinkingReplayEntry{
		Timestamp:  now,
		Generation: uuid.NewString(),
		Deleted:    true,
	}
	claudeThinkingReplayEntries[key] = entry
	enforceClaudeThinkingReplayLimitsLocked()
	return entry
}

func appendClaudeThinkingReplayContent(contents [][]byte, content []byte) [][]byte {
	cloned := cloneReplayItems(contents)
	for _, existing := range cloned {
		if claudeThinkingReplayJSONEqual(existing, content) {
			return cloned
		}
	}
	cloned = append(cloned, append([]byte(nil), content...))
	for len(cloned) > claudeThinkingReplayCacheMaxTurnsPerSession ||
		claudeThinkingReplayEntryBytes(cloned) > claudeThinkingReplayCacheMaxBytesPerSession {
		cloned = cloned[1:]
	}
	return cloned
}

func claudeThinkingReplayEntryBytes(contents [][]byte) int {
	total := 0
	for _, content := range contents {
		total += len(content)
	}
	return total
}

func claudeThinkingReplayCacheKey(modelFamily, sessionKey string) string {
	modelFamily = strings.TrimSpace(modelFamily)
	sessionKey = strings.TrimSpace(sessionKey)
	if modelFamily == "" || sessionKey == "" {
		return ""
	}
	return strings.Join([]string{"claude-thinking-replay", modelFamily, sessionKey}, "\x00")
}

func claudeThinkingReplayKVKey(modelFamily, sessionKey string) string {
	return "cpa:claude:thinking-replay:" +
		kimiThinkingReplayHashKeyPart(strings.TrimSpace(modelFamily)) + ":" +
		kimiThinkingReplayHashKeyPart(strings.TrimSpace(sessionKey))
}

func validClaudeThinkingReplayContent(content []byte) bool {
	return validThinkingReplayBlocks(
		content, claudeThinkingReplayCacheMaxBytesPerSession, claudeThinkingReplayCacheMaxBlocksPerTurn,
	)
}

func claudeThinkingReplayJSONEqual(left, right []byte) bool {
	leftCanonical, leftOK := claudeThinkingReplayCanonicalJSON(left)
	rightCanonical, rightOK := claudeThinkingReplayCanonicalJSON(right)
	return leftOK && rightOK && bytes.Equal(leftCanonical, rightCanonical)
}

func claudeThinkingReplayCanonicalJSON(raw []byte) ([]byte, bool) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if errDecode := decoder.Decode(&value); errDecode != nil {
		return nil, false
	}
	canonical, errMarshal := json.Marshal(value)
	return canonical, errMarshal == nil
}

func enforceClaudeThinkingReplayLimitsLocked() {
	for len(claudeThinkingReplayEntries) > claudeThinkingReplayCacheMaxEntries ||
		claudeThinkingReplayTotalBytes > claudeThinkingReplayCacheMaxTotalBytes {
		if len(claudeThinkingReplayEntries) == 0 {
			claudeThinkingReplayTotalBytes = 0
			return
		}
		evictOldestClaudeThinkingReplayEntriesLocked(claudeThinkingReplayCacheEvictBatchSize)
	}
}

func evictOldestClaudeThinkingReplayEntriesLocked(count int) {
	candidates := oldestReplayEntries(
		claudeThinkingReplayEntries, count,
		func(e claudeThinkingReplayEntry) time.Time { return e.Timestamp },
	)
	for _, candidate := range candidates {
		entry := claudeThinkingReplayEntries[candidate.key]
		claudeThinkingReplayTotalBytes -= claudeThinkingReplayEntryBytes(entry.Contents)
		delete(claudeThinkingReplayEntries, candidate.key)
	}
}

func purgeExpiredClaudeThinkingReplayCache(now time.Time) {
	claudeThinkingReplayMu.Lock()
	for key, entry := range claudeThinkingReplayEntries {
		if now.Sub(entry.Timestamp) > claudeThinkingReplayCacheTTL {
			claudeThinkingReplayTotalBytes -= claudeThinkingReplayEntryBytes(entry.Contents)
			delete(claudeThinkingReplayEntries, key)
		}
	}
	claudeThinkingReplayMu.Unlock()
}
