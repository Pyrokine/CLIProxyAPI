package auth

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/auth/googleultra"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/config"
)

func TestGoogleUltraSDKRegistrationAndPreflight(t *testing.T) {
	provider := NewGoogleUltraAuthenticator()
	lead := coreauth.ProviderRefreshLead(provider.Provider(), nil)
	if provider.Provider() != "google-ultra" || lead == nil || *lead != 15*time.Minute {
		t.Fatal("refresh not registered")
	}
	if _, err := provider.Login(t.Context(), &config.Config{}, nil); !errors.Is(err, googleultra.ErrNotConfigured) {
		t.Fatalf("unexpected disabled login result: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := provider.Login(ctx, nil, nil); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
