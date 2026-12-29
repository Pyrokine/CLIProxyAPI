package cache

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/home"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/signature"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const (
	xaiReasoningReplayCacheTTL            = 1 * time.Hour
	xaiReasoningReplayCacheMaxEntries     = 10240
	xaiReasoningReplayCacheEvictBatchSize = 128
	xaiReasoningReplayCacheMaxItemBytes   = 256 * 1024
	xaiReasoningReplayCacheMaxEntryBytes  = 1024 * 1024
)

var (
	xaiReasoningReplayMu      sync.Mutex
	xaiReasoningReplayEntries = make(map[string]reasoningReplayEntry)
)

type xaiReasoningReplayKVClient interface {
	KVGet(ctx context.Context, key string) ([]byte, bool, error)
	KVSet(ctx context.Context, key string, value []byte, opts home.KVSetOptions) (bool, error)
	KVDel(ctx context.Context, keys ...string) (int64, error)
	KVExpire(ctx context.Context, key string, ttl time.Duration) (bool, error)
}

var currentXAIReasoningReplayKVClient = currentReplayClient[xaiReasoningReplayKVClient]

func xaiReasoningReplayRuntime(
	ctx context.Context,
) (client xaiReasoningReplayKVClient, homeMode bool, scopeID string, err error) {
	return replayRuntime(ctx, currentXAIReasoningReplayKVClient, home.ErrCompareAndSwapUnsupported)
}

func XAIReasoningReplayItems(modelName, sessionKey string, items [][]byte) bool {
	return cacheXAIReasoningReplayItemsBestEffort(context.Background(), modelName, sessionKey, items)
}

func cacheXAIReasoningReplayItemsBestEffort(
	ctx context.Context,
	modelName string,
	sessionKey string,
	items [][]byte,
) bool {
	return StoreXAIReasoningReplayItems(ctx, modelName, sessionKey, items) == XAIReasoningReplayStored
}

type XAIReasoningReplayStoreStatus int

const (
	xaiReasoningReplayStoreInvalidArgs XAIReasoningReplayStoreStatus = iota
	XAIReasoningReplayStored
	XAIReasoningReplayNoReplayableState
	XAIReasoningReplayStoreBackendError
)

func StoreXAIReasoningReplayItems(
	ctx context.Context,
	modelName string,
	sessionKey string,
	items [][]byte,
) XAIReasoningReplayStoreStatus {
	key := xaiReasoningReplayCacheKey(modelName, sessionKey)
	if key == "" {
		return xaiReasoningReplayStoreInvalidArgs
	}
	normalized, ok := normalizeXAIReasoningReplayItems(items)
	if !ok {
		return XAIReasoningReplayNoReplayableState
	}
	if ctx == nil {
		ctx = context.Background()
	}
	client, homeMode, scopeID, errClient := xaiReasoningReplayRuntime(ctx)
	if homeMode {
		if errClient != nil {
			log.Errorf("home kv best-effort xai reasoning replay set failed prefix=cpa:xai:*: %v", errClient)
			return XAIReasoningReplayStoreBackendError
		}
		raw, errMarshal := json.Marshal(normalized)
		if errMarshal != nil {
			log.Errorf("home kv best-effort xai reasoning replay set failed prefix=cpa:xai:*: %v", errMarshal)
			return XAIReasoningReplayStoreBackendError
		}
		written, errSet := client.KVSet(
			ctx,
			xaiReasoningReplayKVKey(modelName, sessionKey),
			raw,
			home.KVSetOptions{EX: xaiReasoningReplayCacheTTL},
		)
		if errSet != nil {
			log.Errorf("home kv best-effort xai reasoning replay set failed prefix=cpa:xai:*: %v", errSet)
			return XAIReasoningReplayStoreBackendError
		}
		if !written {
			log.Error("home kv best-effort xai reasoning replay set failed prefix=cpa:xai:*: value was not written")
			return XAIReasoningReplayStoreBackendError
		}
		return XAIReasoningReplayStored
	}

	key = xaiReasoningReplayLocalCacheKey(scopeID, key)
	cacheCleanupOnce.Do(startCacheCleanup)
	now := time.Now()
	xaiReasoningReplayMu.Lock()
	defer xaiReasoningReplayMu.Unlock()
	xaiReasoningReplayEntries[key] = reasoningReplayEntry{Items: normalized, Timestamp: now}
	if len(xaiReasoningReplayEntries) > xaiReasoningReplayCacheMaxEntries {
		evictOldestXAIReasoningReplayEntries(xaiReasoningReplayCacheEvictBatchSize)
	}
	return XAIReasoningReplayStored
}

func GetXAIReasoningReplayItems(modelName, sessionKey string) ([][]byte, bool) {
	items, ok, err := GetXAIReasoningReplayItemsRequired(context.Background(), modelName, sessionKey)
	if err != nil {
		log.Warnf("xai reasoning replay cache read failed: %v", err)
		return nil, false
	}
	return items, ok
}

func GetXAIReasoningReplayItemsRequired(
	ctx context.Context,
	modelName string,
	sessionKey string,
) ([][]byte, bool, error) {
	key := xaiReasoningReplayCacheKey(modelName, sessionKey)
	if key == "" {
		return nil, false, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	client, homeMode, scopeID, errClient := xaiReasoningReplayRuntime(ctx)
	if homeMode {
		if errClient != nil {
			return nil, false, errClient
		}
		remoteKey := xaiReasoningReplayKVKey(modelName, sessionKey)
		raw, found, errGet := client.KVGet(ctx, remoteKey)
		if errGet != nil || !found {
			return nil, false, errGet
		}
		if len(raw) > xaiReasoningReplayCacheMaxEntryBytes*2 {
			return nil, false, fmt.Errorf("home kv xai reasoning replay value exceeds serialized size limit")
		}
		items, errDecode := decodeReasoningReplayHomeItems(raw)
		if errDecode != nil {
			return nil, false, errDecode
		}
		normalized, ok := normalizeXAIReasoningReplayItems(items)
		if !ok {
			return nil, false, fmt.Errorf("home kv xai reasoning replay value is invalid")
		}
		if _, errExpire := client.KVExpire(ctx, remoteKey, xaiReasoningReplayCacheTTL); errExpire != nil {
			log.Warnf("home kv xai reasoning replay expire failed prefix=cpa:xai:*: %v", errExpire)
		}
		return normalized, true, nil
	}

	key = xaiReasoningReplayLocalCacheKey(scopeID, key)
	cacheCleanupOnce.Do(startCacheCleanup)
	now := time.Now()
	xaiReasoningReplayMu.Lock()
	defer xaiReasoningReplayMu.Unlock()
	items, found := readReasoningReplayLocked(xaiReasoningReplayEntries, key, now, xaiReasoningReplayCacheTTL)
	return items, found, nil
}

func DeleteXAIReasoningReplayItemRequired(ctx context.Context, modelName, sessionKey string) error {
	key := xaiReasoningReplayCacheKey(modelName, sessionKey)
	if key == "" {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	client, homeMode, scopeID, errClient := xaiReasoningReplayRuntime(ctx)
	if homeMode {
		if errClient != nil {
			return errClient
		}
		_, errDel := client.KVDel(ctx, xaiReasoningReplayKVKey(modelName, sessionKey))
		return errDel
	}
	key = xaiReasoningReplayLocalCacheKey(scopeID, key)
	xaiReasoningReplayMu.Lock()
	delete(xaiReasoningReplayEntries, key)
	xaiReasoningReplayMu.Unlock()
	return nil
}

func ClearXAIReasoningReplayCache() {
	xaiReasoningReplayMu.Lock()
	xaiReasoningReplayEntries = make(map[string]reasoningReplayEntry)
	xaiReasoningReplayMu.Unlock()
}

func xaiReasoningReplayCacheKey(modelName, sessionKey string) string {
	modelName = strings.TrimSpace(modelName)
	sessionKey = strings.TrimSpace(sessionKey)
	if modelName == "" || sessionKey == "" {
		return ""
	}
	return strings.Join([]string{"xai-reasoning-replay", modelName, sessionKey}, "\x00")
}

func xaiReasoningReplayLocalCacheKey(scopeID, key string) string {
	scopeID = strings.TrimSpace(scopeID)
	if scopeID == "" {
		return key
	}
	return strings.Join([]string{scopeID, key}, "\x00")
}

func xaiReasoningReplayKVKey(modelName, sessionKey string) string {
	return "cpa:xai:reasoning-replay:" + xaiReasoningReplayHashKeyPart(strings.TrimSpace(modelName)) + ":" +
		xaiReasoningReplayHashKeyPart(strings.TrimSpace(sessionKey))
}

func xaiReasoningReplayHashKeyPart(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func normalizeXAIReasoningReplayItems(items [][]byte) ([][]byte, bool) {
	normalized := make([][]byte, 0, len(items))
	totalBytes := 0
	hasReplayAnchor := false
	for _, item := range items {
		if len(item) > xaiReasoningReplayCacheMaxItemBytes {
			return nil, false
		}
		normalizedItem, ok := normalizeXAIReasoningReplayItem(item)
		if !ok {
			continue
		}
		totalBytes += len(normalizedItem)
		if totalBytes > xaiReasoningReplayCacheMaxEntryBytes {
			return nil, false
		}
		normalized = append(normalized, normalizedItem)
		switch strings.TrimSpace(gjson.GetBytes(normalizedItem, "type").String()) {
		case "reasoning", "function_call", "custom_tool_call":
			hasReplayAnchor = true
		}
	}
	return normalized, hasReplayAnchor
}

func normalizeXAIReasoningReplayItem(item []byte) ([]byte, bool) {
	itemResult := gjson.ParseBytes(item)
	switch strings.TrimSpace(itemResult.Get("type").String()) {
	case "reasoning":
		return normalizeXAIReasoningReplayReasoningItem(itemResult)
	case "message":
		return normalizeXAIReasoningReplayMessageItem(itemResult)
	case "function_call":
		return normalizeReplayFunctionCall(itemResult, strings.TrimSpace(itemResult.Get("namespace").String()))
	case "custom_tool_call":
		return normalizeReasoningReplayCustomToolCallItem(itemResult)
	default:
		return nil, false
	}
}

func normalizeXAIReasoningReplayReasoningItem(itemResult gjson.Result) ([]byte, bool) {
	encryptedContentResult := itemResult.Get("encrypted_content")
	if encryptedContentResult.Type != gjson.String {
		return nil, false
	}
	encryptedContent := encryptedContentResult.String()
	if encryptedContent != strings.TrimSpace(encryptedContent) {
		return nil, false
	}
	if _, err := signature.InspectGrokEncryptedContent(encryptedContent); err != nil {
		return nil, false
	}

	normalized := []byte(`{"type":"reasoning","summary":[],"content":null}`)
	normalized, _ = sjson.SetBytes(normalized, "encrypted_content", encryptedContent)
	return normalized, true
}

func normalizeXAIReasoningReplayMessageItem(itemResult gjson.Result) ([]byte, bool) {
	if !strings.EqualFold(strings.TrimSpace(itemResult.Get("role").String()), "assistant") {
		return nil, false
	}
	content := itemResult.Get("content")
	if !content.IsArray() || len(content.Array()) == 0 {
		return nil, false
	}

	normalized := []byte(`{"type":"message","role":"assistant","content":[]}`)
	for _, part := range content.Array() {
		partType := strings.TrimSpace(part.Get("type").String())
		var nextPart []byte
		switch partType {
		case "output_text":
			text := part.Get("text")
			if text.Type != gjson.String {
				continue
			}
			nextPart = []byte(`{"type":"output_text","text":""}`)
			nextPart, _ = sjson.SetBytes(nextPart, "text", text.String())
		case "refusal":
			refusal := part.Get("refusal")
			if refusal.Type != gjson.String {
				continue
			}
			nextPart = []byte(`{"type":"refusal","refusal":""}`)
			nextPart, _ = sjson.SetBytes(nextPart, "refusal", refusal.String())
		default:
			continue
		}
		updated, err := sjson.SetRawBytes(normalized, "content.-1", nextPart)
		if err != nil {
			return nil, false
		}
		normalized = updated
	}
	if len(gjson.GetBytes(normalized, "content").Array()) == 0 {
		return nil, false
	}
	return normalized, true
}

func evictOldestXAIReasoningReplayEntries(count int) {
	candidates := oldestReplayEntries(
		xaiReasoningReplayEntries, count,
		func(e reasoningReplayEntry) time.Time { return e.Timestamp },
	)
	for _, candidate := range candidates {
		delete(xaiReasoningReplayEntries, candidate.key)
	}
}

func purgeExpiredXAIReasoningReplayCache(now time.Time) {
	xaiReasoningReplayMu.Lock()
	for key, entry := range xaiReasoningReplayEntries {
		if now.Sub(entry.Timestamp) > xaiReasoningReplayCacheTTL {
			delete(xaiReasoningReplayEntries, key)
		}
	}
	xaiReasoningReplayMu.Unlock()
}
