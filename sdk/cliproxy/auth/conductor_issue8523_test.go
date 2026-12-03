package auth

import (
	"net/http"
	"testing"
	"time"

	core "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
)

func TestAuthAvailabilityIgnoresOnlyUnexplainedActiveFlag(t *testing.T) {
	now := time.Now()
	a := &Auth{Status: StatusActive, Unavailable: true}
	if blocked, _, _ := isAuthBlockedForModel(a, "model", now); blocked {
		t.Fatal("active credential with no failure or deadline is blocked")
	}
	a.LastError = &Error{HTTPStatus: http.StatusUnauthorized}
	a.Status = StatusError
	if blocked, _, _ := isAuthBlockedForModel(a, "model", now); !blocked {
		t.Fatal("unresolved unauthorized credential remains selectable")
	}
	a.LastError = nil
	a.Status = StatusActive
	a.StateEffectScope = core.StateEffectScopeCredential
	if blocked, _, _ := isAuthBlockedForModel(a, "model", now); !blocked {
		t.Fatal("credential-scoped availability block was ignored")
	}
}
