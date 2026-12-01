package auth

import (
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/auth/copilot"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
)

func TestCodexRefreshLeadRegistrationUsesNinetySixHours(t *testing.T) {
	const expected = 96 * time.Hour
	for _, lead := range []*time.Duration{
		NewCodexAuthenticator().RefreshLead(),
		coreauth.ProviderRefreshLead("codex", nil),
	} {
		if lead == nil || *lead != expected {
			t.Fatalf("Codex refresh lead=%v, want %v", lead, expected)
		}
		*lead = time.Second
	}
	if lead := coreauth.ProviderRefreshLead("codex", nil); lead == nil || *lead != expected {
		t.Fatalf("registered Codex refresh lead aliases a returned value: %v", lead)
	}
}

func TestDevinRefreshLeadRegistrationRemainsNil(t *testing.T) {
	if lead := NewDevinAuthenticator().RefreshLead(); lead != nil {
		t.Fatalf("Devin authenticator refresh lead = %v, want nil", lead)
	}
	if lead := coreauth.ProviderRefreshLead("devin", nil); lead != nil {
		t.Fatalf("registered Devin refresh lead = %v, want nil", lead)
	}
}

func TestCopilotLoginRequiresAppWhileStoredGrantKeepsRefreshLead(t *testing.T) {
	t.Setenv(copilot.OAuthClientIDEnv, " ")
	if CopilotOAuthAvailable() {
		t.Fatal("Copilot login is enabled without a configured application")
	}
	if lead := coreauth.ProviderRefreshLead("copilot", nil); lead == nil || *lead != 5*time.Minute {
		t.Fatalf("stored Copilot grants should keep their refresh lead: %v", lead)
	}
	t.Setenv(copilot.OAuthClientIDEnv, "synthetic-client-id")
	if !CopilotOAuthAvailable() {
		t.Fatal("configured Copilot application did not enable login")
	}
}

func TestAntigravityRefreshLeadRegistration(t *testing.T) {
	for _, lead := range []*time.Duration{
		NewAntigravityAuthenticator().RefreshLead(),
		coreauth.ProviderRefreshLead("antigravity", nil),
	} {
		if lead == nil || *lead != 30*time.Minute {
			t.Fatalf("Antigravity refresh lead=%v, want 30m", lead)
		}
		*lead = time.Second
	}
	lead := coreauth.ProviderRefreshLead("antigravity", nil)
	if lead == nil || *lead != 30*time.Minute {
		t.Fatalf("registered refresh lead aliases returned value: %v", lead)
	}
}
