package management

import (
	"testing"
	"time"

	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
)

func TestAuthFileViewUsesEffectiveAvailability(t *testing.T) {
	now := time.Now()
	a := &coreauth.Auth{Status: coreauth.StatusActive, Unavailable: true}
	if unavailable, status, _, _ := reconcileAuthFileCooldownState(a, now); unavailable ||
		status != coreauth.StatusActive {
		t.Fatalf("orphaned flag produced unavailable=%t status=%s", unavailable, status)
	}
	a.NextRetryAfter = now.Add(time.Minute)
	if unavailable, _, _, next := reconcileAuthFileCooldownState(a, now); !unavailable ||
		!next.Equal(a.NextRetryAfter) {
		t.Fatalf("active cooldown produced unavailable=%t next=%s", unavailable, next)
	}
}
