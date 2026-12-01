package helps

import (
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
)

func TestCredentialConnectionPoolConcurrentBuild(t *testing.T) {
	cfg := &config.Config{}
	auth := &coreauth.Auth{
		ID: "synthetic-key", Provider: "gemini", ProxyConnectionPool: &config.ProxyConnectionPoolConfig{},
		Attributes: map[string]string{coreauth.AttributeAPIKey: "synthetic", coreauth.AttributeSource: "config:gemini"},
	}
	var publisher CredentialPoolPublisher
	publisher.Prepare(cfg, []*coreauth.Auth{auth})
	publisher.Finish(cfg, true)
	t.Cleanup(publisher.Close)
	var builds atomic.Int32
	factory := func() (*http.Transport, error) {
		builds.Add(1)
		return &http.Transport{}, nil
	}
	first, err := CredentialPoolTransport(cfg, auth, "direct", "standard", nil, factory)
	if err != nil {
		t.Fatal(err)
	}
	transport := first.(*CachedTransport)
	if transport.IdleConnTimeout != 300*time.Second || transport.MaxIdleConns != 2 ||
		transport.MaxIdleConnsPerHost != 2 {
		t.Fatalf(
			"empty pool settings = idle %s, total %d, per host %d", transport.IdleConnTimeout, transport.MaxIdleConns,
			transport.MaxIdleConnsPerHost,
		)
	}
	var workers sync.WaitGroup
	for range 16 {
		workers.Go(
			func() {
				if got, err := CredentialPoolTransport(
					cfg, auth, "none", "standard", nil, factory,
				); err != nil || got != first {
					t.Errorf("equivalent direct selections return different transports: %v", err)
				}
			},
		)
	}
	workers.Wait()
	if builds.Load() != 1 {
		t.Fatalf("same pool built %d transports", builds.Load())
	}
	publisher.Close()
	late, err := CredentialPoolTransport(cfg, auth, "direct", "standard", nil, factory)
	if err != nil || !late.(*http.Transport).DisableKeepAlives || publisher.transports.Len() != 0 ||
		!transport.retired.Load() {
		t.Fatalf("late selection after close did not retire the cache: %v", err)
	}
}

func TestCredentialConnectionPoolSettings(t *testing.T) {
	for _, test := range []struct {
		name          string
		pool          *config.ProxyConnectionPoolConfig
		wantKeepAlive bool
		wantIdle      time.Duration
	}{
		{"omitted", nil, false, 0},
		{"opt-out", &config.ProxyConnectionPoolConfig{Enabled: new(false)}, false, 0},
		{"zero idle", &config.ProxyConnectionPoolConfig{IdleConnTimeout: "0"}, false, 0},
		{"negative idle", &config.ProxyConnectionPoolConfig{IdleConnTimeout: "-1s"}, false, 0},
		{"zero max", &config.ProxyConnectionPoolConfig{MaxIdleConnsPerHost: new(0)}, false, 0},
		{"negative max", &config.ProxyConnectionPoolConfig{MaxIdleConnsPerHost: new(-1)}, false, 0},
		{
			"invalid old value", &config.ProxyConnectionPoolConfig{IdleConnTimeout: "legacy-invalid"}, true,
			300 * time.Second,
		},
	} {
		t.Run(
			test.name, func(t *testing.T) {
				cfg := &config.Config{}
				auth := &coreauth.Auth{
					ID: "synthetic-settings", Provider: "gemini", ProxyConnectionPool: test.pool,
					Attributes: map[string]string{
						coreauth.AttributeAPIKey: "synthetic", coreauth.AttributeSource: "config:gemini",
					},
				}
				var owner CredentialPoolPublisher
				owner.Prepare(cfg, []*coreauth.Auth{auth})
				owner.Finish(cfg, true)
				t.Cleanup(owner.Close)
				rt, err := CredentialPoolTransport(
					cfg, auth, "direct", "standard", nil, func() (*http.Transport, error) {
						return &http.Transport{}, nil
					},
				)
				if err != nil {
					t.Fatal(err)
				}
				if !CredentialPoolEnabled(auth) {
					if rt != nil {
						t.Fatal("disabled setting selected an explicit pool transport")
					}
					return
				}
				transport := rt.(*CachedTransport)
				if transport.DisableKeepAlives == test.wantKeepAlive || transport.IdleConnTimeout != test.wantIdle {
					t.Fatalf(
						"transport keep-alives=%t idle=%s", !transport.DisableKeepAlives, transport.IdleConnTimeout,
					)
				}
			},
		)
	}
}
