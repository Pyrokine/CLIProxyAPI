package executor

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor/helps"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/httptransport"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/proxyutil"
	log "github.com/sirupsen/logrus"
)

type metaTransportKey struct {
	base            *http.Transport
	identity        string
	route           [32]byte
	idle, handshake time.Duration
	maxIdle         int
}

var metaTransports = helps.NewTransportCache[metaTransportKey](helps.DefaultTransportCacheCapacity)

func ResetMetaTransports() { metaTransports.Purge() }

func CloseMetaAuthIdleTransports(auth *cliproxyauth.Auth) {
	if auth != nil && auth.ID != "" {
		metaTransports.CloseMatching(func(k metaTransportKey) bool { return k.identity == auth.ID })
	}
}

func metaPoolLimits(pool config.MetaConnectionPoolConfig) (time.Duration, int) {
	if pool.Enabled == nil || !*pool.Enabled {
		return 0, 0
	}
	idle, count := time.Minute, http.DefaultMaxIdleConnsPerHost
	if raw := strings.TrimSpace(pool.IdleConnTimeout); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil {
			idle = min(d, 10*time.Minute)
		} else {
			log.Warn("meta: invalid idle-conn-timeout, using 60s")
		}
	}
	if pool.MaxIdleConnsPerHost != nil {
		count = min(*pool.MaxIdleConnsPerHost, 100)
	}
	if idle <= 0 || count <= 0 {
		return 0, 0
	}
	return idle, count
}

func hasCustomTLSDialer(tr *http.Transport) bool {
	//lint:ignore SA1019 调用方仍可通过 DialTLS 指定 TLS 握手和协议
	return tr.DialTLSContext != nil || tr.DialTLS != nil
}

func (e *MetaExecutor) httpClient(ctx context.Context, auth *cliproxyauth.Auth, lane string) *http.Client {
	if e.cfg == nil || e.cfg.Meta.ConnectionPool.Enabled == nil {
		return newOriginBoundHTTPClient(ctx, e.cfg, auth)
	}
	proxy := effectiveProxyURL(ctx, e.cfg, auth)
	rt := http.DefaultTransport
	if proxy == "" && ctx != nil {
		if injected, ok := util.RoundTripperValue(ctx).(http.RoundTripper); ok && injected != nil {
			rt = injected
		}
	}
	base, _ := rt.(*http.Transport)
	client := &http.Client{CheckRedirect: checkUpstreamRedirect}
	if proxy == "" && (base == nil || hasCustomTLSDialer(base)) {
		client.Transport = rt
		return httptransport.Decorate(ctx, client)
	}
	endpoint, key := metaCredentials(auth)
	idle, count := metaPoolLimits(e.cfg.Meta.ConnectionPool)
	k := metaTransportKey{
		base: base, identity: auth.ID, idle: idle, maxIdle: count, handshake: e.cfg.TLSHandshakeTimeout(),
		route: sha256.Sum256(fmt.Appendf(nil, "%q/%q/%q/%q/%d", lane, endpoint, key, proxy, auth.Generation)),
	}
	transport, err := metaTransports.Get(
		k, func() (*http.Transport, error) {
			var tr *http.Transport
			if proxy == "" {
				tr = withTLSHandshakeTimeout(base.Clone(), k.handshake)
			} else {
				var errBuild error
				tr, _, errBuild = proxyutil.BuildHTTPTransportWithTLSHandshakeTimeout(proxy, k.handshake)
				if errBuild != nil || tr == nil {
					return nil, fmt.Errorf("meta: invalid proxy transport")
				}
			}
			if tr.Proxy != nil || !hasCustomTLSDialer(tr) {
				tr.Protocols = new(http.Protocols)
				tr.Protocols.SetHTTP1(true)
				tr.ForceAttemptHTTP2 = false
				tr.TLSNextProto = nil
				if tr.TLSClientConfig == nil {
					tr.TLSClientConfig = &tls.Config{}
				}
				tr.TLSClientConfig.NextProtos = []string{"http/1.1"}
			}
			tr.DisableKeepAlives = count == 0
			tr.IdleConnTimeout, tr.MaxIdleConns, tr.MaxIdleConnsPerHost = idle, count, count
			return tr, nil
		},
	)
	if err != nil {
		client.Transport = proxyErrorTransport{err: err}
	} else {
		client.Transport = transport
	}
	return httptransport.Decorate(ctx, client)
}
