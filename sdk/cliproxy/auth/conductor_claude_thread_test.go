package auth

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/clienterror"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	cliproxysession "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/session"
)

func TestNativeClaudeThreadOwnerTerminalPriority(t *testing.T) {
	ctx := context.WithValue(
		t.Context(), claudeThreadContextKey{}, &ClaudeThreadTurn{
			Request: cliproxysession.ClaudeThreadRequest{Type: "continue", PreviousID: "msg_previous"},
		},
	)
	for _, err := range []error{
		&Error{Code: "auth_unavailable", HTTPStatus: http.StatusServiceUnavailable},
		pinnedAuthNotFoundError("fixture"),
		NewTerminalAuthError(&Error{HTTPStatus: http.StatusUnauthorized}, errors.New("owner requires reauthorization")),
	} {
		if got := claudeThreadOwnerError(ctx, err); !clienterror.IsClaudeThreadNotFound(http.StatusNotFound, got) ||
			clienterror.HTTPStatusFromError(got) != http.StatusNotFound || !isRequestScopedError(got) {
			t.Fatalf("Owner failure %v returned %v", err, got)
		}
		if got := claudeThreadOwnerError(t.Context(), err); got != err {
			t.Fatalf("ordinary Messages error changed: %v", got)
		}
	}
	for _, err := range []error{
		context.Canceled,
		context.DeadlineExceeded,
		&cliproxyexecutor.RequestTerminatedError{HTTPStatus: http.StatusForbidden},
		&Error{Code: "permission_error", HTTPStatus: http.StatusForbidden},
		&Error{Code: "user_credits_insufficient", HTTPStatus: http.StatusPaymentRequired},
		&Error{Code: "user_period_limit_exceeded", HTTPStatus: http.StatusTooManyRequests},
		NewModelCooldownError("fixture", "claude", 2*time.Second),
		NewHomeConcurrencyBusyError("fixture busy", time.Second),
	} {
		if got := claudeThreadOwnerError(ctx, err); got != err {
			t.Fatalf("non-owner error changed: %v => %v", err, got)
		}
	}
}
