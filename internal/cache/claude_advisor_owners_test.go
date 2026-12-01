package cache

import (
	"crypto/sha256"
	"testing"
	"time"
)

func TestClaudeAdvisorOwnerExpiresWithoutReassigningLiveOwner(t *testing.T) {
	scope := sha256.Sum256([]byte(t.Name()))
	owner := sha256.Sum256([]byte("fixture-owner"))
	replacement := sha256.Sum256([]byte("fixture-replacement"))
	const id = "srvtoolu_fixture"
	key := claudeAdvisorOwnerKey{scope, id}
	t.Cleanup(func() { claudeAdvisorOwners.Delete(key) })
	claudeAdvisorOwners.GetOrAdd(
		key, func() claudeAdvisorOwner {
			return claudeAdvisorOwner{owner, time.Now().Add(-time.Second)}
		},
	)
	if _, ok := ClaudeAdvisorOwner(scope, id); ok {
		t.Fatal("expired entry returned a credential")
	}
	RememberClaudeAdvisorOwner(scope, id, replacement)
	RememberClaudeAdvisorOwner(scope, id, owner)
	if got, ok := ClaudeAdvisorOwner(scope, id); !ok || got != replacement {
		t.Fatal("live owner was overwritten")
	}
}
