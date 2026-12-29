package cache

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	homekv "github.com/Pyrokine/CLIProxyAPI/v6/internal/home"
	"github.com/google/uuid"
)

const (
	// kimiThinkingReplayCacheTTL limits how long signed assistant content stays replayable.
	kimiThinkingReplayCacheTTL = time.Hour

	// kimiThinkingReplayCacheMaxEntries bounds process memory used for replay continuity.
	kimiThinkingReplayCacheMaxEntries = 10240

	// kimiThinkingReplayCacheEvictBatchSize leaves headroom after reaching capacity.
	kimiThinkingReplayCacheEvictBatchSize = 128

	// KimiThinkingReplayCacheMaxBytesPerEntry bounds one complete assistant content array.
	KimiThinkingReplayCacheMaxBytesPerEntry = 8 << 20

	// KimiThinkingReplayCacheMaxBlocksPerEntry prevents pathological content arrays.
	KimiThinkingReplayCacheMaxBlocksPerEntry = 512

	// kimiThinkingReplayCacheMaxTotalBytes bounds aggregate in-process replay content.
	kimiThinkingReplayCacheMaxTotalBytes = 256 << 20

	kimiThinkingReplayCacheMaxSerializedBytes = KimiThinkingReplayCacheMaxBytesPerEntry + 1024
)

type kimiThinkingReplayEntry struct {
	Content    []byte
	Timestamp  time.Time
	Generation string
	Deleted    bool
}

// KimiThinkingReplaySnapshot identifies the exact replay generation read for one request.
// Its fields are intentionally opaque outside this package.
type KimiThinkingReplaySnapshot struct {
	raw        []byte
	generation string
	loaded     bool
	found      bool
}

type kimiThinkingReplayHomeValue struct {
	Generation string          `json:"generation"`
	Deleted    bool            `json:"deleted,omitempty"`
	Content    json.RawMessage `json:"content,omitempty"`
}

var (
	kimiThinkingReplayMu         sync.Mutex
	kimiThinkingReplayEntries    = make(map[string]kimiThinkingReplayEntry)
	kimiThinkingReplayTotalBytes int
)

type kimiThinkingReplayKVClient interface {
	KVGet(ctx context.Context, key string) ([]byte, bool, error)
	KVCompareAndSwap(
		ctx context.Context,
		key string,
		expected []byte,
		expectedExists bool,
		value []byte,
		ttl time.Duration,
	) (bool, error)
	KVExpire(ctx context.Context, key string, ttl time.Duration) (bool, error)
}

var currentKimiThinkingReplayKVClient = currentReplayClient[kimiThinkingReplayKVClient]
var errKimiReplayCAS = fmt.Errorf("home kv store unavailable: %w", homekv.ErrCompareAndSwapUnsupported)

func kimiThinkingReplayRuntime(
	ctx context.Context,
) (client kimiThinkingReplayKVClient, homeMode bool, scopeID string, err error) {
	return replayRuntime(ctx, currentKimiThinkingReplayKVClient, errKimiReplayCAS)
}

// GetKimiThinkingReplayWithSnapshotRequired retrieves replay content and the exact cache state read.
func GetKimiThinkingReplayWithSnapshotRequired(
	ctx context.Context,
	modelFamily,
	sessionKey string,
) ([]byte, KimiThinkingReplaySnapshot, bool, error) {
	key := kimiThinkingReplayCacheKey(modelFamily, sessionKey)
	if key == "" {
		return nil, KimiThinkingReplaySnapshot{}, false, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	client, homeMode, scopeID, errClient := kimiThinkingReplayRuntime(ctx)
	if errClient != nil {
		return nil, KimiThinkingReplaySnapshot{}, false, errClient
	}
	if homeMode {
		kvKey := kimiThinkingReplayKVKey(modelFamily, sessionKey)
		raw, errRead := readOrReserveKimiThinkingReplayHomeValue(ctx, client, kvKey)
		if errRead != nil {
			return nil, KimiThinkingReplaySnapshot{}, false, errRead
		}
		snapshot := KimiThinkingReplaySnapshot{
			raw:    append([]byte(nil), raw...),
			loaded: true,
			found:  true,
		}
		content, generation, deleted, okDecode := decodeKimiThinkingReplayHomeValue(raw)
		if !okDecode {
			return nil, KimiThinkingReplaySnapshot{}, false, fmt.Errorf("invalid kimi thinking replay content")
		}
		snapshot.generation = generation
		if err := refreshThinkingReplayTTL(ctx, client, kvKey, kimiThinkingReplayCacheTTL, "kimi"); err != nil {
			return nil, KimiThinkingReplaySnapshot{}, false, err
		}
		if deleted {
			return nil, snapshot, false, nil
		}
		return content, snapshot, true, nil
	}

	key = kimiThinkingReplayLocalCacheKey(scopeID, key)
	cacheCleanupOnce.Do(startCacheCleanup)
	now := time.Now()
	kimiThinkingReplayMu.Lock()
	defer kimiThinkingReplayMu.Unlock()
	entry, ok := kimiThinkingReplayEntries[key]
	if !ok || now.Sub(entry.Timestamp) > kimiThinkingReplayCacheTTL {
		if ok {
			kimiThinkingReplayTotalBytes -= len(entry.Content)
			delete(kimiThinkingReplayEntries, key)
		}
		entry = reserveKimiThinkingReplayLocalLocked(key, now)
	}
	entry.Timestamp = now
	kimiThinkingReplayEntries[key] = entry
	snapshot := KimiThinkingReplaySnapshot{
		generation: entry.Generation,
		loaded:     true,
		found:      true,
	}
	if entry.Deleted {
		return nil, snapshot, false, nil
	}
	return append([]byte(nil), entry.Content...), snapshot, true, nil
}

// ReplaceKimiThinkingReplayIfUnchanged stores completed content only if the request snapshot is current.
func ReplaceKimiThinkingReplayIfUnchanged(
	ctx context.Context,
	modelFamily,
	sessionKey string,
	snapshot KimiThinkingReplaySnapshot,
	content []byte,
) (bool, error) {
	key := kimiThinkingReplayCacheKey(modelFamily, sessionKey)
	if key == "" {
		return false, nil
	}
	if !validKimiThinkingReplayContent(content) {
		return false, fmt.Errorf("invalid kimi thinking replay content")
	}
	if !snapshot.loaded {
		return false, fmt.Errorf("kimi thinking replay snapshot was not loaded")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	cloned := append([]byte(nil), content...)
	generation := uuid.NewString()
	client, homeMode, scopeID, errClient := kimiThinkingReplayRuntime(ctx)
	if errClient != nil {
		return false, errClient
	}
	if homeMode {
		raw, errMarshal := marshalKimiThinkingReplayHomeValue(generation, false, cloned)
		if errMarshal != nil {
			return false, errMarshal
		}
		return snapshot.compareAndSwap(
			ctx, client, kimiThinkingReplayKVKey(modelFamily, sessionKey), raw, kimiThinkingReplayCacheTTL,
		)
	}

	key = kimiThinkingReplayLocalCacheKey(scopeID, key)
	cacheCleanupOnce.Do(startCacheCleanup)
	kimiThinkingReplayMu.Lock()
	defer kimiThinkingReplayMu.Unlock()
	entry, found := kimiThinkingReplayEntries[key]
	if found != snapshot.found || (found && entry.Generation != snapshot.generation) {
		return false, nil
	}
	kimiThinkingReplayTotalBytes -= len(entry.Content)
	kimiThinkingReplayTotalBytes += len(cloned)
	kimiThinkingReplayEntries[key] = kimiThinkingReplayEntry{
		Content:    cloned,
		Timestamp:  time.Now(),
		Generation: generation,
	}
	enforceKimiThinkingReplayLimitsLocked()
	return true, nil
}

// DeleteKimiThinkingReplayIfUnchanged clears replay state only if the request snapshot is current.
func DeleteKimiThinkingReplayIfUnchanged(
	ctx context.Context,
	modelFamily,
	sessionKey string,
	snapshot KimiThinkingReplaySnapshot,
) (bool, error) {
	key := kimiThinkingReplayCacheKey(modelFamily, sessionKey)
	if key == "" {
		return false, nil
	}
	if !snapshot.loaded {
		return false, fmt.Errorf("kimi thinking replay snapshot was not loaded")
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
		tombstone, errMarshal := marshalKimiThinkingReplayHomeValue(generation, true, nil)
		if errMarshal != nil {
			return false, errMarshal
		}
		return snapshot.compareAndSwap(
			ctx, client, kimiThinkingReplayKVKey(modelFamily, sessionKey), tombstone, kimiThinkingReplayCacheTTL,
		)
	}

	key = kimiThinkingReplayLocalCacheKey(scopeID, key)
	cacheCleanupOnce.Do(startCacheCleanup)
	kimiThinkingReplayMu.Lock()
	defer kimiThinkingReplayMu.Unlock()
	entry, found := kimiThinkingReplayEntries[key]
	if found != snapshot.found || (found && entry.Generation != snapshot.generation) {
		return false, nil
	}
	kimiThinkingReplayTotalBytes -= len(entry.Content)
	kimiThinkingReplayEntries[key] = kimiThinkingReplayEntry{
		Timestamp:  time.Now(),
		Generation: generation,
		Deleted:    true,
	}
	return true, nil
}

// ClearKimiThinkingReplayCache clears all in-process Kimi replay state.
func ClearKimiThinkingReplayCache() {
	kimiThinkingReplayMu.Lock()
	kimiThinkingReplayEntries = make(map[string]kimiThinkingReplayEntry)
	kimiThinkingReplayTotalBytes = 0
	kimiThinkingReplayMu.Unlock()
}

func readOrReserveKimiThinkingReplayHomeValue(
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
			if len(raw) > kimiThinkingReplayCacheMaxSerializedBytes {
				return nil, fmt.Errorf("kimi thinking replay value exceeds size limit")
			}
			if validKimiThinkingReplayContent(raw) {
				migrated, errMarshal := marshalKimiThinkingReplayHomeValue(uuid.NewString(), false, raw)
				if errMarshal != nil {
					return nil, errMarshal
				}
				swapped, errMigrate := client.KVCompareAndSwap(
					ctx, key, raw, true, migrated, kimiThinkingReplayCacheTTL,
				)
				if errMigrate != nil {
					return nil, fmt.Errorf("migrate legacy kimi thinking replay content: %w", errMigrate)
				}
				if swapped {
					return migrated, nil
				}
				continue
			}
			return raw, nil
		}
		tombstone, errMarshal := marshalKimiThinkingReplayHomeValue(uuid.NewString(), true, nil)
		if errMarshal != nil {
			return nil, errMarshal
		}
		swapped, errReserve := client.KVCompareAndSwap(
			ctx,
			key,
			nil,
			false,
			tombstone,
			kimiThinkingReplayCacheTTL,
		)
		if errReserve != nil {
			return nil, errReserve
		}
		if swapped {
			return tombstone, nil
		}
	}
	return nil, fmt.Errorf("could not reserve or migrate kimi thinking replay state after concurrent changes")
}

func marshalKimiThinkingReplayHomeValue(
	generation string,
	deleted bool,
	content []byte,
) ([]byte, error) {
	value := kimiThinkingReplayHomeValue{Generation: generation, Deleted: deleted}
	if !deleted {
		value.Content = append(json.RawMessage(nil), content...)
	}
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	// 避免 HTML 转义将合法内容扩展到缓存大小上限之外
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(out.Bytes(), []byte("\n")), nil
}

func decodeKimiThinkingReplayHomeValue(raw []byte) ([]byte, string, bool, bool) {
	var value kimiThinkingReplayHomeValue
	if !decodeThinkingReplayValue(raw, kimiThinkingReplayCacheMaxSerializedBytes, &value) ||
		strings.TrimSpace(value.Generation) == "" {
		return nil, "", false, false
	}
	if value.Deleted {
		return nil, value.Generation, true, true
	}
	if !validKimiThinkingReplayContent(value.Content) {
		return nil, "", false, false
	}
	return append([]byte(nil), value.Content...), value.Generation, false, true
}

func reserveKimiThinkingReplayLocalLocked(key string, now time.Time) kimiThinkingReplayEntry {
	if len(kimiThinkingReplayEntries) >= kimiThinkingReplayCacheMaxEntries {
		evictOldestKimiThinkingReplayEntriesLocked(kimiThinkingReplayCacheEvictBatchSize)
	}
	entry := kimiThinkingReplayEntry{
		Timestamp:  now,
		Generation: uuid.NewString(),
		Deleted:    true,
	}
	kimiThinkingReplayEntries[key] = entry
	enforceKimiThinkingReplayLimitsLocked()
	return entry
}

func kimiThinkingReplayCacheKey(modelFamily, sessionKey string) string {
	modelFamily = strings.TrimSpace(modelFamily)
	sessionKey = strings.TrimSpace(sessionKey)
	if modelFamily == "" || sessionKey == "" {
		return ""
	}
	return strings.Join([]string{"kimi-thinking-replay", modelFamily, sessionKey}, "\x00")
}

func kimiThinkingReplayLocalCacheKey(scopeID, key string) string {
	scopeID = strings.TrimSpace(scopeID)
	if scopeID == "" {
		return key
	}
	return strings.Join([]string{scopeID, key}, "\x00")
}

func kimiThinkingReplayKVKey(modelFamily, sessionKey string) string {
	return "cpa:kimi:thinking-replay:" +
		kimiThinkingReplayHashKeyPart(strings.TrimSpace(modelFamily)) + ":" +
		kimiThinkingReplayHashKeyPart(strings.TrimSpace(sessionKey))
}

func kimiThinkingReplayHashKeyPart(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func validKimiThinkingReplayContent(content []byte) bool {
	return validThinkingReplayBlocks(
		content, KimiThinkingReplayCacheMaxBytesPerEntry, KimiThinkingReplayCacheMaxBlocksPerEntry,
	)
}

func enforceKimiThinkingReplayLimitsLocked() {
	for len(kimiThinkingReplayEntries) > kimiThinkingReplayCacheMaxEntries ||
		kimiThinkingReplayTotalBytes > kimiThinkingReplayCacheMaxTotalBytes {
		if len(kimiThinkingReplayEntries) == 0 {
			kimiThinkingReplayTotalBytes = 0
			return
		}
		evictOldestKimiThinkingReplayEntriesLocked(kimiThinkingReplayCacheEvictBatchSize)
	}
}

func evictOldestKimiThinkingReplayEntriesLocked(count int) {
	candidates := oldestReplayEntries(
		kimiThinkingReplayEntries, count,
		func(e kimiThinkingReplayEntry) time.Time { return e.Timestamp },
	)
	for _, candidate := range candidates {
		entry := kimiThinkingReplayEntries[candidate.key]
		kimiThinkingReplayTotalBytes -= len(entry.Content)
		delete(kimiThinkingReplayEntries, candidate.key)
	}
}

func purgeExpiredKimiThinkingReplayCache(now time.Time) {
	kimiThinkingReplayMu.Lock()
	for key, entry := range kimiThinkingReplayEntries {
		if now.Sub(entry.Timestamp) > kimiThinkingReplayCacheTTL {
			kimiThinkingReplayTotalBytes -= len(entry.Content)
			delete(kimiThinkingReplayEntries, key)
		}
	}
	kimiThinkingReplayMu.Unlock()
}
