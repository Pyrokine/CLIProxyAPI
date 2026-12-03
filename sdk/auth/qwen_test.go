package auth

import (
	"context"
	"errors"
	"testing"
	"time"

	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
)

func TestQwenRefreshLeadRegistered(t *testing.T) {
	lead := cliproxyauth.ProviderRefreshLead("qwen", nil)
	if lead == nil || *lead != 20*time.Minute {
		t.Fatalf("Qwen provider refresh lead = %v, want 20 minutes", lead)
	}
}

func TestQwenLoginEmailCancellationWinsAfterPrompt(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	options := &LoginOptions{
		Prompt: func(string) (string, error) {
			cancel()
			return "cancelled@example.com", nil
		},
	}

	email, err := qwenLoginEmail(ctx, options)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("qwenLoginEmail error = %v, want context.Canceled", err)
	}
	if email != "" {
		t.Fatalf("qwenLoginEmail email = %q, want empty", email)
	}
}
