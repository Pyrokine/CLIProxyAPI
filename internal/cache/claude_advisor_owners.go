package cache

import (
	"crypto/sha256"
	"sync"
	"time"
)

type claudeAdvisorOwnerKey struct {
	scope [sha256.Size]byte
	id    string
}

type claudeAdvisorOwner struct {
	credential [sha256.Size]byte
	expiresAt  time.Time
}

var (
	claudeAdvisorOwners   = NewBoundedLRU[claudeAdvisorOwnerKey, claudeAdvisorOwner](4096, nil)
	claudeAdvisorOwnersMu sync.Mutex
)

func ClaudeAdvisorOwner(scope [sha256.Size]byte, id string) (credential [sha256.Size]byte, found bool) {
	if entry, ok := claudeAdvisorOwners.get(
		claudeAdvisorOwnerKey{
			scope, id,
		},
	); ok && time.Now().Before(entry.expiresAt) {
		return entry.credential, true
	}
	return credential, false
}

func RememberClaudeAdvisorOwner(scope [sha256.Size]byte, id string, credential [sha256.Size]byte) {
	key := claudeAdvisorOwnerKey{scope, id}
	claudeAdvisorOwnersMu.Lock()
	defer claudeAdvisorOwnersMu.Unlock()
	now := time.Now()
	if entry, ok := claudeAdvisorOwners.get(key); ok {
		if now.Before(entry.expiresAt) {
			return
		}
		claudeAdvisorOwners.Delete(key)
	}
	claudeAdvisorOwners.GetOrAdd(
		key, func() claudeAdvisorOwner {
			return claudeAdvisorOwner{credential, now.Add(24 * time.Hour)}
		},
	)
}
