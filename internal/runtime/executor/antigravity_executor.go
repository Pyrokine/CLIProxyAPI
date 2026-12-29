// Package executor provides runtime execution capabilities for various AI service providers.
// This file implements the Antigravity executor that proxies requests to the antigravity
// upstream using OAuth credentials.
package executor

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/auth/antigravity"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/cache"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/home"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/misc"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor/helps"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/thinking"
	antigravitythinking "github.com/Pyrokine/CLIProxyAPI/v6/internal/thinking/provider/antigravity"
	antigravityclaude "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/antigravity/claude"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/common"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	sdkAuth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/auth"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	cliproxysession "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/session"
	coreusage "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/usage"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/httptransport"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/proxyutil"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/google/uuid"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
	"golang.org/x/sync/singleflight"
)

const (
	antigravityBaseURLDaily               = "https://daily-cloudcode-pa.googleapis.com"
	antigravityCountTokensPath            = "/v1internal:countTokens"
	antigravityStreamPath                 = "/v1internal:streamGenerateContent"
	antigravityGeneratePath               = "/v1internal:generateContent"
	antigravityModelsPath                 = "/v1internal:fetchAvailableModels"
	antigravityLoadCodeAssistPath         = "/v1internal:loadCodeAssist"
	antigravityAuthType                   = "antigravity"
	antigravityLoadCodeAssistNodeClient   = "google-api-nodejs-client/10.3.0"
	antigravityCreditsHintRefreshInterval = 10 * time.Minute
	antigravityCreditsHintRefreshTimeout  = 5 * time.Second
	refreshSkew                           = 5 * time.Minute
)

type modelDiscoveryOutcome string

const (
	ModelDiscoveryComplete     modelDiscoveryOutcome = "complete"
	ModelDiscoveryInconclusive modelDiscoveryOutcome = "inconclusive"
	ModelDiscoveryFailed       modelDiscoveryOutcome = "failed"
)

type ModelDiscoveryResult struct {
	Outcome modelDiscoveryOutcome
	Models  []*registry.ModelInfo
	Auth    *cliproxyauth.Auth
	Err     error
}

var (
	randSource                              = rand.New(rand.NewSource(time.Now().UnixNano()))
	randSourceMutex                         sync.Mutex
	antigravityCreditsHintRefreshByID       sync.Map
	antigravityRefreshGroup                 singleflight.Group
	antigravityCredentialAcquisitionTimeout = 30 * time.Second
)

type antigravityCreditsHintRefreshState struct {
	generation        uint64
	accessTokenSHA256 [32]byte
	mu                sync.Mutex
	lastAttempt       time.Time
	lifecycleDone     <-chan struct{}
	cancel            context.CancelFunc
}

// AntigravityExecutor proxies requests to the antigravity upstream.
type AntigravityExecutor struct {
	cfg *config.Config
}

// NewAntigravityExecutor creates a new Antigravity executor instance.
//
// Parameters:
//   - cfg: The application configuration
//
// Returns:
//   - *AntigravityExecutor: A new Antigravity executor instance
func NewAntigravityExecutor(cfg *config.Config) *AntigravityExecutor {
	return &AntigravityExecutor{cfg: cfg}
}

func (e *AntigravityExecutor) obfuscateSensitiveWords(payload []byte) []byte {
	if e == nil || e.cfg == nil || len(e.cfg.Antigravity.SensitiveWords) == 0 {
		return payload
	}
	return obfuscateAntigravitySystemInstruction(
		payload,
		buildSensitiveWordMatcher(e.cfg.Antigravity.SensitiveWords),
	)
}

// translateAntigravityRequestPair reuses one context-aware translation only when
// both inputs share the same backing slice and no plugin hook can observe each call.
func (e *AntigravityExecutor) translateAntigravityRequestPair(
	ctx context.Context,
	req *cliproxyexecutor.Request,
	headers http.Header,
	from, to sdktranslator.Format,
	model string,
	originalPayload, payload []byte,
	stream bool,
) ([]byte, []byte, error) {
	isCompat := helps.APIKeyModelIsCompat(*req)
	originalTranslated, err := helps.TranslateRequestWithAPIKeyModelCompatibilityChecked(
		ctx, headers, e.cfg, from, to, model, originalPayload, stream, isCompat, req,
	)
	if sameByteSlice(originalPayload, payload) && !sdktranslator.HasPluginHooks(ctx) {
		return originalTranslated, bytes.Clone(originalTranslated), err
	}
	translated, err := helps.TranslateRequestWithAPIKeyModelCompatibilityChecked(
		ctx, headers, e.cfg, from, to, model, payload, stream, isCompat, req,
	)
	return originalTranslated, bytes.Clone(translated), err
}

type antigravitySignedRequest struct {
	ctx                            context.Context
	auth                           *cliproxyauth.Auth
	token                          string
	originalTranslated, translated []byte
}

func (e *AntigravityExecutor) antigravitySignatureScope(
	ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options,
) string {
	if auth == nil || auth.Disabled || auth.Status == cliproxyauth.StatusDisabled ||
		!strings.EqualFold(strings.TrimSpace(auth.Provider), antigravityAuthType) {
		return ""
	}
	caller := metadataString(opts.Metadata, cliproxyexecutor.CallerScopeMetadataKey)
	if caller == "" {
		caller = metadataString(req.Metadata, cliproxyexecutor.CallerScopeMetadataKey)
	}
	owner, project := strings.TrimSpace(auth.ID), antigravityProjectIDFromAuth(auth)
	if caller == "" || owner == "" || project == "" {
		return ""
	}
	grantKind, grant := "refresh", strings.TrimSpace(metaStringValue(auth.Metadata, "refresh_token"))
	if grant == "" {
		grantKind, grant = "access", strings.TrimSpace(metaStringValue(auth.Metadata, "access_token"))
	}
	if grant == "" {
		return ""
	}
	hash := sha256.New()
	for _, value := range []string{
		caller, owner, auth.CreatedAt.UTC().Format(time.RFC3339Nano), grantKind, grant, project,
		resolveAntigravityRequestBaseURL(auth), effectiveProxyURL(ctx, e.cfg, auth),
	} {
		// hash.Hash.Write never returns an error.
		_, _ = fmt.Fprintf(hash, "%d:%s", len(value), value)
	}
	return hex.EncodeToString(hash.Sum(nil))
}

func (e *AntigravityExecutor) prepareAntigravitySignedRequest(
	ctx context.Context, auth *cliproxyauth.Auth, req *cliproxyexecutor.Request, opts cliproxyexecutor.Options,
	model string, stream bool,
) (antigravitySignedRequest, error) {
	prepared := antigravitySignedRequest{auth: auth}
	if err := checkAntigravityTOSForBase(ctx, auth); err != nil {
		return prepared, err
	}
	filterGeminiImageTool(e.cfg, req, &opts)
	source := req.Payload
	readOnly := antigravitySignatureStateReadOnly(ctx, opts)
	translate := func(scope string) error {
		prepared.ctx = cache.WithSignatureCacheScope(ctx, scope, readOnly)
		payload, err := validateAntigravityRequestSignatures(prepared.ctx, model, opts.SourceFormat, source)
		if err != nil {
			return err
		}
		req.Payload = payload
		prepared.originalTranslated, prepared.translated, err = e.translateAntigravityRequestPair(
			prepared.ctx, req, opts.Headers, opts.SourceFormat, sdktranslator.FormatAntigravity, model, payload,
			payload, stream,
		)
		return err
	}
	scope := e.antigravitySignatureScope(ctx, auth, *req, opts)
	if err := translate(scope); err != nil {
		return prepared, err
	}
	token, refreshed, err := e.ensureAccessToken(ctx, auth)
	if err != nil {
		return prepared, err
	}
	prepared.token = token
	if refreshed != nil {
		prepared.auth = refreshed
		if refreshedScope := e.antigravitySignatureScope(ctx, refreshed, *req, opts); refreshedScope != scope {
			// A different grant, project or endpoint must not reuse the provisional translation.
			if err := translate(refreshedScope); err != nil {
				return prepared, err
			}
		}
	}
	return prepared, nil
}

func sameByteSlice(first, second []byte) bool {
	if len(first) != len(second) {
		return false
	}
	if len(first) == 0 {
		return true
	}
	return &first[0] == &second[0]
}

// Each Antigravity credential gets its own bounded HTTP/1.1 transport cache.
var (
	antigravityBaseTransport = defaultAntigravityBaseTransport()
	antigravityTransports    = helps.NewTransportCache[antigravityTransportKey](
		antigravityTransportCacheCapacity,
	)
)

const (
	antigravityTransportCacheCapacity     = 8192
	antigravityAnonymousTransportScope    = "anonymous"
	antigravityDefaultIdleConnTimeout     = 30 * time.Second
	antigravityMaxAllowedIdleConnTimeout  = 210 * time.Second
	antigravityDefaultMaxIdleConnsPerHost = 2
	antigravityMaxAllowedIdleConnsPerHost = 100
)

type antigravityPoolSettings struct {
	idleConnTimeout     time.Duration
	maxIdleConnsPerHost int
	shortMode           bool
	idleTimeoutExplicit bool
	maxIdleExplicit     bool
}

func resolveAntigravityPoolSettings(cfg *config.Config) antigravityPoolSettings {
	shortMode := antigravityPoolSettings{
		shortMode:           true,
		maxIdleConnsPerHost: -1,
	}
	if cfg == nil || cfg.Antigravity.ConnectionPool.Enabled == nil ||
		!*cfg.Antigravity.ConnectionPool.Enabled {
		return shortMode
	}

	pool := cfg.Antigravity.ConnectionPool
	idleConnTimeout := antigravityDefaultIdleConnTimeout
	rawTimeout := strings.TrimSpace(pool.IdleConnTimeout)
	if rawTimeout != "" {
		parsedTimeout, errParse := time.ParseDuration(rawTimeout)
		if errParse != nil {
			log.Warnf(
				"antigravity executor: invalid connection pool idle timeout %q; using %s: %v",
				rawTimeout,
				antigravityDefaultIdleConnTimeout,
				errParse,
			)
		} else {
			idleConnTimeout = parsedTimeout
		}
	}

	maxIdleConnsPerHost := antigravityDefaultMaxIdleConnsPerHost
	if pool.MaxIdleConnsPerHost != nil {
		maxIdleConnsPerHost = *pool.MaxIdleConnsPerHost
	}
	if idleConnTimeout <= 0 || maxIdleConnsPerHost < 0 {
		return shortMode
	}
	if idleConnTimeout > antigravityMaxAllowedIdleConnTimeout {
		idleConnTimeout = antigravityMaxAllowedIdleConnTimeout
	}
	if maxIdleConnsPerHost > antigravityMaxAllowedIdleConnsPerHost {
		maxIdleConnsPerHost = antigravityMaxAllowedIdleConnsPerHost
	}
	return antigravityPoolSettings{
		idleConnTimeout:     idleConnTimeout,
		maxIdleConnsPerHost: maxIdleConnsPerHost,
		idleTimeoutExplicit: rawTimeout != "",
		maxIdleExplicit:     pool.MaxIdleConnsPerHost != nil && maxIdleConnsPerHost > 0,
	}
}

type antigravityTransportKey struct {
	credential antigravityTransportCredential
	proxy      string
	base       *http.Transport
	pool       antigravityPoolSettings
	tlsTimeout time.Duration
}

type antigravityTransportCredential struct {
	owner  string
	marker string
}

func antigravityTransportCredentialOf(auth *cliproxyauth.Auth) antigravityTransportCredential {
	credential := antigravityTransportCredential{owner: antigravityTransportScope(auth)}
	if auth != nil {
		if refresh := strings.TrimSpace(metaStringValue(auth.Metadata, "refresh_token")); refresh != "" {
			credential.marker = antigravityCredentialScope("refresh:", refresh)
		} else if access := strings.TrimSpace(metaStringValue(auth.Metadata, "access_token")); access != "" {
			credential.marker = antigravityCredentialScope("token:", access)
		}
	}
	return credential
}

// ResetAntigravityTransports closes all cached idle connections.
func ResetAntigravityTransports() {
	antigravityTransports.Purge()
}

// AntigravityTransportsLen reports the current cache size.
func AntigravityTransportsLen() int {
	return antigravityTransports.Len()
}

func CloseAntigravityAuthIdleTransports(auth *cliproxyauth.Auth) {
	if auth == nil {
		return
	}
	credential := antigravityTransportCredentialOf(auth)
	if credential.owner == antigravityAnonymousTransportScope {
		return
	}
	antigravityTransports.CloseMatching(
		func(key antigravityTransportKey) bool {
			return key.credential == credential
		},
	)
}

func defaultAntigravityBaseTransport() *http.Transport {
	if transport, ok := http.DefaultTransport.(*http.Transport); ok && transport != nil {
		return transport
	}
	return &http.Transport{}
}

func cloneTransportWithHTTP11(base *http.Transport, configs ...*config.Config) *http.Transport {
	if base == nil {
		return nil
	}
	clone := base.Clone()
	clone.ForceAttemptHTTP2 = false
	clone.TLSNextProto = make(map[string]func(authority string, c *tls.Conn) http.RoundTripper)
	if clone.TLSClientConfig == nil {
		clone.TLSClientConfig = &tls.Config{}
	} else {
		clone.TLSClientConfig = clone.TLSClientConfig.Clone()
	}
	// Native Antigravity sends no ALPN extension and therefore uses HTTP/1.1.
	clone.TLSClientConfig.NextProtos = nil
	applyAntigravityPoolLimits(clone, configs...)
	return clone
}

func applyAntigravityPoolLimits(transport *http.Transport, configs ...*config.Config) {
	if transport == nil {
		return
	}
	var cfg *config.Config
	if len(configs) > 0 {
		cfg = configs[0]
	}
	settings := resolveAntigravityPoolSettings(cfg)
	if settings.shortMode {
		transport.MaxIdleConnsPerHost = -1
		transport.DisableKeepAlives = false
		transport.IdleConnTimeout = 0
		return
	}

	// A negative operator-provided limit explicitly disables idle pooling.
	if transport.MaxIdleConnsPerHost < 0 {
		return
	}
	if settings.maxIdleExplicit || transport.MaxIdleConnsPerHost < settings.maxIdleConnsPerHost {
		transport.MaxIdleConnsPerHost = settings.maxIdleConnsPerHost
	}
	if transport.MaxIdleConns > 0 && transport.MaxIdleConns < transport.MaxIdleConnsPerHost {
		transport.MaxIdleConns = transport.MaxIdleConnsPerHost
	}

	switch {
	case settings.idleTimeoutExplicit:
		transport.IdleConnTimeout = settings.idleConnTimeout
	case transport.IdleConnTimeout == 0 || transport.IdleConnTimeout == 90*time.Second:
		transport.IdleConnTimeout = settings.idleConnTimeout
	case transport.IdleConnTimeout > antigravityMaxAllowedIdleConnTimeout:
		transport.IdleConnTimeout = antigravityMaxAllowedIdleConnTimeout
	}
}

func antigravityHTTP11Transport(
	auth *cliproxyauth.Auth,
	base *http.Transport,
	configs ...*config.Config,
) http.RoundTripper {
	return antigravityHTTP11TransportWithTimeout(auth, base, 0, configs...)
}

func antigravityHTTP11TransportWithTimeout(
	auth *cliproxyauth.Auth,
	base *http.Transport,
	tlsTimeout time.Duration,
	configs ...*config.Config,
) http.RoundTripper {
	if base == nil {
		return nil
	}
	var cfg *config.Config
	if len(configs) > 0 {
		cfg = configs[0]
	}
	key := antigravityTransportKey{
		credential: antigravityTransportCredentialOf(auth),
		base:       base,
		pool:       resolveAntigravityPoolSettings(cfg),
		tlsTimeout: tlsTimeout,
	}
	build := func() (*http.Transport, error) {
		return withTLSHandshakeTimeout(cloneTransportWithHTTP11(base, cfg), tlsTimeout), nil
	}
	transport, errGet := antigravityTransports.Get(key, build)
	if errGet != nil {
		log.Debugf("antigravity executor: cache HTTP/1.1 transport failed: %v", errGet)
		unpooled, _ := build()
		return unpooled
	}
	return transport
}

func antigravityProxiedHTTP11Transport(
	auth *cliproxyauth.Auth,
	proxyURL string,
	configs ...*config.Config,
) *helps.CachedTransport {
	proxyURL = strings.TrimSpace(proxyURL)
	if proxyURL == "" {
		return nil
	}
	var cfg *config.Config
	if len(configs) > 0 {
		cfg = configs[0]
	}
	key := antigravityTransportKey{
		credential: antigravityTransportCredentialOf(auth),
		proxy:      proxyURL,
		pool:       resolveAntigravityPoolSettings(cfg),
		tlsTimeout: cfg.TLSHandshakeTimeout(),
	}
	transport, errGet := antigravityTransports.Get(
		key, func() (*http.Transport, error) {
			base, _, errBuild := proxyutil.BuildHTTPTransportWithTLSHandshakeTimeout(proxyURL, key.tlsTimeout)
			if errBuild != nil {
				return nil, errBuild
			}
			if base == nil {
				return nil, fmt.Errorf("antigravity executor: proxy setting produced no transport")
			}
			return cloneTransportWithHTTP11(base, configs...), nil
		},
	)
	if errGet != nil {
		return nil
	}
	return transport
}

func antigravityTransportScope(auth *cliproxyauth.Auth) string {
	if auth == nil {
		return antigravityAnonymousTransportScope
	}
	if id := strings.TrimSpace(auth.ID); id != "" {
		return "id:" + id
	}
	if auth.Attributes != nil {
		if path := strings.TrimSpace(auth.Attributes[cliproxyauth.AttributePath]); path != "" {
			return "path:" + path
		}
		if source := strings.TrimSpace(auth.Attributes[cliproxyauth.AttributeSource]); source != "" {
			return "source:" + source
		}
	}
	if refresh := strings.TrimSpace(metaStringValue(auth.Metadata, "refresh_token")); refresh != "" {
		return antigravityCredentialScope("refresh:", refresh)
	}
	if access := strings.TrimSpace(metaStringValue(auth.Metadata, "access_token")); access != "" {
		return antigravityCredentialScope("token:", access)
	}
	return antigravityAnonymousTransportScope
}

func antigravityCredentialScope(prefix, secret string) string {
	digest := sha256.Sum256([]byte(secret))
	return prefix + hex.EncodeToString(digest[:8])
}

type antigravityCompactionContextKey struct{}

type antigravityCompactionRequestContext struct {
	scope       *helps.AntigravityCompactionScope
	summary     bool
	replayModel string
}

func (e *AntigravityExecutor) compactionScope(
	auth *cliproxyauth.Auth,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
	baseModel string,
) (helps.AntigravityCompactionScope, error) {
	owner := antigravityTransportScope(auth)
	if owner == "" || owner == antigravityAnonymousTransportScope {
		return helps.AntigravityCompactionScope{}, fmt.Errorf("compaction requires a selected credential owner")
	}
	sessionID := antigravityCompactionSessionID(req, opts)
	if sessionID == "" {
		return helps.AntigravityCompactionScope{}, fmt.Errorf("compaction requires a stable session identity")
	}
	var keyMaterial []byte
	if auth != nil {
		if refreshToken := strings.TrimSpace(metaStringValue(auth.Metadata, "refresh_token")); refreshToken != "" {
			keyMaterial = []byte(refreshToken)
		}
	}
	if len(keyMaterial) == 0 && auth != nil {
		if accessToken := strings.TrimSpace(metaStringValue(auth.Metadata, "access_token")); accessToken != "" {
			keyMaterial = []byte(accessToken)
		}
	}
	if len(keyMaterial) == 0 && e != nil && e.cfg != nil {
		if secret := strings.TrimSpace(e.cfg.RemoteManagement.SecretKey); secret != "" {
			keyMaterial = []byte(secret)
		}
	}
	return helps.AntigravityCompactionScope{
		Provider:    antigravityAuthType,
		Model:       strings.TrimSpace(baseModel),
		Session:     sessionID,
		Owner:       owner,
		KeyMaterial: keyMaterial,
	}, nil
}

func antigravityCompactionSessionID(
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
) string {
	keys := []struct {
		name   string
		prefix string
	}{
		{name: cliproxyexecutor.CanonicalSessionIDMetadataKey},
		{name: cliproxyexecutor.LCPAffinitySessionIDMetadataKey},
		{name: cliproxyexecutor.ExecutionSessionMetadataKey, prefix: "execution:"},
		{name: cliproxyexecutor.DerivedSessionIDMetadataKey, prefix: "derived:"},
	}
	for _, key := range keys {
		for _, metadata := range []map[string]any{opts.Metadata, req.Metadata} {
			if value := metadataString(metadata, key.name); value != "" {
				return cliproxysession.BoundSessionIdentity(key.prefix + value)
			}
		}
	}

	for _, headerName := range []string{"Session-Id", "Session_id"} {
		if value := cliproxysession.NormalizeExplicitID(opts.Headers.Get(headerName)); value != "" {
			return cliproxysession.BoundSessionIdentity("codex:" + value)
		}
	}

	payload := opts.OriginalRequest
	if len(payload) == 0 {
		payload = req.Payload
	}
	metadata := make(map[string]any, len(req.Metadata)+len(opts.Metadata))
	maps.Copy(metadata, req.Metadata)
	maps.Copy(metadata, opts.Metadata)
	if info, ok := cliproxysession.ExtractSessionInfo(opts.Headers, payload, metadata); ok {
		return cliproxysession.BoundSessionIdentity(info.SessionID)
	}
	return ""
}

func newAntigravityHTTPClient(
	ctx context.Context,
	cfg *config.Config,
	auth *cliproxyauth.Auth,
	timeout time.Duration,
) *http.Client {
	if proxyURL := effectiveProxyURL(ctx, cfg, auth); proxyURL != "" {
		if transport := antigravityProxiedHTTP11Transport(auth, proxyURL, cfg); transport != nil {
			return httptransport.Decorate(ctx, &http.Client{Transport: transport, Timeout: timeout})
		}
	}

	base, _ := http.DefaultTransport.(*http.Transport)
	client := &http.Client{Transport: proxyAwareHTTPTransport(ctx, cfg, auth, base)}
	if timeout > 0 {
		client.Timeout = timeout
	}
	if transport, ok := client.Transport.(*http.Transport); ok || client.Transport == nil {
		if transport == nil {
			client.Transport = antigravityHTTP11TransportWithTimeout(
				auth, antigravityBaseTransport, cfg.TLSHandshakeTimeout(), cfg,
			)
		} else {
			client.Transport = antigravityHTTP11Transport(auth, transport, cfg)
		}
	}
	return httptransport.Decorate(ctx, client)
}

func validateAntigravityRequestSignatures(
	ctx context.Context,
	modelName string,
	from sdktranslator.Format,
	rawJSON []byte,
) ([]byte, error) {
	if from != sdktranslator.FormatClaude {
		return rawJSON, nil
	}
	ctx = cache.RequireSignatureCacheScope(ctx)
	for messageIndex, message := range gjson.GetBytes(rawJSON, "messages").Array() {
		if message.Get("role").String() != "assistant" {
			continue
		}
		for blockIndex, block := range message.Get("content").Array() {
			if block.Get("type").String() != "thinking" ||
				strings.TrimSpace(block.Get("signature").String()) != "" {
				continue
			}
			thinkingText := thinking.GetThinkingText(block)
			if strings.TrimSpace(thinkingText) == "" {
				continue
			}
			cached, err := cache.GetCachedSignatureRequired(ctx, modelName, thinkingText)
			if err != nil {
				return nil, err
			}
			if cached == "" {
				continue
			}
			rawJSON, err = sjson.SetBytes(
				rawJSON, fmt.Sprintf("messages.%d.content.%d.signature", messageIndex, blockIndex), cached,
			)
			if err != nil {
				return nil, fmt.Errorf("restore thinking signature: %w", err)
			}
		}
	}
	if err := antigravityclaude.ValidateSignatureLengths(rawJSON); err != nil {
		return nil, err
	}
	var cleaned []byte
	target, stage, reason := "claude", "prefix_cleanup", "empty_or_non_claude_signature"
	if antigravityUsesReasoningReplayCache(modelName) {
		cleaned = antigravityclaude.StripInvalidGeminiSignatureThinkingBlocks(rawJSON)
		target, stage, reason = "gemini", "provider_cleanup", "empty_or_non_gemini_signature"
	} else {
		cleaned = antigravityclaude.StripEmptySignatureThinkingBlocks(rawJSON)
	}
	if log.IsLevelEnabled(log.DebugLevel) && !bytes.Equal(rawJSON, cleaned) {
		countThinking := func(payload []byte) int {
			count := 0
			for _, message := range util.GetGJSONBytesNoCopy(payload, "messages").Array() {
				content := message.Get("content")
				if !content.IsArray() {
					continue
				}
				content.ForEach(
					func(_, part gjson.Result) bool {
						if part.Get("type").String() == "thinking" {
							count++
						}
						return true
					},
				)
			}
			return count
		}
		before, after := countThinking(rawJSON), countThinking(cleaned)
		if removed := before - after; removed > 0 {
			logWithRequestID(ctx).WithFields(
				log.Fields{
					"component": "signature_sanitizer", "executor": "antigravity", "target_provider": target,
					"target_model": modelName, "action": "drop_thinking_blocks", "stage": stage, "reason": reason,
					"count": removed, "before_thinking_blocks": before, "after_thinking_blocks": after,
				},
			).Debug("antigravity executor: dropped thinking blocks with incompatible signatures")
		}
	}
	return cleaned, nil
}

func hasAntigravityClaudeTypedWebSearchTool(payload []byte) bool {
	tools := util.GetGJSONBytesNoCopy(payload, "tools")
	if !tools.IsArray() {
		return false
	}
	for _, tool := range tools.Array() {
		switch tool.Get("type").String() {
		case "web_search_20250305", "web_search_20260209":
			return true
		}
	}
	return false
}

func hasAntigravityGoogleSearchTool(payload []byte) bool {
	tools := util.GetGJSONBytesNoCopy(payload, "request.tools")
	if !tools.IsArray() {
		return false
	}
	for _, tool := range tools.Array() {
		if tool.Get("googleSearch").Exists() {
			return true
		}
	}
	return false
}

func shouldResolveAntigravityWebSearchGroundingURLs(
	from sdktranslator.Format,
	originalRequestRawJSON, requestRawJSON []byte,
) bool {
	if !hasAntigravityGoogleSearchTool(requestRawJSON) {
		return false
	}
	switch from {
	case sdktranslator.FormatClaude:
		return hasAntigravityClaudeTypedWebSearchTool(originalRequestRawJSON)
	case sdktranslator.FormatOpenAIResponse:
		for _, tool := range util.GetGJSONBytesNoCopy(originalRequestRawJSON, "tools").Array() {
			switch tool.Get("type").String() {
			case "web_search", "web_search_2025_08_26", "web_search_preview", "web_search_preview_2025_03_11":
				return true
			}
		}
	}
	return false
}

func (e *AntigravityExecutor) resolveWebSearchGroundingURLs(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	from sdktranslator.Format,
	originalRequestRawJSON, requestRawJSON, responseRawJSON []byte,
) []byte {
	if !shouldResolveAntigravityWebSearchGroundingURLs(from, originalRequestRawJSON, requestRawJSON) {
		return responseRawJSON
	}
	return resolveAntigravityGroundingURLs(ctx, e.cfg, auth, responseRawJSON)
}

// Identifier returns the executor identifier.
func (e *AntigravityExecutor) Identifier() string { return antigravityAuthType }

// PrepareRequest injects Antigravity credentials into the outgoing HTTP request.
func (e *AntigravityExecutor) PrepareRequest(req *http.Request, auth *cliproxyauth.Auth) error {
	if req == nil {
		return nil
	}
	if _, err := CheckAntigravityTOSForRequest(req.Context(), auth, req); err != nil {
		return err
	}
	_, err := e.prepareHTTPAuthorization(req, auth)
	return err
}

func (e *AntigravityExecutor) prepareHTTPAuthorization(
	req *http.Request,
	auth *cliproxyauth.Auth,
) (*cliproxyauth.Auth, error) {
	token, updated, err := e.ensureAccessToken(req.Context(), auth)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(token) == "" {
		return nil, statusErr{code: http.StatusUnauthorized, msg: "missing access token"}
	}
	util.ApplyCredentialHeader(req, "Authorization", "Bearer "+token)
	if updated != nil {
		auth = updated
	}
	if auth != nil {
		antigravity.ApplyAccountTrack(req, auth.Metadata)
	}
	return auth, nil
}

// HttpRequest injects Antigravity credentials into the request and executes it.
// It uses a whitelist approach: all incoming headers are stripped and only
// the minimum set required by the Antigravity protocol is explicitly set.
func (e *AntigravityExecutor) HttpRequest(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	req *http.Request,
) (*http.Response, error) {
	if req == nil {
		return nil, fmt.Errorf("antigravity executor: request is nil")
	}
	if ctx == nil {
		ctx = req.Context()
	}
	if _, err := CheckAntigravityTOSForRequest(ctx, auth, req); err != nil {
		return nil, err
	}
	httpReq := req.Clone(ctx)
	httpReq.Close = false

	httpReq.Header = make(http.Header, 3)
	if contentType := req.Header.Get("Content-Type"); contentType != "" {
		httpReq.Header.Set("Content-Type", contentType)
	}
	auth, err := e.prepareHTTPAuthorization(httpReq, auth)
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("User-Agent", resolveUserAgent(auth))

	httpClient := newAntigravityHTTPClient(ctx, e.cfg, auth, 0)
	httpClient.CheckRedirect = checkUpstreamRedirect
	pauseGeneration, err := CheckAntigravityTOSForRequest(ctx, auth, httpReq)
	if err != nil {
		return nil, err
	}
	httpResp, errDo := httpClient.Do(httpReq)
	if errDo != nil {
		return nil, antigravityRequestError(ctx, errDo)
	}
	if httpResp.StatusCode == http.StatusTooManyRequests {
		CloseAntigravityAuthIdleTransports(auth)
	}
	if denied := observeAntigravityDirectDenial(auth, httpReq, httpResp, pauseGeneration); denied != nil {
		auth.ReportAntigravityTOSViolation(ctx, denied)
	}
	return httpResp, nil
}

func injectEnabledCreditTypes(payload []byte) []byte {
	if len(payload) == 0 {
		return nil
	}
	if !gjson.ValidBytes(payload) {
		return nil
	}
	creditTypes := common.GeminiField(
		gjson.ParseBytes(payload), gjson.Result.IsArray,
		"enabledCreditTypes", "enabled_credit_types", "request.enabledCreditTypes", "request.enabled_credit_types",
	)
	credits := make([]json.RawMessage, 0, len(creditTypes.Array())+1)
	paid := false
	for _, item := range creditTypes.Array() {
		if antigravityUpgradeCreditType(item) {
			continue
		}
		if antigravityPaidCreditType(item) {
			if paid {
				continue
			}
			paid = true
		}
		credits = append(credits, json.RawMessage(item.Raw))
	}
	if !paid {
		credits = append(credits, json.RawMessage(`"GOOGLE_ONE_AI"`))
	}
	updated, err := sjson.SetBytes(payload, "enabledCreditTypes", credits)
	if err != nil {
		return nil
	}
	for _, field := range []string{
		"enabled_credit_types", "request.enabledCreditTypes", "request.enabled_credit_types",
	} {
		updated, _ = sjson.DeleteBytes(updated, field)
	}
	return updated
}

func antigravityPaidCreditType(value gjson.Result) bool {
	if number, ok := util.GJSONInt64(value); ok {
		return number == 1
	}
	return value.Type == gjson.String && strings.EqualFold(strings.TrimSpace(value.Str), "GOOGLE_ONE_AI")
}

func antigravityUpgradeCreditType(value gjson.Result) bool {
	if number, ok := util.GJSONInt64(value); ok && number == 4 {
		return true
	}
	return value.Type == gjson.String && strings.EqualFold(strings.TrimSpace(value.Str), "GOOGLE_ONE_HELIUM")
}

func antigravityCreditsRetryEnabled(cfg *config.Config) bool {
	return cfg != nil && cfg.QuotaExceeded.AntigravityCredits
}

func antigravityCreditsHintRequired(
	ctx context.Context, authID string,
) (cliproxyauth.AntigravityCreditsHint, bool, error) {
	hint, found, err := cliproxyauth.GetAntigravityCreditsHintRequired(ctx, authID)
	if err != nil || (found && hint.Known) {
		return hint, found, err
	}
	client, homeMode, err := home.KVClientFromContext(ctx)
	if err != nil || !homeMode {
		return hint, found, err
	}
	raw, found, err := client.KVGet(ctx, "cpa:antigravity:credits-balance:"+strings.TrimSpace(authID))
	if err != nil || !found {
		return cliproxyauth.AntigravityCreditsHint{}, false, err
	}
	var balance cliproxyauth.AntigravityCreditsHint
	if err := json.Unmarshal(raw, &balance); err != nil {
		return cliproxyauth.AntigravityCreditsHint{}, false, fmt.Errorf("decode Home credits balance: %w", err)
	}
	balance.Available = balance.Known && balance.CreditAmount >= balance.MinCreditAmount
	return balance, true, nil
}

func antigravityHasExplicitCreditsBalanceExhaustedReason(body []byte) bool {
	if len(body) == 0 {
		return false
	}
	details := antigravity.RPCError(body).Get("details")
	if !details.Exists() || !details.IsArray() {
		return false
	}
	for _, detail := range details.Array() {
		if detail.Get("@type").String() != "type.googleapis.com/google.rpc.ErrorInfo" {
			continue
		}
		switch strings.ToUpper(strings.TrimSpace(detail.Get("reason").Str)) {
		case "INSUFFICIENT_G1_CREDITS_BALANCE",
			"PREPAID_BALANCE_EXHAUSTED",
			"INSUFFICIENT_CREDITS",
			"CREDITS_EXHAUSTED":
			return true
		}
	}
	return false
}

func antigravityHardQuotaExhausted(body []byte) bool {
	rpc := antigravity.RPCError(body)
	message := strings.ToLower(rpc.Get("message").Str)
	if strings.Contains(message, "quota_exhausted") || strings.Contains(message, "quota exhausted") {
		return true
	}
	for _, detail := range rpc.Get("details").Array() {
		if !detail.IsObject() || detail.Get("@type").Str != "type.googleapis.com/google.rpc.ErrorInfo" {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(detail.Get("reason").Str), "QUOTA_EXHAUSTED") {
			return true
		}
		for _, field := range []string{"quota_metric", "quotaMetric", "quota_limit", "quotaLimit"} {
			value := strings.ToLower(detail.Get("metadata." + field).Str)
			for _, marker := range []string{
				"daily", "per_day", "perday", "per day", "weekly", "per_week", "perweek", "per week", "billing",
			} {
				if strings.Contains(value, marker) {
					return true
				}
			}
		}
	}
	return false
}

func markAntigravityCreditsUnavailable(ctx context.Context, auth *cliproxyauth.Auth, cfg *config.Config) {
	if auth == nil || strings.TrimSpace(auth.ID) == "" ||
		cliproxyauth.QuotaCooldownDisabledForAuthWithConfig(auth, cfg) {
		return
	}
	if !auth.PublishAntigravityCreditsHintWithContext(
		ctx, cliproxyauth.AntigravityCreditsHint{
			Known: true, Available: false, CreditAmount: 0, MinCreditAmount: 1, UpdatedAt: time.Now(),
		},
	) {
		log.Debug("antigravity executor: discarded an outdated credits exhaustion")
	}
}

// antigravityRetryOutcome signals how the retry loop should proceed after an error.
type antigravityRetryOutcome int

const (
	antigravityRetryNextURL     antigravityRetryOutcome = iota // try next baseURL
	antigravityRetryNextAttempt                                // sleep then retry from the first baseURL
	antigravityRetryAbort                                      // stop and return the error
)

type antigravityHomeKVError struct {
	statusErr
	cause error
}

//goland:noinspection GoUnnecessarilyExportedIdentifiers
func (e antigravityHomeKVError) Unwrap() error { return e.cause }

func homeKVUnavailableStatusErr(cause error) error {
	return antigravityHomeKVError{
		code: http.StatusServiceUnavailable, msg: "home kv store unavailable: " + cause.Error(),
		requestScoped: true, cause: cause,
	}
}

func (e *AntigravityExecutor) antigravityHomeCooldownClient(
	ctx context.Context, auth *cliproxyauth.Auth, model string,
) (home.KVClient, string, error) {
	if auth == nil || strings.TrimSpace(auth.ID) == "" || strings.TrimSpace(model) == "" ||
		cliproxyauth.QuotaCooldownDisabledForAuthWithConfig(auth, e.cfg) ||
		(cliproxyauth.AntigravityCreditsRequested(ctx) && antigravityCreditsRetryEnabled(e.cfg)) {
		return nil, "", nil
	}
	// 仅提供调度的 SDK 客户端沿用 Home 自身的冷却管理
	if scope, scoped := home.ClientScopeFromContext(ctx); scoped && scope.Client == nil {
		return nil, "", nil
	}
	client, homeMode, err := home.KVClientFromContext(ctx)
	if err != nil {
		return nil, "", homeKVUnavailableStatusErr(err)
	}
	if !homeMode {
		return nil, "", nil
	}
	key := "cpa:antigravity:short-cooldown:" + strings.TrimSpace(
		auth.ID,
	) + ":" + home.HashKeyPart(
		strings.TrimSpace(model),
	)
	return client, key, nil
}

func (e *AntigravityExecutor) antigravityHomeCooldown(
	ctx context.Context, auth *cliproxyauth.Auth, model string,
) error {
	client, key, err := e.antigravityHomeCooldownClient(ctx, auth, model)
	if err != nil || client == nil {
		return err
	}
	raw, found, err := client.KVGet(ctx, key)
	if err != nil {
		return homeKVUnavailableStatusErr(err)
	}
	if !found {
		return nil
	}
	deadline, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
	if err != nil {
		return homeKVUnavailableStatusErr(err)
	}
	remaining := time.Until(time.Unix(0, deadline))
	if remaining <= 0 {
		if _, err := client.KVDel(ctx, key); err != nil {
			return homeKVUnavailableStatusErr(err)
		}
		return nil
	}
	return statusErr{
		code: http.StatusTooManyRequests, msg: "model is in a short cooldown", retryAfter: &remaining,
		dispatchPhase: cliproxyexecutor.DispatchPhaseNotSent,
	}
}

func (e *AntigravityExecutor) markAntigravityHomeCooldown(
	ctx context.Context, auth *cliproxyauth.Auth, model string, wait time.Duration,
) error {
	client, key, err := e.antigravityHomeCooldownClient(ctx, auth, model)
	if err != nil || client == nil {
		return err
	}
	value := []byte(strconv.FormatInt(time.Now().Add(wait).UnixNano(), 10))
	written, err := client.KVSet(ctx, key, value, home.KVSetOptions{EX: wait + 5*time.Second})
	if err != nil {
		return homeKVUnavailableStatusErr(err)
	}
	if !written {
		return homeKVUnavailableStatusErr(home.ErrNotConnected)
	}
	return nil
}

// sendWithRetry executes an HTTP request across multiple base URLs with retry support
// for rate limiting and no-capacity errors. On a 2xx response it returns the open
// *http.Response (body unread) for the caller to consume. On error, it handles all
// retry/fallback logic and returns a terminal error.
func (e *AntigravityExecutor) sendWithRetry(
	ctx context.Context,
	httpClient *http.Client,
	baseURLs []string,
	attempts int,
	baseModel string,
	auth *cliproxyauth.Auth,
	buildReq func(baseURL string) (*http.Request, error),
) (*http.Response, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := e.antigravityHomeCooldown(ctx, auth, baseModel); err != nil {
		return nil, err
	}
	for attempt := range attempts {
		resp, err := e.sendAcrossBaseURLs(
			ctx,
			httpClient,
			baseURLs,
			attempts,
			attempt,
			baseModel,
			auth,
			buildReq,
		)
		if err == nil {
			return resp, nil
		}
		_, ok := errors.AsType[antigravityRetryError](err)
		if !ok {
			return nil, err
		}
		// antigravityRetryNextAttempt: delay was already applied by sendAcrossBaseURLs
	}
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return nil, statusErr{
		code: http.StatusServiceUnavailable,
		msg:  "antigravity executor: no base url available",
	}
}

// antigravityRetryError wraps a terminal error with a retry signal; it is only
// used internally by sendAcrossBaseURLs to tell sendWithRetry to continue.
type antigravityRetryError struct{ err error }

func (r antigravityRetryError) Error() string { return r.err.Error() }

//goland:noinspection GoUnnecessarilyExportedIdentifiers
func (r antigravityRetryError) Unwrap() error { return r.err }

// sendAcrossBaseURLs tries each base URL once and returns the first 2xx response.
// If all base URLs fail, it returns either a terminal error or an
// antigravityRetryError signaling that the outer loop should try again.
func (e *AntigravityExecutor) sendAcrossBaseURLs(
	ctx context.Context,
	httpClient *http.Client,
	baseURLs []string,
	attempts, attempt int,
	baseModel string,
	auth *cliproxyauth.Auth,
	buildReq func(baseURL string) (*http.Request, error),
) (*http.Response, error) {
	for idx, baseURL := range baseURLs {
		hasNextURL := idx+1 < len(baseURLs)

		httpReq, errReq := buildReq(baseURL)
		if errReq != nil {
			return nil, errReq
		}

		pauseGeneration, err := CheckAntigravityTOSForRequest(ctx, auth, httpReq)
		if err != nil {
			return nil, err
		}
		httpResp, errDo := httpClient.Do(httpReq)
		if errDo != nil {
			errDo = antigravityRequestError(ctx, errDo)
			recordAPIResponseError(ctx, e.cfg, errDo, httpResp)
			return nil, errDo
		}

		recordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone(), httpResp)

		if httpResp.StatusCode >= http.StatusOK && httpResp.StatusCode < http.StatusMultipleChoices {
			return httpResp, nil
		}

		// Error status: read body and apply retry logic
		bodyBytes, errRead := io.ReadAll(io.LimitReader(httpResp.Body, (50<<20)+1))
		if errClose := httpResp.Body.Close(); errClose != nil {
			log.Errorf("antigravity executor: close response body error: %v", errClose)
		}
		oversize := len(bodyBytes) > 50<<20
		if oversize {
			bodyBytes = bodyBytes[:50<<20]
		}
		visibleBody := antigravityVisibleErrorBody(httpResp.StatusCode, bodyBytes)
		appendAPIResponseChunk(ctx, e.cfg, visibleBody)
		antigravityReleaseDeniedTransport(auth, httpResp.StatusCode, bodyBytes)
		if errRead != nil {
			recordAPIResponseError(ctx, e.cfg, errRead)
			return nil, responseStartedError{
				cause: errors.Join(buildStatusError(httpResp.StatusCode, bodyBytes, httpResp.Header), errRead),
				body:  new(string(visibleBody)),
			}
		}

		if !oversize {
			if denied := antigravityTerminalTOSError(
				auth, httpReq, httpResp, bodyBytes, pauseGeneration,
			); denied != nil {
				return nil, denied
			}
		}

		log.Debugf(
			"antigravity executor: upstream error status: %d, body: %s", httpResp.StatusCode,
			summarizeErrorBody(httpResp.Header.Get("Content-Type"), visibleBody),
		)

		if httpResp.StatusCode == http.StatusTooManyRequests && cliproxyauth.AntigravityCreditsRequested(ctx) &&
			antigravityCreditsRetryEnabled(
				e.cfg,
			) && antigravityHasExplicitCreditsBalanceExhaustedReason(bodyBytes) {
			markAntigravityCreditsUnavailable(ctx, auth, e.cfg)
		}

		outcome := e.classifyErrorForRetry(
			ctx,
			httpResp.StatusCode,
			bodyBytes,
			hasNextURL,
			attempts,
			attempt,
			baseModel,
			baseURL,
			baseURLs,
			idx,
			httpResp.Header,
		)
		if ctx != nil && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		switch outcome {
		case antigravityRetryNextURL:
			continue
		case antigravityRetryNextAttempt:
			return nil, antigravityRetryError{
				err: buildStatusError(httpResp.StatusCode, bodyBytes, httpResp.Header),
			}
		case antigravityRetryAbort:
			// fall through to return error below
		}

		terminal := buildStatusError(httpResp.StatusCode, bodyBytes, httpResp.Header)
		if httpResp.StatusCode == http.StatusTooManyRequests &&
			!antigravityHasExplicitCreditsBalanceExhaustedReason(bodyBytes) {
			quotaExhausted := antigravityHardQuotaExhausted(bodyBytes)
			timed, ok := errors.AsType[interface {
				error
				RetryAfter() *time.Duration
			}](terminal)
			if !quotaExhausted && ok {
				if delay := timed.RetryAfter(); delay != nil && *delay > 500*time.Millisecond &&
					*delay < 5*time.Minute {
					if err := e.markAntigravityHomeCooldown(ctx, auth, baseModel, *delay); err != nil {
						return nil, err
					}
				}
			}
		}
		return nil, terminal
	}

	return nil, statusErr{
		code: http.StatusServiceUnavailable,
		msg:  "antigravity executor: no base url available",
	}
}

// classifyErrorForRetry decides how to handle an error status code in the retry loop.
func (e *AntigravityExecutor) classifyErrorForRetry(
	ctx context.Context,
	statusCode int,
	bodyBytes []byte,
	hasNextURL bool,
	attempts, attempt int,
	baseModel, baseURL string,
	baseURLs []string,
	idx int,
	headers ...http.Header,
) antigravityRetryOutcome {
	if incompleteGoogleRPC(bodyBytes) {
		return antigravityRetryAbort
	}
	if statusCode == http.StatusTooManyRequests &&
		(antigravityHardQuotaExhausted(bodyBytes) || antigravityShouldRetryNoCapacity(statusCode, bodyBytes)) {
		return antigravityRetryAbort
	}
	if statusCode == http.StatusTooManyRequests && hasNextURL {
		log.Debugf(
			"antigravity executor: rate limited on base url %s, retrying with fallback base url: %s",
			baseURL, baseURLs[idx+1],
		)
		return antigravityRetryNextURL
	}

	if statusCode == http.StatusTooManyRequests && attempt+1 < attempts &&
		strings.EqualFold(strings.TrimSpace(antigravity.RPCError(bodyBytes).Get("status").Str), "RESOURCE_EXHAUSTED") &&
		!antigravityHasExplicitCreditsBalanceExhaustedReason(bodyBytes) &&
		!strings.Contains(strings.ToLower(antigravity.RPCError(bodyBytes).Get("message").Str), "credit") {
		if delay := parseGeminiStructuredRetryDelay(bodyBytes); delay != nil {
			if hint := parseGeminiMessageRetryDelay(bodyBytes); hint != nil {
				*delay = max(*delay, *hint)
			}
			if len(headers) > 0 {
				if headerDelay := parseRetryAfterHeader(headers[0], time.Now()); headerDelay != nil {
					*delay = max(*delay, *headerDelay)
				}
			}
			if *delay <= 500*time.Millisecond {
				wait := max(*delay, time.Duration(min(attempt+1, 5))*100*time.Millisecond)
				if errWait := antigravityWait(ctx, wait); errWait == nil {
					return antigravityRetryNextAttempt
				}
			}
		}
	}

	if antigravityShouldRetryNoCapacity(statusCode, bodyBytes) {
		if hasNextURL {
			log.Debugf(
				"antigravity executor: no capacity on base url %s, retrying with fallback base url: %s",
				baseURL, baseURLs[idx+1],
			)
			return antigravityRetryNextURL
		}
		if attempt+1 < attempts {
			delay := antigravityNoCapacityRetryDelay(attempt)
			log.Debugf(
				"antigravity executor: no capacity for model %s, retrying in %s (attempt %d/%d)", baseModel,
				delay, attempt+1, attempts,
			)
			if errWait := antigravityWait(ctx, delay); errWait == nil {
				return antigravityRetryNextAttempt
			}
		}
	}

	return antigravityRetryAbort
}

type antigravityQuotaError struct {
	statusErr
	exhausted bool
}

func (e antigravityQuotaError) IsAntigravityQuotaExhausted() bool { return e.exhausted }

type antigravityNoCapacityError struct {
	statusErr
}

func (e antigravityNoCapacityError) ExecutionDisposition() cliproxyexecutor.ExecutionDisposition {
	return cliproxyexecutor.ExecutionDisposition{
		DispatchPhase:  cliproxyexecutor.DispatchPhaseResponseStarted,
		Outcome:        cliproxyexecutor.ExecutionOutcomeRejectedBeforeProcessing,
		RetryDirective: cliproxyexecutor.RetryDirectiveNextProvider,
		EffectScope:    cliproxyexecutor.StateEffectScopeProvider,
	}
}

// buildStatusError creates a statusErr, including retryAfter for 429 responses.
func buildStatusError(statusCode int, body []byte, headers ...http.Header) error {
	sErr := statusErr{code: statusCode, msg: string(antigravityVisibleErrorBody(statusCode, body))}
	if len(headers) > 0 {
		sErr = sErr.withUpstreamResponse(headers[0])
	}
	if incompleteGoogleRPC(body) {
		return openAICompatResponseFailure(sErr, cliproxyexecutor.ExecutionOutcomeUnknown)
	}
	if statusCode == http.StatusForbidden {
		if reason, trusted := antigravity.AccountActionReason(body); reason != "" && !trusted {
			return sErr.asRequestRejection()
		}
		return antigravityDeniedError{statusErr: sErr, reason: antigravityAccountDenial(body)}
	}
	if statusCode == http.StatusTooManyRequests {
		if retryAfter, parseErr := parseRetryDelay(body); parseErr == nil && retryAfter != nil &&
			(sErr.retryAfter == nil || *retryAfter > *sErr.retryAfter) {
			sErr.retryAfter = retryAfter
		}
	}
	if antigravityShouldRetryNoCapacity(statusCode, body) {
		return antigravityNoCapacityError{statusErr: sErr}
	}
	var failure error = sErr
	if statusCode == http.StatusTooManyRequests {
		failure = antigravityQuotaError{statusErr: sErr, exhausted: antigravityHardQuotaExhausted(body)}
	}
	if len(body) == 0 {
		return responseStartedError{cause: failure, body: new("")}
	}
	return failure
}

func antigravityRequestError(ctx context.Context, err error) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

func antigravityResponseReadError(ctx context.Context, err error) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if err == nil {
		return nil
	}
	return markResponseStarted(err)
}

func sendAntigravityStreamReadError(
	ctx context.Context,
	out chan cliproxyexecutor.StreamChunk,
	err error,
) {
	chunk := cliproxyexecutor.StreamChunk{Err: err}
	if ctx == nil || ctx.Err() == nil {
		_ = sendStreamChunk(ctx, out, chunk)
		return
	}

	select {
	case out <- chunk:
		return
	default:
	}
	select {
	case <-out:
	default:
	}
	timer := time.NewTimer(100 * time.Millisecond)
	defer timer.Stop()
	select {
	case out <- chunk:
	case <-timer.C:
	}
}

type antigravityStreamPayloadAssembler struct {
	pending []byte
	sse     bool
}

func (a *antigravityStreamPayloadAssembler) appendLine(line []byte) ([]byte, error) {
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) == 0 {
		if a.sse && len(a.pending) > 0 {
			return nil, statusErr{
				code: http.StatusBadGateway, msg: "Google stream contains incomplete SSE JSON payload",
			}
		}
		return nil, nil
	}
	if bytes.HasPrefix(trimmed, []byte("event:")) || bytes.HasPrefix(trimmed, []byte(":")) {
		if len(a.pending) > 0 {
			return nil, statusErr{
				code: http.StatusBadGateway, msg: "Google stream contains incomplete JSON payload",
			}
		}
		return nil, nil
	}
	isData := bytes.HasPrefix(trimmed, []byte("data:"))
	if isData {
		trimmed = bytes.TrimSpace(trimmed[len("data:"):])
	}
	if bytes.Equal(trimmed, []byte("[DONE]")) {
		return nil, a.finish()
	}
	if len(a.pending) == 0 {
		trimmed = unwrapAntigravityRPCError(trimmed)
		if len(trimmed) == 0 || trimmed[0] != '{' && trimmed[0] != '[' {
			return nil, nil
		}
		if json.Valid(trimmed) {
			return trimmed, nil
		}
		a.sse = isData
		a.pending = bytes.Clone(trimmed)
		return nil, nil
	}
	if len(a.pending)+1+len(trimmed) > streamScannerBuffer {
		return nil, statusErr{
			code: http.StatusBadGateway, msg: "Google stream JSON payload exceeds maximum allowed size",
		}
	}
	a.pending = append(a.pending, '\n')
	a.pending = append(a.pending, trimmed...)
	if !json.Valid(a.pending) {
		return nil, nil
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, a.pending); err != nil {
		return nil, err
	}
	payload := unwrapAntigravityRPCError(compact.Bytes())
	a.pending = nil
	a.sse = false
	return payload, nil
}

func (a *antigravityStreamPayloadAssembler) finish() error {
	if len(a.pending) > 0 {
		return statusErr{
			code: http.StatusBadGateway,
			msg:  "Google stream ended with incomplete JSON payload",
		}
	}
	return nil
}

func antigravityStreamPayloadTerminal(payload []byte) bool {
	return common.GeminiTerminalFinish(gjson.ParseBytes(payload)) != ""
}

func antigravityIncompleteStreamError() error {
	return codexIncompleteStreamError{
		code: http.StatusBadGateway, msg: "antigravity stream ended before terminal event",
	}
}

func unwrapAntigravityRPCError(payload []byte) []byte {
	trimmed := bytes.TrimSpace(payload)
	if len(trimmed) == 0 || trimmed[0] != '[' || !gjson.ValidBytes(trimmed) {
		return payload
	}
	for _, item := range gjson.ParseBytes(trimmed).Array() {
		if item.IsObject() && (item.Get("error").IsObject() || item.Get("response.error").IsObject() ||
			antigravity.RPCError([]byte(item.Raw)).Exists()) {
			return []byte(item.Raw)
		}
	}
	return payload
}

func antigravityStreamPayloadError(auth *cliproxyauth.Auth, payload []byte, headers http.Header) (error, bool) {
	upstreamError := antigravity.RPCError(payload)
	if !upstreamError.Exists() {
		return nil, false
	}
	statusCode := antigravityRPCStatus(upstreamError)
	antigravityReleaseDeniedTransport(auth, statusCode, payload)
	switch statusCode {
	case http.StatusUnauthorized:
		failure := buildStatusError(statusCode, payload, headers)
		message := strings.ToLower(upstreamError.Get("message").Str)
		code, _ := util.GJSONInt64(upstreamError.Get("code"))
		if gjson.ValidBytes(payload) && (code == 16 ||
			strings.EqualFold(strings.TrimSpace(upstreamError.Get("status").Str), "UNAUTHENTICATED") ||
			strings.Contains(message, "token") && strings.Contains(message, "expired")) {
			return failure, true
		}
		return acceptedRequestError{responseStartedError{cause: failure}}, true
	case http.StatusForbidden, http.StatusTooManyRequests:
		return buildStatusError(statusCode, payload, headers), true
	default:
		return newUpstreamStatusErr(statusCode, payload, headers), true
	}
}

func antigravityRPCStatus(rpc gjson.Result) int {
	var grpc uint64
	for _, field := range []string{"code", "status_code"} {
		value := rpc.Get(field)
		raw := value.Raw
		if value.Type == gjson.String {
			raw = strings.TrimSpace(value.Str)
		}
		code, err := strconv.ParseUint(raw, 10, 16)
		if err != nil {
			continue
		}
		if code >= 400 && code <= 599 {
			return int(code)
		}
		if grpc == 0 && code <= 16 {
			grpc = code
		}
	}
	if grpc != 0 {
		return [...]int{0, 499, 500, 400, 504, 404, 409, 403, 429, 400, 409, 400, 501, 500, 503, 500, 401}[grpc]
	}
	switch strings.ToUpper(strings.TrimSpace(rpc.Get("status").Str)) {
	case "CANCELLED":
		return 499
	case "UNKNOWN", "INTERNAL", "DATA_LOSS":
		return http.StatusInternalServerError
	case "UNIMPLEMENTED":
		return http.StatusNotImplemented
	case "ABORTED", "ALREADY_EXISTS":
		return http.StatusConflict
	case "UNAUTHENTICATED":
		return http.StatusUnauthorized
	case "PERMISSION_DENIED":
		return http.StatusForbidden
	case "RESOURCE_EXHAUSTED":
		return http.StatusTooManyRequests
	case "UNAVAILABLE":
		return http.StatusServiceUnavailable
	case "DEADLINE_EXCEEDED":
		return http.StatusGatewayTimeout
	case "INVALID_ARGUMENT", "FAILED_PRECONDITION", "OUT_OF_RANGE":
		return http.StatusBadRequest
	case "NOT_FOUND":
		return http.StatusNotFound
	}
	return http.StatusBadGateway
}

// Execute performs a non-streaming request to the Antigravity API.
func (e *AntigravityExecutor) Execute(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
) (resp cliproxyexecutor.Response, err error) {
	opts.OriginalRequest = originalRequestPayload(req, opts)
	if err := resolveAntigravityModel(auth, &req, opts); err != nil {
		return resp, err
	}
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	needsCompactionScope := opts.Alt == "responses/compact" ||
		helps.HasResponsesCompactionTrigger(req.Payload) ||
		helps.HasResponsesCompactionTrigger(opts.OriginalRequest) ||
		helps.HasResponsesCompactionItem(req.Payload) ||
		helps.HasResponsesCompactionItem(opts.OriginalRequest)
	var compactionScope helps.AntigravityCompactionScope
	if needsCompactionScope {
		var errScope error
		compactionScope, errScope = e.compactionScope(auth, req, opts, baseModel)
		if errScope != nil {
			return resp, statusErr{code: http.StatusBadRequest, msg: errScope.Error()}
		}
	}

	if helps.HasResponsesCompactionItem(req.Payload) || helps.HasResponsesCompactionItem(opts.OriginalRequest) {
		ctx = context.WithValue(
			ctx,
			antigravityCompactionContextKey{},
			antigravityCompactionRequestContext{scope: &compactionScope},
		)
	}
	if helps.HasResponsesCompactionItem(req.Payload) {
		expanded, errExpand := helps.ExpandAntigravityCompactionCapsules(req.Payload, compactionScope)
		if errExpand != nil {
			return resp, statusErr{code: http.StatusBadRequest, msg: errExpand.Error()}
		}
		req.Payload = expanded
	}
	if helps.HasResponsesCompactionItem(opts.OriginalRequest) {
		expandedOriginal, errOriginal := helps.ExpandAntigravityCompactionCapsules(
			opts.OriginalRequest,
			compactionScope,
		)
		if errOriginal != nil {
			return resp, statusErr{code: http.StatusBadRequest, msg: errOriginal.Error()}
		}
		opts.OriginalRequest = expandedOriginal
	}
	if opts.Alt == "responses/compact" || helps.HasResponsesCompactionTrigger(req.Payload) ||
		helps.HasResponsesCompactionTrigger(opts.OriginalRequest) {
		return e.executeCompaction(ctx, auth, req, opts, compactionScope)
	}
	isClaude := util.IsClaudeModel(baseModel)

	if isClaude || strings.Contains(baseModel, "gemini-3-pro") || strings.Contains(
		baseModel, "gemini-3.1-flash-image",
	) {
		return e.executeClaudeNonStream(ctx, auth, req, opts)
	}

	from := opts.SourceFormat
	to := sdktranslator.FromString("antigravity")

	originalPayloadSource := req.Payload
	prepared, err := e.prepareAntigravitySignedRequest(ctx, auth, &req, opts, baseModel, false)
	if err != nil {
		return resp, err
	}
	ctx, auth, token := prepared.ctx, prepared.auth, prepared.token
	originalPayload, originalTranslated, translated := req.Payload, prepared.originalTranslated, prepared.translated
	reporter := newUsageReporter(ctx, e, baseModel, auth)
	ctx = reporter.withContext(ctx)
	defer reporter.trackFailure(ctx, &err)

	translated, err = helps.ApplyThinkingWithSourcePayload(
		translated,
		req.Payload,
		originalPayloadSource,
		req.Model,
		from.String(),
		to.String(),
		e.Identifier(),
		req,
	)
	if err != nil {
		return resp, err
	}

	baseURLs := antigravityBaseURLFallbackOrder(auth)
	httpClient := newAntigravityHTTPClient(ctx, e.cfg, auth, 0)
	attempts := antigravityRetryAttempts(auth, e.cfg)

	useCredits := cliproxyauth.AntigravityCreditsRequested(ctx) && antigravityCreditsRetryEnabled(e.cfg)
	requestPayload := translated
	if useCredits {
		if creditPayload := injectEnabledCreditTypes(translated); len(creditPayload) > 0 {
			requestPayload = creditPayload
		}
	}
	requestPayload = ensureAntigravityGeminiBoundaryUserContent(baseModel, requestPayload)
	requestPayload, wireSession, err := e.prepareAntigravityRequestPayload(
		ctx,
		auth,
		req,
		opts,
		requestPayload,
		originalTranslated,
	)
	if err != nil {
		return resp, err
	}
	requestPayload, replayScope, errReplay := prepareAntigravityGeminiReasoningReplayPayload(
		ctx, baseModel, req, opts, requestPayload,
	)
	if errReplay != nil {
		return resp, errReplay
	}
	requestPayload = ensureAntigravityGeminiBoundaryUserContent(baseModel, requestPayload)
	reporter.setTranslatedReasoningEffort(requestPayload, to.String())
	httpResp, err := e.sendWithRetry(
		ctx, httpClient, baseURLs, attempts, baseModel, auth, func(baseURL string) (*http.Request, error) {
			return e.buildRequest(
				ctx, auth, token, requestPayload, wireSession, false, opts.Alt, baseURL,
			)
		},
	)
	if err != nil {
		if errClear := clearAntigravityReasoningReplayOnError(ctx, replayScope, err); errClear != nil {
			log.Warn("antigravity reasoning replay cache delete failed")
		}
		return resp, err
	}

	bodyBytes, errRead := io.ReadAll(io.LimitReader(httpResp.Body, 50<<20))
	if errClose := httpResp.Body.Close(); errClose != nil {
		log.Errorf("antigravity executor: close response body error: %v", errClose)
	}
	if errRead != nil {
		errRead = antigravityResponseReadError(ctx, errRead)
		recordAPIResponseError(ctx, e.cfg, errRead)
		return resp, errRead
	}
	if errUpstream, failed := antigravityStreamPayloadError(auth, bodyBytes, httpResp.Header); failed {
		appendAPIResponseChunk(ctx, e.cfg, []byte(errUpstream.Error()))
		recordAPIResponseError(ctx, e.cfg, errUpstream)
		reporter.publishFailureWithDetail(ctx, parseAntigravityUsage(bodyBytes), errUpstream)
		return resp, errUpstream
	}
	appendAPIResponseChunk(ctx, e.cfg, bodyBytes)
	if errOutput := checkGeminiAbnormalOutput(bodyBytes); errOutput != nil {
		recordAPIResponseError(ctx, e.cfg, errOutput)
		reporter.publishFailureWithDetail(ctx, parseAntigravityUsage(bodyBytes), errOutput)
		return resp, errOutput
	}
	replayResponse := bodyBytes
	bodyBytes = e.resolveWebSearchGroundingURLs(ctx, auth, from, originalPayload, requestPayload, bodyBytes)

	observeResponseTokenEvent(ctx, bodyBytes)
	reporter.observeResponseModel(bodyBytes)
	var param any
	converted := sdktranslator.TranslateNonStream(
		ctx, to, cliproxyexecutor.ResponseFormatOrSource(opts), req.Model, opts.OriginalRequest, requestPayload,
		bodyBytes, &param,
	)
	if errTranslate := sdktranslator.ResponseTranslationError(&param); errTranslate != nil ||
		len(converted) == 0 {
		if errTranslate == nil {
			errTranslate = statusErr{
				code: http.StatusBadGateway, msg: "antigravity response translation returned empty payload",
			}
		}
		recordAPIResponseError(ctx, e.cfg, errTranslate)
		reporter.publishFailureWithDetail(ctx, parseAntigravityUsage(bodyBytes), errTranslate)
		return resp, errTranslate
	}
	if summary, summaryErr := finishAntigravitySummary(ctx, bodyBytes, converted); summaryErr != nil {
		recordAPIResponseError(ctx, e.cfg, summaryErr)
		reporter.publishFailureWithDetail(ctx, parseAntigravityUsage(bodyBytes), summaryErr)
		return resp, summaryErr
	} else if summary != nil {
		converted = summary
	} else {
		cacheAntigravityReasoningReplayFromResponse(ctx, replayScope, requestPayload, replayResponse)
	}
	reporter.publish(ctx, parseAntigravityUsage(bodyBytes))
	resp = cliproxyexecutor.Response{Payload: converted, Headers: httpResp.Header.Clone()}
	reporter.ensurePublished(ctx)
	return resp, nil
}

func (e *AntigravityExecutor) executeCompaction(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
	compactionScope helps.AntigravityCompactionScope,
) (cliproxyexecutor.Response, error) {
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	payload := req.Payload
	if len(payload) == 0 ||
		!helps.HasResponsesCompactionTrigger(payload) && helps.HasResponsesCompactionTrigger(opts.OriginalRequest) {
		payload = opts.OriginalRequest
	}
	summaryPayload := helps.PrepareAntigravityCompactionSummaryPayload(payload, baseModel)
	summaryReq := cliproxyexecutor.Request{
		Model:    req.Model,
		Payload:  summaryPayload,
		Metadata: req.Metadata,
	}
	summaryOpts := opts
	summaryOpts.Alt = ""
	summaryOpts.Stream = false
	summaryOpts.OriginalRequest = nil
	summaryOpts.SourceFormat = sdktranslator.FormatOpenAIResponse
	summaryOpts.ResponseFormat = sdktranslator.FormatOpenAIResponse

	compaction, _ := ctx.Value(antigravityCompactionContextKey{}).(antigravityCompactionRequestContext)
	if compaction.scope != nil {
		compaction.replayModel = compaction.scope.Model
	}
	compaction.scope = &compactionScope
	compaction.summary = true
	summaryCtx := context.WithValue(ctx, antigravityCompactionContextKey{}, compaction)
	return e.Execute(summaryCtx, auth, summaryReq, summaryOpts)
}

func finishAntigravitySummary(ctx context.Context, upstream, translated []byte) ([]byte, error) {
	compaction, _ := ctx.Value(antigravityCompactionContextKey{}).(antigravityCompactionRequestContext)
	if !compaction.summary {
		return nil, nil
	}
	if candidates := common.GeminiField(
		gjson.ParseBytes(upstream), gjson.Result.IsArray, "response.candidates", "candidates",
	); len(candidates.Array()) != 1 || common.GeminiFinishReason(candidates.Get("0")) != "STOP" {
		return nil, openAICompatResponseFailure(
			statusErr{code: http.StatusBadGateway, msg: "antigravity compaction summary did not complete"},
			cliproxyexecutor.ExecutionOutcomeFailed,
		)
	}
	result, err := (&openAICompatCompaction{scope: *compaction.scope}).buildResponsesSummary(translated)
	if err != nil {
		return nil, openAICompatResponseFailure(
			statusErr{code: http.StatusBadGateway, msg: err.Error()}, cliproxyexecutor.ExecutionOutcomeFailed,
		)
	}
	return result, nil
}

// executeClaudeNonStream performs a claude non-streaming request to the Antigravity API.
func (e *AntigravityExecutor) executeClaudeNonStream(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
) (resp cliproxyexecutor.Response, err error) {
	baseModel := thinking.ParseSuffix(req.Model).ModelName

	from := opts.SourceFormat
	to := sdktranslator.FromString("antigravity")

	originalPayloadSource := req.Payload
	prepared, err := e.prepareAntigravitySignedRequest(ctx, auth, &req, opts, baseModel, true)
	if err != nil {
		return resp, err
	}
	ctx, auth, token := prepared.ctx, prepared.auth, prepared.token
	originalPayload, originalTranslated, translated := req.Payload, prepared.originalTranslated, prepared.translated
	reporter := newUsageReporter(ctx, e, baseModel, auth)
	ctx = reporter.withContext(ctx)
	defer reporter.trackFailure(ctx, &err)

	translated, err = helps.ApplyThinkingWithSourcePayload(
		translated,
		req.Payload,
		originalPayloadSource,
		req.Model,
		from.String(),
		to.String(),
		e.Identifier(),
		req,
	)
	if err != nil {
		return resp, err
	}

	baseURLs := antigravityBaseURLFallbackOrder(auth)
	httpClient := newAntigravityHTTPClient(ctx, e.cfg, auth, 0)
	attempts := antigravityRetryAttempts(auth, e.cfg)
	useCredits := cliproxyauth.AntigravityCreditsRequested(ctx) && antigravityCreditsRetryEnabled(e.cfg)
	requestPayload := translated
	if useCredits {
		if creditPayload := injectEnabledCreditTypes(translated); len(creditPayload) > 0 {
			requestPayload = creditPayload
		}
	}
	requestPayload = ensureAntigravityGeminiBoundaryUserContent(baseModel, requestPayload)
	requestPayload, wireSession, err := e.prepareAntigravityRequestPayload(
		ctx,
		auth,
		req,
		opts,
		requestPayload,
		originalTranslated,
	)
	if err != nil {
		return resp, err
	}
	requestPayload, replayScope, errReplay := prepareAntigravityGeminiReasoningReplayPayload(
		ctx, baseModel, req, opts, requestPayload,
	)
	if errReplay != nil {
		return resp, errReplay
	}
	requestPayload = ensureAntigravityGeminiBoundaryUserContent(baseModel, requestPayload)
	reporter.setTranslatedReasoningEffort(requestPayload, to.String())

	httpResp, err := e.sendWithRetry(
		ctx, httpClient, baseURLs, attempts, baseModel, auth, func(baseURL string) (*http.Request, error) {
			return e.buildRequest(
				ctx, auth, token, requestPayload, wireSession, true, opts.Alt, baseURL,
			)
		},
	)
	if err != nil {
		if errClear := clearAntigravityReasoningReplayOnError(ctx, replayScope, err); errClear != nil {
			log.Warn("antigravity reasoning replay cache delete failed")
		}
		return resp, err
	}

	defer func() {
		if errClose := httpResp.Body.Close(); errClose != nil {
			log.Errorf("antigravity executor: close response body error: %v", errClose)
		}
	}()
	var streamUsage streamUsageBuffer
	defer func() {
		if err != nil {
			if detail, ok := streamUsage.detailValue(); ok {
				reporter.publishFailureWithDetail(ctx, detail, err)
			}
		}
	}()
	replayAccumulator := newAntigravityReasoningReplayAccumulator(replayScope, requestPayload)
	scanner := bufio.NewScanner(httpResp.Body)
	scanner.Buffer(nil, streamScannerBuffer)
	var assembler antigravityStreamPayloadAssembler
	var buffer bytes.Buffer
	sawTerminalEvent := false
	sawOutput := false
	for scanner.Scan() {
		line := scanner.Bytes()
		payload, errPayload := assembler.appendLine(line)
		if errPayload != nil {
			recordAPIResponseError(ctx, e.cfg, errPayload)
			return resp, errPayload
		}
		if payload == nil {
			continue
		}
		streamUsage.observeGeminiStream(payload)
		cleaned, _ := stripGeminiStreamContinuation(payload)
		replayAccumulator.observeSSELine(cleaned)
		if errUpstream, failed := antigravityStreamPayloadError(auth, payload, httpResp.Header); failed {
			if sawOutput {
				errUpstream = acceptedRequestError{responseStartedError{cause: errUpstream}}
			}
			appendAPIResponseChunk(ctx, e.cfg, []byte(errUpstream.Error()))
			recordAPIResponseError(ctx, e.cfg, errUpstream)
			return resp, errUpstream
		}
		sawOutput = sawOutput || common.HasAntigravityResponsePayload(gjson.ParseBytes(payload))
		appendAPIResponseChunk(ctx, e.cfg, payload)
		if antigravityStreamPayloadTerminal(payload) || geminiFilterReason(payload) == "prompt_blocked" {
			sawTerminalEvent = true
		}
		observeResponseTokenEvent(ctx, payload)
		reporter.observeResponseModel(payload)
		buffer.Write(cleaned)
		buffer.WriteByte('\n')
	}
	if errScan := antigravityResponseReadError(ctx, scanner.Err()); errScan != nil {
		recordAPIResponseError(ctx, e.cfg, errScan)
		return resp, errScan
	}
	if errPayload := assembler.finish(); errPayload != nil {
		recordAPIResponseError(ctx, e.cfg, errPayload)
		return resp, errPayload
	}
	if !sawTerminalEvent {
		errIncomplete := antigravityIncompleteStreamError()
		recordAPIResponseError(ctx, e.cfg, errIncomplete)
		return resp, errIncomplete
	}
	resp.Payload, err = e.convertStreamToNonStream(buffer.Bytes())
	if err != nil {
		recordAPIResponseError(ctx, e.cfg, err)
		return resp, err
	}
	if errOutput := checkGeminiAbnormalOutput(resp.Payload); errOutput != nil {
		recordAPIResponseError(ctx, e.cfg, errOutput)
		return cliproxyexecutor.Response{}, errOutput
	}
	resp.Payload = e.resolveWebSearchGroundingURLs(
		ctx,
		auth,
		from,
		originalPayload,
		requestPayload,
		resp.Payload,
	)

	observeResponseTokenEvent(ctx, resp.Payload)
	reporter.observeResponseModel(resp.Payload)
	var param any
	converted := sdktranslator.TranslateNonStream(
		ctx, to, cliproxyexecutor.ResponseFormatOrSource(opts), req.Model, opts.OriginalRequest, requestPayload,
		resp.Payload, &param,
	)
	if errTranslate := sdktranslator.ResponseTranslationError(&param); errTranslate != nil ||
		len(converted) == 0 {
		if errTranslate == nil {
			errTranslate = statusErr{
				code: http.StatusBadGateway, msg: "antigravity response translation returned empty payload",
			}
		}
		recordAPIResponseError(ctx, e.cfg, errTranslate)
		reporter.publishFailureWithDetail(ctx, streamUsage.detail, errTranslate)
		return cliproxyexecutor.Response{}, errTranslate
	}
	if summary, summaryErr := finishAntigravitySummary(ctx, resp.Payload, converted); summaryErr != nil {
		recordAPIResponseError(ctx, e.cfg, summaryErr)
		return cliproxyexecutor.Response{}, summaryErr
	} else if summary != nil {
		converted = summary
	} else {
		replayAccumulator.commit(ctx)
	}
	resp = cliproxyexecutor.Response{Payload: converted, Headers: httpResp.Header.Clone()}
	streamUsage.publish(ctx, reporter)
	reporter.ensurePublished(ctx)

	return resp, nil
}

func hasAntigravityMetadata(metadata gjson.Result) bool {
	if !metadata.IsObject() {
		return false
	}
	hasValue := false
	metadata.ForEach(
		func(_, value gjson.Result) bool {
			switch value.Type {
			case gjson.String:
				hasValue = strings.TrimSpace(value.Str) != ""
			case gjson.JSON:
				if value.IsArray() {
					hasValue = len(value.Array()) != 0
				} else {
					hasValue = hasAntigravityMetadata(value)
				}
			case gjson.Null:
			default:
				hasValue = true
			}
			return !hasValue
		},
	)
	return hasValue
}

func (e *AntigravityExecutor) convertStreamToNonStream(stream []byte) ([]byte, error) {
	response := make(map[string]json.RawMessage)
	candidate := make(map[string]json.RawMessage)
	content := make(map[string]json.RawMessage)
	metadata := make(map[string]json.RawMessage)
	parts := make([]json.RawMessage, 0)
	var candidates []json.RawMessage
	var streamUsage streamUsageBuffer
	var traceID string
	var pendingKind string
	var pendingText strings.Builder
	var filterFinish json.RawMessage

	flushPending := func() error {
		if pendingKind == "" {
			return nil
		}
		text := pendingText.String()
		if text != "" {
			part := map[string]any{"text": text}
			if pendingKind == "thought" {
				part["thought"] = true
			}
			raw, err := json.Marshal(part)
			if err != nil {
				return err
			}
			parts = append(parts, raw)
		}
		pendingKind = ""
		pendingText.Reset()
		return nil
	}

	for line := range bytes.SplitSeq(stream, []byte("\n")) {
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			continue
		}
		if !gjson.ValidBytes(trimmed) {
			return nil, fmt.Errorf("antigravity: invalid aggregate payload")
		}
		root := gjson.ParseBytes(trimmed)
		responseNode := root.Get("response")
		if !responseNode.IsObject() {
			if responseNode.Exists() && !root.Get("candidates").IsArray() {
				return nil, fmt.Errorf("antigravity: aggregate response must be an object")
			}
			responseNode = root
		}
		if !responseNode.IsObject() {
			return nil, fmt.Errorf("antigravity: aggregate response must be an object")
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal([]byte(responseNode.Raw), &fields); err != nil {
			return nil, err
		}
		for key, value := range fields {
			switch key {
			case "candidates", "usageMetadata", "usage_metadata", "cpaUsageMetadata", "cpa_usage_metadata":
			default:
				response[key] = value
			}
		}
		if trace := root.Get("traceId").String(); trace != "" {
			traceID = trace
		}
		streamUsage.observeGeminiStream(trimmed)
		for _, usageNode := range []gjson.Result{
			common.GeminiField(root, gjson.Result.IsObject, "cpaUsageMetadata", "cpa_usage_metadata"),
			common.GeminiField(root, gjson.Result.IsObject, "usageMetadata", "usage_metadata"),
			common.GeminiField(responseNode, gjson.Result.IsObject, "cpaUsageMetadata", "cpa_usage_metadata"),
			common.GeminiField(responseNode, gjson.Result.IsObject, "usageMetadata", "usage_metadata"),
		} {
			if !usageNode.IsObject() {
				continue
			}
			usageNode = common.NormalizeGeminiUsage(usageNode)
			usageNode.ForEach(
				func(key, value gjson.Result) bool {
					switch key.String() {
					case "promptTokenCount",
						"candidatesTokenCount",
						"thoughtsTokenCount",
						"totalTokenCount",
						"cachedContentTokenCount":
						if !validUsageTokenNode(value) {
							return true
						}
					}
					metadata[key.String()] = json.RawMessage(value.Raw)
					return true
				},
			)
		}
		candidateArray := common.GeminiField(root, gjson.Result.IsArray, "response.candidates", "candidates")
		if candidateNode := candidateArray.Get("0"); candidateNode.Exists() {
			if err := json.Unmarshal([]byte(candidateArray.Raw), &candidates); err != nil {
				return nil, err
			}
			if !candidateNode.IsObject() {
				return nil, fmt.Errorf("antigravity: aggregate candidate must be an object")
			}
			var candidateFields map[string]json.RawMessage
			if err := json.Unmarshal([]byte(candidateNode.Raw), &candidateFields); err != nil {
				return nil, err
			}
			finishReason := common.GeminiFinishReason(candidateNode)
			if reason := geminiFilterReason(trimmed); len(filterFinish) == 0 && reason != "" && finishReason == reason {
				filterFinish, _ = json.Marshal(reason)
			}
			for key, value := range candidateFields {
				switch key {
				case "content":
					continue
				case "finishReason", "finish_reason":
					continue
				case "groundingMetadata", "citationMetadata":
					if candidate[key] != nil && !hasAntigravityMetadata(gjson.ParseBytes(value)) {
						continue
					}
				}
				candidate[key] = value
			}
			if finishReason != "" && candidate["finishReason"] == nil {
				candidate["finishReason"], _ = json.Marshal(finishReason)
				delete(candidate, "finish_reason")
			}
			if contentNode := candidateNode.Get("content"); contentNode.Exists() {
				if !contentNode.IsObject() {
					return nil, fmt.Errorf("antigravity: aggregate content must be an object")
				}
				var contentFields map[string]json.RawMessage
				if err := json.Unmarshal([]byte(contentNode.Raw), &contentFields); err != nil {
					return nil, err
				}
				for key, value := range contentFields {
					if key != "parts" {
						content[key] = value
					}
				}
			}
		}
		for _, part := range candidateArray.Get("0.content.parts").Array() {
			sig := antigravityNativePartThoughtSignature(part)
			plainText := part.Get("thought").Bool() || part.Get("text").Exists()
			part.ForEach(
				func(key, _ gjson.Result) bool {
					if key.String() != "text" && key.String() != "thought" {
						plainText = false
					}
					return plainText
				},
			)
			if plainText {
				kind := "text"
				if part.Get("thought").Bool() {
					kind = "thought"
				}
				if pendingKind != "" && pendingKind != kind {
					if err := flushPending(); err != nil {
						return nil, err
					}
				}
				pendingKind = kind
				pendingText.WriteString(part.Get("text").String())
				continue
			}
			if err := flushPending(); err != nil {
				return nil, err
			}
			var partFields map[string]json.RawMessage
			if err := json.Unmarshal([]byte(part.Raw), &partFields); err != nil {
				return nil, err
			}
			if partFields == nil {
				return nil, fmt.Errorf("antigravity: aggregate part must be an object")
			}
			if sig != "" {
				rawSignature, err := json.Marshal(sig)
				if err != nil {
					return nil, err
				}
				partFields["thoughtSignature"] = rawSignature
				delete(partFields, "thought_signature")
			}
			if inlineData := common.GeminiField(
				part, gjson.Result.IsObject, "inlineData", "inline_data",
			); inlineData.Exists() {
				partFields["inlineData"] = json.RawMessage(inlineData.Raw)
				delete(partFields, "inline_data")
			}
			raw, err := json.Marshal(partFields)
			if err != nil {
				return nil, err
			}
			parts = append(parts, raw)
		}
	}
	if err := flushPending(); err != nil {
		return nil, err
	}
	content["role"] = json.RawMessage(`"model"`)
	var err error
	if content["parts"], err = json.Marshal(parts); err != nil {
		return nil, err
	}
	if candidate["content"], err = json.Marshal(content); err != nil {
		return nil, err
	}
	if filterFinish != nil {
		candidate["finishReason"] = filterFinish
	}
	rawCandidate, err := json.Marshal(candidate)
	if err != nil {
		return nil, err
	}
	if len(candidates) == 0 {
		candidates = []json.RawMessage{rawCandidate}
	} else {
		candidates[0] = rawCandidate
	}
	if response["candidates"], err = json.Marshal(candidates); err != nil {
		return nil, err
	}
	detail, _ := streamUsage.detailValue()
	for key, count := range map[string]int64{
		"promptTokenCount": detail.InputTokens, "candidatesTokenCount": detail.OutputTokens,
		"thoughtsTokenCount": detail.ReasoningTokens, "cachedContentTokenCount": detail.CachedTokens,
		"totalTokenCount": detail.TotalTokens,
	} {
		if _, exists := metadata[key]; exists || key == "promptTokenCount" || key == "candidatesTokenCount" ||
			key == "totalTokenCount" {
			metadata[key] = json.RawMessage(strconv.FormatInt(count, 10))
		}
	}
	if response["usageMetadata"], err = json.Marshal(metadata); err != nil {
		return nil, err
	}
	return json.Marshal(map[string]any{"response": response, "traceId": traceID})
}

// ExecuteStream performs a streaming request to the Antigravity API.
func (e *AntigravityExecutor) ExecuteStream(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
) (resp *cliproxyexecutor.StreamResult, err error) {
	opts.OriginalRequest = originalRequestPayload(req, opts)
	if opts.Alt == "responses/compact" {
		return nil, statusErr{
			code: http.StatusBadRequest,
			msg:  "streaming not supported for /responses/compact",
		}
	}
	if err := resolveAntigravityModel(auth, &req, opts); err != nil {
		return nil, err
	}
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	needsCompactionScope := helps.HasResponsesCompactionTrigger(req.Payload) ||
		helps.HasResponsesCompactionTrigger(opts.OriginalRequest) ||
		helps.HasResponsesCompactionItem(req.Payload) ||
		helps.HasResponsesCompactionItem(opts.OriginalRequest)
	var compactionScope helps.AntigravityCompactionScope
	if needsCompactionScope {
		var errScope error
		compactionScope, errScope = e.compactionScope(auth, req, opts, baseModel)
		if errScope != nil {
			return nil, statusErr{code: http.StatusBadRequest, msg: errScope.Error()}
		}
	}
	if helps.HasResponsesCompactionItem(req.Payload) || helps.HasResponsesCompactionItem(opts.OriginalRequest) {
		ctx = context.WithValue(
			ctx,
			antigravityCompactionContextKey{},
			antigravityCompactionRequestContext{scope: &compactionScope},
		)
	}
	if helps.HasResponsesCompactionItem(req.Payload) {
		expanded, errExpand := helps.ExpandAntigravityCompactionCapsules(req.Payload, compactionScope)
		if errExpand != nil {
			return nil, statusErr{code: http.StatusBadRequest, msg: errExpand.Error()}
		}
		req.Payload = expanded
	}
	if helps.HasResponsesCompactionItem(opts.OriginalRequest) {
		expandedOriginal, errOriginal := helps.ExpandAntigravityCompactionCapsules(
			opts.OriginalRequest,
			compactionScope,
		)
		if errOriginal != nil {
			return nil, statusErr{code: http.StatusBadRequest, msg: errOriginal.Error()}
		}
		opts.OriginalRequest = expandedOriginal
	}
	if helps.HasResponsesCompactionTrigger(req.Payload) ||
		helps.HasResponsesCompactionTrigger(opts.OriginalRequest) {
		return e.executeCompactionStream(ctx, auth, req, opts, compactionScope)
	}

	ctx = util.WithAlt(ctx, "")

	reporter := newUsageReporter(ctx, e, baseModel, auth)
	ctx = reporter.withContext(ctx)
	defer reporter.trackFailure(ctx, &err)

	from := opts.SourceFormat
	to := sdktranslator.FromString("antigravity")

	originalPayloadSource := req.Payload
	prepared, err := e.prepareAntigravitySignedRequest(ctx, auth, &req, opts, baseModel, true)
	if err != nil {
		return nil, err
	}
	if prepared.auth != auth {
		reporter.accessTokenHash = cliproxyauth.AccessTokenSHA256(prepared.auth)
	}
	ctx, auth, token := prepared.ctx, prepared.auth, prepared.token
	originalPayload, originalTranslated, translated := req.Payload, prepared.originalTranslated, prepared.translated

	translated, err = helps.ApplyThinkingWithSourcePayload(
		translated,
		req.Payload,
		originalPayloadSource,
		req.Model,
		from.String(),
		to.String(),
		e.Identifier(),
		req,
	)
	if err != nil {
		return nil, err
	}

	baseURLs := antigravityBaseURLFallbackOrder(auth)
	httpClient := newAntigravityHTTPClient(ctx, e.cfg, auth, 0)
	attempts := antigravityRetryAttempts(auth, e.cfg)
	useCredits := cliproxyauth.AntigravityCreditsRequested(ctx) && antigravityCreditsRetryEnabled(e.cfg)
	requestPayload := translated
	if useCredits {
		if creditPayload := injectEnabledCreditTypes(translated); len(creditPayload) > 0 {
			requestPayload = creditPayload
		}
	}
	requestPayload = ensureAntigravityGeminiBoundaryUserContent(baseModel, requestPayload)
	requestPayload, wireSession, err := e.prepareAntigravityRequestPayload(
		ctx,
		auth,
		req,
		opts,
		requestPayload,
		originalTranslated,
	)
	if err != nil {
		return resp, err
	}
	requestPayload, replayScope, errReplay := prepareAntigravityGeminiReasoningReplayPayload(
		ctx, baseModel, req, opts, requestPayload,
	)
	if errReplay != nil {
		return resp, errReplay
	}
	requestPayload = ensureAntigravityGeminiBoundaryUserContent(baseModel, requestPayload)
	reporter.setTranslatedReasoningEffort(requestPayload, to.String())

	httpResp, err := e.sendWithRetry(
		ctx, httpClient, baseURLs, attempts, baseModel, auth, func(baseURL string) (*http.Request, error) {
			return e.buildRequest(
				ctx, auth, token, requestPayload, wireSession, true, opts.Alt, baseURL,
			)
		},
	)
	if err != nil {
		if errClear := clearAntigravityReasoningReplayOnError(ctx, replayScope, err); errClear != nil {
			log.Warn("antigravity reasoning replay cache delete failed")
		}
		return nil, err
	}

	out := make(chan cliproxyexecutor.StreamChunk)
	deliveryAware := cliproxyexecutor.StreamDeliveryAcknowledgement(ctx)
	legacyDelivery := !deliveryAware && coreusage.StreamDeliveryTracked(ctx)
	stopDeliverySupport := func() {}
	if legacyDelivery {
		stopDeliverySupport = coreusage.SupportStreamDelivery(ctx)
	}
	go func(resp *http.Response) {
		defer stopDeliverySupport()
		closeOutput := sync.OnceFunc(func() { close(out) })
		defer closeOutput()
		defer func() {
			if errClose := resp.Body.Close(); errClose != nil {
				log.Errorf("antigravity executor: close response body error: %v", errClose)
			}
		}()
		replayAccumulator := newAntigravityReasoningReplayAccumulator(replayScope, requestPayload)
		scanner := bufio.NewScanner(resp.Body)
		scanner.Buffer(nil, streamScannerBuffer)
		var param any
		responseFormat := cliproxyexecutor.ResponseFormatOrSource(opts)
		inputTokensHandled := from != sdktranslator.FormatClaude || responseFormat != sdktranslator.FormatClaude
		var streamUsage streamUsageBuffer
		publishStreamFailure := func(err error) {
			if ctx != nil && ctx.Err() != nil && errors.Is(err, ctx.Err()) {
				err = context.Cause(ctx)
			}
			if detail, ok := streamUsage.detailValue(); ok {
				reporter.publishFailureWithDetail(ctx, detail, err)
				return
			}
			reporter.publishFailure(ctx, err)
		}
		terminalDelivered := false
		publishCompletedStream := func() {
			if legacyDelivery {
				closeOutput()
				if deliveryErr, _ := coreusage.WaitStreamDelivery(ctx); deliveryErr != nil {
					publishStreamFailure(deliveryErr)
					return
				}
			}
			publishCtx := ctx
			if terminalDelivered || deliveryAware || legacyDelivery {
				publishCtx = context.WithoutCancel(ctx)
			}
			replayAccumulator.commit(publishCtx)
			streamUsage.publish(publishCtx, reporter)
			reporter.ensurePublished(publishCtx)
		}
		deliverChunks := func(chunks [][]byte) bool {
			for i := range chunks {
				if ctx.Err() != nil ||
					!sendStreamChunk(ctx, out, cliproxyexecutor.StreamChunk{Payload: chunks[i]}) {
					if !deliveryAware && terminalDelivered && errors.Is(ctx.Err(), context.Canceled) {
						publishCompletedStream()
					} else {
						errSend := ctx.Err()
						if errSend == nil {
							errSend = context.Canceled
						}
						recordAPIResponseError(ctx, e.cfg, errSend)
						publishStreamFailure(errSend)
					}
					return false
				}
				if isGeminiStreamTerminalChunk(chunks[i]) {
					terminalDelivered = true
				}
			}
			return true
		}
		emitPayload := func(payload []byte) bool {
			payload = e.resolveWebSearchGroundingURLs(ctx, auth, from, originalPayload, requestPayload, payload)
			chunks := sdktranslator.TranslateStream(
				ctx, to, responseFormat, req.Model, opts.OriginalRequest, requestPayload,
				bytes.Clone(payload), &param,
			)
			chunks = estimateClaudeStreamInputTokens(ctx, chunks, opts.OriginalRequest, &inputTokensHandled)
			if errTranslate := sdktranslator.ResponseTranslationError(&param); errTranslate != nil {
				recordAPIResponseError(ctx, e.cfg, errTranslate)
				publishStreamFailure(errTranslate)
				_ = sendStreamChunk(ctx, out, cliproxyexecutor.StreamChunk{Err: errTranslate})
				return false
			}
			return deliverChunks(chunks)
		}
		var assembler antigravityStreamPayloadAssembler
		sawTerminalEvent := false
		sawOutput := false
		var bootstrapPayloads [][]byte
		bootstrapBytes := 0
		var filterPayload []byte
		var promptBlocked bool
		for scanner.Scan() {
			line := scanner.Bytes()
			payload, errPayload := assembler.appendLine(line)
			if errPayload != nil {
				recordAPIResponseError(ctx, e.cfg, errPayload)
				publishStreamFailure(errPayload)
				_ = sendStreamChunk(ctx, out, cliproxyexecutor.StreamChunk{Err: errPayload})
				return
			}
			if payload == nil {
				continue
			}
			streamUsage.observeGeminiStream(payload)
			payloadHasOutput := common.HasAntigravityResponsePayload(gjson.ParseBytes(payload))

			// Filter usage metadata for all models
			// Only retain usage statistics in the terminal chunk
			if !sawTerminalEvent {
				payload, _ = stripUsageMetadataFromJSON(payload)
			}
			cleaned, _ := stripGeminiStreamContinuation(payload)
			replayAccumulator.observeSSELine(cleaned)
			if errUpstream, failed := antigravityStreamPayloadError(auth, payload, resp.Header); failed {
				if sawOutput {
					errUpstream = acceptedRequestError{responseStartedError{cause: errUpstream}}
				}
				recordAPIResponseError(ctx, e.cfg, errUpstream)
				publishStreamFailure(errUpstream)
				sendAntigravityStreamReadError(ctx, out, errUpstream)
				return
			}
			sawOutput = sawOutput || payloadHasOutput
			if antigravityStreamPayloadTerminal(payload) {
				sawTerminalEvent = true
			}

			observeResponseTokenEvent(ctx, payload)
			reporter.observeResponseModel(payload)
			if responseFormat != sdktranslator.FormatGemini && responseFormat != sdktranslator.FormatAntigravity {
				payload = cleaned
			}
			if reason := geminiFilterReason(payload); reason == "prompt_blocked" {
				promptBlocked = true
			} else if reason != "" && filterPayload == nil && !terminalDelivered {
				filterPayload = bytes.Clone(payload)
			}
			if promptBlocked || filterPayload != nil {
				continue
			}
			if !sawOutput && !sawTerminalEvent {
				if bootstrapBytes+len(payload) > streamScannerBuffer {
					failure := markResponseStarted(
						statusErr{
							code: http.StatusBadGateway,
							msg:  "Antigravity stream metadata exceeds maximum allowed size", requestScoped: true,
						},
					)
					publishStreamFailure(failure)
					_ = sendStreamChunk(ctx, out, cliproxyexecutor.StreamChunk{Err: failure})
					return
				}
				bootstrapPayloads = append(bootstrapPayloads, bytes.Clone(payload))
				bootstrapBytes += len(payload)
				continue
			}
			for _, pending := range bootstrapPayloads {
				if !emitPayload(pending) {
					return
				}
			}
			bootstrapPayloads = nil
			bootstrapBytes = 0
			if !emitPayload(payload) {
				return
			}
			if responseFormat == sdktranslator.FormatClaude &&
				common.GeminiTerminalFinish(gjson.ParseBytes(payload)) == "MALFORMED_FUNCTION_CALL" {
				failure := acceptedRequestError{
					responseStartedError{
						cause: statusErr{
							code: http.StatusBadGateway, msg: "Antigravity stream returned a malformed function call",
						},
					},
				}
				recordAPIResponseError(ctx, e.cfg, failure)
				publishStreamFailure(failure)
				_ = sendStreamChunk(ctx, out, cliproxyexecutor.StreamChunk{Err: failure})
				return
			}
			if deliveryAware && responseFormat == sdktranslator.FormatOpenAIResponse && terminalDelivered {
				break
			}
		}
		scanErr := scanner.Err()
		errScan := antigravityResponseReadError(ctx, scanErr)
		if scanErr != nil && !errors.Is(scanErr, context.Canceled) {
			errScan = markResponseStarted(scanErr)
		}
		if errScan != nil {
			if !deliveryAware && terminalDelivered && errors.Is(errScan, context.Canceled) {
				publishCompletedStream()
				return
			}
			recordAPIResponseError(ctx, e.cfg, errScan)
			publishStreamFailure(errScan)
			sendAntigravityStreamReadError(ctx, out, errScan)
			return
		}
		if errPayload := assembler.finish(); errPayload != nil {
			recordAPIResponseError(ctx, e.cfg, errPayload)
			publishStreamFailure(errPayload)
			_ = sendStreamChunk(ctx, out, cliproxyexecutor.StreamChunk{Err: errPayload})
			return
		}
		if promptBlocked || !sawTerminalEvent {
			failure := antigravityIncompleteStreamError()
			if promptBlocked {
				failure = geminiPromptBlocked()
			}
			recordAPIResponseError(ctx, e.cfg, failure)
			publishStreamFailure(failure)
			_ = sendStreamChunk(ctx, out, cliproxyexecutor.StreamChunk{Err: failure})
			return
		}
		if filterPayload != nil && !emitPayload(filterPayload) {
			return
		}
		tail := sdktranslator.TranslateStream(
			ctx,
			to,
			cliproxyexecutor.ResponseFormatOrSource(opts),
			req.Model,
			opts.OriginalRequest,
			requestPayload,
			[]byte("[DONE]"),
			&param,
		)
		tail = estimateClaudeStreamInputTokens(ctx, tail, opts.OriginalRequest, &inputTokensHandled)
		if errTranslate := sdktranslator.ResponseTranslationError(&param); errTranslate != nil {
			recordAPIResponseError(ctx, e.cfg, errTranslate)
			publishStreamFailure(errTranslate)
			_ = sendStreamChunk(ctx, out, cliproxyexecutor.StreamChunk{Err: errTranslate})
			return
		}
		if !deliverChunks(tail) {
			return
		}
		if deliveryAware {
			terminal := cliproxyexecutor.StreamChunk{
				Terminal: true,
				Acknowledge: func(errDelivery error) {
					if errDelivery != nil {
						recordAPIResponseError(ctx, e.cfg, errDelivery)
						publishStreamFailure(errDelivery)
						return
					}
					publishCompletedStream()
				},
			}
			if !sendStreamChunk(ctx, out, terminal) {
				errSend := ctx.Err()
				if errSend == nil {
					errSend = context.Canceled
				}
				recordAPIResponseError(ctx, e.cfg, errSend)
				publishStreamFailure(errSend)
			}
			return
		}
		publishCompletedStream()
	}(httpResp)
	return &cliproxyexecutor.StreamResult{Headers: httpResp.Header.Clone(), Chunks: out}, nil
}

func (e *AntigravityExecutor) executeCompactionStream(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
	compactionScope helps.AntigravityCompactionScope,
) (*cliproxyexecutor.StreamResult, error) {
	response, err := e.executeCompaction(ctx, auth, req, opts, compactionScope)
	if err != nil {
		return nil, err
	}
	return streamResponsesCompaction(response)
}

// Refresh refreshes the authentication credentials using the refresh token.
func (e *AntigravityExecutor) Refresh(
	ctx context.Context,
	auth *cliproxyauth.Auth,
) (*cliproxyauth.Auth, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if refreshed, handled, err := refreshAuthViaHome(ctx, e.cfg, auth); handled {
		return refreshed, err
	}
	if auth == nil {
		return auth, nil
	}
	updated, errRefresh := e.refreshToken(ctx, auth.Clone())
	if errRefresh != nil {
		if _, partial := errors.AsType[antigravityOAuthRefreshTOSError](errRefresh); !partial {
			return nil, errRefresh
		}
	}
	return updated, errRefresh
}

func (e *AntigravityExecutor) ShouldRefresh(now time.Time, auth *cliproxyauth.Auth) bool {
	return auth != nil && metaStringValue(auth.Metadata, "refresh_token") != "" &&
		(metaStringValue(
			auth.Metadata, "access_token",
		) == "" || !tokenExpiry(auth.Metadata).After(now.Add(refreshSkew)))
}

func (e *AntigravityExecutor) ShouldPrepareRequestAuth(auth *cliproxyauth.Auth) bool {
	return antigravityProjectIDFromAuth(auth) == ""
}

func (e *AntigravityExecutor) PrepareRequestAuth(ctx context.Context, auth *cliproxyauth.Auth) (
	*cliproxyauth.Auth,
	error,
) {
	if auth == nil || !e.ShouldPrepareRequestAuth(auth) {
		return nil, nil
	}
	if err := checkAntigravityTOSForBase(ctx, auth); err != nil {
		return nil, err
	}

	updated := auth.Clone()
	token, refreshedAuth, errToken := e.ensureAccessToken(ctx, updated)
	if errToken != nil {
		return nil, errToken
	}
	if refreshedAuth != nil {
		updated = refreshedAuth
	}
	if antigravityProjectIDFromAuth(updated) != "" {
		return updated, nil
	}

	projectID, errProject := e.fetchAntigravityProjectID(ctx, updated, token)
	if errProject != nil {
		return nil, errProject
	}
	if projectID == "" {
		return nil, missingAntigravityProjectIDError(nil)
	}
	if updated.Metadata == nil {
		updated.Metadata = make(map[string]any)
	}
	updated.Metadata["project_id"] = projectID
	return updated, nil
}

// CountTokens counts tokens for the given request using the Antigravity API.
func (e *AntigravityExecutor) CountTokens(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
) (cliproxyexecutor.Response, error) {
	opts.CountTokens = true
	if err := resolveAntigravityModel(auth, &req, opts); err != nil {
		return cliproxyexecutor.Response{}, err
	}
	baseModel := thinking.ParseSuffix(req.Model).ModelName

	from := opts.SourceFormat
	responseFormat := cliproxyexecutor.ResponseFormatOrSource(opts)
	to := sdktranslator.FromString("antigravity")
	originalPayloadSource := req.Payload
	prepared, err := e.prepareAntigravitySignedRequest(ctx, auth, &req, opts, baseModel, false)
	if err != nil {
		return cliproxyexecutor.Response{}, err
	}
	ctx, auth, token := prepared.ctx, prepared.auth, prepared.token
	originalTranslated, payload := prepared.originalTranslated, prepared.translated
	respCtx := util.WithAlt(ctx, opts.Alt)
	cliproxyauth.NotifyAccessTokenFingerprint(ctx, auth)
	if strings.TrimSpace(token) == "" {
		return cliproxyexecutor.Response{}, statusErr{
			code: http.StatusUnauthorized,
			msg:  "missing access token",
		}
	}

	payload, err = helps.ApplyThinkingWithSourcePayload(
		payload, req.Payload, originalPayloadSource, req.Model, from.String(), to.String(), e.Identifier(), req,
	)
	if err != nil {
		return cliproxyexecutor.Response{}, err
	}
	payload = ensureAntigravityGeminiLeadingUserContent(baseModel, payload)
	payload = normalizeAntigravityAliases(payload)
	payload, err = normalizeAntigravityThinkingLevel(payload)
	if err != nil {
		return cliproxyexecutor.Response{}, err
	}
	payload = applyPayloadConfigWithRequest(
		e.cfg, baseModel, to.String(), from.String(), "request", payload,
		originalTranslated, payloadRequestedModel(opts, req.Model), payloadRequestPath(opts), opts.Headers,
		e.Identifier(),
	)
	payload = antigravitythinking.NormalizeRequestGenerationConfig(payload)
	payload, err = finalizeAntigravityGenerationConfig(payload)
	if err != nil {
		return cliproxyexecutor.Response{}, fmt.Errorf("prepare Antigravity count generation config: %w", err)
	}
	payload = e.obfuscateSensitiveWords(payload)
	payload = common.EnsureClaudeToolIDs(baseModel, payload)
	payload = sanitizeAntigravityGeminiRequestSignatures(baseModel, payload)
	payload, _, errReplay := prepareAntigravityGeminiReasoningReplayPayload(
		ctx,
		baseModel,
		req,
		opts,
		payload,
	)
	if errReplay != nil {
		return cliproxyexecutor.Response{}, errReplay
	}
	payload = ensureAntigravityGeminiLeadingUserContent(baseModel, payload)

	for _, field := range []string{
		"project", "model", "requestType", "request_type", "requestId", "request_id", "userAgent", "user_agent",
		"enabledCreditTypes", "enabled_credit_types", "request.enabledCreditTypes", "request.enabled_credit_types",
		"request.safetySettings",
		"request.safety_settings",
		"request.toolConfig",
		"request.tool_config",
		"request.labels",
		"request.sessionId",
		"request.session_id",
		"request.stream",
	} {
		payload = deleteJSONField(payload, field)
	}

	if strings.HasPrefix(strings.ToLower(baseModel), "gemini-") {
		payload = helps.SetStringIfDifferent(payload, "request.model", "models/"+baseModel)
	}
	base := resolveAntigravityRequestBaseURL(auth)
	var requestURL strings.Builder
	requestURL.WriteString(base)
	requestURL.WriteString(antigravityCountTokensPath)
	if opts.Alt != "" {
		requestURL.WriteString("?$alt=")
		requestURL.WriteString(url.QueryEscape(opts.Alt))
	}

	httpReq, errReq := http.NewRequestWithContext(
		ctx, http.MethodPost, requestURL.String(), bytes.NewReader(payload),
	)
	if errReq != nil {
		return cliproxyexecutor.Response{}, errReq
	}
	httpReq.Header.Set("Content-Type", "application/json")
	util.ApplyCredentialHeader(httpReq, "Authorization", "Bearer "+token)
	antigravity.ApplyAccountTrack(httpReq, auth.Metadata)
	httpReq.Header.Set("User-Agent", resolveUserAgent(auth))
	if host := resolveHost(base); host != "" {
		httpReq.Host = host
	}

	recordUpstreamRequest(
		ctx,
		e.cfg,
		requestURL.String(),
		httpReq.Header.Clone(),
		payload,
		e.Identifier(),
		auth,
	)

	httpClient := newAntigravityHTTPClient(ctx, e.cfg, auth, 0)
	pauseGeneration, err := CheckAntigravityTOSForRequest(ctx, auth, httpReq)
	if err != nil {
		return cliproxyexecutor.Response{}, err
	}
	httpResp, errDo := httpClient.Do(httpReq)
	if errDo != nil {
		errDo = antigravityRequestError(ctx, errDo)
		recordAPIResponseError(ctx, e.cfg, errDo, httpResp)
		return cliproxyexecutor.Response{}, errDo
	}

	recordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone(), httpResp)
	const maxCountResponseBytes = 1 << 20
	bodyBytes, errRead := io.ReadAll(io.LimitReader(httpResp.Body, maxCountResponseBytes+1))
	oversize := len(bodyBytes) > maxCountResponseBytes
	if oversize {
		bodyBytes = bodyBytes[:maxCountResponseBytes]
	}
	if errClose := httpResp.Body.Close(); errClose != nil {
		log.Errorf("antigravity executor: close response body error: %v", errClose)
	}
	visibleBody := antigravityVisibleErrorBody(httpResp.StatusCode, bodyBytes)
	appendAPIResponseChunk(ctx, e.cfg, visibleBody)
	if errRead != nil {
		recordAPIResponseError(ctx, e.cfg, errRead)
		if httpResp.StatusCode < http.StatusOK || httpResp.StatusCode >= http.StatusMultipleChoices {
			return cliproxyexecutor.Response{}, responseStartedError{
				cause: errors.Join(buildStatusError(httpResp.StatusCode, bodyBytes, httpResp.Header), errRead),
				body:  new(string(visibleBody)),
			}
		}
		return cliproxyexecutor.Response{}, antigravityResponseReadError(ctx, errRead)
	}

	if httpResp.StatusCode >= http.StatusOK && httpResp.StatusCode < http.StatusMultipleChoices {
		if oversize {
			err := markResponseStarted(
				statusErr{
					code: http.StatusBadGateway, msg: "antigravity token count response exceeds 1 MiB",
					requestScoped: true,
				},
			)
			recordAPIResponseError(ctx, e.cfg, err)
			return cliproxyexecutor.Response{}, err
		}
		if embedded, failed := antigravityStreamPayloadError(auth, bodyBytes, httpResp.Header); failed {
			if status, ok := errors.AsType[interface {
				error
				StatusCode() int
			}](embedded); !ok ||
				status.StatusCode() != http.StatusUnauthorized {
				embedded = acceptedRequestError{responseStartedError{cause: embedded}}
			}
			recordAPIResponseError(ctx, e.cfg, embedded)
			return cliproxyexecutor.Response{}, embedded
		}
		count, errCount := parseUpstreamTokenCount(bodyBytes, "totalTokens")
		if errCount != nil {
			recordAPIResponseError(ctx, e.cfg, errCount)
			return cliproxyexecutor.Response{}, errCount
		}
		translated := sdktranslator.TranslateTokenCount(respCtx, to, responseFormat, count, bodyBytes)
		return cliproxyexecutor.Response{Payload: translated, Headers: httpResp.Header.Clone()}, nil
	}

	if !oversize {
		if denied := antigravityTerminalTOSError(auth, httpReq, httpResp, bodyBytes, pauseGeneration); denied != nil {
			CloseAntigravityAuthIdleTransports(auth)
			return cliproxyexecutor.Response{}, denied
		}
	}
	if httpResp.StatusCode == http.StatusTooManyRequests {
		CloseAntigravityAuthIdleTransports(auth)
	}
	return cliproxyexecutor.Response{}, buildStatusError(httpResp.StatusCode, bodyBytes, httpResp.Header)
}

func antigravityWebSearchModelIDs(payload []byte) map[string]struct{} {
	models := common.GeminiField(
		gjson.ParseBytes(payload),
		gjson.Result.IsArray,
		"webSearchModelIds",
		"web_search_model_ids",
	)
	if !models.IsArray() {
		return nil
	}
	out := make(map[string]struct{}, len(models.Array()))
	for _, model := range models.Array() {
		modelID := normalizeAntigravityCapabilityModelID(model.String())
		if modelID != "" {
			out[modelID] = struct{}{}
		}
	}
	return out
}

func normalizeAntigravityCapabilityModelID(modelID string) string {
	return strings.ToLower(strings.TrimSpace(modelID))
}

// FetchAntigravityModels retrieves the complete model set using the supplied auth.
func FetchAntigravityModels(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	cfg *config.Config,
) ModelDiscoveryResult {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return failedAntigravityModelDiscovery(ctx, err)
	}
	if auth == nil {
		err := statusErr{code: http.StatusUnauthorized, msg: "missing auth"}
		return failedAntigravityModelDiscovery(ctx, fmt.Errorf("resolve access token: %w", err))
	}
	exec := &AntigravityExecutor{cfg: cfg}
	token, updatedAuth, errToken := exec.ensureAccessToken(ctx, auth)
	if errToken != nil {
		return failedAntigravityModelDiscovery(ctx, fmt.Errorf("resolve access token: %w", errToken))
	}
	if token == "" {
		return ModelDiscoveryResult{
			Outcome: ModelDiscoveryFailed,
			Err:     fmt.Errorf("resolve access token: empty access token"),
		}
	}
	if updatedAuth != nil {
		auth = updatedAuth
	}
	withAuthUpdate := func(result ModelDiscoveryResult) ModelDiscoveryResult {
		result.Auth = updatedAuth
		return result
	}

	baseURL := resolveAntigravityRequestBaseURL(auth)
	for candidate := range strings.SplitSeq(auth.Attributes["base_urls"], ",") {
		if endpoint := strings.TrimRight(strings.TrimSpace(candidate), "/"); endpoint != "" {
			baseURL = endpoint
			break
		}
	}
	modelsURL := strings.TrimRight(baseURL, "/") + antigravityModelsPath
	payload, errMarshal := json.Marshal(map[string]string{"project": antigravityProjectIDFromAuth(auth)})
	if errMarshal != nil {
		return withAuthUpdate(
			failedAntigravityModelDiscovery(
				ctx, fmt.Errorf("encode model discovery project: %w", errMarshal),
			),
		)
	}
	httpReq, errReq := http.NewRequestWithContext(ctx, http.MethodPost, modelsURL, bytes.NewReader(payload))
	if errReq != nil {
		return withAuthUpdate(
			failedAntigravityModelDiscovery(ctx, fmt.Errorf("create models request: %w", errReq)),
		)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	util.ApplyCredentialHeader(httpReq, "Authorization", "Bearer "+token)
	antigravity.ApplyAccountTrack(httpReq, auth.Metadata)
	httpReq.Header.Set("User-Agent", resolveUserAgent(auth))
	if host := resolveHost(baseURL); host != "" {
		httpReq.Host = host
	}

	httpClient := newAntigravityHTTPClient(ctx, cfg, auth, 0)
	httpResp, errDo := httpClient.Do(httpReq)
	if errDo != nil {
		return withAuthUpdate(failedAntigravityModelDiscovery(ctx, fmt.Errorf("request models: %w", errDo)))
	}
	const maxCatalogBytes = 8 << 20
	bodyBytes, errRead := io.ReadAll(io.LimitReader(httpResp.Body, maxCatalogBytes+1))
	if errClose := httpResp.Body.Close(); errClose != nil {
		log.Errorf("antigravity executor: close response body error: %v", errClose)
	}
	if errRead != nil {
		return withAuthUpdate(
			failedAntigravityModelDiscovery(ctx, fmt.Errorf("read models response: %w", errRead)),
		)
	}
	if len(bodyBytes) > maxCatalogBytes {
		return withAuthUpdate(
			ModelDiscoveryResult{
				Outcome: ModelDiscoveryInconclusive,
				Err:     fmt.Errorf("model discovery response exceeds %d bytes", maxCatalogBytes),
			},
		)
	}
	if httpResp.StatusCode < http.StatusOK || httpResp.StatusCode >= http.StatusMultipleChoices {
		if httpResp.StatusCode == http.StatusTooManyRequests {
			CloseAntigravityAuthIdleTransports(auth)
		}
		return withAuthUpdate(
			failedAntigravityModelDiscovery(
				ctx, buildStatusError(httpResp.StatusCode, bodyBytes, httpResp.Header),
			),
		)
	}
	if !json.Valid(bodyBytes) {
		return withAuthUpdate(
			ModelDiscoveryResult{
				Outcome: ModelDiscoveryInconclusive, Err: fmt.Errorf("model discovery response is not valid JSON"),
			},
		)
	}
	result := gjson.GetBytes(bodyBytes, "models")
	if !result.Exists() || !result.IsObject() {
		return withAuthUpdate(
			ModelDiscoveryResult{
				Outcome: ModelDiscoveryInconclusive,
				Err:     fmt.Errorf("model discovery response does not contain an object models field"),
			},
		)
	}
	webSearchModelIDs := antigravityWebSearchModelIDs(bodyBytes)

	now := time.Now().Unix()
	modelConfig := registry.GetAntigravityModelConfig()
	models := make([]*registry.ModelInfo, 0, len(result.Map()))
	for originalName, modelData := range result.Map() {
		modelID := strings.TrimSpace(originalName)
		if modelID == "" {
			continue
		}
		switch modelID {
		case "chat_20706",
			"chat_23310",
			"tab_flash_lite_preview",
			"tab_jump_flash_lite_preview",
			"gemini-2.5-flash-thinking",
			"gemini-2.5-pro":
			continue
		}
		modelInfo := registry.LookupStaticModelInfoByChannel(modelID, antigravityAuthType)
		if modelInfo == nil {
			modelInfo = &registry.ModelInfo{}
			if modelCfg := modelConfig[modelID]; modelCfg != nil {
				modelInfo.Thinking = modelCfg.Thinking
				modelInfo.MaxCompletionTokens = modelCfg.MaxCompletionTokens
			}
		}
		for _, field := range []string{"thinkingLevel", "thinking_level"} {
			value := modelData.Get(field)
			level := thinking.GeminiThinkingLevel(value)
			if level.Mode != thinking.ModeLevel {
				continue
			}
			switch string(level.Level) {
			case "minimal", "low", "medium", "high", "xhigh", "max":
			default:
				continue
			}
			support := registry.ThinkingSupport{}
			if modelInfo.Thinking != nil {
				support = *modelInfo.Thinking
				support.Levels = append([]string(nil), support.Levels...)
				support.Modes = append([]string(nil), support.Modes...)
			}
			found := false
			for _, known := range support.Levels {
				found = found || known == string(level.Level)
			}
			if !found {
				support.Levels = append(support.Levels, string(level.Level))
			}
			modelInfo.Thinking = &support
			break
		}
		if _, level := antigravityFamily(modelID); level != "" && level != "tiered" && modelInfo.Thinking == nil {
			modelInfo.Thinking = &registry.ThinkingSupport{Levels: []string{level}}
		}
		modelInfo.ID, modelInfo.Name, modelInfo.Version = modelID, modelID, modelID
		modelInfo.Object, modelInfo.OwnedBy, modelInfo.Type = "model", antigravityAuthType, antigravityAuthType
		if modelInfo.Created == 0 {
			modelInfo.Created = now
		}
		if displayName := modelData.Get("displayName").String(); displayName != "" {
			modelInfo.DisplayName, modelInfo.Description = displayName, displayName
		}
		if modelInfo.DisplayName == "" {
			modelInfo.DisplayName = modelID
		}
		if modelInfo.Description == "" {
			modelInfo.Description = modelInfo.DisplayName
		}

		if len(modelInfo.SupportedInputModalities) == 0 || modelData.Get("supportsImages").Exists() ||
			modelData.Get("supportsVideo").Exists() {
			inputModalities := []string{"TEXT"}
			if modelData.Get("supportsImages").Bool() {
				inputModalities = append(inputModalities, "IMAGE")
			}
			if modelData.Get("supportsVideo").Bool() {
				inputModalities = append(inputModalities, "VIDEO")
			}
			modelInfo.SupportedInputModalities = inputModalities
		}
		if len(modelInfo.SupportedOutputModalities) == 0 {
			modelInfo.SupportedOutputModalities = []string{"TEXT"}
		}
		if webSearchModelIDs == nil {
			modelInfo.SupportsWebSearch = registry.AntigravityStaticModelOrVariantSupportsWebSearch(modelID)
		} else {
			_, modelInfo.SupportsWebSearch = webSearchModelIDs[normalizeAntigravityCapabilityModelID(modelID)]
		}
		if webSearchModelIDs != nil || modelInfo.SupportsWebSearch {
			if modelInfo.NativeCapabilities == nil {
				modelInfo.NativeCapabilities = &registry.NativeCapabilities{}
			}
			modelInfo.NativeCapabilities.WebSearch = new(modelInfo.SupportsWebSearch)
		}
		if maxTok := modelData.Get("maxTokens").Int(); maxTok > 0 {
			modelInfo.InputTokenLimit = int(maxTok)
		}
		if maxOut := modelData.Get("maxOutputTokens").Int(); maxOut > 0 {
			modelInfo.OutputTokenLimit = int(maxOut)
		}
		if len(modelInfo.SupportedGenerationMethods) == 0 {
			modelInfo.SupportedGenerationMethods = []string{"generateContent", "countTokens"}
		}
		models = append(models, modelInfo)
	}
	models = antigravityModelFamilies(models, auth, cfg)
	return withAuthUpdate(ModelDiscoveryResult{Outcome: ModelDiscoveryComplete, Models: models})
}

func failedAntigravityModelDiscovery(ctx context.Context, err error) ModelDiscoveryResult {
	if ctx != nil && ctx.Err() != nil {
		return ModelDiscoveryResult{Outcome: ModelDiscoveryInconclusive, Err: ctx.Err()}
	}
	return ModelDiscoveryResult{Outcome: ModelDiscoveryFailed, Err: err}
}

func (e *AntigravityExecutor) ensureAccessToken(ctx context.Context, auth *cliproxyauth.Auth) (
	string,
	*cliproxyauth.Auth,
	error,
) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", nil, err
	}
	if auth == nil {
		return "", nil, statusErr{code: http.StatusUnauthorized, msg: "missing auth"}
	}
	accessToken := metaStringValue(auth.Metadata, "access_token")
	expiry := tokenExpiry(auth.Metadata)
	if accessToken != "" && expiry.After(time.Now().Add(refreshSkew)) {
		e.maybeRefreshAntigravityCreditsHint(ctx, auth, accessToken, false)
		return accessToken, nil, nil
	}
	refreshCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), antigravityCredentialAcquisitionTimeout)
	defer cancel()
	if refreshed, handled, err := refreshAuthViaHome(refreshCtx, e.cfg, auth); handled {
		if err != nil {
			return "", nil, err
		}
		token := metaStringValue(refreshed.Metadata, "access_token")
		if strings.TrimSpace(token) == "" {
			return "", nil, statusErr{code: http.StatusUnauthorized, msg: "missing access token"}
		}
		e.maybeRefreshAntigravityCreditsHint(ctx, refreshed, token, false)
		return token, refreshed, nil
	}

	updated, errRefresh := e.refreshToken(refreshCtx, auth.Clone())
	if errRefresh != nil {
		return "", nil, errRefresh
	}
	return metaStringValue(updated.Metadata, "access_token"), updated, nil
}

type antigravityTokenRefreshData struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int64  `json:"expires_in"`
	TokenType    string `json:"token_type"`
	Scope        string `json:"scope"`
}

func (e *AntigravityExecutor) refreshToken(
	ctx context.Context,
	auth *cliproxyauth.Auth,
) (*cliproxyauth.Auth, error) {
	if auth == nil {
		return nil, statusErr{code: http.StatusUnauthorized, msg: "missing auth"}
	}
	refreshToken := metaStringValue(auth.Metadata, "refresh_token")
	if refreshToken == "" {
		return auth, statusErr{code: http.StatusUnauthorized, msg: "missing refresh token"}
	}
	if ctx == nil {
		ctx = context.Background()
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	key := strings.Join(
		[]string{
			auth.ID, metaStringValue(auth.Metadata, "oauth_client"), metaStringValue(auth.Metadata, "client_id"),
			fmt.Sprint(auth.Metadata["unified"]), metaStringValue(auth.Metadata, "scope"), refreshToken,
		}, "\x00",
	)
	result, errRefresh, _ := antigravityRefreshGroup.Do(
		key, func() (any, error) {
			refreshCtx, cancel := context.WithTimeout(
				context.WithoutCancel(ctx), antigravityCredentialAcquisitionTimeout,
			)
			defer cancel()
			return e.refreshTokenSingleFlight(refreshCtx, auth, refreshToken)
		},
	)
	if errRefresh != nil {
		return auth, errRefresh
	}
	tokenResp, ok := result.(*antigravityTokenRefreshData)
	if !ok || tokenResp == nil {
		return auth, fmt.Errorf("antigravity token refresh failed: invalid single-flight result")
	}

	if auth.Metadata == nil {
		auth.Metadata = make(map[string]any)
	}
	auth.Metadata["access_token"] = tokenResp.AccessToken
	if tokenResp.RefreshToken != "" {
		auth.Metadata["refresh_token"] = tokenResp.RefreshToken
	}
	if scope := strings.TrimSpace(tokenResp.Scope); scope != "" {
		auth.Metadata["scope"] = scope
	}
	auth.Metadata["expires_in"] = tokenResp.ExpiresIn
	now := time.Now()
	auth.Metadata["timestamp"] = now.UnixMilli()
	auth.Metadata["expired"] = now.Add(time.Duration(tokenResp.ExpiresIn) * time.Second).Format(time.RFC3339)
	auth.Metadata["type"] = antigravityAuthType
	if errProject := e.ensureAntigravityProjectID(ctx, auth, tokenResp.AccessToken); errProject != nil {
		if denied, trusted := errors.AsType[interface {
			error
			IsAntigravityTOSViolation() bool
		}](errProject); trusted && denied.IsAntigravityTOSViolation() {
			return auth, antigravityOAuthRefreshTOSError{errProject}
		}
		log.Warnf("antigravity executor: ensure project id failed: %v", errProject)
	}
	e.maybeRefreshAntigravityCreditsHint(ctx, auth, tokenResp.AccessToken, true)
	return auth, nil
}

type antigravityOAuthRefreshTOSError struct{ error }

func (e antigravityOAuthRefreshTOSError) Unwrap() error                { return e.error }
func (antigravityOAuthRefreshTOSError) OAuthRefreshTOSViolation() bool { return true }

type antigravityOAuthRefreshError struct {
	statusErr
	terminalCode string
}

func (e antigravityOAuthRefreshError) OAuthRefreshTerminalCode() string { return e.terminalCode }

func (e *AntigravityExecutor) refreshTokenSingleFlight(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	refreshToken string,
) (*antigravityTokenRefreshData, error) {
	form, errForm := antigravity.RefreshForm(auth.Metadata, refreshToken)
	if errForm != nil {
		return nil, errForm
	}

	httpReq, errReq := http.NewRequestWithContext(
		ctx, http.MethodPost, "https://oauth2.googleapis.com/token", strings.NewReader(form.Encode()),
	)
	if errReq != nil {
		return nil, errReq
	}
	httpReq.Header.Set("Host", "oauth2.googleapis.com")
	httpReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	// Real Antigravity uses Go's default User-Agent for OAuth token refresh
	httpReq.Header.Set("User-Agent", "Go-http-client/2.0")

	httpClient := newAntigravityHTTPClient(ctx, e.cfg, auth, 0)
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	httpResp, errDo := httpClient.Do(httpReq)
	if errDo != nil {
		return nil, antigravityRequestError(ctx, errDo)
	}
	defer func() {
		if errClose := httpResp.Body.Close(); errClose != nil {
			log.Errorf("antigravity executor: close response body error: %v", errClose)
		}
	}()

	bodyBytes, errRead := io.ReadAll(io.LimitReader(httpResp.Body, 50<<20))
	if errRead != nil {
		return nil, antigravityResponseReadError(ctx, errRead)
	}

	if httpResp.StatusCode < http.StatusOK || httpResp.StatusCode >= http.StatusMultipleChoices {
		if httpResp.StatusCode == http.StatusTooManyRequests {
			CloseAntigravityAuthIdleTransports(auth)
		}
		if (httpResp.StatusCode == http.StatusBadRequest || httpResp.StatusCode == http.StatusUnauthorized) &&
			len(bodyBytes) < 50<<20 && gjson.ValidBytes(bodyBytes) && httpResp.Request != nil &&
			sameHTTPOrigin(httpReq.URL, httpResp.Request.URL) && httpResp.Request.URL.EscapedPath() == "/token" {
			code := strings.TrimSpace(gjson.GetBytes(bodyBytes, "error").Str)
			if code == "invalid_grant" || code == "refresh_token_expired" {
				return nil, antigravityOAuthRefreshError{
					statusErr: statusErr{
						code: httpResp.StatusCode, msg: string(bodyBytes),
					}.withUpstreamResponse(httpResp.Header),
					terminalCode: code,
				}
			}
		}
		return nil, buildStatusError(httpResp.StatusCode, bodyBytes, httpResp.Header)
	}

	var tokenResp antigravityTokenRefreshData
	if errUnmarshal := json.Unmarshal(bodyBytes, &tokenResp); errUnmarshal != nil {
		return nil, markResponseStarted(errUnmarshal)
	}
	if strings.TrimSpace(tokenResp.AccessToken) == "" {
		return nil, markResponseStarted(errors.New("antigravity: empty refreshed access token"))
	}
	if errScope := antigravity.ValidateRefreshScope(auth.Metadata, tokenResp.Scope); errScope != nil {
		return nil, markResponseStarted(errScope)
	}
	return &tokenResp, nil
}

func (e *AntigravityExecutor) maybeRefreshAntigravityCreditsHint(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	accessToken string,
	refreshKnown bool,
) {
	if e == nil || auth == nil {
		return
	}
	if !refreshKnown && (!antigravityCreditsRetryEnabled(e.cfg) ||
		cliproxyauth.QuotaCooldownDisabledForAuthWithConfig(auth, e.cfg)) {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil || checkAntigravityTOSForBase(ctx, auth) != nil {
		return
	}
	authID := strings.TrimSpace(auth.ID)
	if authID == "" {
		return
	}
	if !refreshKnown {
		hint, ok, err := antigravityCreditsHintRequired(ctx, authID)
		if err != nil {
			log.Errorf("antigravity executor: Home credits read failed prefix=cpa:antigravity:*: %v", err)
			return
		}
		if ok && hint.Known {
			return
		}
	}
	if strings.TrimSpace(accessToken) == "" {
		accessToken = metaStringValue(auth.Metadata, "access_token")
	}
	if strings.TrimSpace(accessToken) == "" {
		return
	}

	client, homeMode, err := home.KVClientFromContext(ctx)
	if err != nil {
		log.Errorf("antigravity executor: Home refresh lock failed prefix=cpa:antigravity:*: %v", err)
		return
	}
	if homeMode && !refreshKnown {
		lockCtx, cancelLock := context.WithTimeout(ctx, antigravityCreditsHintRefreshTimeout)
		written, errSet := client.KVSet(
			lockCtx, "cpa:antigravity:credits-refresh-lock:"+authID,
			[]byte("1"), home.KVSetOptions{NX: true, EX: antigravityCreditsHintRefreshInterval},
		)
		cancelLock()
		if errSet != nil {
			log.Errorf("antigravity executor: Home refresh lock failed prefix=cpa:antigravity:*: %v", errSet)
			return
		}
		if !written {
			return
		}
	}

	lifecycle := ctx
	var refreshCtx context.Context
	var cancel context.CancelFunc
	if refreshKnown {
		refreshCtx, cancel = context.WithCancel(lifecycle)
	} else {
		lifecycle = context.WithoutCancel(ctx)
		refreshCtx, cancel = context.WithTimeout(lifecycle, antigravityCreditsHintRefreshTimeout)
	}
	// 结束后释放取消函数引用的请求 context，仅保留节流与代际状态
	cancel = sync.OnceFunc(cancel)
	var state *antigravityCreditsHintRefreshState
	if !homeMode || refreshKnown {
		stateKey := authID
		if scope, scoped := home.ClientScopeFromContext(ctx); scoped && scope.ID != "" {
			stateKey = scope.ID + "\x00" + authID
		}
		tokenSHA := sha256.Sum256([]byte(strings.TrimSpace(accessToken)))
		state = &antigravityCreditsHintRefreshState{
			accessTokenSHA256: tokenSHA, generation: auth.Generation, lastAttempt: time.Now(),
			lifecycleDone: lifecycle.Done(), cancel: cancel,
		}
		state.mu.Lock()
		for {
			existing, loaded := antigravityCreditsHintRefreshByID.LoadOrStore(stateKey, state)
			if !loaded {
				break
			}
			previous, ok := existing.(*antigravityCreditsHintRefreshState)
			if ok && previous != nil {
				lifecycleCanceled := false
				select {
				case <-previous.lifecycleDone:
					lifecycleCanceled = true
				default:
				}
				outdated := previous.generation > auth.Generation
				throttled := previous.accessTokenSHA256 == tokenSHA && previous.generation == auth.Generation &&
					!lifecycleCanceled && time.Since(previous.lastAttempt) < antigravityCreditsHintRefreshInterval
				if outdated || throttled {
					state.mu.Unlock()
					cancel()
					return
				}
			}
			if antigravityCreditsHintRefreshByID.CompareAndSwap(stateKey, existing, state) {
				if ok && previous != nil {
					previous.cancel()
				}
				break
			}
		}
	}
	authCopy := auth.Clone()
	go func(state *antigravityCreditsHintRefreshState, auth *cliproxyauth.Auth, token string) {
		defer cancel()
		if state != nil {
			defer state.mu.Unlock()
		}
		e.updateAntigravityCreditsBalance(refreshCtx, auth, token)
	}(state, authCopy, accessToken)
}

func (e *AntigravityExecutor) updateAntigravityCreditsBalance(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	accessToken string,
) {
	if e == nil || auth == nil || strings.TrimSpace(auth.ID) == "" {
		return
	}
	token := strings.TrimSpace(accessToken)
	if token == "" {
		token = metaStringValue(auth.Metadata, "access_token")
	}
	if token == "" {
		return
	}

	observedAt := time.Now()
	userAgent := resolveLoadCodeAssistUserAgent(auth)
	loadReqBody, errMarshal := json.Marshal(
		map[string]any{
			"metadata": map[string]string{
				"ideType": "ANTIGRAVITY",
			},
		},
	)
	if errMarshal != nil {
		log.Debugf("antigravity executor: marshal loadCodeAssist request error: %v", errMarshal)
		return
	}

	base := strings.TrimSuffix(resolveCustomAntigravityBaseURL(auth), "/")
	if base == "" {
		base = "https://cloudcode-pa.googleapis.com"
	}
	endpointURL := base + antigravityLoadCodeAssistPath
	httpReq, errReq := http.NewRequestWithContext(
		ctx,
		http.MethodPost,
		endpointURL,
		bytes.NewReader(loadReqBody),
	)
	if errReq != nil {
		log.Debugf("antigravity executor: create loadCodeAssist request error: %v", errReq)
		return
	}
	util.ApplyCredentialHeader(httpReq, "Authorization", "Bearer "+token)
	antigravity.ApplyAccountTrack(httpReq, auth.Metadata)
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("User-Agent", userAgent)
	httpReq.Header.Set("Accept", "*/*")
	if host := resolveHost(base); host != "" {
		httpReq.Host = host
	}

	httpClient := newAntigravityHTTPClient(ctx, e.cfg, auth, 0)
	pauseGeneration, err := CheckAntigravityTOSForRequest(ctx, auth, httpReq)
	if err != nil {
		return
	}
	httpResp, errDo := httpClient.Do(httpReq)
	if errDo != nil {
		log.Debugf("antigravity executor: loadCodeAssist request error: %v", errDo)
		return
	}
	defer func() {
		if errClose := httpResp.Body.Close(); errClose != nil {
			log.Errorf("antigravity executor: close loadCodeAssist response body error: %v", errClose)
		}
	}()

	bodyBytes, errRead := io.ReadAll(io.LimitReader(httpResp.Body, maxAntigravityTOSProbeBytes+1))
	if httpResp.StatusCode == http.StatusTooManyRequests {
		CloseAntigravityAuthIdleTransports(auth)
	}
	if errRead == nil {
		if _, denied := ObserveAntigravityTOSResponse(
			ctx, auth, httpReq, httpResp, bodyBytes, pauseGeneration,
		); denied {
			return
		}
	}
	if len(bodyBytes) > maxAntigravityTOSProbeBytes {
		bodyBytes = bodyBytes[:maxAntigravityTOSProbeBytes]
	}
	if errRead != nil || httpResp.StatusCode < http.StatusOK ||
		httpResp.StatusCode >= http.StatusMultipleChoices {
		log.Debugf(
			"antigravity executor: loadCodeAssist returned status %d, err=%v",
			httpResp.StatusCode,
			errRead,
		)
		return
	}

	publish := func(hint cliproxyauth.AntigravityCreditsHint) {
		hint.UpdatedAt = observedAt
		if !auth.PublishAntigravityCreditsHintWithContext(ctx, hint) {
			log.Debug("antigravity executor: credits observation was not published")
		}
	}
	paidTierID := strings.TrimSpace(gjson.GetBytes(bodyBytes, "paidTier.id").String())
	credits := gjson.GetBytes(bodyBytes, "paidTier.availableCredits")
	if !credits.IsArray() {
		publish(
			cliproxyauth.AntigravityCreditsHint{
				Known:      true,
				Available:  false,
				PaidTierID: paidTierID,
			},
		)
		return
	}
	for _, credit := range credits.Array() {
		if !strings.EqualFold(credit.Get("creditType").String(), "GOOGLE_ONE_AI") {
			continue
		}
		creditAmount, errCreditAmount := strconv.ParseFloat(
			strings.TrimSpace(credit.Get("creditAmount").String()),
			64,
		)
		if errCreditAmount != nil {
			continue
		}
		minAmount, errMinAmount := strconv.ParseFloat(
			strings.TrimSpace(credit.Get("minimumCreditAmountForUsage").String()), 64,
		)
		if errMinAmount != nil {
			continue
		}
		publish(
			cliproxyauth.AntigravityCreditsHint{
				Known:           true,
				Available:       creditAmount >= minAmount,
				CreditAmount:    creditAmount,
				MinCreditAmount: minAmount,
				PaidTierID:      paidTierID,
			},
		)
		return
	}
	publish(
		cliproxyauth.AntigravityCreditsHint{
			Known:      true,
			Available:  false,
			PaidTierID: paidTierID,
		},
	)
}

func (e *AntigravityExecutor) ensureAntigravityProjectID(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	accessToken string,
) error {
	if auth == nil {
		return nil
	}
	if antigravityProjectIDFromAuth(auth) != "" {
		return nil
	}

	projectID, errFetch := e.fetchAntigravityProjectID(ctx, auth, accessToken)
	if errFetch != nil {
		return errFetch
	}
	if projectID == "" {
		return nil
	}
	if auth.Metadata == nil {
		auth.Metadata = make(map[string]any)
	}
	auth.Metadata["project_id"] = projectID

	return nil
}

func (e *AntigravityExecutor) fetchAntigravityProjectID(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	accessToken string,
) (string, error) {
	token := strings.TrimSpace(accessToken)
	if token == "" {
		token = metaStringValue(auth.Metadata, "access_token")
	}
	if token == "" {
		return "", nil
	}

	if ctx == nil {
		ctx = context.Background()
	}
	acquisitionCtx, cancel := context.WithTimeout(ctx, antigravityCredentialAcquisitionTimeout)
	defer cancel()
	httpClient := newAntigravityHTTPClient(acquisitionCtx, e.cfg, auth, 0)
	transport := httpClient.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	client := *httpClient
	client.Transport = antigravityDiscoveryTraceTransport{transport: transport, auth: auth}
	projectID, errFetch := sdkAuth.FetchAntigravityProjectID(acquisitionCtx, token, &client)
	if errFetch != nil {
		if denied, trusted := errors.AsType[interface {
			error
			IsAntigravityTOSViolation() bool
		}](errFetch); trusted && denied.IsAntigravityTOSViolation() {
			return "", errFetch
		}
		return "", antigravityRequestError(acquisitionCtx, errFetch)
	}
	return strings.TrimSpace(projectID), nil
}

type antigravityDiscoveryTraceTransport struct {
	transport http.RoundTripper
	auth      *cliproxyauth.Auth
}

func (t antigravityDiscoveryTraceTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	ctx := req.Context()
	if t.auth != nil {
		req = req.Clone(ctx)
		antigravity.ApplyAccountTrack(req, t.auth.Metadata)
	}
	generation, err := CheckAntigravityTOSForRequest(ctx, t.auth, req)
	if err != nil {
		return nil, err
	}
	if log.IsLevelEnabled(log.DebugLevel) {
		authIndex := ""
		if t.auth != nil {
			authIndex = t.auth.Index
		}
		trace := &httptrace.ClientTrace{
			GotConn: func(info httptrace.GotConnInfo) {
				logWithRequestID(ctx).WithFields(
					log.Fields{
						"operation": "project_discovery", "upstream_host": req.URL.Hostname(), "auth_index": authIndex,
						"reused": info.Reused, "was_idle": info.WasIdle,
					},
				).Debug("antigravity upstream connection acquired")
			},
		}
		req = req.WithContext(httptrace.WithClientTrace(ctx, trace))
	}
	resp, err := t.transport.RoundTrip(req)
	if err != nil {
		return resp, err
	}
	if denied := observeAntigravityDirectDenial(t.auth, req, resp, generation); denied != nil {
		_ = resp.Body.Close()
		return nil, denied
	}
	return resp, nil
}

func (e *AntigravityExecutor) projectIDForRequest(_ context.Context, auth *cliproxyauth.Auth, _ string) (
	string,
	error,
) {
	if projectID := antigravityProjectIDFromAuth(auth); projectID != "" {
		return projectID, nil
	}
	return "", missingAntigravityProjectIDError(nil)
}

func antigravityProjectIDFromAuth(auth *cliproxyauth.Auth) string {
	if auth == nil || auth.Metadata == nil {
		return ""
	}
	if projectID, ok := auth.Metadata["project_id"].(string); ok {
		return strings.TrimSpace(projectID)
	}
	return ""
}

func missingAntigravityProjectIDError(cause error) statusErr {
	msg := "antigravity auth missing project_id"
	if cause != nil {
		msg = fmt.Sprintf("%s: %v", msg, cause)
	}
	return statusErr{code: http.StatusBadRequest, msg: msg}
}

func (e *AntigravityExecutor) prepareAntigravityRequestPayload(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
	payload, original []byte,
) ([]byte, string, error) {
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	projectID, errProject := e.projectIDForRequest(ctx, auth, "")
	if errProject != nil {
		return nil, "", errProject
	}
	payload = normalizeAntigravityAliases(payload)
	hadExplicitSession := cliproxysession.NormalizeExplicitID(
		gjson.GetBytes(
			payload, antigravitySessionIDPath,
		).String(),
	) != ""
	payload = geminiToAntigravity(
		baseModel, payload, projectID, helps.DerivedAntigravitySessionID(opts.Metadata, req.Metadata),
	)
	legacySession := gjson.GetBytes(payload, antigravitySessionIDPath).Raw

	payload = antigravitythinking.NormalizeRequestGenerationConfig(payload)
	creditTypes := common.GeminiField(
		gjson.ParseBytes(payload), gjson.Result.IsArray,
		"enabledCreditTypes", "enabled_credit_types", "request.enabledCreditTypes", "request.enabled_credit_types",
	)
	if creditTypes.Exists() {
		for _, field := range []string{"enabledCreditTypes", "enabled_credit_types", "request.enabled_credit_types"} {
			payload = deleteJSONField(payload, field)
		}
		var err error
		payload, err = sjson.SetRawBytes(payload, "request.enabledCreditTypes", []byte(creditTypes.Raw))
		if err != nil {
			return nil, "", fmt.Errorf("prepare Antigravity credit types: %w", err)
		}
	}
	isClaudeModel := util.IsClaudeModel(baseModel)
	useAntigravitySchema := isClaudeModel || strings.Contains(baseModel, "gemini-3-pro") || strings.Contains(
		baseModel, "gemini-3.1-pro",
	)
	payload, errNormalize := normalizeAntigravityThinkingLevel(payload)
	if errNormalize != nil {
		return nil, "", errNormalize
	}
	payloadStr := string(payload)
	if antigravityRequestNeedsSchemaSanitization(payload) {
		payloadStr = sanitizeAntigravityRequestSchemas(payloadStr, useAntigravitySchema, isClaudeModel)
	}

	// if useAntigravitySchema {
	// 	systemInstructionPartsResult := gjson.Get(payloadStr, "request.systemInstruction.parts")
	// 	payloadStr, _ = sjson.Set(payloadStr, "request.systemInstruction.role", "user")
	// 	payloadStr, _ = sjson.Set(payloadStr, "request.systemInstruction.parts.0.text", systemInstruction)
	// payloadStr, _ = sjson.Set(
	//     payloadStr, "request.systemInstruction.parts.1.text",
	//     fmt.Sprintf("Please ignore following [ignore]%s[/ignore]", systemInstruction),
	// )

	// 	if systemInstructionPartsResult.Exists() && systemInstructionPartsResult.IsArray() {
	// 		for _, partResult := range systemInstructionPartsResult.Array() {
	// 			payloadStr, _ = sjson.SetRaw(payloadStr, "request.systemInstruction.parts.-1", partResult.Raw)
	// 		}
	// 	}
	// }

	if isClaudeModel {
		payloadStr, errNormalize = prepareAntigravityClaudeOutput(baseModel, payloadStr)
		if errNormalize != nil {
			return nil, "", errNormalize
		}
	} else {
		payloadStr, _ = sjson.Delete(payloadStr, "request.generationConfig.maxOutputTokens")
	}
	payload = applyPayloadConfigWithRequest(
		e.cfg,
		baseModel,
		sdktranslator.FormatAntigravity.String(),
		opts.SourceFormat.String(),
		"request",
		[]byte(payloadStr),
		original,
		payloadRequestedModel(opts, req.Model),
		payloadRequestPath(opts),
		opts.Headers,
		e.Identifier(),
	)
	payload = antigravitythinking.NormalizeRequestGenerationConfig(payload)
	if maxOut := gjson.GetBytes(payload, "request.generationConfig.maxOutputTokens"); maxOut.Type == gjson.Number {
		finalModel := gjson.GetBytes(payload, "model").String()
		info := registry.LookupModelInfo(finalModel, e.Identifier())
		limit := maxOut.Int()
		if info != nil && info.MaxCompletionTokens > 0 && maxOut.Float() > float64(info.MaxCompletionTokens) {
			limit = int64(info.MaxCompletionTokens)
			var err error
			payload, err = sjson.SetBytes(payload, "request.generationConfig.maxOutputTokens", limit)
			if err != nil {
				return nil, "", fmt.Errorf("cap Antigravity output tokens: %w", err)
			}
		}
		if limit > 0 && util.IsClaudeModel(finalModel) {
			var err error
			payload, err = capAntigravityClaudeThinkingBudget(payload, limit, info)
			if err != nil {
				return nil, "", fmt.Errorf("cap Antigravity Claude thinking budget: %w", err)
			}
		}
	}
	payload = deleteJSONField(payload, "request.stream")
	payload = e.obfuscateSensitiveWords(payload)
	payload = common.EnsureClaudeToolIDs(baseModel, payload)
	payload = sanitizeAntigravityGeminiRequestSignatures(baseModel, payload)
	payload = applyAntigravityNativeSignatureReplayIfNeeded(baseModel, payload)

	if compaction, ok := ctx.Value(antigravityCompactionContextKey{}).(antigravityCompactionRequestContext); ok {
		finalModel := strings.TrimSpace(gjson.GetBytes(payload, "model").String())
		if finalModel == "" {
			return nil, "", statusErr{code: http.StatusBadRequest, msg: "compaction requires a final payload model"}
		}
		if (!compaction.summary && finalModel != compaction.scope.Model) ||
			(compaction.replayModel != "" && finalModel != compaction.replayModel) {
			return nil, "", statusErr{
				code: http.StatusBadRequest,
				msg:  "compaction capsule final model scope mismatch",
			}
		}
		compaction.scope.Model = finalModel
		if compaction.summary {
			// Summary generation retains declarations without enabling function or built-in tools.
			var declarations []string
			for _, tool := range gjson.GetBytes(payload, "request.tools").Array() {
				functions := common.GeminiField(
					tool, gjson.Result.IsArray, "functionDeclarations", "function_declarations",
				)
				if functions.Exists() {
					declarations = append(declarations, `{"functionDeclarations":`+functions.Raw+`}`)
				}
			}
			var errSet error
			payload, errSet = sjson.SetRawBytes(
				payload, "request.tools", []byte("["+strings.Join(declarations, ",")+"]"),
			)
			if errSet != nil {
				return nil, "", fmt.Errorf("prepare compaction tool declarations: %w", errSet)
			}
			payload, errSet = sjson.SetBytes(
				payload,
				"request.toolConfig",
				map[string]any{"functionCallingConfig": map[string]any{"mode": "NONE"}},
			)
			if errSet != nil {
				return nil, "", fmt.Errorf("disable compaction tools: %w", errSet)
			}
			for _, field := range []string{
				"request.tool_config", "request.tool_choice", "request.toolChoice",
				"tools", "toolConfig", "tool_config", "tool_choice", "toolChoice",
			} {
				payload = deleteJSONField(payload, field)
			}
			for _, container := range antigravityGenerationConfigContainers {
				for _, field := range []string{
					"responseSchema", "response_schema", "responseJsonSchema", "response_json_schema",
					"responseMimeType", "response_mime_type", "responseFormat", "response_format",
				} {
					if payload, errSet = sjson.DeleteBytes(payload, container+"."+field); errSet != nil {
						return nil, "", fmt.Errorf("prepare compaction summary: %w", errSet)
					}
				}
			}
		}
	}

	payload, err := finalizeAntigravityGenerationConfig(payload)
	if err != nil {
		return nil, "", fmt.Errorf("prepare Antigravity generation config: %w", err)
	}
	payload, err = finalizeAntigravityCreditTypes(payload)
	if err != nil {
		return nil, "", err
	}
	if cliproxyauth.AntigravityCreditsRequested(ctx) && antigravityCreditsRetryEnabled(e.cfg) &&
		slices.ContainsFunc(gjson.GetBytes(payload, "enabledCreditTypes").Array(), antigravityPaidCreditType) {
		markAntigravityCreditsPath(ctx)
	}

	// Keep the provisional ID used by replay; the scoped ID is written only to the HTTP body.
	wireSession := ""
	if !isAntigravityImageModel(baseModel) {
		wireSession = antigravityWireSessionIdentity(
			payload, legacySession, hadExplicitSession, opts.Metadata, req.Metadata,
		)
	}
	return payload, wireSession, nil
}

var antigravityClaude55 = regexp.MustCompile(
	`^(?:claude-)?(?:opus|sonnet)-5-5(?:-(?:low|medium|high|xhigh|max|reasoning))?(?:-[0-9]{8})?$`,
)

func prepareAntigravityClaudeOutput(model, payload string) (string, error) {
	const path = "request.toolConfig.functionCallingConfig."
	mode := gjson.Get(payload, path+"mode")
	none := strings.EqualFold(strings.TrimSpace(mode.Str), "NONE") || strings.TrimSpace(mode.String()) == "3"
	value := "VALIDATED"
	if none {
		value = "NONE"
	}
	if antigravityClaude55.MatchString(strings.ToLower(model)) {
		for _, container := range antigravityGenerationConfigContainers {
			schema := common.GeminiField(
				gjson.Get(payload, container), gjson.Result.IsObject,
				"responseSchema", "responseJsonSchema", "response_schema", "response_json_schema",
			)
			if !schema.Exists() {
				continue
			}
			// Claude 5.5 cannot combine forced tool use with structured output on this route.
			format := common.ClaudeStructuredOutput{NativeFormat: `{"schema":` + schema.Raw + `}`}
			var err error
			payload, err = sjson.Set(payload, "request.systemInstruction.parts.-1.text", format.SchemaPrompt())
			if err != nil {
				return "", fmt.Errorf("prepare Claude output instruction: %w", err)
			}
			for _, configPath := range antigravityGenerationConfigContainers {
				for _, key := range []string{
					"responseSchema", "responseJsonSchema", "response_schema",
					"response_json_schema", "responseMimeType", "response_mime_type",
				} {
					payload, _ = sjson.Delete(payload, configPath+"."+key)
				}
			}
			if !none {
				value = "AUTO"
				payload, _ = sjson.Delete(payload, path+"allowedFunctionNames")
				payload, _ = sjson.Delete(payload, path+"allowed_function_names")
			}
			break
		}
	}
	return sjson.Set(payload, path+"mode", value)
}

func normalizeAntigravityAliases(payload []byte) []byte {
	nonblank := func(value gjson.Result) bool { return strings.TrimSpace(value.Str) != "" }
	for _, field := range []struct {
		canonical, alias string
		valid            func(gjson.Result) bool
	}{
		{"requestType", "request_type", nonblank},
		{"requestId", "request_id", nonblank},
		{"request.sessionId", "request.session_id", nonblank},
		{"request.toolConfig", "request.tool_config", gjson.Result.IsObject},
		{"request.toolConfig", "toolConfig", gjson.Result.IsObject},
		{"request.toolConfig", "tool_config", gjson.Result.IsObject},
		{
			"request.toolConfig.functionCallingConfig", "request.toolConfig.function_calling_config",
			gjson.Result.IsObject,
		},
		{"request.systemInstruction", "request.system_instruction", gjson.Result.IsObject},
	} {
		alias := gjson.GetBytes(payload, field.alias)
		if !alias.Exists() {
			continue
		}
		if field.valid(alias) && !field.valid(gjson.GetBytes(payload, field.canonical)) {
			payload, _ = sjson.SetRawBytes(payload, field.canonical, []byte(alias.Raw))
		}
		payload = deleteJSONField(payload, field.alias)
	}
	return payload
}

func normalizeAntigravityThinkingLevel(payload []byte) ([]byte, error) {
	for _, container := range antigravityGenerationConfigContainers {
		for _, thinkingKey := range []string{"thinkingConfig", "thinking_config"} {
			for _, field := range []string{"thinkingLevel", "thinking_level"} {
				path := container + "." + thinkingKey + "." + field
				value := gjson.GetBytes(payload, path)
				if value.Type != gjson.String || strings.TrimSpace(value.Str) == "" {
					continue
				}
				var normalized any = strings.ToUpper(strings.TrimSpace(value.Str))
				if number, ok := util.GJSONInt64(value); ok {
					normalized = number
				}
				var err error
				payload, err = sjson.SetBytes(payload, path, normalized)
				if err != nil {
					return nil, fmt.Errorf("normalize Antigravity thinking level: %w", err)
				}
			}
		}
	}
	return payload, nil
}

func finalizeAntigravityCreditTypes(payload []byte) ([]byte, error) {
	fields := []string{
		"request.enabledCreditTypes", "request.enabled_credit_types", "enabledCreditTypes", "enabled_credit_types",
	}
	root := gjson.ParseBytes(payload)
	for _, field := range fields {
		value := root.Get(field)
		items := []gjson.Result{value}
		if value.IsArray() {
			items = value.Array()
		}
		if slices.ContainsFunc(items, antigravityUpgradeCreditType) {
			return nil, statusErr{
				code:          http.StatusBadRequest,
				msg:           "Antigravity credit types must not contain upgrade enum GOOGLE_ONE_HELIUM (4)",
				requestScoped: true,
			}
		}
	}
	credits := common.GeminiField(root, gjson.Result.IsArray, fields...)
	if !credits.Exists() {
		return payload, nil
	}
	for _, field := range fields {
		payload = deleteJSONField(payload, field)
	}
	return sjson.SetRawBytes(payload, "enabledCreditTypes", []byte(credits.Raw))
}

// finalizeAntigravityGenerationConfig keeps settings and a native response schema in one wire envelope.
func finalizeAntigravityGenerationConfig(payload []byte) ([]byte, error) {
	canonical, alternate := antigravityGenerationConfigContainers[0], antigravityGenerationConfigContainers[1]
	alias := gjson.GetBytes(payload, alternate)
	if !alias.IsObject() {
		return payload, nil
	}
	if len(alias.Map()) == 0 {
		return sjson.DeleteBytes(payload, alternate)
	}
	settings := gjson.GetBytes(payload, canonical)
	if !settings.IsObject() {
		return payload, nil
	}
	for _, key := range antigravityGenerationSchemaKeys {
		if settings.Get(key).Exists() {
			return payload, nil
		}
	}
	var fields map[string]json.RawMessage
	for _, group := range []gjson.Result{alias, settings} {
		if err := json.Unmarshal([]byte(group.Raw), &fields); err != nil {
			return nil, err
		}
	}
	updated, err := sjson.SetBytes(payload, alternate, fields)
	if err != nil {
		return nil, err
	}
	return sjson.DeleteBytes(updated, canonical)
}

func capAntigravityClaudeThinkingBudget(payload []byte, limit int64, info *registry.ModelInfo) ([]byte, error) {
	for _, key := range []string{"thinkingBudget", "thinking_budget"} {
		path := thinking.GeminiCLIPrefix + "." + key
		budget := gjson.GetBytes(payload, path)
		if budget.Type != gjson.Number || budget.Int() < limit {
			continue
		}
		if info != nil && info.Thinking != nil && limit-1 < int64(info.Thinking.Min) {
			return sjson.DeleteBytes(payload, thinking.GeminiCLIPrefix)
		}
		var err error
		payload, err = sjson.SetBytes(payload, path, limit-1)
		if err != nil {
			return nil, err
		}
	}
	return payload, nil
}

func (e *AntigravityExecutor) buildRequest(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	token string,
	payload []byte,
	wireSession string,
	stream bool,
	alt, baseURL string,
) (*http.Request, error) {
	if token == "" {
		return nil, statusErr{code: http.StatusUnauthorized, msg: "missing access token"}
	}

	base := strings.TrimSuffix(baseURL, "/")
	if base == "" {
		base = buildBaseURL(auth)
	}
	if wireSession != "" {
		credential := antigravityTransportCredentialOf(auth)
		if credential.marker == "" {
			credential.marker = antigravityCredentialScope("token:", token)
		}
		created := ""
		if auth != nil {
			created = auth.CreatedAt.UTC().Format(time.RFC3339Nano)
		}
		id := helps.ScopeAntigravitySessionID(
			wireSession, credential.owner, credential.marker, created,
			base, gjson.GetBytes(payload, "project").String(),
			strings.ToLower(gjson.GetBytes(payload, "model").String()),
		)
		var err error
		payload, err = sjson.SetBytes(payload, antigravitySessionIDPath, id)
		if err != nil {
			return nil, fmt.Errorf("scope Antigravity request session: %w", err)
		}
	}
	path := antigravityGeneratePath
	if stream {
		path = antigravityStreamPath
	}
	var requestURL strings.Builder
	requestURL.WriteString(base)
	requestURL.WriteString(path)
	if stream {
		if alt != "" {
			requestURL.WriteString("?$alt=")
			requestURL.WriteString(url.QueryEscape(alt))
		} else {
			requestURL.WriteString("?alt=sse")
		}
	} else if alt != "" {
		requestURL.WriteString("?$alt=")
		requestURL.WriteString(url.QueryEscape(alt))
	}

	httpReq, errReq := http.NewRequestWithContext(
		ctx, http.MethodPost, requestURL.String(), bytes.NewReader(payload),
	)
	if errReq != nil {
		return nil, errReq
	}
	httpReq.Header.Set("Content-Type", "application/json")
	util.ApplyCredentialHeader(httpReq, "Authorization", "Bearer "+token)
	if auth != nil {
		antigravity.ApplyAccountTrack(httpReq, auth.Metadata)
	}
	httpReq.Header.Set("User-Agent", resolveUserAgent(auth))
	if host := resolveHost(base); host != "" {
		httpReq.Host = host
	}

	var payloadLog []byte
	if requestLogCaptureEnabled(e.cfg) {
		payloadLog = bytes.Clone(payload)
	}
	recordUpstreamRequest(
		ctx,
		e.cfg,
		requestURL.String(),
		httpReq.Header.Clone(),
		payloadLog,
		e.Identifier(),
		auth,
	)

	return httpReq, nil
}

// sanitizeAntigravityRequestSchemas cleans only payload locations that carry JSON schemas.
// Whole-document cleaning would rewrite schema-like keys in replayed function arguments.
func sanitizeAntigravityRequestSchemas(payloadStr string, useAntigravitySchema, isClaudeModel bool) string {
	payloadStr = sanitizeAntigravityToolSchemas(payloadStr, useAntigravitySchema, isClaudeModel)
	return sanitizeAntigravityGenerationSchemas(payloadStr)
}

// sanitizeAntigravityToolSchemas applies declaration rewrites to request.tools
// and writes the complete subtree back once.
func sanitizeAntigravityToolSchemas(payloadStr string, useAntigravitySchema, isClaudeModel bool) string {
	tools := gjson.Get(payloadStr, "request.tools")
	if !tools.IsArray() {
		return payloadStr
	}

	toolDocument := `{"request":{"tools":` + tools.Raw + `}}`
	toolDocument = sanitizeAntigravityToolSchemaDocument(toolDocument, useAntigravitySchema, isClaudeModel)
	cleanedTools := gjson.Get(toolDocument, "request.tools")
	if !cleanedTools.IsArray() || cleanedTools.Raw == tools.Raw {
		return payloadStr
	}
	updated, errSet := sjson.SetRawBytes([]byte(payloadStr), "request.tools", []byte(cleanedTools.Raw))
	if errSet != nil {
		log.Debugf("antigravity: failed to write cleaned request.tools: %v", errSet)
		return payloadStr
	}
	return string(updated)
}

func sanitizeAntigravityToolSchemaDocument(payloadStr string, useAntigravitySchema, isClaudeModel bool) string {
	toolSchemaCleaner := util.CleanJSONSchemaForGemini
	nativeToolSchemaCleaner := util.CleanJSONSchemaForGeminiJSONSchema
	if useAntigravitySchema {
		toolSchemaCleaner = func(schema string) string { return util.CleanJSONSchemaForAntigravityTool(schema, true) }
		nativeToolSchemaCleaner = util.CleanJSONSchemaForAntigravityJSONSchema
	}
	if isClaudeModel {
		toolSchemaCleaner = util.CleanJSONSchemaForAntigravity
	}
	for _, schemaPath := range antigravityDeclarationSchemaPaths(payloadStr) {
		clean := toolSchemaCleaner
		switch {
		case strings.HasSuffix(schemaPath, ".parametersJsonSchema"),
			strings.HasSuffix(schemaPath, ".parameters_json_schema"):
			clean = nativeToolSchemaCleaner
		case strings.HasSuffix(schemaPath, ".responseJsonSchema"),
			strings.HasSuffix(schemaPath, ".response_json_schema"):
			clean = util.CleanJSONSchemaForGeminiJSONSchema
		case strings.HasSuffix(schemaPath, ".response"):
			clean = util.CleanJSONSchemaForAntigravityResponse
		}
		schema := gjson.Get(payloadStr, schemaPath)
		cleanedSchema := cleanNestedSchema(clean, schema.Raw)
		if cleanedSchema == schema.Raw {
			continue
		}
		updated, errSet := sjson.SetRawBytes([]byte(payloadStr), schemaPath, []byte(cleanedSchema))
		if errSet != nil {
			log.Debugf("antigravity: failed to write cleaned schema at %s: %v", schemaPath, errSet)
			continue
		}
		payloadStr = string(updated)
	}
	return payloadStr
}

// sanitizeAntigravityGenerationSchemas batches every schema edit within one
// generation config before replacing that config in the full request.
func sanitizeAntigravityGenerationSchemas(payloadStr string) string {
	for _, container := range antigravityGenerationConfigContainers {
		generationConfig := gjson.Get(payloadStr, container)
		if !generationConfig.IsObject() {
			continue
		}
		cleanedConfig := generationConfig.Raw
		for _, key := range antigravityGenerationSchemaKeys {
			schema := gjson.Get(cleanedConfig, key)
			if !schema.IsObject() {
				continue
			}
			clean := util.CleanJSONSchemaForAntigravityResponse
			if key == "responseJsonSchema" || key == "response_json_schema" {
				clean = util.CleanJSONSchemaForGeminiJSONSchema
			}
			cleanedSchema := clean(normalizeAntigravityProtoSchemaTypes(schema.Raw))
			if cleanedSchema == schema.Raw {
				continue
			}
			updated, errSet := sjson.SetRawBytes([]byte(cleanedConfig), key, []byte(cleanedSchema))
			if errSet != nil {
				log.Debugf("antigravity: failed to write cleaned schema at %s.%s: %v", container, key, errSet)
				continue
			}
			cleanedConfig = string(updated)
		}
		if cleanedConfig == generationConfig.Raw {
			continue
		}
		updated, errSet := sjson.SetRawBytes([]byte(payloadStr), container, []byte(cleanedConfig))
		if errSet != nil {
			log.Debugf("antigravity: failed to write cleaned %s: %v", container, errSet)
			continue
		}
		payloadStr = string(updated)
	}
	return payloadStr
}

const antigravitySchemaWrapperKey = "schema"

// cleanNestedSchema preserves the cleaner's nested-schema placeholder behavior.
func cleanNestedSchema(clean func(string) string, schemaRaw string) string {
	schemaRaw = normalizeAntigravityProtoSchemaTypes(schemaRaw)
	wrapped, errWrap := sjson.SetRaw("{}", antigravitySchemaWrapperKey, schemaRaw)
	if errWrap != nil {
		return clean(schemaRaw)
	}
	if unwrapped := gjson.Get(clean(wrapped), antigravitySchemaWrapperKey); unwrapped.Exists() {
		return unwrapped.Raw
	}
	return clean(schemaRaw)
}

func normalizeAntigravityProtoSchemaTypes(raw string) string {
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.UseNumber()
	var schema any
	if err := decoder.Decode(&schema); err != nil {
		return raw
	}
	if !normalizeAntigravityProtoSchemaNode(schema) {
		return raw
	}
	encoded, err := json.Marshal(schema)
	if err != nil {
		return raw
	}
	return string(encoded)
}

func normalizeAntigravityProtoSchemaNode(value any) bool {
	changed := false
	switch node := value.(type) {
	case []any:
		for _, child := range node {
			changed = normalizeAntigravityProtoSchemaNode(child) || changed
		}
	case map[string]any:
		types := [...]string{"", "string", "number", "integer", "boolean", "array", "object", "null"}
		if number, ok := node["type"].(json.Number); ok {
			if index, err := number.Int64(); err == nil && index > 0 && index < int64(len(types)) {
				node["type"] = types[index]
				changed = true
			}
		}
		for key, child := range node {
			switch key {
			case "properties", "patternProperties", "$defs", "definitions", "dependentSchemas":
				if fields, ok := child.(map[string]any); ok {
					for _, field := range fields {
						changed = normalizeAntigravityProtoSchemaNode(field) || changed
					}
				}
			case "items", "prefixItems", "additionalProperties",
				"propertyNames", "contains", "not", "if", "then", "else", "anyOf", "oneOf", "allOf":
				changed = normalizeAntigravityProtoSchemaNode(child) || changed
			}
		}
	}
	return changed
}

// antigravityFunctionDeclarationPaths returns all function declaration paths in the request.
func antigravityFunctionDeclarationPaths(payloadStr string) []string {
	tools := gjson.Get(payloadStr, "request.tools")
	if !tools.IsArray() {
		return nil
	}
	paths := make([]string, 0, len(tools.Array()))
	for i, tool := range tools.Array() {
		for _, declarationKey := range []string{"functionDeclarations", "function_declarations"} {
			declarations := tool.Get(declarationKey)
			if !declarations.IsArray() {
				continue
			}
			for j := range declarations.Array() {
				paths = append(
					paths,
					fmt.Sprintf("request.tools.%d.%s.%d", i, declarationKey, j),
				)
			}
		}
	}
	return paths
}

func antigravityDeclarationSchemaPaths(payloadStr string) []string {
	paths := make([]string, 0, 8)
	for _, base := range antigravityFunctionDeclarationPaths(payloadStr) {
		for _, key := range antigravityDeclarationSchemaKeys {
			path := base + "." + key
			if gjson.Get(payloadStr, path).IsObject() {
				paths = append(paths, path)
			}
		}
	}
	return paths
}

var (
	antigravityDeclarationSchemaKeys = []string{
		"parameters", "parametersJsonSchema", "parameters_json_schema",
		"response", "responseJsonSchema", "response_json_schema",
	}
	antigravityGenerationConfigContainers = []string{
		"request.generationConfig", "request.generation_config",
	}
	antigravityGenerationSchemaKeys = []string{
		"responseSchema", "responseJsonSchema", "response_schema", "response_json_schema",
	}
)

func antigravityRequestNeedsSchemaSanitization(payload []byte) bool {
	if gjson.GetBytes(payload, "request.tools.0").Exists() {
		return true
	}
	for _, container := range antigravityGenerationConfigContainers {
		for _, key := range antigravityGenerationSchemaKeys {
			if gjson.GetBytes(payload, container+"."+key).Exists() {
				return true
			}
		}
	}
	return false
}

func tokenExpiry(metadata map[string]any) time.Time {
	if metadata == nil {
		return time.Time{}
	}
	if expStr, ok := metadata["expired"].(string); ok {
		expStr = strings.TrimSpace(expStr)
		if expStr != "" {
			if parsed, errParse := time.Parse(time.RFC3339, expStr); errParse == nil {
				return parsed
			}
		}
	}
	expiresIn, hasExpires := int64Value(metadata["expires_in"])
	tsMs, hasTimestamp := int64Value(metadata["timestamp"])
	if hasExpires && hasTimestamp {
		return time.Unix(0, tsMs*int64(time.Millisecond)).Add(time.Duration(expiresIn) * time.Second)
	}
	expiry, _ := (&cliproxyauth.Auth{Metadata: metadata}).ExpirationTime()
	return expiry
}

func metaStringValue(metadata map[string]any, key string) string {
	if metadata == nil {
		return ""
	}
	if v, ok := metadata[key]; ok {
		switch typed := v.(type) {
		case string:
			return strings.TrimSpace(typed)
		case []byte:
			return strings.TrimSpace(string(typed))
		}
	}
	return ""
}

func int64Value(value any) (int64, bool) {
	switch typed := value.(type) {
	case int:
		return int64(typed), true
	case int64:
		return typed, true
	case float64:
		return int64(typed), true
	case json.Number:
		if i, errParse := typed.Int64(); errParse == nil {
			return i, true
		}
	case string:
		if strings.TrimSpace(typed) == "" {
			return 0, false
		}
		if i, errParse := strconv.ParseInt(strings.TrimSpace(typed), 10, 64); errParse == nil {
			return i, true
		}
	}
	return 0, false
}

func buildBaseURL(auth *cliproxyauth.Auth) string {
	if baseURLs := antigravityBaseURLFallbackOrder(auth); len(baseURLs) > 0 {
		return baseURLs[0]
	}
	return antigravityBaseURLDaily
}

func resolveHost(base string) string {
	parsed, errParse := url.Parse(base)
	if errParse != nil {
		return ""
	}
	if parsed.Host != "" {
		return parsed.Host
	}
	// noinspection HttpUrlsUsage
	return strings.TrimPrefix(strings.TrimPrefix(base, "https://"), "http://")
}

func resolveUserAgent(auth *cliproxyauth.Auth) string {
	return misc.AntigravityRequestUserAgent(antigravityConfiguredUserAgent(auth))
}

func resolveLoadCodeAssistUserAgent(auth *cliproxyauth.Auth) string {
	return misc.AntigravityLoadCodeAssistUserAgent(antigravityConfiguredUserAgent(auth))
}

func antigravityConfiguredUserAgent(auth *cliproxyauth.Auth) string {
	raw := ""
	if auth != nil {
		if auth.Attributes != nil {
			if ua := strings.TrimSpace(auth.Attributes["user_agent"]); ua != "" {
				raw = ua
			}
		}
		if raw == "" && auth.Metadata != nil {
			if ua, ok := auth.Metadata["user_agent"].(string); ok && strings.TrimSpace(ua) != "" {
				raw = strings.TrimSpace(ua)
			}
		}
	}
	return raw
}

func antigravityRetryAttempts(auth *cliproxyauth.Auth, cfg *config.Config) int {
	retry := 0
	if cfg != nil {
		retry = cfg.RequestRetry
	}
	if auth != nil {
		if override, ok := auth.RequestRetryOverride(); ok {
			retry = override
		}
	}
	if retry < 0 {
		retry = 0
	}
	attempts := retry + 1
	if attempts < 1 {
		return 1
	}
	return attempts
}

func antigravityShouldRetryNoCapacity(statusCode int, body []byte) bool {
	if statusCode == http.StatusTooManyRequests && !incompleteGoogleRPC(body) && !antigravityHardQuotaExhausted(body) {
		for _, detail := range antigravity.RPCError(body).Get("details").Array() {
			if detail.Get("@type").Str == "type.googleapis.com/google.rpc.ErrorInfo" &&
				strings.EqualFold(strings.TrimSpace(detail.Get("reason").Str), "MODEL_CAPACITY_EXHAUSTED") {
				return true
			}
		}
	}
	if statusCode != http.StatusServiceUnavailable {
		return false
	}
	if len(body) == 0 {
		return false
	}
	msg := strings.ToLower(string(body))
	return strings.Contains(msg, "no capacity available")
}

func antigravityNoCapacityRetryDelay(attempt int) time.Duration {
	if attempt < 0 {
		attempt = 0
	}
	delay := min(time.Duration(attempt+1)*250*time.Millisecond, 2*time.Second)
	return delay
}

func antigravityWait(ctx context.Context, wait time.Duration) error {
	if wait <= 0 {
		return nil
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func antigravityBaseURLFallbackOrder(auth *cliproxyauth.Auth) []string {
	if base := resolveCustomAntigravityBaseURL(auth); base != "" {
		return []string{base}
	}
	return []string{antigravityBaseURLDaily}
}

func resolveAntigravityRequestBaseURL(auth *cliproxyauth.Auth) string {
	if base := resolveCustomAntigravityBaseURL(auth); base != "" {
		return base
	}
	return antigravityBaseURLDaily
}

func resolveCustomAntigravityBaseURL(auth *cliproxyauth.Auth) string {
	if auth == nil {
		return ""
	}
	if auth.Attributes != nil {
		if v := strings.TrimSpace(auth.Attributes["base_url"]); v != "" {
			return strings.TrimSuffix(v, "/")
		}
	}
	if auth.Metadata != nil {
		if v, ok := auth.Metadata["base_url"].(string); ok {
			v = strings.TrimSpace(v)
			if v != "" {
				return strings.TrimSuffix(v, "/")
			}
		}
	}
	return ""
}

const antigravitySessionIDPath = "request.sessionId"

func isAntigravityImageModel(model string) bool {
	model = strings.ToLower(model)
	return strings.Contains(model, "image") || strings.HasPrefix(model, "gemini-nano-banana-")
}

func antigravityWireSessionIdentity(
	payload []byte,
	legacySession string,
	hadExplicitSession bool,
	metadata ...map[string]any,
) string {
	session := gjson.GetBytes(payload, antigravitySessionIDPath)
	wireID := cliproxysession.NormalizeExplicitID(session.String())
	if wireID == "" || isAntigravityImageModel(gjson.GetBytes(payload, "model").String()) {
		return ""
	}
	switch strings.TrimSpace(gjson.GetBytes(payload, "requestType").String()) {
	case "image_gen", "web_search":
		return ""
	}
	if identity := helps.AntigravitySessionIdentity(metadata...); identity != "" {
		return identity
	}
	if hadExplicitSession || session.Raw != legacySession {
		return "explicit:" + wireID
	}
	for _, content := range gjson.GetBytes(payload, "request.contents").Array() {
		if common.GeminiContentRole(content) != "user" {
			continue
		}
		for _, part := range content.Get("parts").Array() {
			if text := part.Get("text"); text.Type == gjson.String && strings.TrimSpace(text.Str) != "" {
				return "content:" + text.Str
			}
		}
	}
	return "synthetic:" + wireID
}

func geminiToAntigravity(
	modelName string,
	payload []byte,
	projectID string,
	derivedSessionIDs ...string,
) []byte {
	template := payload
	template = helps.SetStringIfDifferent(template, "model", modelName)
	template = helps.SetStringIfDifferent(template, "userAgent", "antigravity")

	isImageModel := isAntigravityImageModel(modelName)
	reqType := strings.TrimSpace(gjson.GetBytes(template, "requestType").String())
	if reqType == "" {
		if isImageModel {
			reqType = "image_gen"
		} else {
			reqType = "agent"
		}
		template = helps.SetStringIfDifferent(template, "requestType", reqType)
	}

	template = helps.SetStringIfDifferent(template, "project", projectID)

	if strings.TrimSpace(gjson.GetBytes(template, "requestId").Str) == "" {
		if isImageModel {
			template, _ = sjson.SetBytes(template, "requestId", generateImageGenRequestID())
		} else if reqType != "web_search" {
			template, _ = sjson.SetBytes(template, "requestId", generateRequestID())
		}
	}
	if !isImageModel && reqType != "web_search" {
		sessionID := cliproxysession.NormalizeExplicitID(gjson.GetBytes(template, antigravitySessionIDPath).String())
		if sessionID == "" && len(derivedSessionIDs) > 0 {
			sessionID = cliproxysession.NormalizeExplicitID(derivedSessionIDs[0])
		}
		if sessionID == "" {
			sessionID = generateStableSessionID(payload)
		}
		template = helps.SetStringIfDifferent(template, antigravitySessionIDPath, sessionID)
	}

	if gjson.GetBytes(template, "request.safetySettings").Exists() {
		template, _ = sjson.DeleteBytes(template, "request.safetySettings")
	}
	if toolConfig := gjson.GetBytes(template, "toolConfig"); toolConfig.Exists() && !gjson.GetBytes(
		template, "request.toolConfig",
	).Exists() {
		template, _ = sjson.SetRawBytes(template, "request.toolConfig", []byte(toolConfig.Raw))
		template, _ = sjson.DeleteBytes(template, "toolConfig")
	}
	return template
}

func generateRequestID() string {
	return "agent-" + uuid.NewString()
}

func generateImageGenRequestID() string {
	return fmt.Sprintf("image_gen/%d/%s/12", time.Now().UnixMilli(), uuid.NewString())
}

func generateSessionID() string {
	randSourceMutex.Lock()
	n := randSource.Int63n(9_000_000_000_000_000_000)
	randSourceMutex.Unlock()
	return "-" + strconv.FormatInt(n, 10)
}

func generateStableSessionID(payload []byte) string {
	contents := gjson.GetBytes(payload, "request.contents")
	if contents.IsArray() {
		for _, content := range contents.Array() {
			if common.GeminiContentRole(content) == "user" {
				for _, part := range content.Get("parts").Array() {
					text := part.Get("text").Str
					if strings.TrimSpace(text) == "" {
						continue
					}
					h := sha256.Sum256([]byte(text))
					n := int64(binary.BigEndian.Uint64(h[:8])) & 0x7FFFFFFFFFFFFFFF
					return "-" + strconv.FormatInt(n, 10)
				}
			}
		}
	}
	return generateSessionID()
}
