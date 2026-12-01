package auth

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/auth/codex"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/config"
)

type proxyLoginAuthenticator func(*config.Config) *coreauth.Auth

func (proxyLoginAuthenticator) Provider() string            { return "synthetic" }
func (proxyLoginAuthenticator) RefreshLead() *time.Duration { return nil }
func (f proxyLoginAuthenticator) Login(_ context.Context, cfg *config.Config, _ *LoginOptions) (*coreauth.Auth, error) {
	return f(cfg), nil
}

func TestManagerLoginProxyOverridePersistsWithoutChangingConfig(t *testing.T) {
	const inherited = "direct"
	cfg := &config.Config{AuthDir: t.TempDir()}
	cfg.ProxyURL = inherited
	store := NewFileTokenStore()
	for i, proxy := range []string{"https://login.example.invalid:8443", "socks5h://replacement.example.invalid:1080"} {
		t.Run(
			proxy, func(t *testing.T) {
				manager := NewManager(
					store, proxyLoginAuthenticator(
						func(flow *config.Config) *coreauth.Auth {
							if flow == cfg || flow.ProxyURL != proxy || flow.AuthDir != cfg.AuthDir {
								t.Fatalf("login config proxy = %q, auth dir = %q", flow.ProxyURL, flow.AuthDir)
							}
							record := &coreauth.Auth{
								ID: "codex-fixture.json", Provider: "codex",
								Storage: &codex.TokenStorage{AccessToken: "fixture-access"},
							}
							if i == 0 {
								record.Metadata = map[string]any{"prefix": "keep-me"}
							}
							return record
						},
					),
				)
				record, path, err := manager.Login(
					t.Context(), "synthetic", cfg, &LoginOptions{ProxyURL: "  " + proxy + "  "},
				)
				if err != nil {
					t.Fatal(err)
				}
				if record.ProxyURL != proxy || cfg.ProxyURL != inherited {
					t.Fatalf("record proxy = %q, shared config proxy = %q", record.ProxyURL, cfg.ProxyURL)
				}
				raw, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				var saved map[string]any
				if err := json.Unmarshal(
					raw, &saved,
				); err != nil || saved["proxy_url"] != proxy || saved["prefix"] != "keep-me" {
					t.Fatalf(
						"saved proxy = %v, saved prefix = %v, decode error = %v", saved["proxy_url"], saved["prefix"],
						err,
					)
				}
			},
		)
	}
}

func TestManagerLoginWithoutExplicitProxyPreservesFlowAndRecord(t *testing.T) {
	cfg := &config.Config{}
	cfg.ProxyURL = "http://default.example.invalid:8080"
	manager := NewManager(
		nil, proxyLoginAuthenticator(
			func(flow *config.Config) *coreauth.Auth {
				if flow != cfg {
					t.Fatal("login without an override received a different config")
				}
				return &coreauth.Auth{ProxyURL: "direct"}
			},
		),
	)
	for _, opts := range []*LoginOptions{nil, {ProxyURL: " "}} {
		record, _, err := manager.Login(t.Context(), "synthetic", cfg, opts)
		if err != nil || record.ProxyURL != "direct" || record.Metadata != nil {
			t.Fatalf("login record = %#v, error = %v", record, err)
		}
	}
}

func TestManagerLoginRejectsInvalidProxyBeforeAuthenticator(t *testing.T) {
	store := &recordingManagerStore{}
	manager := NewManager(
		store, proxyLoginAuthenticator(
			func(*config.Config) *coreauth.Auth {
				t.Fatal("authenticator called with invalid proxy")
				return nil
			},
		),
	)
	for _, proxy := range []string{
		"http://fixture-user:fixture-pass@bad%zz", "http://example.invalid:65536", "direct", "none",
	} {
		record, path, err := manager.Login(t.Context(), "synthetic", nil, &LoginOptions{ProxyURL: proxy})
		if err == nil || strings.Contains(err.Error(), proxy) || strings.Contains(
			err.Error(), "fixture-pass",
		) || record != nil || path != "" || store.saves != 0 {
			t.Fatalf("invalid login: record = %#v, path = %q, error = %v, saves = %d", record, path, err, store.saves)
		}
	}
}
