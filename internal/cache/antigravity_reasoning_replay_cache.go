package cache

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	homekv "github.com/Pyrokine/CLIProxyAPI/v6/internal/home"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/signature"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

//goland:noinspection GoUnnecessarilyExportedIdentifiers
const (
	// antigravityReasoningReplayCacheTTL limits how long encrypted reasoning replay
	// items stay in process memory.
	antigravityReasoningReplayCacheTTL = 1 * time.Hour

	// antigravityReasoningReplayCacheMaxEntries bounds process memory for replay
	// continuity. Oldest entries are evicted first.
	antigravityReasoningReplayCacheMaxEntries = 10240

	// antigravityReasoningReplayCacheEvictBatchSize leaves headroom after the cache
	// reaches capacity so high write volume does not rescan the map every turn.
	antigravityReasoningReplayCacheEvictBatchSize = 128

	AntigravityReasoningReplayCacheTTL            = antigravityReasoningReplayCacheTTL
	AntigravityReasoningReplayCacheMaxEntries     = antigravityReasoningReplayCacheMaxEntries
	AntigravityReasoningReplayCacheEvictBatchSize = antigravityReasoningReplayCacheEvictBatchSize

	minAntigravityThoughtSignatureReplayLen = 16

	// AntigravityReasoningReplayCacheMaxItemsPerEntry and MaxBytesPerEntry
	// bound one logical conversation. Oversized chains are not partially cached,
	// because dropping an arbitrary prefix would break native signature ordering.
	AntigravityReasoningReplayCacheMaxItemsPerEntry = 4096
	AntigravityReasoningReplayCacheMaxBytesPerEntry = 16 << 20

	// JSON encodes each normalized []byte item as base64. Leave enough room for
	// that expansion while rejecting oversized Home values before unmarshalling.
	antigravityReasoningReplayCacheMaxSerializedBytes = 24 << 20
)

type antigravityReasoningReplayEntry struct {
	Items     [][]byte
	Timestamp time.Time
	Revision  uint64
	Branch    string
	Deleted   bool
}

const antigravityReasoningReplayGenerationItemType = "cpa_antigravity_replay_generation"

// AntigravityReasoningReplaySnapshot identifies the exact replay state read for
// one request. Its fields are intentionally opaque outside this package.
type AntigravityReasoningReplaySnapshot struct {
	raw             []byte
	items           [][]byte
	loaded          bool
	found           bool
	mutationBlocked bool
	revision        uint64
	branch          string
	evictionEpoch   uint64
}

var (
	antigravityReasoningReplayMu            sync.Mutex
	antigravityReasoningReplayEntries       = make(map[string]antigravityReasoningReplayEntry)
	antigravityReasoningReplayNextRevision  uint64
	antigravityReasoningReplayEvictionEpoch uint64
)

type antigravityReasoningReplayKVClient interface {
	KVGet(ctx context.Context, key string) ([]byte, bool, error)
	KVSet(ctx context.Context, key string, value []byte, opts homekv.KVSetOptions) (bool, error)
	KVExpire(ctx context.Context, key string, ttl time.Duration) (bool, error)
}

type antigravityReasoningReplayCASClient interface {
	KVCompareAndSwap(
		ctx context.Context,
		key string,
		expected []byte,
		expectedExists bool,
		value []byte,
		ttl time.Duration,
	) (bool, error)
}

var currentAntigravityReasoningReplayKVClient = func() (antigravityReasoningReplayKVClient, bool, error) {
	client := homekv.Current()
	if client == nil {
		return nil, false, nil
	}
	if !client.Enabled() {
		return nil, true, fmt.Errorf("home kv store unavailable: %w", homekv.ErrDisabled)
	}
	if !client.HeartbeatOK() {
		return nil, true, fmt.Errorf("home kv store unavailable: %w", homekv.ErrNotConnected)
	}
	return client, true, nil
}

func antigravityReasoningReplayRuntime(
	ctx context.Context,
) (client antigravityReasoningReplayKVClient, homeMode bool, scopeID string, err error) {
	if scope, ok := homekv.ClientScopeFromContext(ctx); ok {
		scopeID = strings.TrimSpace(scope.ID)
		if !scope.Enabled {
			return nil, false, scopeID, nil
		}
		if scope.Client == nil {
			return nil, true, scopeID, fmt.Errorf("home kv store unavailable: %w", homekv.ErrNotConnected)
		}
		if !scope.Client.Enabled() {
			return nil, true, scopeID, fmt.Errorf("home kv store unavailable: %w", homekv.ErrDisabled)
		}
		if !scope.Client.HeartbeatOK() {
			return nil, true, scopeID, fmt.Errorf("home kv store unavailable: %w", homekv.ErrNotConnected)
		}
		return scope.Client, true, scopeID, nil
	}

	client, homeMode, err = currentAntigravityReasoningReplayKVClient()
	if scoped, ok := client.(interface{ RuntimeScopeID() string }); ok {
		scopeID = strings.TrimSpace(scoped.RuntimeScopeID())
	}
	return client, homeMode, scopeID, err
}

// AntigravityReasoningReplayItems 保存下一回合所需的 Antigravity 回放内容
func AntigravityReasoningReplayItems(modelName, sessionKey string, items [][]byte) bool {
	return CacheAntigravityReasoningReplayItems(modelName, sessionKey, items)
}

// CacheAntigravityReasoningReplayItem 保存一项回放内容
//
//goland:noinspection GoNameStartsWithPackageName,GoUnnecessarilyExportedIdentifiers
func CacheAntigravityReasoningReplayItem(modelName, sessionKey string, item []byte) bool {
	return CacheAntigravityReasoningReplayItems(modelName, sessionKey, [][]byte{item})
}

// CacheAntigravityReasoningReplayItems 保存下一回合所需的回放内容
//
//goland:noinspection GoNameStartsWithPackageName,GoUnnecessarilyExportedIdentifiers
func CacheAntigravityReasoningReplayItems(modelName, sessionKey string, items [][]byte) bool {
	return CacheAntigravityReasoningReplayItemsBestEffort(context.Background(), modelName, sessionKey, items)
}

// CacheAntigravityReasoningReplayItemsBestEffort stores replay items for completed response paths.
//
//goland:noinspection GoNameStartsWithPackageName,GoUnnecessarilyExportedIdentifiers
func CacheAntigravityReasoningReplayItemsBestEffort(
	ctx context.Context,
	modelName, sessionKey string,
	items [][]byte,
) bool {
	key := antigravityReasoningReplayCacheKey(modelName, sessionKey)
	if key == "" {
		return false
	}
	normalized, ok := normalizeAntigravityReasoningReplayItems(items)
	if !ok {
		return false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	client, homeMode, scopeID, errClient := antigravityReasoningReplayRuntime(ctx)
	if homeMode {
		if errClient != nil {
			log.Errorf(
				"home kv best-effort antigravity reasoning replay set failed prefix=cpa:antigravity:*: %v",
				errClient,
			)
			return false
		}
		raw, errMarshal := marshalAntigravityReasoningReplayHomeValue(normalized, "")
		if errMarshal != nil {
			log.Errorf(
				"home kv best-effort antigravity reasoning replay set failed prefix=cpa:antigravity:*: %v",
				errMarshal,
			)
			return false
		}
		written, errSet := client.KVSet(
			ctx, antigravityReasoningReplayKVKey(modelName, sessionKey), raw,
			homekv.KVSetOptions{EX: antigravityReasoningReplayCacheTTL},
		)
		if errSet != nil {
			log.Errorf(
				"home kv best-effort antigravity reasoning replay set failed prefix=cpa:antigravity:*: %v",
				errSet,
			)
			return false
		}
		return written
	}

	key = antigravityReasoningReplayLocalCacheKey(scopeID, key)
	cacheCleanupOnce.Do(startCacheCleanup)
	now := time.Now()
	antigravityReasoningReplayMu.Lock()
	defer antigravityReasoningReplayMu.Unlock()
	antigravityReasoningReplayNextRevision++
	antigravityReasoningReplayEntries[key] = antigravityReasoningReplayEntry{
		Items:     normalized,
		Timestamp: now,
		Revision:  antigravityReasoningReplayNextRevision,
		Branch:    newAntigravityReasoningReplayGeneration(),
	}
	if len(antigravityReasoningReplayEntries) > antigravityReasoningReplayCacheMaxEntries {
		evictOldestAntigravityReasoningReplayEntries(antigravityReasoningReplayCacheEvictBatchSize)
	}
	return true
}

// GetAntigravityReasoningReplayItem 读取第一项回放内容，返回值与缓存独立
//
//goland:noinspection GoUnnecessarilyExportedIdentifiers
func GetAntigravityReasoningReplayItem(modelName, sessionKey string) ([]byte, bool) {
	items, found := GetAntigravityReasoningReplayItems(modelName, sessionKey)
	if !found || len(items) == 0 {
		return nil, false
	}
	return items[0], true
}

// GetAntigravityReasoningReplayItems retrieves normalized assistant output items.
func GetAntigravityReasoningReplayItems(modelName, sessionKey string) ([][]byte, bool) {
	items, ok, err := GetAntigravityReasoningReplayItemsRequired(context.Background(), modelName, sessionKey)
	if err == nil {
		return items, ok
	}
	return nil, false
}

// GetAntigravityReasoningReplayItemsRequired retrieves replay items for request-time paths.
//
//goland:noinspection GoUnnecessarilyExportedIdentifiers
func GetAntigravityReasoningReplayItemsRequired(ctx context.Context, modelName, sessionKey string) (
	[][]byte,
	bool,
	error,
) {
	items, _, found, errGet := getAntigravityReasoningReplayItems(ctx, modelName, sessionKey, false)
	return items, found, errGet
}

// GetAntigravityReasoningReplayItemsWithSnapshotRequired retrieves replay items
// and the exact cache state that guarded this request.
func GetAntigravityReasoningReplayItemsWithSnapshotRequired(
	ctx context.Context,
	modelName, sessionKey string,
) ([][]byte, AntigravityReasoningReplaySnapshot, bool, error) {
	return getAntigravityReasoningReplayItems(ctx, modelName, sessionKey, true)
}

func getAntigravityReasoningReplayItems(
	ctx context.Context,
	modelName, sessionKey string,
	reserveAbsent bool,
) ([][]byte, AntigravityReasoningReplaySnapshot, bool, error) {
	key := antigravityReasoningReplayCacheKey(modelName, sessionKey)
	if key == "" {
		return nil, AntigravityReasoningReplaySnapshot{}, false, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	client, homeMode, scopeID, errClient := antigravityReasoningReplayRuntime(ctx)
	if homeMode {
		// A failed read supplies neither an exact version nor a confirmed miss.
		mutationBlocked := AntigravityReasoningReplaySnapshot{loaded: true, mutationBlocked: true}
		if errClient != nil {
			return nil, mutationBlocked, false, errClient
		}
		casClient, supportsCAS := client.(antigravityReasoningReplayCASClient)
		if reserveAbsent && !supportsCAS {
			return nil, mutationBlocked, false, homekv.ErrCompareAndSwapUnsupported
		}
		kvKey := antigravityReasoningReplayKVKey(modelName, sessionKey)
		var raw []byte
		found := false
		for range 4 {
			currentRaw, currentFound, errGet := client.KVGet(ctx, kvKey)
			if errGet != nil {
				return nil, mutationBlocked, false, errGet
			}
			if currentFound {
				raw = currentRaw
				found = true
				break
			}
			if !reserveAbsent {
				return nil, AntigravityReasoningReplaySnapshot{}, false, nil
			}
			reservation := newAntigravityReasoningReplayHomeTombstone()
			swapped, errReserve := casClient.KVCompareAndSwap(
				ctx, kvKey, nil, false, reservation.raw, antigravityReasoningReplayCacheTTL,
			)
			if errReserve != nil {
				return nil, mutationBlocked, false, errReserve
			}
			if swapped {
				return nil, reservation, false, nil
			}
		}
		if !found {
			return nil, mutationBlocked, false, fmt.Errorf("could not fence absent antigravity reasoning replay state")
		}
		if len(raw) > antigravityReasoningReplayCacheMaxSerializedBytes {
			return nil, mutationBlocked, false, nil
		}
		homeItems, deleted, _, branch, okDecode := decodeAntigravityReasoningReplayHomeValue(raw)
		if !okDecode {
			return nil, mutationBlocked, false, nil
		}
		snapshot := AntigravityReasoningReplaySnapshot{
			raw:    bytes.Clone(raw),
			loaded: true,
			found:  true,
			branch: branch,
		}
		if deleted || len(homeItems) == 0 {
			return nil, snapshot, false, nil
		}
		normalized, okNormalize := normalizeAntigravityReasoningReplayItems(homeItems)
		if !okNormalize || len(normalized) != len(homeItems) {
			return nil, mutationBlocked, false, nil
		}
		if _, errExpire := client.KVExpire(ctx, kvKey, antigravityReasoningReplayCacheTTL); errExpire != nil {
			return nil, mutationBlocked, false, errExpire
		}
		snapshot.items = cloneAntigravityReasoningReplayItems(normalized)
		return normalized, snapshot, true, nil
	}

	key = antigravityReasoningReplayLocalCacheKey(scopeID, key)
	cacheCleanupOnce.Do(startCacheCleanup)
	now := time.Now()
	antigravityReasoningReplayMu.Lock()
	defer antigravityReasoningReplayMu.Unlock()
	entry, ok := antigravityReasoningReplayEntries[key]
	if ok && now.Sub(entry.Timestamp) > antigravityReasoningReplayCacheTTL {
		antigravityReasoningReplayEvictionEpoch++
		delete(antigravityReasoningReplayEntries, key)
		ok = false
	}
	if !ok {
		if !reserveAbsent {
			return nil, AntigravityReasoningReplaySnapshot{}, false, nil
		}
		return nil, writeAntigravityReasoningReplayTombstoneLocked(key, now), false, nil
	}
	snapshot := AntigravityReasoningReplaySnapshot{
		loaded: true, found: true, revision: entry.Revision, branch: entry.Branch,
		evictionEpoch: antigravityReasoningReplayEvictionEpoch,
	}
	if entry.Deleted || len(entry.Items) == 0 {
		return nil, snapshot, false, nil
	}
	entry.Timestamp = now
	antigravityReasoningReplayEntries[key] = entry
	snapshot.items = cloneAntigravityReasoningReplayItems(entry.Items)
	return cloneAntigravityReasoningReplayItems(entry.Items), snapshot, true, nil
}

// writeAntigravityReasoningReplayTombstoneLocked returns the version of the tombstone written under the cache lock.
func writeAntigravityReasoningReplayTombstoneLocked(
	key string,
	now time.Time,
) AntigravityReasoningReplaySnapshot {
	if _, found := antigravityReasoningReplayEntries[key]; !found &&
		len(antigravityReasoningReplayEntries) >= antigravityReasoningReplayCacheMaxEntries {
		evictOldestAntigravityReasoningReplayEntries(antigravityReasoningReplayCacheEvictBatchSize)
	}
	antigravityReasoningReplayNextRevision++
	entry := antigravityReasoningReplayEntry{
		Timestamp: now,
		Revision:  antigravityReasoningReplayNextRevision,
		Branch:    newAntigravityReasoningReplayGeneration(),
		Deleted:   true,
	}
	antigravityReasoningReplayEntries[key] = entry
	return AntigravityReasoningReplaySnapshot{
		loaded:        true,
		found:         true,
		revision:      entry.Revision,
		branch:        entry.Branch,
		evictionEpoch: antigravityReasoningReplayEvictionEpoch,
	}
}

// ReplaceAntigravityReasoningReplayItemsIfUnchanged publishes a completed chain
// only when no newer request has changed the state read by this request.
func ReplaceAntigravityReasoningReplayItemsIfUnchanged(
	ctx context.Context,
	modelName, sessionKey string,
	snapshot AntigravityReasoningReplaySnapshot,
	items [][]byte,
) (bool, error) {
	key := antigravityReasoningReplayCacheKey(modelName, sessionKey)
	if key == "" || snapshot.mutationBlocked {
		return false, nil
	}
	normalized, okNormalize := normalizeAntigravityReasoningReplayItems(items)
	if !okNormalize {
		return false, fmt.Errorf("invalid antigravity reasoning replay items")
	}
	if !snapshot.loaded {
		return CacheAntigravityReasoningReplayItemsBestEffort(ctx, modelName, sessionKey, normalized), nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	client, homeMode, scopeID, errClient := antigravityReasoningReplayRuntime(ctx)
	if homeMode {
		if errClient != nil {
			return false, errClient
		}
		casClient, supportsCAS := client.(antigravityReasoningReplayCASClient)
		if !supportsCAS {
			return false, homekv.ErrCompareAndSwapUnsupported
		}
		kvKey := antigravityReasoningReplayKVKey(modelName, sessionKey)
		expectedRaw := snapshot.raw
		expectedFound := snapshot.found
		branch := snapshot.branch
		if branch == "" || !antigravityReasoningReplayItemsPrefix(snapshot.items, normalized) {
			branch = newAntigravityReasoningReplayGeneration()
		}
		for range 4 {
			raw, errMarshal := marshalAntigravityReasoningReplayHomeValue(normalized, branch)
			if errMarshal != nil {
				return false, errMarshal
			}
			swapped, errCAS := casClient.KVCompareAndSwap(
				ctx, kvKey, expectedRaw, expectedFound, raw, antigravityReasoningReplayCacheTTL,
			)
			if errCAS != nil || swapped {
				return swapped, errCAS
			}
			currentRaw, currentFound, errGet := client.KVGet(ctx, kvKey)
			if errGet != nil || !currentFound {
				return false, errGet
			}
			if len(currentRaw) > antigravityReasoningReplayCacheMaxSerializedBytes {
				return false, nil
			}
			currentItems, deleted, _, currentBranch, okDecode := decodeAntigravityReasoningReplayHomeValue(
				currentRaw,
			)
			if !okDecode || deleted || snapshot.branch == "" || currentBranch != snapshot.branch {
				return false, nil
			}
			normalizedCurrent, okNormalizeCurrent := normalizeAntigravityReasoningReplayItems(currentItems)
			if !okNormalizeCurrent || len(normalizedCurrent) != len(currentItems) ||
				!antigravityReasoningReplayItemsPrefix(
					normalizedCurrent, normalized,
				) {
				return false, nil
			}
			expectedRaw = currentRaw
			expectedFound = true
		}
		return false, nil
	}

	key = antigravityReasoningReplayLocalCacheKey(scopeID, key)
	cacheCleanupOnce.Do(startCacheCleanup)
	now := time.Now()
	antigravityReasoningReplayMu.Lock()
	defer antigravityReasoningReplayMu.Unlock()
	entry, found := antigravityReasoningReplayEntries[key]
	matchesSnapshot := found == snapshot.found &&
		((found &&
			entry.Revision ==
				snapshot.revision) ||
			(!found &&
				snapshot.evictionEpoch ==
					antigravityReasoningReplayEvictionEpoch))
	isDescendant := found && !entry.Deleted && snapshot.branch != "" && entry.Branch == snapshot.branch &&
		antigravityReasoningReplayItemsPrefix(
			entry.Items, normalized,
		)
	if !matchesSnapshot && !isDescendant {
		return false, nil
	}
	branch := snapshot.branch
	if branch == "" || (matchesSnapshot && !antigravityReasoningReplayItemsPrefix(snapshot.items, normalized)) {
		branch = newAntigravityReasoningReplayGeneration()
	}
	antigravityReasoningReplayNextRevision++
	antigravityReasoningReplayEntries[key] = antigravityReasoningReplayEntry{
		Items: normalized, Timestamp: now, Revision: antigravityReasoningReplayNextRevision, Branch: branch,
	}
	if len(antigravityReasoningReplayEntries) > antigravityReasoningReplayCacheMaxEntries {
		evictOldestAntigravityReasoningReplayEntries(antigravityReasoningReplayCacheEvictBatchSize)
	}
	return true, nil
}

// DeleteAntigravityReasoningReplayItemsIfUnchanged clears replay state only when
// it still matches the state read for this request.
func DeleteAntigravityReasoningReplayItemsIfUnchanged(
	ctx context.Context,
	modelName, sessionKey string,
	snapshot AntigravityReasoningReplaySnapshot,
) (bool, error) {
	if !snapshot.loaded && antigravityReasoningReplayCacheKey(modelName, sessionKey) != "" {
		return true, DeleteAntigravityReasoningReplayItemRequired(ctx, modelName, sessionKey)
	}
	_, deleted, err := DeleteAntigravityReasoningReplayItemsIfUnchangedWithSnapshot(
		ctx, modelName, sessionKey, snapshot,
	)
	return deleted, err
}

// DeleteAntigravityReasoningReplayItemsIfUnchangedWithSnapshot returns the exact
// tombstone version on success. A failed delete supplies no writable version.
func DeleteAntigravityReasoningReplayItemsIfUnchangedWithSnapshot(
	ctx context.Context,
	modelName, sessionKey string,
	snapshot AntigravityReasoningReplaySnapshot,
) (AntigravityReasoningReplaySnapshot, bool, error) {
	blocked := AntigravityReasoningReplaySnapshot{loaded: true, mutationBlocked: true}
	key := antigravityReasoningReplayCacheKey(modelName, sessionKey)
	if key == "" || !snapshot.loaded || snapshot.mutationBlocked {
		return blocked, false, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	client, homeMode, scopeID, errClient := antigravityReasoningReplayRuntime(ctx)
	if homeMode {
		if errClient != nil {
			return blocked, false, errClient
		}
		casClient, supportsCAS := client.(antigravityReasoningReplayCASClient)
		if !supportsCAS {
			return blocked, false, homekv.ErrCompareAndSwapUnsupported
		}
		tombstone := newAntigravityReasoningReplayHomeTombstone()
		deleted, err := casClient.KVCompareAndSwap(
			ctx, antigravityReasoningReplayKVKey(modelName, sessionKey), snapshot.raw, snapshot.found,
			tombstone.raw, antigravityReasoningReplayCacheTTL,
		)
		if err != nil || !deleted {
			return blocked, false, err
		}
		return tombstone, true, nil
	}
	key = antigravityReasoningReplayLocalCacheKey(scopeID, key)
	cacheCleanupOnce.Do(startCacheCleanup)
	antigravityReasoningReplayMu.Lock()
	defer antigravityReasoningReplayMu.Unlock()
	entry, found := antigravityReasoningReplayEntries[key]
	if found != snapshot.found || (found && entry.Revision != snapshot.revision) ||
		(!found && snapshot.evictionEpoch != antigravityReasoningReplayEvictionEpoch) {
		return blocked, false, nil
	}
	return writeAntigravityReasoningReplayTombstoneLocked(key, time.Now()), true, nil
}

// DeleteAntigravityReasoningReplayItem 清除会话回放内容，失败时记录告警
//
//goland:noinspection GoUnnecessarilyExportedIdentifiers
func DeleteAntigravityReasoningReplayItem(modelName, sessionKey string) {
	if err := DeleteAntigravityReasoningReplayItemRequired(context.Background(), modelName, sessionKey); err != nil {
		log.Warn("antigravity reasoning replay cache delete failed")
	}
}

// DeleteAntigravityReasoningReplayItemRequired removes one replay item for request-time paths.
//
//goland:noinspection GoUnnecessarilyExportedIdentifiers
func DeleteAntigravityReasoningReplayItemRequired(ctx context.Context, modelName, sessionKey string) error {
	key := antigravityReasoningReplayCacheKey(modelName, sessionKey)
	if key == "" {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	client, homeMode, scopeID, errClient := antigravityReasoningReplayRuntime(ctx)
	if homeMode {
		if errClient != nil {
			return errClient
		}
		_, errSet := client.KVSet(
			ctx,
			antigravityReasoningReplayKVKey(modelName, sessionKey),
			newAntigravityReasoningReplayHomeTombstone().raw,
			homekv.KVSetOptions{EX: antigravityReasoningReplayCacheTTL},
		)
		return errSet
	}
	key = antigravityReasoningReplayLocalCacheKey(scopeID, key)
	cacheCleanupOnce.Do(startCacheCleanup)
	antigravityReasoningReplayMu.Lock()
	writeAntigravityReasoningReplayTombstoneLocked(key, time.Now())
	antigravityReasoningReplayMu.Unlock()
	return nil
}

func newAntigravityReasoningReplayGeneration() string {
	var nonce [16]byte
	if _, errRead := rand.Read(nonce[:]); errRead != nil {
		return fmt.Sprintf("fallback-%d", time.Now().UnixNano())
	}
	return fmt.Sprintf("%x", nonce[:])
}

func marshalAntigravityReasoningReplayHomeValue(items [][]byte, branch string) ([]byte, error) {
	if branch == "" {
		branch = newAntigravityReasoningReplayGeneration()
	}
	marker := []byte(`{"type":"","generation":"","branch":""}`)
	marker, _ = sjson.SetBytes(marker, "type", antigravityReasoningReplayGenerationItemType)
	marker, _ = sjson.SetBytes(marker, "generation", newAntigravityReasoningReplayGeneration())
	marker, _ = sjson.SetBytes(marker, "branch", branch)
	stored := make([][]byte, 0, len(items)+1)
	stored = append(stored, marker)
	stored = append(stored, items...)
	return json.Marshal(stored)
}

// decodeReasoningReplayHomeItems reads legacy base64 strings and direct JSON objects.
func decodeReasoningReplayHomeItems(raw []byte) ([][]byte, error) {
	var elements []json.RawMessage
	if err := json.Unmarshal(raw, &elements); err != nil {
		return nil, err
	}
	if elements == nil {
		return nil, fmt.Errorf("reasoning replay value must be an array")
	}
	items := make([][]byte, len(elements))
	for index, element := range elements {
		switch element[0] {
		case '{':
			items[index] = element
		case '"':
			if err := json.Unmarshal(element, &items[index]); err != nil {
				return nil, fmt.Errorf("invalid legacy reasoning replay item %d: %w", index, err)
			}
			object := bytes.TrimSpace(items[index])
			if len(object) == 0 || object[0] != '{' || !json.Valid(items[index]) {
				return nil, fmt.Errorf("invalid JSON object in legacy reasoning replay item %d", index)
			}
		default:
			return nil, fmt.Errorf("unsupported reasoning replay item type at index %d", index)
		}
	}
	return items, nil
}

func decodeAntigravityReasoningReplayHomeValue(raw []byte) (
	items [][]byte,
	deleted bool,
	generation, branch string,
	ok bool,
) {
	items, err := decodeReasoningReplayHomeItems(raw)
	if err != nil {
		log.Warnf("home kv antigravity reasoning replay decode failed: %v", err)
		return nil, false, "", "", false
	}
	if len(items) == 0 || strings.TrimSpace(
		gjson.GetBytes(
			items[0], "type",
		).String(),
	) != antigravityReasoningReplayGenerationItemType {
		return items, false, "", "", true
	}
	marker := gjson.ParseBytes(items[0])
	deleted = marker.Get("deleted").Bool()
	generation = strings.TrimSpace(marker.Get("generation").String())
	branch = strings.TrimSpace(marker.Get("branch").String())
	return items[1:], deleted, generation, branch, true
}

func antigravityReasoningReplayItemsPrefix(prefix, items [][]byte) bool {
	if len(prefix) > len(items) {
		return false
	}
	for index := range prefix {
		if !bytes.Equal(prefix[index], items[index]) {
			return false
		}
	}
	return true
}

func newAntigravityReasoningReplayHomeTombstone() AntigravityReasoningReplaySnapshot {
	branch := newAntigravityReasoningReplayGeneration()
	marker := []byte(`{"type":"","generation":"","branch":"","deleted":true}`)
	marker, _ = sjson.SetBytes(marker, "type", antigravityReasoningReplayGenerationItemType)
	marker, _ = sjson.SetBytes(marker, "generation", newAntigravityReasoningReplayGeneration())
	marker, _ = sjson.SetBytes(marker, "branch", branch)
	raw, _ := json.Marshal([][]byte{marker})
	return AntigravityReasoningReplaySnapshot{raw: raw, loaded: true, found: true, branch: branch}
}

// ClearAntigravityReasoningReplayCache clears all Antigravity reasoning replay state.
func ClearAntigravityReasoningReplayCache() {
	antigravityReasoningReplayMu.Lock()
	antigravityReasoningReplayEntries = make(map[string]antigravityReasoningReplayEntry)
	antigravityReasoningReplayEvictionEpoch++
	antigravityReasoningReplayMu.Unlock()
}

// AntigravityReplaySession separates the same downstream session across credential and caller scopes.
func AntigravityReplaySession(ctx context.Context, session string) string {
	if ctx != nil && session != "" {
		if scope, ok := ctx.Value(signatureCacheScopeKey{}).(signatureCacheScope); ok {
			if scope.identity == "" {
				return ""
			}
			return scope.identity + "\x00" + session
		}
	}
	return session
}

func antigravityReasoningReplayCacheKey(modelName, sessionKey string) string {
	modelName = strings.TrimSpace(modelName)
	sessionKey = strings.TrimSpace(sessionKey)
	if modelName == "" || sessionKey == "" {
		return ""
	}
	return strings.Join([]string{"antigravity-reasoning-replay", modelName, sessionKey}, "\x00")
}

func antigravityReasoningReplayLocalCacheKey(scopeID, key string) string {
	scopeID = strings.TrimSpace(scopeID)
	if scopeID == "" {
		return key
	}
	return strings.Join([]string{scopeID, key}, "\x00")
}

func antigravityReasoningReplayKVKey(modelName, sessionKey string) string {
	return "cpa:antigravity:reasoning-replay:" + antigravityReasoningReplayHashKeyPart(
		strings.TrimSpace(modelName),
	) + ":" + antigravityReasoningReplayHashKeyPart(
		strings.TrimSpace(sessionKey),
	)
}

func antigravityReasoningReplayHashKeyPart(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func normalizeAntigravityReasoningReplayItems(items [][]byte) ([][]byte, bool) {
	if len(items) > AntigravityReasoningReplayCacheMaxItemsPerEntry {
		return nil, false
	}
	normalized := make([][]byte, 0, len(items))
	totalBytes := 0
	for _, item := range items {
		normalizedItem, ok := normalizeAntigravityReasoningReplayItem(item)
		if !ok || len(normalizedItem) > AntigravityReasoningReplayCacheMaxBytesPerEntry-totalBytes {
			return nil, false
		}
		totalBytes += len(normalizedItem)
		normalized = append(normalized, normalizedItem)
	}
	return normalized, len(normalized) > 0
}

func normalizeAntigravityReasoningReplayItem(item []byte) ([]byte, bool) {
	if !gjson.ValidBytes(item) {
		return nil, false
	}
	itemResult := gjson.ParseBytes(item)
	switch strings.TrimSpace(itemResult.Get("type").Str) {
	case "thought_signature":
		return normalizeAntigravityThoughtSignatureReplayItem(itemResult)
	case "function_call_part":
		return normalizeAntigravityFunctionCallPartReplayItem(itemResult)
	default:
		return nil, false
	}
}

func normalizeAntigravityThoughtSignatureReplayItem(itemResult gjson.Result) ([]byte, bool) {
	sig := strings.TrimSpace(itemResult.Get("thoughtSignature").Str)
	if sig == "" {
		sig = strings.TrimSpace(itemResult.Get("thought_signature").Str)
	}
	if sig == "" || signature.IsGeminiBypass(signature.PayloadWithoutProviderPrefix(sig)) ||
		len(sig) < minAntigravityThoughtSignatureReplayLen {
		return nil, false
	}
	normalized := []byte(`{"type":"thought_signature"}`)
	normalized, _ = sjson.SetBytes(normalized, "thoughtSignature", sig)
	if contentIndex := itemResult.Get("contentIndex"); contentIndex.Type == gjson.Number {
		normalized, _ = sjson.SetBytes(normalized, "contentIndex", contentIndex.Int())
	}
	if partIndex := itemResult.Get("partIndex"); partIndex.Type == gjson.Number {
		normalized, _ = sjson.SetBytes(normalized, "partIndex", partIndex.Int())
	}
	if targetKind := strings.TrimSpace(itemResult.Get("targetKind").String()); targetKind == "text" ||
		targetKind == "thought" {
		normalized, _ = sjson.SetBytes(normalized, "targetKind", targetKind)
	}
	if targetHash := strings.TrimSpace(itemResult.Get("targetHash").String()); targetHash != "" {
		normalized, _ = sjson.SetBytes(normalized, "targetHash", targetHash)
	}
	return withAntigravityReplayTarget(normalized, itemResult), true
}

func normalizeAntigravityFunctionCallPartReplayItem(itemResult gjson.Result) ([]byte, bool) {
	callID := strings.TrimSpace(itemResult.Get("call_id").String())
	if callID == "" {
		callID = strings.TrimSpace(itemResult.Get("id").String())
	}
	name := strings.TrimSpace(itemResult.Get("name").String())
	args := itemResult.Get("args")
	if name == "" || !args.Exists() {
		fc := itemResult.Get("functionCall")
		if fc.Exists() {
			if callID == "" {
				callID = strings.TrimSpace(fc.Get("id").String())
			}
			if name == "" {
				name = strings.TrimSpace(fc.Get("name").String())
			}
			if !args.Exists() {
				args = fc.Get("args")
			}
		}
	}
	if name == "" || !args.Exists() {
		return nil, false
	}
	normalized := []byte(`{"type":"function_call_part"}`)
	if callID != "" {
		normalized, _ = sjson.SetBytes(normalized, "call_id", callID)
	}
	normalized, _ = sjson.SetBytes(normalized, "name", name)
	if args.Type == gjson.String {
		normalized, _ = sjson.SetBytes(normalized, "args", args.String())
	} else {
		normalized, _ = sjson.SetRawBytes(normalized, "args", []byte(args.Raw))
	}
	sig := strings.TrimSpace(itemResult.Get("thoughtSignature").Str)
	if sig != "" && !signature.IsGeminiBypass(signature.PayloadWithoutProviderPrefix(sig)) {
		normalized, _ = sjson.SetBytes(normalized, "thoughtSignature", sig)
	}
	if contentIndex := itemResult.Get("contentIndex"); contentIndex.Type == gjson.Number {
		normalized, _ = sjson.SetBytes(normalized, "contentIndex", contentIndex.Int())
	}
	if partIndex := itemResult.Get("partIndex"); partIndex.Type == gjson.Number {
		normalized, _ = sjson.SetBytes(normalized, "partIndex", partIndex.Int())
	}
	return withAntigravityReplayTarget(normalized, itemResult), true
}

func withAntigravityReplayTarget(normalized []byte, itemResult gjson.Result) []byte {
	if targetOccurrence := itemResult.Get("targetOccurrence"); targetOccurrence.Type == gjson.Number &&
		targetOccurrence.Int() >= 0 {
		normalized, _ = sjson.SetBytes(normalized, "targetOccurrence", targetOccurrence.Int())
	}
	if contextHash := strings.TrimSpace(itemResult.Get("contextHash").String()); contextHash != "" {
		normalized, _ = sjson.SetBytes(normalized, "contextHash", contextHash)
	}
	return normalized
}

func cloneAntigravityReasoningReplayItems(items [][]byte) [][]byte {
	cloned := make([][]byte, 0, len(items))
	for _, item := range items {
		cloned = append(cloned, append([]byte(nil), item...))
	}
	return cloned
}

func evictOldestAntigravityReasoningReplayEntries(count int) {
	if count <= 0 || len(antigravityReasoningReplayEntries) == 0 {
		return
	}
	type candidate struct {
		key       string
		timestamp time.Time
	}
	candidates := make([]candidate, 0, len(antigravityReasoningReplayEntries))
	for key, entry := range antigravityReasoningReplayEntries {
		candidates = append(candidates, candidate{key: key, timestamp: entry.Timestamp})
	}
	sort.Slice(
		candidates, func(i, j int) bool {
			return candidates[i].timestamp.Before(candidates[j].timestamp)
		},
	)
	if count > len(candidates) {
		count = len(candidates)
	}
	for i := 0; i < count; i++ {
		antigravityReasoningReplayEvictionEpoch++
		delete(antigravityReasoningReplayEntries, candidates[i].key)
	}
}

func purgeExpiredAntigravityReasoningReplayCache(now time.Time) {
	antigravityReasoningReplayMu.Lock()
	for key, entry := range antigravityReasoningReplayEntries {
		if now.Sub(entry.Timestamp) > antigravityReasoningReplayCacheTTL {
			antigravityReasoningReplayEvictionEpoch++
			delete(antigravityReasoningReplayEntries, key)
		}
	}
	antigravityReasoningReplayMu.Unlock()
}
