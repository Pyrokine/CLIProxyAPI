package helps

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
	"weak"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/proxyutil"
	log "github.com/sirupsen/logrus"
)

type credentialPoolCacheKey struct {
	config.CredentialTransportKey
	lease *byte
}

// CredentialPoolPublisher tracks the live credentials of one Service.
type CredentialPoolPublisher struct {
	mu         sync.RWMutex
	closed     bool
	active     map[[32]byte]*byte
	pending    *credentialPoolSnapshot
	transports *TransportCache[credentialPoolCacheKey]
}

type credentialPoolSnapshot struct {
	publisher *CredentialPoolPublisher
	leases    map[[32]byte]*byte
}

// Prepare attaches a candidate snapshot without retiring any current connections.
func (p *CredentialPoolPublisher) Prepare(cfg *config.Config, auths []*coreauth.Auth) {
	p.mu.Lock()
	next := make(map[[32]byte]*byte)
	if !p.closed {
		for _, auth := range auths {
			if !CredentialPoolEnabled(auth) || auth.Disabled {
				continue
			}
			identity := credentialPoolIdentity(cfg, auth)
			lease := p.active[identity]
			if lease == nil {
				lease = new(byte)
			}
			next[identity] = lease
		}
		if p.transports == nil && len(next) > 0 {
			p.transports = NewTransportCache[credentialPoolCacheKey](DefaultTransportCacheCapacity)
		}
	}
	snapshot := &credentialPoolSnapshot{publisher: p, leases: next}
	cfg.CredentialTransports = snapshot
	if !p.closed {
		p.pending = snapshot
	}
	p.mu.Unlock()
}

// Finish activates an accepted candidate and discards rejected candidates.
func (p *CredentialPoolPublisher) Finish(cfg *config.Config, accepted bool) {
	snapshot, _ := cfg.CredentialTransports.(*credentialPoolSnapshot)
	p.mu.Lock()
	if p.closed || snapshot == nil || p.pending != snapshot {
		p.mu.Unlock()
		return
	}
	p.pending = nil
	if !accepted {
		p.mu.Unlock()
		return
	}
	previous, next, cache := p.active, snapshot.leases, p.transports
	p.active = next
	p.mu.Unlock()

	cache.CloseMatching(
		func(key credentialPoolCacheKey) bool {
			return key.lease == previous[key.Credential] && key.lease != next[key.Credential]
		},
	)
}

// Close retires idle connections and prevents late requests from reopening a pool.
func (p *CredentialPoolPublisher) Close() {
	p.mu.Lock()
	p.closed = true
	p.active = nil
	p.pending = nil
	cache := p.transports
	p.mu.Unlock()
	cache.Purge()
}

func (s *credentialPoolSnapshot) Get(
	key config.CredentialTransportKey, build func() (*http.Transport, error),
) (http.RoundTripper, error) {
	lease := s.leases[key.Credential]
	p := s.publisher
	p.mu.RLock()
	defer p.mu.RUnlock()
	if lease == nil || lease != p.active[key.Credential] {
		return nil, nil
	}
	transport, err := p.transports.Get(credentialPoolCacheKey{CredentialTransportKey: key, lease: lease}, build)
	if err != nil {
		return nil, err
	}
	return transport, nil
}

type detachedCredentialPoolKey struct {
	config.CredentialTransportKey
	cfg weak.Pointer[config.Config]
}

var detachedCredentialPools = NewTransportCache[detachedCredentialPoolKey](DefaultTransportCacheCapacity)

func CredentialPoolEnabled(auth *coreauth.Auth) bool {
	if auth == nil || auth.ProxyConnectionPool == nil {
		return false
	}
	pool := auth.ProxyConnectionPool
	return (pool.Enabled == nil || *pool.Enabled) && auth.ID != "" && auth.Attributes["api_key"] != "" &&
		coreauth.IsConfigAPIKeyAuth(auth)
}

// CredentialPoolTransport keeps proxy choice and the TLS transport factory with the caller.
func CredentialPoolTransport(
	cfg *config.Config, auth *coreauth.Auth, proxyURL, wire string, base *http.Transport,
	build func() (*http.Transport, error),
) (http.RoundTripper, error) {
	if !CredentialPoolEnabled(auth) {
		return nil, nil
	}
	proxyKey, err := poolProxyIdentity(proxyURL)
	if err != nil {
		return nil, err
	}
	key := config.CredentialTransportKey{
		Credential: credentialPoolIdentity(cfg, auth),
		Route:      sha256.Sum256(fmt.Appendf(nil, "%q/%q", wire, proxyKey)),
		Base:       base,
	}
	settings := auth.ProxyConnectionPool
	buildConfigured := func() (*http.Transport, error) {
		transport, errBuild := build()
		if errBuild != nil {
			return nil, errBuild
		}
		if transport == nil {
			return nil, fmt.Errorf("credential connection pool: missing HTTP transport")
		}
		idle := 300 * time.Second
		if raw := strings.TrimSpace(settings.IdleConnTimeout); raw != "" {
			if duration, errParse := time.ParseDuration(raw); errParse == nil {
				idle = duration
			} else {
				log.Warn("credential connection pool: invalid idle-conn-timeout, using 300s")
			}
		}
		maxIdle := http.DefaultMaxIdleConnsPerHost
		if settings.MaxIdleConnsPerHost != nil {
			maxIdle = *settings.MaxIdleConnsPerHost
		}
		if idle <= 0 || maxIdle <= 0 {
			transport.DisableKeepAlives = true
		} else {
			transport.IdleConnTimeout = idle
			transport.MaxIdleConns = maxIdle
			transport.MaxIdleConnsPerHost = maxIdle
		}
		return transport, nil
	}

	if cfg != nil {
		if scope := cfg.CredentialTransports; scope != nil {
			transport, errGet := scope.Get(key, buildConfigured)
			if transport != nil || errGet != nil {
				return transport, errGet
			}
		} else {
			transport, errGet := detachedCredentialPools.Get(
				detachedCredentialPoolKey{CredentialTransportKey: key, cfg: weak.Make(cfg)}, buildConfigured,
			)
			if errGet != nil {
				return nil, errGet
			}
			return transport, nil
		}
	}
	// A request with a retired snapshot can still finish on a fresh connection.
	unpooled, errBuild := buildConfigured()
	if errBuild != nil {
		return nil, errBuild
	}
	unpooled.DisableKeepAlives = true
	return unpooled, nil
}

func credentialPoolIdentity(cfg *config.Config, auth *coreauth.Auth) [32]byte {
	proxyURL := strings.TrimSpace(auth.ProxyURL)
	if proxyURL == "" && cfg != nil {
		proxyURL = cfg.ProxyURL
	}
	proxyKey, err := poolProxyIdentity(proxyURL)
	if err != nil {
		proxyKey = proxyURL
	}
	return sha256.Sum256(
		fmt.Appendf(
			nil, "%q/%q/%q/%q/%q/%q/%d", auth.Provider, auth.ID,
			auth.Attributes["api_key"], auth.Attributes["base_url"], auth.ProxyConnectionPool.Identity(), proxyKey,
			cfg.TLSHandshakeTimeout(),
		),
	)
}

func poolProxyIdentity(raw string) (string, error) {
	setting, err := proxyutil.Parse(raw)
	if err != nil {
		return "", err
	}
	if setting.Mode == proxyutil.ModeDirect {
		return "direct", nil
	}
	if setting.URL != nil {
		return setting.URL.String(), nil
	}
	return "", nil
}
