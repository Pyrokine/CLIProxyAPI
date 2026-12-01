package cache

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/home"
	log "github.com/sirupsen/logrus"
)

// signatureEntry holds a cached thinking signature with timestamp
type signatureEntry struct {
	Signature string
	Timestamp time.Time
}

const (
	// signatureCacheTTL is how long signatures are valid
	signatureCacheTTL = 3 * time.Hour

	// minValidSignatureLen is the minimum length for a signature to be considered valid
	minValidSignatureLen = 50

	// cleanupInterval controls how often stale entries are purged
	cleanupInterval = 10 * time.Minute
)

// signatureCache stores signatures by service, credential and model group.
var signatureCache sync.Map

type signatureCacheScopeKey struct{}

type signatureCacheScope struct {
	identity string
	readOnly bool
}

// WithSignatureCacheScope binds cache operations to a selected credential and caller.
// An empty identity disables caching for the request without consulting legacy entries.
func WithSignatureCacheScope(ctx context.Context, identity string, readOnly bool) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, signatureCacheScopeKey{}, signatureCacheScope{identity: identity, readOnly: readOnly})
}

// RequireSignatureCacheScope keeps Antigravity callers without a selected scope out of the legacy cache.
func RequireSignatureCacheScope(ctx context.Context) context.Context {
	if ctx != nil {
		if _, ok := ctx.Value(signatureCacheScopeKey{}).(signatureCacheScope); ok {
			return ctx
		}
	}
	return WithSignatureCacheScope(ctx, "", false)
}

type signatureGroupKey struct {
	model, service, credential string
}

func signatureCacheKey(ctx context.Context, modelName string) (signatureGroupKey, bool, bool) {
	key := signatureGroupKey{model: GetModelGroup(modelName)}
	if service, ok := home.ClientScopeFromContext(ctx); ok {
		key.service = service.ID
	}
	if scope, ok := ctx.Value(signatureCacheScopeKey{}).(signatureCacheScope); ok {
		key.credential = scope.identity
		return key, scope.identity != "" && (key.model == "claude" || key.model == "gemini"), scope.readOnly
	}
	return key, true, false
}

// cacheCleanupOnce ensures the background cleanup goroutine starts only once
var cacheCleanupOnce sync.Once

// groupCache is the inner map type
type groupCache struct {
	mu      sync.RWMutex
	entries map[string]signatureEntry
}

// getOrCreateGroupCache gets or creates a cache bucket for a model group
func getOrCreateGroupCache(groupKey signatureGroupKey) *groupCache {
	// Start background cleanup on first access
	cacheCleanupOnce.Do(startCacheCleanup)

	if val, ok := signatureCache.Load(groupKey); ok {
		return val.(*groupCache)
	}
	sc := &groupCache{entries: make(map[string]signatureEntry)}
	actual, _ := signatureCache.LoadOrStore(groupKey, sc)
	return actual.(*groupCache)
}

// startCacheCleanup launches a background goroutine that periodically
// removes caches where all entries have expired.
func startCacheCleanup() {
	go func() {
		ticker := time.NewTicker(cleanupInterval)
		defer ticker.Stop()
		for range ticker.C {
			purgeExpiredCaches()
		}
	}()
}

// purgeExpiredCaches removes caches with no valid (non-expired) entries.
func purgeExpiredCaches() {
	now := time.Now()
	signatureCache.Range(
		func(key, value any) bool {
			sc := value.(*groupCache)
			sc.mu.Lock()
			// Remove expired entries
			for k, entry := range sc.entries {
				if now.Sub(entry.Timestamp) > signatureCacheTTL {
					delete(sc.entries, k)
				}
			}
			if len(sc.entries) == 0 {
				signatureCache.CompareAndDelete(key, sc)
			}
			sc.mu.Unlock()
			return true
		},
	)
	purgeExpiredCodexReasoningReplayCache(now)
	purgeExpiredXAIReasoningReplayCache(now)
	purgeExpiredAntigravityReasoningReplayCache(now)
	purgeExpiredKimiThinkingReplayCache(now)
	purgeExpiredClaudeThinkingReplayCache(now)
}

// StoreSignature stores a thinking signature for a given model group and text.
// Used for Claude models that require signed thinking blocks in multi-turn conversations.
func StoreSignature(modelName, text, signature string) {
	CacheSignatureBestEffort(context.Background(), modelName, text, signature)
}

// CacheSignatureBestEffort 保存当前请求的签名，Home 写入失败时记录错误
//
//goland:noinspection GoNameStartsWithPackageName
func CacheSignatureBestEffort(ctx context.Context, modelName, text, signature string) bool {
	if text == "" || len(signature) < minValidSignatureLen {
		return false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	group, usable, readOnly := signatureCacheKey(ctx, modelName)
	if !usable || readOnly {
		return false
	}
	client, homeMode, err := home.KVClientFromContext(ctx)
	if homeMode {
		if err != nil {
			log.Errorf("home kv best-effort signature set failed prefix=cpa:signature:*: %v", err)
			return false
		}
		written, err := client.KVSet(
			ctx, group.homeKey(text), []byte(signature), home.KVSetOptions{EX: signatureCacheTTL},
		)
		if err != nil {
			log.Errorf("home kv best-effort signature set failed prefix=cpa:signature:*: %v", err)
			return false
		}
		if !written {
			log.Warn("home kv best-effort signature set not written prefix=cpa:signature:*")
		}
		return written
	}

	textHash := home.HashKeyPart(text)
	for {
		sc := getOrCreateGroupCache(group)
		sc.mu.Lock()
		if current, _ := signatureCache.Load(group); current == sc {
			sc.entries[textHash] = signatureEntry{Signature: strings.Clone(signature), Timestamp: time.Now()}
			sc.mu.Unlock()
			return true
		}
		sc.mu.Unlock()
	}
}

// GetCachedSignature retrieves a cached signature for a given model group and text.
// Returns empty string if not found or expired.
func GetCachedSignature(modelName, text string) string {
	signature, err := GetCachedSignatureRequired(context.Background(), modelName, text)
	if err != nil {
		log.Errorf("home kv signature get failed prefix=cpa:signature:*: %v", err)
	}
	return signature
}

type signatureKVError struct {
	cause error
}

func (e signatureKVError) Error() string { return e.cause.Error() }

//goland:noinspection GoUnnecessarilyExportedIdentifiers
func (e signatureKVError) Unwrap() error       { return e.cause }
func (signatureKVError) StatusCode() int       { return http.StatusServiceUnavailable }
func (signatureKVError) IsRequestScoped() bool { return true }

// GetCachedSignatureRequired 读取签名并延长有效期，Home 错误继续返回调用方
func GetCachedSignatureRequired(ctx context.Context, modelName, text string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	group, usable, readOnly := signatureCacheKey(ctx, modelName)
	missing := ""
	if group.model == "gemini" {
		missing = "skip_thought_signature_validator"
	}
	if text == "" || !usable {
		return missing, nil
	}
	client, homeMode, err := home.KVClientFromContext(ctx)
	if homeMode {
		if err != nil {
			return "", signatureKVError{cause: err}
		}
		key := group.homeKey(text)
		raw, found, err := client.KVGet(ctx, key)
		if err != nil {
			return "", signatureKVError{cause: err}
		}
		if !found {
			return missing, nil
		}
		if !readOnly {
			if _, err := client.KVExpire(ctx, key, signatureCacheTTL); err != nil {
				return "", signatureKVError{cause: err}
			}
		}
		return string(raw), nil
	}
	val, ok := signatureCache.Load(group)
	if !ok {
		return missing, nil
	}
	sc := val.(*groupCache)

	textHash := home.HashKeyPart(text)
	sc.mu.Lock()
	defer sc.mu.Unlock()
	entry, exists := sc.entries[textHash]
	if !exists {
		return missing, nil
	}
	now := time.Now()
	if now.Sub(entry.Timestamp) > signatureCacheTTL {
		if !readOnly {
			delete(sc.entries, textHash)
		}
		return missing, nil
	}
	if !readOnly {
		entry.Timestamp = now
		sc.entries[textHash] = entry
	}
	return entry.Signature, nil
}

// ClearSignatureCache clears signature cache for a specific model group or all groups.
func ClearSignatureCache(modelName string) {
	if modelName == "" {
		signatureCache.Range(
			func(key, _ any) bool {
				signatureCache.Delete(key)
				return true
			},
		)
		return
	}
	groupKey := GetModelGroup(modelName)
	signatureCache.Range(
		func(key, _ any) bool {
			if key.(signatureGroupKey).model == groupKey {
				signatureCache.Delete(key)
			}
			return true
		},
	)
}

// DeleteCachedSignatureRequired 删除当前请求作用域内的一项签名
func DeleteCachedSignatureRequired(ctx context.Context, modelName, text string) error {
	if text == "" {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	group, usable, readOnly := signatureCacheKey(ctx, modelName)
	if !usable || readOnly {
		return nil
	}
	client, homeMode, err := home.KVClientFromContext(ctx)
	if homeMode {
		if err != nil {
			return err
		}
		_, err := client.KVDel(ctx, group.homeKey(text))
		return err
	}
	if value, ok := signatureCache.Load(group); ok {
		sc := value.(*groupCache)
		sc.mu.Lock()
		delete(sc.entries, home.HashKeyPart(text))
		if len(sc.entries) == 0 {
			signatureCache.CompareAndDelete(group, sc)
		}
		sc.mu.Unlock()
	}
	return nil
}

func (group signatureGroupKey) homeKey(text string) string {
	if group.credential == "" {
		return "cpa:signature:" + group.model + ":" + home.HashKeyPart(text)
	}
	return "cpa:signature-scope:" + home.HashKeyPart(
		group.service,
	) + ":" + home.HashKeyPart(
		group.credential,
	) + ":" + group.model + ":" + home.HashKeyPart(
		text,
	)
}

// hasValidSignature checks if a signature is valid (non-empty and long enough)
func hasValidSignature(modelName, signature string) bool {
	return (signature != "" && len(signature) >= minValidSignatureLen) ||
		(signature == "skip_thought_signature_validator" && GetModelGroup(modelName) == "gemini")
}

func GetModelGroup(modelName string) string {
	normalized := strings.ToLower(strings.TrimSpace(modelName))
	for _, family := range []string{"gpt", "claude", "gemini"} {
		if normalized == family || strings.HasPrefix(normalized, family+"-") {
			return family
		}
	}
	return modelName
}
