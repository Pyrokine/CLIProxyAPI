package config

import (
	"net/http"
	"strconv"
	"strings"
)

// ProxyConnectionPoolConfig opts an API key into its own upstream connection pool.
type ProxyConnectionPoolConfig struct {
	Enabled             *bool  `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	IdleConnTimeout     string `yaml:"idle-conn-timeout,omitempty" json:"idle-conn-timeout,omitempty"`
	MaxIdleConnsPerHost *int   `yaml:"max-idle-conns-per-host,omitempty" json:"max-idle-conns-per-host,omitempty"`
}

func (p *ProxyConnectionPoolConfig) Clone() *ProxyConnectionPoolConfig {
	if p == nil {
		return nil
	}
	clone := *p
	if p.Enabled != nil {
		clone.Enabled = new(*p.Enabled)
	}
	if p.MaxIdleConnsPerHost != nil {
		clone.MaxIdleConnsPerHost = new(*p.MaxIdleConnsPerHost)
	}
	return &clone
}

// Identity is empty only for an omitted block, preserving pre-pool credential IDs.
func (p *ProxyConnectionPoolConfig) Identity() string {
	if p == nil {
		return ""
	}
	var enabled, maxIdle string
	if p.Enabled != nil {
		enabled = strconv.FormatBool(*p.Enabled)
	}
	if p.MaxIdleConnsPerHost != nil {
		maxIdle = strconv.Itoa(*p.MaxIdleConnsPerHost)
	}
	return "pool:" + enabled + ":" + strconv.Quote(strings.TrimSpace(p.IdleConnTimeout)) + ":" + maxIdle
}

// EffectiveConnectionPool applies key settings over the provider's defaults.
func (c OpenAICompatibility) EffectiveConnectionPool(key OpenAICompatibilityAPIKey) *ProxyConnectionPoolConfig {
	group := c.ConnectionPool
	if key.ConnectionPool == nil {
		return group
	}
	if group == nil {
		return key.ConnectionPool
	}
	pool := *key.ConnectionPool
	if pool.Enabled == nil {
		pool.Enabled = group.Enabled
	}
	if strings.TrimSpace(pool.IdleConnTimeout) == "" {
		pool.IdleConnTimeout = group.IdleConnTimeout
	}
	if pool.MaxIdleConnsPerHost == nil {
		pool.MaxIdleConnsPerHost = group.MaxIdleConnsPerHost
	}
	return &pool
}

// CredentialTransportKey identifies a credential and its resolved HTTP route without storing secrets.
type CredentialTransportKey struct {
	Credential [32]byte
	Route      [32]byte
	Base       *http.Transport
}

// credentialTransportPool selects which HTTP transport to use for a published runtime snapshot.
// A nil transport and nil error mean the credential is no longer owned by the snapshot.
type credentialTransportPool interface {
	Get(CredentialTransportKey, func() (*http.Transport, error)) (http.RoundTripper, error)
}

// HasCredentialConnectionPools reports whether a runtime needs initial pool bindings.
func (cfg *Config) HasCredentialConnectionPools() bool {
	for _, keys := range [][]GeminiKey{cfg.GeminiKey, cfg.InteractionsKey} {
		for _, key := range keys {
			if key.ConnectionPool != nil {
				return true
			}
		}
	}
	for _, keys := range [][]CodexKey{cfg.CodexKey, cfg.MetaKey, cfg.XAIKey} {
		for _, key := range keys {
			if key.ConnectionPool != nil {
				return true
			}
		}
	}
	for _, key := range cfg.ClaudeKey {
		if key.ConnectionPool != nil {
			return true
		}
	}
	for _, key := range cfg.VertexCompatAPIKey {
		if key.ConnectionPool != nil {
			return true
		}
	}
	for _, group := range cfg.OpenAICompatibility {
		if group.ConnectionPool != nil {
			return true
		}
		for _, key := range group.APIKeyEntries {
			if key.ConnectionPool != nil {
				return true
			}
		}
	}
	return false
}
