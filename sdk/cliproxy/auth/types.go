package auth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/proxyutil"
)

// TokenStorage persists provider-owned authentication data.
type TokenStorage interface {
	SaveTokenToFile(authFilePath string) error
}

// PersistenceTokenStorage 为 Manager 保存已发布凭据提供独立 Storage 副本
// 副本需独立持有 setter 和 saver 会修改的私有状态；直接保存独占对象时可沿用 TokenStorage
type PersistenceTokenStorage interface {
	TokenStorage
	CloneForPersistence() TokenStorage
}

// RefreshCommitGuard publishes a refreshed credential against its provider owner.
type RefreshCommitGuard interface {
	CommitRefresh(func() bool) bool
}

// PostAuthHook defines a function that is called after an Auth record is created
// but before it is persisted to storage. This allows for modification of the
// Auth record (e.g., injecting metadata) based on external context.
type PostAuthHook func(context.Context, *Auth) error

// RequestInfo holds information extracted from the HTTP request.
// It is injected into the context passed to PostAuthHook.
type RequestInfo struct {
	Query   url.Values
	Headers http.Header
}

type requestInfoKey struct{}

// WithRequestInfo returns a new context with the given RequestInfo attached.
func WithRequestInfo(ctx context.Context, info *RequestInfo) context.Context {
	return context.WithValue(ctx, requestInfoKey{}, info)
}

// GetRequestInfo retrieves the RequestInfo from the context, if present.
// noinspection GoUnusedExportedFunction — public SDK API.
func GetRequestInfo(ctx context.Context) *RequestInfo {
	if val, ok := ctx.Value(requestInfoKey{}).(*RequestInfo); ok {
		return val
	}
	return nil
}

func (a *Auth) allowsRelayOwner(identity string) bool {
	return a != nil && (a.RelayOwner == "" || a.RelayOwner == identity)
}

// Auth encapsulates the runtime state and metadata associated with a single credential.
type Auth struct {
	// ID uniquely identifies the auth record across restarts.
	ID string `json:"id"`
	// Index is a stable runtime identifier derived from auth metadata (not persisted).
	Index string `json:"-"`
	// Provider is the upstream provider key (e.g. "gemini", "claude").
	Provider string `json:"provider"`
	// Prefix optionally namespaces models for routing (e.g., "teamA/gemini-3-pro-preview").
	Prefix string `json:"prefix,omitempty"`
	// FileName stores the relative or absolute path of the backing auth file.
	FileName string `json:"-"`
	// Storage holds the token persistence implementation used during login flows.
	Storage TokenStorage `json:"-"`
	// Label is an optional human-readable label for logging.
	Label string `json:"label,omitempty"`
	// Status is the lifecycle status managed by the AuthManager.
	Status Status `json:"status"`
	// StatusMessage holds a short description for the current status.
	StatusMessage string `json:"status_message,omitempty"`
	// Disabled indicates the auth is intentionally disabled by operator.
	Disabled bool `json:"disabled"`
	// Unavailable flags transient provider unavailability (e.g. quota exceeded).
	Unavailable bool `json:"unavailable"`
	// ProxyURL overrides the global proxy setting for this auth if provided.
	ProxyURL string `json:"proxy_url,omitempty"`
	// ProxyConnectionPool is set only for synthesized API keys with explicit pool settings.
	ProxyConnectionPool *config.ProxyConnectionPoolConfig `json:"-"`
	// Attributes stores provider specific metadata needed by executors (immutable configuration).
	Attributes map[string]string `json:"attributes,omitempty"`
	// Metadata stores runtime mutable provider state (e.g. tokens, cookies).
	Metadata map[string]any `json:"metadata,omitempty"`
	// Quota captures recent quota information for load balancers.
	Quota QuotaState `json:"quota"`
	// LastError stores the last failure encountered while executing or refreshing.
	LastError *Error `json:"last_error,omitempty"`
	// CreatedAt is the creation timestamp in UTC.
	CreatedAt time.Time `json:"created_at"`
	// UpdatedAt is the last modification timestamp in UTC.
	UpdatedAt time.Time `json:"updated_at"`
	// LastRefreshedAt records the last successful refresh time in UTC.
	LastRefreshedAt time.Time `json:"last_refreshed_at"`
	// RefreshFailures counts consecutive invalid-grant refresh failures in memory.
	RefreshFailures int `json:"-"`
	// NextRefreshAfter is the earliest time a refresh should retrigger.
	NextRefreshAfter time.Time `json:"next_refresh_after"`
	// NextRetryAfter is the earliest time a retry should retrigger.
	NextRetryAfter time.Time `json:"next_retry_after"`
	// ModelStates tracks per-model runtime availability data.
	ModelStates map[string]*ModelState `json:"model_states,omitempty"`
	// StateGeneration orders credential-scoped runtime state changes.
	StateGeneration uint64 `json:"state_generation,omitempty"`
	// StateEffectScope identifies the source scope of the credential-level state.
	StateEffectScope cliproxyexecutor.StateEffectScope `json:"state_effect_scope,omitempty"`
	// StateEffectKey identifies the provider or group associated with the state.
	StateEffectKey string `json:"state_effect_key,omitempty"`
	// ResetAuthority defines the weakest action allowed to clear an authoritative state.
	ResetAuthority StateResetAuthority `json:"reset_authority,omitempty"`

	// Runtime carries non-serializable data used during execution (in-memory only).
	Runtime any `json:"-"`
	// RelayOwner scopes a WebSocket relay credential to its authenticated client.
	RelayOwner string `json:"-"`
	// Generation identifies the manager-published credential version used by a request.
	Generation uint64 `json:"-"`
	// RefreshCommit guards provider-owned refresh publication against owner replacement.
	RefreshCommit RefreshCommitGuard `json:"-"`
	// RefreshPersistence carries a persistent owner update for runtime-only virtual credentials.
	RefreshPersistence *Auth `json:"-"`

	executorKey string
	Success     int64 `json:"-"`
	Failed      int64 `json:"-"`

	recentRequests             recentRequestRing
	indexAssigned              bool
	credentialGeneration       uint64
	registrationGeneration     uint64
	homeRuntimeOwner           *HomeDispatchSelection
	quotaUpdateBase            *QuotaState
	creditsHintManager         *Manager
	creditsHintRemovalEpoch    uint64
	creditsHintGeneration      uint64
	creditsRetryAfter          time.Time
	rejectedAccessTokenSHA256  string
	rejectedRefreshTokenSHA256 string
	refreshError               *Error
	oauthRefreshOrigin         string
	oauthRefreshGrant          string
	refreshTokenExpired        bool
	quotaPersistedRevision     string
	quotaPersistedSHA256       string
}

var authSnapshotMu sync.Mutex

const (
	AttributeAuthIndexSeed   = "auth_index_seed"
	AttributePluginVirtual   = "plugin_virtual"
	AttributeVirtualSource   = "virtual_source"
	pluginVirtualAttrEnabled = "true"
)

// MarkPluginVirtualAuth marks an auth expanded from a plugin-owned source file.
func MarkPluginVirtualAuth(auth *Auth, sourcePath string, ordinal int) {
	if auth == nil {
		return
	}
	if auth.Attributes == nil {
		auth.Attributes = make(map[string]string)
	}
	auth.Attributes[AttributePluginVirtual] = pluginVirtualAttrEnabled
	sourcePath = strings.TrimSpace(sourcePath)
	if sourcePath != "" {
		auth.Attributes[AttributeVirtualSource] = sourcePath
	}
	seedID := strings.TrimSpace(auth.ID)
	if seedID == "" {
		seedID = strings.TrimSpace(auth.FileName)
	}
	if seedID == "" {
		seedID = strconv.Itoa(ordinal)
	}
	auth.Attributes[AttributeAuthIndexSeed] = strings.Join(
		[]string{
			strings.ToLower(strings.TrimSpace(auth.Provider)),
			sourcePath,
			seedID,
			strconv.Itoa(ordinal),
		}, "|",
	)
}

// IsPluginVirtualAuth reports whether an auth was expanded from a plugin-owned source file.
func IsPluginVirtualAuth(auth *Auth) bool {
	if auth == nil || len(auth.Attributes) == 0 {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(auth.Attributes[AttributePluginVirtual]), pluginVirtualAttrEnabled)
}

const (
	recentRequestBucketSeconds int64 = 10 * 60
	recentRequestBucketCount         = 24
)

type recentRequestBucket struct {
	bucketID int64
	success  int64
	failed   int64
}

type recentRequestRing struct {
	buckets        [recentRequestBucketCount]recentRequestBucket
	cachedBucketID int64
	cachedSnapshot []RecentRequestBucket
}

type RecentRequestBucket struct {
	Time        string `json:"time"`
	StartTimeMS int64  `json:"start_time_ms"`
	EndTimeMS   int64  `json:"end_time_ms"`
	Success     int64  `json:"success"`
	Failed      int64  `json:"failed"`
}

// StateResetAuthority defines which action may clear an authoritative runtime state.
//
//goland:noinspection GoUnnecessarilyExportedIdentifiers
type StateResetAuthority string

//goland:noinspection GoUnnecessarilyExportedIdentifiers
const (
	StateResetAuthoritySuccess  StateResetAuthority = "same_generation_success"
	StateResetAuthorityReset    StateResetAuthority = "reset"
	StateResetAuthorityOperator StateResetAuthority = "operator"
)

// QuotaState contains limiter tracking data for a credential.
type QuotaState struct {
	// Exceeded indicates the credential recently hit a quota error.
	Exceeded bool `json:"exceeded"`
	// Reason provides an optional provider-specific human-readable description.
	Reason string `json:"reason,omitempty"`
	// Family identifies models sharing the same quota state.
	Family string `json:"family,omitempty"`
	// NextRecoverAt is when the credential may become available again.
	NextRecoverAt time.Time `json:"next_recover_at"`
	// BackoffLevel stores the progressive cooldown exponent used for rate limits.
	BackoffLevel int `json:"backoff_level,omitempty"`
	// ObservedAt records when the current passive quota snapshot was observed.
	ObservedAt time.Time `json:"observed_at"`
	// Signals stores a bounded snapshot from one upstream response.
	Signals map[string]string `json:"signals,omitempty"`
	// Generation orders quota-family state changes.
	Generation uint64 `json:"generation,omitempty"`
	// ResetAuthority defines the weakest action allowed to clear the quota state.
	ResetAuthority StateResetAuthority `json:"reset_authority,omitempty"`
}

// Clone returns an independent quota state copy.
//
//goland:noinspection GoMixedReceiverTypes,GoUnnecessarilyExportedIdentifiers
func (q QuotaState) Clone() QuotaState {
	copyQuota := q
	if q.Signals != nil {
		copyQuota.Signals = make(map[string]string, len(q.Signals))
		maps.Copy(copyQuota.Signals, q.Signals)
	}
	return copyQuota
}

// ModelState captures the execution state for a specific model under an auth entry.
type ModelState struct {
	// Status reflects the lifecycle status for this model.
	Status Status `json:"status"`
	// StatusMessage provides an optional short description of the status.
	StatusMessage string `json:"status_message,omitempty"`
	// Unavailable mirrors whether the model is temporarily blocked for retries.
	Unavailable bool `json:"unavailable"`
	// NextRetryAfter defines the per-model retry time.
	NextRetryAfter time.Time `json:"next_retry_after"`
	// LastError records the latest error observed for this model.
	LastError *Error `json:"last_error,omitempty"`
	// Quota retains quota information if this model hit rate limits.
	Quota QuotaState `json:"quota"`
	// EffectScope identifies whether this state belongs to one model or a quota family.
	EffectScope cliproxyexecutor.StateEffectScope `json:"effect_scope,omitempty"`
	// EffectKey identifies the exact model or quota family represented by this state.
	EffectKey string `json:"effect_key,omitempty"`
	// ResetAuthority defines the weakest action allowed to clear an authoritative state.
	ResetAuthority StateResetAuthority `json:"reset_authority,omitempty"`
	// Generation orders model runtime state changes.
	Generation uint64 `json:"generation,omitempty"`
	// UpdatedAt tracks the last update timestamp for this model state.
	UpdatedAt time.Time `json:"updated_at"`
	// QuotaEpoch invalidates in-flight results from before the latest quota barrier.
	QuotaEpoch uint64 `json:"-"`
}

func recentRequestBucketID(now time.Time) int64 {
	if now.IsZero() {
		return 0
	}
	return now.Unix() / recentRequestBucketSeconds
}

func recentRequestBucketIndex(bucketID int64) int {
	mod := bucketID % int64(recentRequestBucketCount)
	if mod < 0 {
		mod += int64(recentRequestBucketCount)
	}
	return int(mod)
}

func recentRequestBucketRange(bucketID int64) (time.Time, time.Time) {
	start := time.Unix(bucketID*recentRequestBucketSeconds, 0)
	return start, start.Add(time.Duration(recentRequestBucketSeconds) * time.Second)
}

func formatRecentRequestBucketLabel(bucketID int64) string {
	start, end := recentRequestBucketRange(bucketID)
	return start.In(time.Local).Format("15:04") + "-" + end.In(time.Local).Format("15:04")
}

func (a *Auth) recordRecentRequest(now time.Time, success bool) {
	if a == nil {
		return
	}
	authSnapshotMu.Lock()
	defer authSnapshotMu.Unlock()
	bucketID := recentRequestBucketID(now)
	idx := recentRequestBucketIndex(bucketID)
	bucket := &a.recentRequests.buckets[idx]
	if bucket.bucketID != bucketID {
		bucket.bucketID = bucketID
		bucket.success = 0
		bucket.failed = 0
	}
	a.recentRequests.cachedBucketID = 0
	a.recentRequests.cachedSnapshot = nil
	if success {
		bucket.success++
		return
	}
	bucket.failed++
}

func (a *Auth) RecentRequestsSnapshot(now time.Time) []RecentRequestBucket {
	out := make([]RecentRequestBucket, 0, recentRequestBucketCount)
	if a == nil {
		return out
	}

	authSnapshotMu.Lock()
	defer authSnapshotMu.Unlock()
	currentBucketID := recentRequestBucketID(now)
	if a.recentRequests.cachedBucketID == currentBucketID &&
		len(a.recentRequests.cachedSnapshot) == recentRequestBucketCount {
		return append(out, a.recentRequests.cachedSnapshot...)
	}
	for i := recentRequestBucketCount - 1; i >= 0; i-- {
		bucketID := currentBucketID - int64(i)
		idx := recentRequestBucketIndex(bucketID)
		bucket := a.recentRequests.buckets[idx]
		start, end := recentRequestBucketRange(bucketID)
		entry := RecentRequestBucket{
			Time:        formatRecentRequestBucketLabel(bucketID),
			StartTimeMS: start.UnixMilli(),
			EndTimeMS:   end.UnixMilli(),
		}
		if bucket.bucketID == bucketID {
			entry.Success = bucket.success
			entry.Failed = bucket.failed
		}
		out = append(out, entry)
	}
	a.recentRequests.cachedBucketID = currentBucketID
	a.recentRequests.cachedSnapshot = append(a.recentRequests.cachedSnapshot[:0], out...)
	return out
}

// Clone shallow copies the Auth structure, duplicating maps to avoid accidental mutation.
func (a *Auth) Clone() *Auth {
	if a == nil {
		return nil
	}
	authSnapshotMu.Lock()
	copyAuth := *a
	copyAuth.recentRequests.cachedBucketID = 0
	copyAuth.recentRequests.cachedSnapshot = nil
	authSnapshotMu.Unlock()
	copyAuth.Quota = a.Quota.Clone()
	copyAuth.LastError = cloneError(a.LastError)
	copyAuth.refreshError = cloneError(a.refreshError)
	copyAuth.ProxyConnectionPool = a.ProxyConnectionPool.Clone()
	if a.quotaUpdateBase != nil {
		base := a.quotaUpdateBase.Clone()
		copyAuth.quotaUpdateBase = &base
	}
	if a.Attributes != nil {
		copyAuth.Attributes = make(map[string]string, len(a.Attributes))
		maps.Copy(copyAuth.Attributes, a.Attributes)
	}
	if a.Metadata != nil {
		copyAuth.Metadata = make(map[string]any, len(a.Metadata))
		maps.Copy(copyAuth.Metadata, a.Metadata)
	}
	if a.ModelStates != nil {
		copyAuth.ModelStates = make(map[string]*ModelState, len(a.ModelStates))
		for key, state := range a.ModelStates {
			copyAuth.ModelStates[key] = state.Clone()
		}
	}
	copyAuth.Runtime = a.Runtime
	if a.RefreshPersistence != nil {
		copyAuth.RefreshPersistence = a.RefreshPersistence.Clone()
	}
	return &copyAuth
}

func (a *Auth) hasRejectedAccessToken() bool {
	return a != nil && a.rejectedAccessTokenSHA256 != "" && a.rejectedAccessTokenSHA256 == AccessTokenSHA256(a)
}

func stableAuthIndex(seed string) string {
	seed = strings.TrimSpace(seed)
	if seed == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(seed))
	return hex.EncodeToString(sum[:8])
}

func (a *Auth) indexSeed() string {
	if a == nil {
		return ""
	}
	if a.Attributes != nil {
		if seed := strings.TrimSpace(a.Attributes[AttributeAuthIndexSeed]); seed != "" {
			return AttributeAuthIndexSeed + ":" + seed
		}
	}

	provider := strings.ToLower(strings.TrimSpace(a.Provider))
	compatName := ""
	baseURL := ""
	apiKey := ""
	filePath := ""
	source := ""
	if a.Attributes != nil {
		compatName = strings.TrimSpace(a.Attributes["compat_name"])
		baseURL = strings.TrimSpace(a.Attributes["base_url"])
		apiKey = strings.TrimSpace(a.Attributes["api_key"])
		filePath = strings.TrimSpace(a.Attributes["path"])
		source = strings.TrimSpace(a.Attributes["source"])
		if filePath == "" {
			filePath = source
		}
	}

	if filePath == "" {
		filePath = strings.TrimSpace(a.FileName)
	}
	if filePath == "" {
		filePath = strings.TrimSpace(a.ID)
	}

	if filePath != "" && strings.HasSuffix(strings.ToLower(filePath), ".json") {
		abs, errAbs := filepath.Abs(filePath)
		if errAbs == nil && strings.TrimSpace(abs) != "" {
			filePath = abs
		}
		filePath = filepath.Clean(filePath)

		authType := ""
		if a.Metadata != nil {
			if rawType, ok := a.Metadata["type"].(string); ok {
				authType = strings.TrimSpace(rawType)
			}
		}
		if authType == "" {
			authType = strings.TrimSpace(provider)
		}
		authType = strings.ToLower(strings.TrimSpace(authType))
		if authType != "" {
			return authType + ":" + filePath
		}
	}

	apiPrefix := ""
	if apiKey != "" {
		switch {
		case compatName != "" || strings.EqualFold(provider, "openai-compatibility"):
			apiPrefix = "openai-compatibility"
		case strings.EqualFold(provider, "gemini"):
			apiPrefix = "gemini-api-key"
		case strings.EqualFold(provider, "codex"):
			apiPrefix = "codex-api-key"
		case strings.EqualFold(provider, "xai"):
			apiPrefix = "xai-api-key"
		case strings.EqualFold(provider, "meta"):
			apiPrefix = "meta-api-key"
		case strings.EqualFold(provider, "claude"):
			apiPrefix = "claude-api-key"
		}
	}
	if apiPrefix != "" {
		parts := []string{apiPrefix, strings.TrimSpace(baseURL), strings.TrimSpace(apiKey)}
		if source != "" && (apiPrefix != "meta-api-key" || a.ProxyConnectionPool != nil) {
			parts = append(parts, source)
		}
		return strings.Join(parts, "\x00")
	}

	if id := strings.TrimSpace(a.ID); id != "" {
		return "id:" + id
	}

	return ""
}

// EnsureIndex returns a stable index derived from the auth file name or credential identity.
func (a *Auth) EnsureIndex() string {
	if a == nil {
		return ""
	}
	authSnapshotMu.Lock()
	defer authSnapshotMu.Unlock()
	if strings.TrimSpace(a.Index) != "" {
		a.indexAssigned = true
		return a.Index
	}

	seed := a.indexSeed()
	if seed == "" {
		return ""
	}

	idx := stableAuthIndex(seed)
	a.Index = idx
	a.indexAssigned = true
	return idx
}

// MatchesIndex 匹配当前索引和旧 API key 引用，保持凭证身份不变
func (a *Auth) MatchesIndex(index string) bool {
	index = strings.TrimSpace(index)
	if a == nil || index == "" {
		return false
	}
	authSnapshotMu.Lock()
	current := strings.TrimSpace(a.Index)
	if current == index {
		authSnapshotMu.Unlock()
		return true
	}
	seed := a.indexSeed()
	authSnapshotMu.Unlock()
	derived := stableAuthIndex(seed)
	if current == "" && derived == index {
		return true
	}
	if current != "" && current != derived {
		return false
	}
	prefix, _, hasTuple := strings.Cut(seed, "\x00")
	if !hasTuple {
		return false
	}
	switch prefix {
	case "gemini-api-key", "claude-api-key", "codex-api-key", "openai-compatibility":
		legacySeed := prefix + ":" + strings.TrimSpace(a.Attributes["base_url"]) + "+" +
			strings.TrimSpace(a.Attributes["api_key"])
		return stableAuthIndex(legacySeed) == index
	default:
		return false
	}
}

// AssignIndex stores an externally assigned stable auth index.
func (a *Auth) AssignIndex(index string) string {
	if a == nil {
		return ""
	}
	index = strings.TrimSpace(index)
	if index == "" {
		return a.EnsureIndex()
	}
	authSnapshotMu.Lock()
	defer authSnapshotMu.Unlock()
	a.Index = index
	a.indexAssigned = true
	return index
}

// Clone duplicates a model state including nested error details.
//
//goland:noinspection GoUnnecessarilyExportedIdentifiers
func (m *ModelState) Clone() *ModelState {
	if m == nil {
		return nil
	}
	copyState := *m
	copyState.Quota = m.Quota.Clone()
	copyState.LastError = cloneError(m.LastError)
	return &copyState
}

//goland:noinspection GoUnnecessarilyExportedIdentifiers
func (a *Auth) ProxyInfo() string {
	if a == nil {
		return ""
	}
	proxyStr := strings.TrimSpace(a.ProxyURL)
	if proxyStr == "" {
		return ""
	}
	if idx := strings.Index(proxyStr, "://"); idx > 0 {
		return "via " + proxyStr[:idx] + " proxy"
	}
	return "via proxy"
}

// DisableCoolingOverride returns the auth-file scoped disable_cooling override when present.
// The value is read from metadata key "disable_cooling" (or legacy "disable-cooling").
func (a *Auth) DisableCoolingOverride() (bool, bool) {
	if a == nil || a.Metadata == nil {
		return false, false
	}
	if val, ok := a.Metadata["disable_cooling"]; ok {
		if parsed, okParse := parseBoolAny(val); okParse {
			return parsed, true
		}
	}
	if val, ok := a.Metadata["disable-cooling"]; ok {
		if parsed, okParse := parseBoolAny(val); okParse {
			return parsed, true
		}
	}
	return false, false
}

// ToolPrefixDisabled returns whether the proxy_ tool name prefix should be
// skipped for this auth. When true, tool names are sent to Anthropic unchanged.
// The value is read from metadata key "tool_prefix_disabled" (or "tool-prefix-disabled").
//
//goland:noinspection GoUnnecessarilyExportedIdentifiers
func (a *Auth) ToolPrefixDisabled() bool {
	if a == nil || a.Metadata == nil {
		return false
	}
	for _, key := range []string{"tool_prefix_disabled", "tool-prefix-disabled"} {
		if val, ok := a.Metadata[key]; ok {
			if parsed, okParse := parseBoolAny(val); okParse {
				return parsed
			}
		}
	}
	return false
}

// RequestRetryOverride returns the auth-file scoped request_retry override when present.
// The value is read from metadata key "request_retry" (or legacy "request-retry").
// 负值继承上级配置，零禁用额外重试
func (a *Auth) RequestRetryOverride() (int, bool) {
	if a == nil || a.Metadata == nil {
		return 0, false
	}
	if val, ok := a.Metadata["request_retry"]; ok {
		if parsed, okParse := parseIntAny(val); okParse {
			if parsed < 0 {
				return 0, false
			}
			return parsed, true
		}
	}
	if val, ok := a.Metadata["request-retry"]; ok {
		if parsed, okParse := parseIntAny(val); okParse {
			if parsed < 0 {
				return 0, false
			}
			return parsed, true
		}
	}
	return 0, false
}

func parseBoolAny(val any) (bool, bool) {
	switch typed := val.(type) {
	case bool:
		return typed, true
	case string:
		trimmed := strings.TrimSpace(typed)
		if trimmed == "" {
			return false, false
		}
		parsed, err := strconv.ParseBool(trimmed)
		if err != nil {
			return false, false
		}
		return parsed, true
	case float64:
		return typed != 0, true
	case json.Number:
		parsed, err := typed.Int64()
		if err != nil {
			return false, false
		}
		return parsed != 0, true
	default:
		return false, false
	}
}

func parseIntAny(val any) (int, bool) {
	switch typed := val.(type) {
	case int:
		return typed, true
	case int32:
		return int(typed), true
	case int64:
		return int(typed), true
	case float64:
		return int(typed), true
	case json.Number:
		parsed, err := typed.Int64()
		if err != nil {
			return 0, false
		}
		return int(parsed), true
	case string:
		trimmed := strings.TrimSpace(typed)
		if trimmed == "" {
			return 0, false
		}
		parsed, err := strconv.Atoi(trimmed)
		if err != nil {
			return 0, false
		}
		return parsed, true
	default:
		return 0, false
	}
}

func ExtractCustomHeadersFromMetadata(metadata map[string]any) map[string]string {
	if len(metadata) == 0 {
		return nil
	}
	raw, ok := metadata["headers"]
	if !ok || raw == nil {
		return nil
	}

	out := make(map[string]string)
	switch headers := raw.(type) {
	case map[string]string:
		for key, value := range headers {
			name := strings.TrimSpace(key)
			if name == "" {
				continue
			}
			val := strings.TrimSpace(value)
			if val == "" {
				continue
			}
			out[name] = val
		}
	case map[string]any:
		for key, value := range headers {
			name := strings.TrimSpace(key)
			if name == "" {
				continue
			}
			rawVal, ok := value.(string)
			if !ok {
				continue
			}
			val := strings.TrimSpace(rawVal)
			if val == "" {
				continue
			}
			out[name] = val
		}
	default:
		return nil
	}

	if len(out) == 0 {
		return nil
	}
	return out
}

func ValidateCustomHeaders(headers map[string]string) error {
	for name, value := range headers {
		trimmedName := strings.TrimSpace(name)
		if trimmedName == "" || strings.TrimSpace(value) == "" {
			continue
		}
		if proxyutil.IsRestrictedCustomHeader(trimmedName) {
			return fmt.Errorf("custom header %q is restricted", trimmedName)
		}
	}
	return nil
}

func ApplyCustomHeadersFromMetadata(auth *Auth) error {
	if auth == nil || len(auth.Metadata) == 0 {
		return nil
	}
	headers := ExtractCustomHeadersFromMetadata(auth.Metadata)
	if len(headers) == 0 {
		return nil
	}
	if err := ValidateCustomHeaders(headers); err != nil {
		return err
	}
	if auth.Attributes == nil {
		auth.Attributes = make(map[string]string)
	}
	for name, value := range headers {
		auth.Attributes["header:"+name] = value
	}
	return nil
}

func (a *Auth) AccountInfo() (string, string) {
	if a == nil {
		return "", ""
	}
	kind := a.AuthKind()
	if kind == AuthKindAPIKey {
		key := authAttribute(a, AttributeAPIKey)
		if key == "" {
			key = authMetadataString(a, AttributeAPIKey)
		}
		return "api_key", key
	}
	// For Gemini CLI, include project ID in the OAuth account info if present.
	if strings.ToLower(a.Provider) == "gemini-cli" {
		if a.Metadata != nil {
			email, _ := a.Metadata["email"].(string)
			email = strings.TrimSpace(email)
			if email != "" {
				if p, ok := a.Metadata["project_id"].(string); ok {
					p = strings.TrimSpace(p)
					if p != "" {
						return "oauth", email + " (" + p + ")"
					}
				}
				return "oauth", email
			}
		}
	}

	// For iFlow provider, prioritize OAuth type if email is present
	if strings.ToLower(a.Provider) == "iflow" {
		if a.Metadata != nil {
			if email, ok := a.Metadata["email"].(string); ok {
				email = strings.TrimSpace(email)
				if email != "" {
					return "oauth", email
				}
			}
		}
	}

	// Check metadata for email first (OAuth-style auth)
	if a.Metadata != nil {
		if v, ok := a.Metadata["email"].(string); ok {
			email := strings.TrimSpace(v)
			if email != "" {
				return "oauth", email
			}
		}
	}
	if kind == AuthKindOAuth {
		return "oauth", ""
	}
	return "", ""
}

// ExpirationTime attempts to extract the credential expiration timestamp from metadata.
// A valid access-token JWT exp claim takes precedence over legacy metadata fields.
func (a *Auth) ExpirationTime() (time.Time, bool) {
	if a == nil {
		return time.Time{}, false
	}
	if token := authAccessToken(a); token != "" {
		if expiresAt, ok := parseJWTExp(token); ok {
			return expiresAt, true
		}
	}
	if expiresAt, ok := expirationFromMap(a.Metadata); ok {
		return expiresAt, true
	}
	return time.Time{}, false
}

// AccessTokenExpirationTime returns the expiration time for access_token.
// JWT exp is authoritative when present; legacy metadata is used otherwise.
func (a *Auth) AccessTokenExpirationTime() (time.Time, bool) {
	if a == nil || authAccessToken(a) == "" {
		return time.Time{}, false
	}
	if expiresAt, ok := parseJWTExp(authAccessToken(a)); ok {
		return expiresAt, true
	}
	if expiresAt, ok := expirationFromMap(a.Metadata); ok {
		return expiresAt, true
	}
	return time.Time{}, false
}

// HasValidAccessToken reports whether a non-empty access token remains usable.
//
//goland:noinspection GoUnnecessarilyExportedIdentifiers
func (a *Auth) HasValidAccessToken(now time.Time) bool {
	if a == nil || authAccessToken(a) == "" {
		return false
	}
	if expiresAt, ok := a.AccessTokenExpirationTime(); ok {
		return expiresAt.After(now)
	}
	return true
}

var (
	refreshLeadMu        sync.RWMutex
	refreshLeadFactories = make(map[string]func() *time.Duration)
)

func RegisterRefreshLeadProvider(provider string, factory func() *time.Duration) {
	provider = strings.ToLower(strings.TrimSpace(provider))
	if provider == "" || factory == nil {
		return
	}
	refreshLeadMu.Lock()
	refreshLeadFactories[provider] = factory
	refreshLeadMu.Unlock()
}

var expireKeys = [...]string{"expired", "expire", "expires_at", "expiresAt", "expiry", "expires"}

func parseJWTExp(token string) (time.Time, bool) {
	token = strings.TrimSpace(token)
	parts := strings.Split(token, ".")
	if token == "" || len(parts) != 3 {
		return time.Time{}, false
	}
	payloadSegment := parts[1]
	var (
		payload []byte
		err     error
	)
	switch len(payloadSegment) % 4 {
	case 2:
		payload, err = base64.URLEncoding.DecodeString(payloadSegment + "==")
	case 3:
		payload, err = base64.URLEncoding.DecodeString(payloadSegment + "=")
	default:
		payload, err = base64.URLEncoding.DecodeString(payloadSegment)
	}
	if err != nil {
		payload, err = base64.RawURLEncoding.DecodeString(payloadSegment)
		if err != nil {
			return time.Time{}, false
		}
	}
	var claims struct {
		ExpiresAt any `json:"exp"`
	}
	if err = json.Unmarshal(payload, &claims); err != nil || claims.ExpiresAt == nil {
		return time.Time{}, false
	}
	expiresAt, ok := parseTimeValue(claims.ExpiresAt)
	return expiresAt, ok && !expiresAt.IsZero()
}

func expirationFromMap(meta map[string]any) (time.Time, bool) {
	if meta == nil {
		return time.Time{}, false
	}
	for _, key := range expireKeys {
		if v, ok := meta[key]; ok {
			if ts, ok1 := parseTimeValue(v); ok1 {
				return ts, true
			}
		}
	}
	if expiresIn, ok := parseRelativeExpirySeconds(meta); ok {
		if issuedAt, okIssued := parseRelativeExpiryTimestamp(meta); okIssued {
			return issuedAt.Add(time.Duration(expiresIn) * time.Second), true
		}
	}
	for _, nestedKey := range []string{"token", "Token"} {
		if nested, ok := meta[nestedKey]; ok {
			switch val := nested.(type) {
			case map[string]any:
				if ts, ok1 := expirationFromMap(val); ok1 {
					return ts, true
				}
			case map[string]string:
				temp := make(map[string]any, len(val))
				for k, v := range val {
					temp[k] = v
				}
				if ts, ok1 := expirationFromMap(temp); ok1 {
					return ts, true
				}
			}
		}
	}
	return time.Time{}, false
}

func parseRelativeExpirySeconds(meta map[string]any) (int, bool) {
	for _, key := range []string{"expires_in", "expiresIn"} {
		if seconds, ok := parseIntAny(meta[key]); ok && seconds > 0 {
			return seconds, true
		}
	}
	return 0, false
}

func parseRelativeExpiryTimestamp(meta map[string]any) (time.Time, bool) {
	for _, key := range []string{"timestamp", "issued_at", "issuedAt"} {
		if issuedAt, ok := parseTimeValue(meta[key]); ok && !issuedAt.IsZero() {
			return issuedAt, true
		}
	}
	return time.Time{}, false
}

func ProviderRefreshLead(provider string, runtime any) *time.Duration {
	provider = strings.ToLower(strings.TrimSpace(provider))
	if runtime != nil {
		if eval, ok := runtime.(interface{ RefreshLead() *time.Duration }); ok {
			if lead := eval.RefreshLead(); lead != nil && *lead > 0 {
				return lead
			}
		}
	}
	refreshLeadMu.RLock()
	factory := refreshLeadFactories[provider]
	refreshLeadMu.RUnlock()
	if factory == nil {
		return nil
	}
	if lead := factory(); lead != nil && *lead > 0 {
		return lead
	}
	return nil
}

func parseTimeValue(v any) (time.Time, bool) {
	switch value := v.(type) {
	case string:
		s := strings.TrimSpace(value)
		if s == "" {
			return time.Time{}, false
		}
		layouts := []string{
			time.RFC3339,
			time.RFC3339Nano,
			"2006-01-02 15:04:05",
			"2006-01-02 15:04",
			"2006-01-02T15:04:05Z07:00",
		}
		for _, layout := range layouts {
			if ts, err := time.Parse(layout, s); err == nil {
				return ts, true
			}
		}
		if unix, err := strconv.ParseInt(s, 10, 64); err == nil {
			return normaliseUnix(unix), true
		}
	case float64:
		return normaliseUnix(int64(value)), true
	case int:
		return normaliseUnix(int64(value)), true
	case int32:
		return normaliseUnix(int64(value)), true
	case int64:
		return normaliseUnix(value), true
	case json.Number:
		if i, err := value.Int64(); err == nil {
			return normaliseUnix(i), true
		}
		if f, err := value.Float64(); err == nil {
			return normaliseUnix(int64(f)), true
		}
	}
	return time.Time{}, false
}

func normaliseUnix(raw int64) time.Time {
	if raw <= 0 {
		return time.Time{}
	}
	// Heuristic: treat values with millisecond precision (>1e12) accordingly.
	if raw > 1_000_000_000_000 {
		return time.UnixMilli(raw)
	}
	return time.Unix(raw, 0)
}
