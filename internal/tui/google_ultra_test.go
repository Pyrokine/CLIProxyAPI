package tui

import "testing"

func TestGoogleUltraProviderFollowsConfig(t *testing.T) {
	m := newOAuthTabModel(nil)
	m.setProviders(map[string]any{"google-ultra": map[string]any{"configured": true}})
	if n := len(m.providers); n != len(oauthProviders)+1 || m.providers[n-1].key != "google-ultra" ||
		m.providers[n-1].apiPath != "google-ultra-auth-url" || m.providers[n-1].deviceFlow {
		t.Fatal("configured provider not available for browser login")
	}
	m.cursor = len(m.providers) - 1
	m.setProviders(map[string]any{})
	if len(m.providers) != len(oauthProviders) || m.cursor >= len(m.providers) {
		t.Fatal("unconfigured provider still available or cursor out of range")
	}
}
