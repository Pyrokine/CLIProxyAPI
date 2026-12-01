package cache

import (
	"crypto/sha256"
	"strings"
	"sync"
	"time"
)

const MaxClaudeSearchReplayResultBytes = 64 << 10

type claudeSearchReplayKey struct {
	scope [sha256.Size]byte
	id    string
}

type claudeSearchReplayEntry struct {
	content   string
	expiresAt time.Time
	expiry    *time.Timer
}

// ClaudeSearchReplayCache 保存当前执行器收到的有限搜索结果
type ClaudeSearchReplayCache struct {
	entries *BoundedLRU[claudeSearchReplayKey, *claudeSearchReplayEntry]
	ttl     time.Duration
	mu      sync.Mutex
}

func NewClaudeSearchReplayCache(limit int, ttl time.Duration) *ClaudeSearchReplayCache {
	return &ClaudeSearchReplayCache{
		ttl: ttl,
		entries: NewBoundedLRU(
			limit, func(_ claudeSearchReplayKey, entry *claudeSearchReplayEntry) {
				entry.expiry.Stop()
			},
		),
	}
}

func (cache *ClaudeSearchReplayCache) Result(scope [sha256.Size]byte, id string) (string, bool) {
	entry, ok := cache.entries.get(claudeSearchReplayKey{scope, id})
	if !ok || !time.Now().Before(entry.expiresAt) {
		return "", false
	}
	return entry.content, true
}

func (cache *ClaudeSearchReplayCache) Remember(scope [sha256.Size]byte, id, content string) {
	if id == "" || len(id) > 256 || content == "" || len(content) > MaxClaudeSearchReplayResultBytes {
		return
	}
	key := claudeSearchReplayKey{scope, strings.Clone(id)}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	now := time.Now()
	if current, ok := cache.entries.get(key); ok {
		if now.Before(current.expiresAt) {
			return
		}
		current.expiry.Stop()
		cache.entries.Delete(key)
	}
	cache.entries.GetOrAdd(
		key, func() *claudeSearchReplayEntry {
			entry := &claudeSearchReplayEntry{content: strings.Clone(content), expiresAt: now.Add(cache.ttl)}
			entry.expiry = time.AfterFunc(
				cache.ttl, func() {
					cache.mu.Lock()
					defer cache.mu.Unlock()
					if current, ok := cache.entries.get(key); ok && current == entry {
						cache.entries.Delete(key)
					}
				},
			)
			return entry
		},
	)
}
