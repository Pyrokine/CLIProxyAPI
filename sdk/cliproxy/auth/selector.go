package auth

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"math/rand/v2"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/credentialweight"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/thinking"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	cliproxysession "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/session"
	"github.com/tidwall/gjson"
)

// RoundRobinSelector provides a simple provider scoped round-robin selection strategy.
type RoundRobinSelector struct {
	mu      sync.Mutex
	cursors map[string]string
	maxKeys int
}

// WeightedRoundRobinSelector provides smooth weighted round-robin selection.
type WeightedRoundRobinSelector struct {
	mu      sync.Mutex
	states  map[string]*smoothWeightedState
	maxKeys int
}

// QuotaAwareSelector enables quota-aware scheduling in Manager.
// Direct selector use preserves weighted round-robin semantics because it has no quota owner.
type QuotaAwareSelector struct {
	fallback WeightedRoundRobinSelector
}

type smoothWeightedState struct {
	current     map[string]int64
	weights     map[string]int64
	generations map[string]uint64
	pending     map[string]int64
	lastPicked  string
	peak        int
	revision    uint64
	sequence    uint64
	committed   uint64
}

// FillFirstSelector selects the first available credential (deterministic ordering).
// This "burns" one account before moving to the next, which can help stagger
// rolling-window subscription caps (e.g. chat message limits).
type FillFirstSelector struct{}

// StoppableSelector releases resources held by a selector.
//
//goland:noinspection GoUnnecessarilyExportedIdentifiers
type StoppableSelector interface {
	Stop()
}

const (
	affinityRebindAny uint32 = iota
	affinityRebindQuota
	affinityRebindNever
)

const affinityAttemptMetadataKey = "internal_session_affinity_attempt"

type affinityAttempt struct {
	selector *SessionAffinitySelector
	boundID  string
	mode     uint32
	held     bool
}

func affinityStopsRedispatch(opts cliproxyexecutor.Options, result Result) bool {
	attempt, _ := opts.Metadata[affinityAttemptMetadataKey].(affinityAttempt)
	return attempt.mode == affinityRebindNever && attempt.boundID != "" && attempt.boundID == result.AuthID &&
		!affinityTerminalFailure(result.Error, result.Disposition)
}

// SessionAffinityConfig configures session-sticky routing.
type SessionAffinityConfig struct {
	Fallback         Selector
	TTL              time.Duration
	SubagentAffinity *bool
	RebindOn         string // "any" (default), "quota", or "never"
}

// SessionAffinitySelector keeps explicit and rolling-prefix sessions on one auth.
type SessionAffinitySelector struct {
	fallback         Selector
	cache            *SessionCache
	matcher          *cliproxysession.MerklePrefixMatcher
	subagentAffinity bool
	rebindOn         atomic.Uint32
	rebindOnModels   atomic.Pointer[map[string]struct{}]
}

func NewSessionAffinitySelector(fallback Selector) *SessionAffinitySelector {
	return NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{Fallback: fallback, TTL: time.Hour})
}

func NewSessionAffinitySelectorWithConfig(cfg SessionAffinityConfig) *SessionAffinitySelector {
	if cfg.Fallback == nil {
		cfg.Fallback = &RoundRobinSelector{}
	}
	if cfg.TTL <= 0 {
		cfg.TTL = time.Hour
	}
	subagentAffinity := true
	if cfg.SubagentAffinity != nil {
		subagentAffinity = *cfg.SubagentAffinity
	}
	selector := &SessionAffinitySelector{
		fallback:         cfg.Fallback,
		cache:            NewSessionCache(cfg.TTL),
		matcher:          cliproxysession.NewMerklePrefixMatcher(cfg.TTL),
		subagentAffinity: subagentAffinity,
	}
	selector.SetRebindOn(cfg.RebindOn)
	return selector
}

// SetRebindOn updates the policy without discarding live session bindings.
func (s *SessionAffinitySelector) SetRebindOn(policy string) {
	mode := affinityRebindAny
	switch policy {
	case "quota":
		mode = affinityRebindQuota
	case "never":
		mode = affinityRebindNever
	}
	s.rebindOn.Store(mode)
}

func (s *SessionAffinitySelector) setRebindOnModels(models []string) {
	values := make(map[string]struct{}, len(models))
	for _, model := range models {
		if key := canonicalModelKey(model); key != "" {
			values[key] = struct{}{}
		}
	}
	s.rebindOnModels.Store(&values)
}

func (s *SessionAffinitySelector) rebindModeForModel(model string) uint32 {
	if values := s.rebindOnModels.Load(); values != nil {
		if _, found := (*values)[canonicalModelKey(model)]; found {
			return affinityRebindNever
		}
	}
	return s.rebindOn.Load()
}

func (s *SessionAffinitySelector) FallbackSelector() Selector {
	if s == nil {
		return nil
	}
	return s.fallback
}

// Trees 返回由调用方管理的独立会话记录，路由仍使用现有绑定
// Deprecated: 层级会话管理由 Home 提供
//
// noinspection GoDeprecation
func (s *SessionAffinitySelector) Trees() *cliproxysession.InMemorySessionTreeStore {
	return cliproxysession.NewInMemorySessionTreeStore(0, time.Hour)
}

//goland:noinspection GoUnnecessarilyExportedIdentifiers
func (s *SessionAffinitySelector) PickSticky(provider string, opts cliproxyexecutor.Options, auths []*Auth) *Auth {
	return s.pickStickyForModel(provider, "", opts, auths)
}

func (s *SessionAffinitySelector) pickStickyForModel(
	provider,
	model string,
	opts cliproxyexecutor.Options,
	auths []*Auth,
) *Auth {
	auth, _, _ := s.pickStickyForModelWithRule(provider, model, opts, auths, nil, nil, nil)
	return auth
}

func (s *SessionAffinitySelector) pickStickyForModelWithRule(
	provider,
	model string,
	opts cliproxyexecutor.Options,
	auths []*Auth,
	resolveModel func(*Auth, string) string,
	lookup func(string) (*Auth, bool),
	reserve quotaReserve,
) (*Auth, string, error) {
	if s == nil {
		return nil, "", nil
	}
	attempt := affinityAttempt{selector: s, mode: s.rebindModeForModel(model)}
	if opts.Metadata != nil {
		defer func() { opts.Metadata[affinityAttemptMetadataKey] = attempt }()
	}
	setSessionAffinityNamespaceMetadata(opts.Metadata, provider, model)
	availabilityCandidates := auths
	if selectorUsesPositiveWeights(s.fallback) {
		availabilityCandidates = positiveWeightAuths(auths, opts, model)
	}
	if resolveModel == nil && attempt.mode != affinityRebindAny {
		resolveModel = func(_ *Auth, model string) string { return model }
	}
	available := availableAffinityAuths(availabilityCandidates, provider, model, opts, resolveModel)
	if len(available) == 0 && attempt.mode == affinityRebindAny {
		return nil, "", nil
	}
	var blockedErr error
	hold := func(authID string) bool {
		if attempt.mode == affinityRebindAny {
			return false
		}
		if entry := reserve[authID]; entry.percent > 0 && attempt.mode == affinityRebindNever {
			attempt.held = true
			blockedErr = newQuotaReservedError(entry.percent, entry.snapshot.ResetAt)
			return true
		}
		candidate, tried := authByID(availabilityCandidates, authID), false
		if lookup != nil {
			candidate, tried = lookup(authID)
		}
		if candidate == nil || (selectorUsesPositiveWeights(s.fallback) && authWeight(candidate) == 0) {
			return false
		}
		target := model
		if resolveModel != nil {
			target = resolveModel(candidate, model)
		}
		err := affinityUnavailable(candidate, target, tried, attempt.mode)
		if err == nil {
			return false
		}
		attempt.held = true
		if attempt.mode == affinityRebindNever {
			blockedErr = &affinityBlockedError{error: err, authID: authID}
		}
		return true
	}

	primaryID, parentID := extractExplicitSessionIDs(opts.Headers, opts.OriginalRequest, opts.Metadata)
	if primaryID == "" {
		if auth, match := s.pickLCPAffinity(provider, model, opts, available, hold); match {
			if auth != nil {
				attempt.boundID = auth.ID
			}
			return auth, "session_affinity_lcp", blockedErr
		}
		if _, prepared := lcpFingerprintsFromMetadata(opts.Metadata); prepared {
			return nil, "", nil
		}
		primaryID, parentID = extractSessionIDs(opts.Headers, opts.OriginalRequest, opts.Metadata)
	}
	if primaryID == "" || s.cache == nil {
		return nil, "", nil
	}
	primaryID = cliproxysession.BoundSessionIdentity(primaryID)
	parentID = cliproxysession.BoundSessionIdentity(parentID)
	setCanonicalSessionMetadata(opts.Metadata, primaryID, parentID)

	isFork := metadataBool(opts.Metadata, cliproxyexecutor.IsForkMetadataKey)
	isSubagent := !isFork && isSubagentSession(primaryID, parentID)
	cacheKey, parentKey, aliasParent := affinityCacheKeys(
		provider, model, primaryID, parentID, isFork, isSubagent, opts.Metadata,
	)
	bind := func(authID string) {
		if aliasParent && parentKey != "" {
			s.cache.SetAliases(authID, cacheKey, parentKey)
			return
		}
		s.cache.Set(cacheKey, authID)
	}
	getBinding := s.cache.Get
	if attempt.mode == affinityRebindAny {
		getBinding = s.cache.GetAndRefresh
	}
	if authID, ok := getBinding(cacheKey); ok {
		if auth := authByID(available, authID); auth != nil {
			bind(authID)
			attempt.boundID = authID
			publishSessionAffinitySelection(opts, auth, provider, model, "session_affinity")
			return auth, "session_affinity", nil
		}
		if hold(authID) {
			return nil, "", blockedErr
		}
	}
	if parentKey != "" && (isFork || (isSubagent && s.subagentAffinity) || aliasParent) {
		if authID, ok := s.cache.Get(parentKey); ok {
			if auth := authByID(available, authID); auth != nil {
				bind(authID)
				attempt.boundID = authID
				rule := "session_affinity_fallback"
				if isFork {
					rule = "session_affinity_fork"
				} else if isSubagent {
					rule = "session_affinity_parent"
				}
				publishSessionAffinitySelection(opts, auth, provider, model, rule)
				return auth, rule, nil
			}
			if aliasParent && hold(authID) {
				return nil, "", blockedErr
			}
		}
	}
	return nil, "", nil
}

func (s *SessionAffinitySelector) pickLCPAffinity(
	provider,
	model string,
	opts cliproxyexecutor.Options,
	available []*Auth,
	hold ...func(string) bool,
) (*Auth, bool) {
	if s == nil || s.matcher == nil {
		return nil, false
	}
	namespace := lcpAffinityNamespace(provider, model, opts.Metadata)
	if namespace == "" {
		return nil, false
	}
	turns := cliproxysession.ExtractCanonicalTurns(opts.SourceFormat, opts.OriginalRequest)
	fingerprints, minimum, tails, envDigest := s.matcher.PrepareExt(turns)
	if len(fingerprints) == 0 || minimum <= 0 || minimum > len(fingerprints) {
		return nil, false
	}
	setLCPMetadata(opts.Metadata, fingerprints, minimum, tails, envDigest)
	match, ok := s.matcher.MatchFingerprintsWithContext(namespace, fingerprints, tails, envDigest, minimum)
	if !ok {
		return nil, false
	}
	auth := authByID(available, match.AuthID)
	if auth == nil {
		if match.AuthID != "" && !match.IsFork && len(hold) != 0 && hold[0](match.AuthID) {
			setLCPMatchMetadata(
				opts.Metadata, match.SessionID, match.ParentSessionID, match.IsFork, match.IsCompaction,
				match.AccessNumber,
			)
			return nil, true
		}
		return nil, false
	}
	if !s.matcher.TouchFingerprintsWithContext(namespace, fingerprints, tails, envDigest, minimum, match.AuthID) {
		return nil, false
	}
	if bound, boundOK := s.matcher.MatchFingerprintsWithContext(
		namespace, fingerprints, tails, envDigest, minimum,
	); boundOK {
		bound.IsFork = match.IsFork
		match = bound
	}
	setLCPMatchMetadata(
		opts.Metadata, match.SessionID, match.ParentSessionID, match.IsFork, match.IsCompaction, match.AccessNumber,
	)
	publishSessionAffinitySelection(opts, auth, provider, model, "session_affinity_lcp")
	return auth, true
}

func (s *SessionAffinitySelector) Remember(provider string, opts cliproxyexecutor.Options, auth *Auth) {
	if s == nil || auth == nil {
		return
	}
	attempt, _ := opts.Metadata[affinityAttemptMetadataKey].(affinityAttempt)
	if attempt.selector == s && attempt.held {
		return
	}
	model := sessionMetadataString(opts.Metadata, cliproxyexecutor.SessionAffinityModelMetadataKey)
	setSessionAffinityNamespaceMetadata(opts.Metadata, provider, model)
	remembered := func() {
		if attempt.selector == s {
			attempt.boundID = auth.ID
			opts.Metadata[affinityAttemptMetadataKey] = attempt
		}
	}
	primaryID, parentID := extractExplicitSessionIDs(opts.Headers, opts.OriginalRequest, opts.Metadata)
	if primaryID == "" {
		if s.rememberLCP(provider, model, opts, auth.ID) {
			remembered()
			return
		}
		primaryID, parentID = extractSessionIDs(opts.Headers, opts.OriginalRequest, opts.Metadata)
	}
	if primaryID == "" || s.cache == nil {
		return
	}
	remembered()
	primaryID = cliproxysession.BoundSessionIdentity(primaryID)
	parentID = cliproxysession.BoundSessionIdentity(parentID)
	setCanonicalSessionMetadata(opts.Metadata, primaryID, parentID)
	isFork := metadataBool(opts.Metadata, cliproxyexecutor.IsForkMetadataKey)
	isSubagent := !isFork && isSubagentSession(primaryID, parentID)
	cacheKey, parentKey, aliasParent := affinityCacheKeys(
		provider, model, primaryID, parentID, isFork, isSubagent, opts.Metadata,
	)
	if aliasParent && parentKey != "" {
		s.cache.SetAliases(auth.ID, cacheKey, parentKey)
		return
	}
	s.cache.Set(cacheKey, auth.ID)
}

func (s *SessionAffinitySelector) rememberLCP(
	provider,
	model string,
	opts cliproxyexecutor.Options,
	authID string,
) bool {
	if s.matcher == nil {
		return false
	}
	fingerprints, prepared := lcpFingerprintsFromMetadata(opts.Metadata)
	if !prepared {
		return false
	}
	minimum := metadataInt(opts.Metadata, cliproxyexecutor.LCPMinPrefixLengthMetadataKey)
	namespace := lcpAffinityNamespace(provider, model, opts.Metadata)
	if namespace == "" || minimum <= 0 || minimum > len(fingerprints) {
		return false
	}
	tails, _ := opts.Metadata[cliproxyexecutor.LCPTailFingerprintsMetadataKey].([]string)
	envDigest := sessionMetadataString(opts.Metadata, cliproxyexecutor.LCPEnvironmentDigestMetadataKey)
	result := s.matcher.BindFingerprintsWithContext(namespace, fingerprints, tails, envDigest, minimum, authID)
	if result.SessionID == "" {
		return false
	}
	setLCPMatchMetadata(
		opts.Metadata,
		result.SessionID,
		result.ParentSessionID,
		result.IsFork,
		result.IsCompaction,
		result.AccessNumber,
	)
	return true
}

// RecordResult applies expected-auth and generation guards to one completed attempt.
//
//goland:noinspection GoUnnecessarilyExportedIdentifiers
func (s *SessionAffinitySelector) RecordResult(
	provider,
	model string,
	opts cliproxyexecutor.Options,
	authID string,
	success bool,
) {
	if s == nil || strings.TrimSpace(authID) == "" {
		return
	}
	if metadataProvider := sessionMetadataString(
		opts.Metadata, cliproxyexecutor.SessionAffinityProviderMetadataKey,
	); metadataProvider != "" {
		provider = metadataProvider
	}
	if metadataModel := sessionMetadataString(
		opts.Metadata, cliproxyexecutor.SessionAffinityModelMetadataKey,
	); metadataModel != "" {
		model = metadataModel
	}
	primaryID, parentID := extractExplicitSessionIDs(opts.Headers, opts.OriginalRequest, opts.Metadata)
	if primaryID == "" && s.matcher != nil {
		fingerprints, prepared := lcpFingerprintsFromMetadata(opts.Metadata)
		minimum := metadataInt(opts.Metadata, cliproxyexecutor.LCPMinPrefixLengthMetadataKey)
		namespace := lcpAffinityNamespace(provider, model, opts.Metadata)
		if prepared && namespace != "" && minimum > 0 && minimum <= len(fingerprints) {
			if success {
				if opts.ExecutionLifecycle != nil {
					s.matcher.CompleteSessionSelection(
						namespace, fingerprints,
						sessionMetadataString(opts.Metadata, cliproxyexecutor.LCPAffinitySessionIDMetadataKey),
						authID, metadataUint64(opts.Metadata, cliproxyexecutor.LCPAccessGenerationMetadataKey),
					)
				} else {
					tails, _ := opts.Metadata[cliproxyexecutor.LCPTailFingerprintsMetadataKey].([]string)
					envDigest := sessionMetadataString(opts.Metadata, cliproxyexecutor.LCPEnvironmentDigestMetadataKey)
					s.matcher.TouchFingerprintsWithContext(namespace, fingerprints, tails, envDigest, minimum, authID)
				}
			} else {
				generation := metadataUint64(opts.Metadata, cliproxyexecutor.LCPAccessGenerationMetadataKey)
				s.matcher.RemoveFingerprintsBefore(namespace, fingerprints, authID, generation)
				if !metadataBool(opts.Metadata, cliproxyexecutor.IsForkMetadataKey) {
					sessionID := sessionMetadataString(opts.Metadata, cliproxyexecutor.LCPAffinitySessionIDMetadataKey)
					s.matcher.UnbindSessionBefore(namespace, sessionID, authID, generation)
				}
			}
			return
		}
	}
	if primaryID == "" {
		primaryID, parentID = extractSessionIDs(opts.Headers, opts.OriginalRequest, opts.Metadata)
	}
	if primaryID == "" || s.cache == nil {
		return
	}
	primaryID = cliproxysession.BoundSessionIdentity(primaryID)
	parentID = cliproxysession.BoundSessionIdentity(parentID)
	isFork := metadataBool(opts.Metadata, cliproxyexecutor.IsForkMetadataKey)
	isSubagent := !isFork && isSubagentSession(primaryID, parentID)
	cacheKey, parentKey, aliasParent := affinityCacheKeys(
		provider, model, primaryID, parentID, isFork, isSubagent, opts.Metadata,
	)
	if success {
		s.cache.Touch(cacheKey, authID)
		if aliasParent && parentKey != "" {
			s.cache.Touch(parentKey, authID)
		}
		return
	}
	s.cache.CompareAndDelete(cacheKey, authID)
	if aliasParent && parentKey != "" {
		s.cache.CompareAndDelete(parentKey, authID)
	}
}

// OnResult refreshes or releases affinity only for credential-attributed outcomes.
//
//goland:noinspection GoUnnecessarilyExportedIdentifiers
func (s *SessionAffinitySelector) OnResult(result Result) {
	if s != nil {
		model := sessionMetadataString(result.Options.Metadata, cliproxyexecutor.SessionAffinityModelMetadataKey)
		if model == "" {
			model = result.Model
		}
		s.onResult(result, s.rebindModeForModel(model))
	}
}

func (s *SessionAffinitySelector) onResult(result Result, mode uint32) {
	if strings.TrimSpace(result.AuthID) == "" {
		return
	}
	if attempt, ok := result.Options.Metadata[affinityAttemptMetadataKey].(affinityAttempt); ok {
		if attempt.selector != s || attempt.mode != mode || attempt.held ||
			(attempt.mode != affinityRebindAny && attempt.boundID != result.AuthID) {
			return
		}
	}
	if result.Error != nil && shouldSkipCredentialCooldown(result.Error) {
		return
	}
	if !result.Success && mode != affinityRebindAny {
		disposition := normalizeResultDisposition(result)
		if !affinityTerminalFailure(result.Error, disposition) &&
			(mode == affinityRebindNever || !affinityQuotaFailure(result.Error, disposition)) {
			return
		}
	}
	s.RecordResult(result.Provider, result.Model, result.Options, result.AuthID, result.Success)
}

func affinityTerminalFailure(err *Error, disposition cliproxyexecutor.ExecutionDisposition) bool {
	if err == nil || dispositionIsAvailabilityNeutral(disposition) {
		return false
	}
	switch disposition.EffectScope {
	case cliproxyexecutor.StateEffectScopeCredential:
		switch err.HTTPStatus {
		case http.StatusUnauthorized, http.StatusForbidden, http.StatusPaymentRequired:
			return true
		}
		return IsTerminalAuthError(err) || err.Code == "invalid_grant" || err.Code == "refresh_token_expired"
	case cliproxyexecutor.StateEffectScopeExactModel:
		return err.HTTPStatus == http.StatusNotFound || err.Code == "model_not_found" ||
			err.Code == "model_not_supported"
	default:
		return false
	}
}

func affinityQuotaFailure(err *Error, disposition cliproxyexecutor.ExecutionDisposition) bool {
	return err != nil && err.HTTPStatus == http.StatusTooManyRequests &&
		!dispositionIsAvailabilityNeutral(disposition) && !isModelCapacityError(err)
}

type affinityBlockedError struct {
	error
	authID string
}

func (e *affinityBlockedError) Unwrap() error     { return e.error }
func (*affinityBlockedError) IsRequestStop() bool { return true }

func affinityUnavailable(auth *Auth, model string, tried bool, mode uint32) error {
	now := time.Now()
	if auth.Disabled || auth.Status == StatusDisabled || hasUnauthorizedAuthFailure(auth) ||
		auth.hasRejectedAccessToken() {
		return nil
	}
	if expiry, ok := auth.AccessTokenExpirationTime(); ok && !expiry.IsZero() && !expiry.After(now) {
		return nil
	}
	state, _ := findModelState(auth, model)
	if state != nil && state.Status == StatusDisabled {
		return nil
	}
	blocked, reason, next := isAuthBlockedForModel(auth, model, now)
	if !blocked && !tried {
		return nil
	}
	lastErr := auth.LastError
	if state != nil &&
		(auth.StateEffectScope != cliproxyexecutor.StateEffectScopeCredential || state.NextRetryAfter.Equal(next)) {
		lastErr = state.LastError
	}
	disposition := normalizeResultDisposition(
		Result{
			AuthID: auth.ID, Provider: auth.Provider, Model: model, Error: lastErr,
		},
	)
	if blocked && (affinityTerminalFailure(lastErr, disposition) ||
		mode == affinityRebindQuota && (reason == blockReasonCooldown || affinityQuotaFailure(lastErr, disposition))) {
		return nil
	}
	status := statusCodeFromResult(lastErr)
	if status == 0 {
		status = http.StatusServiceUnavailable
		if reason == blockReasonCooldown {
			status = http.StatusTooManyRequests
		}
	}
	return &authUnavailableError{
		errorWithCause: &errorWithCause{
			base: &Error{
				Code: "session_auth_unavailable", Message: "session credential is temporarily unavailable",
				HTTPStatus: status, Retryable: next.After(now),
			},
		},
		retryAfter: max(next.Sub(now), 0),
	}
}

//goland:noinspection GoUnnecessarilyExportedIdentifiers
func (s *SessionAffinitySelector) InvalidateAuth(authID string) {
	if s == nil {
		return
	}
	if s.cache != nil {
		s.cache.InvalidateAuth(authID)
	}
	if s.matcher != nil {
		s.matcher.InvalidateAuth(authID)
	}
}

// LookupAffinity observes a session binding without selecting, binding, or refreshing its TTL.
func (s *SessionAffinitySelector) LookupAffinity(
	provider,
	model,
	sessionID string,
	authFilters ...func(string) bool,
) (string, string) {
	return s.lookupAffinity(provider, model, sessionID, "", authFilters...)
}

func (s *SessionAffinitySelector) lookupAffinity(
	provider, model, sessionID, scope string,
	authFilters ...func(string) bool,
) (string, string) {
	if s == nil || s.cache == nil {
		return "", "unsupported"
	}
	provider = strings.ToLower(strings.TrimSpace(provider))
	model = strings.TrimSpace(model)
	sessionID = strings.TrimSpace(sessionID)
	if provider == "" || model == "" || sessionID == "" {
		return "", "unbound"
	}
	var authFilter func(string) bool
	if len(authFilters) > 0 {
		authFilter = authFilters[0]
	}
	modelKey := canonicalModelKey(model)
	if modelKey == "" {
		modelKey = model
	}
	providers := []string{provider}
	if provider != "mixed" {
		providers = append(providers, "mixed")
	}
	prefixes := cliproxysession.CandidateSessionPrefixes
	hasKnownPrefix := false
	for _, prefix := range prefixes {
		if strings.HasPrefix(sessionID, prefix) {
			hasKnownPrefix = true
			break
		}
	}
	candidates := []string{sessionID}
	if !hasKnownPrefix {
		candidates = make([]string, 0, len(prefixes)+1)
		candidates = append(candidates, sessionID)
		for _, prefix := range prefixes {
			candidates = append(candidates, prefix+sessionID)
		}
	}
	foundAuths := make(map[string]struct{})
	for _, candidateProvider := range providers {
		for _, candidate := range candidates {
			bounded := cliproxysession.BoundSessionIdentity(candidate)
			key := affinityCacheKey(candidateProvider, modelKey, bounded, scope)
			if authID, ok := s.cache.Get(key); ok && authID != "" &&
				(authFilter == nil || authFilter(authID)) {
				foundAuths[authID] = struct{}{}
			}
		}
	}
	if s.matcher != nil {
		for _, candidate := range candidates {
			authIDs, namespace, ok := s.matcher.LookupSession(candidate)
			if !ok || len(authIDs) == 0 {
				continue
			}
			namespaceProvider, namespaceModel, caller, parsed := parseLCPNamespace(namespace)
			if scope != "" && (!parsed || caller != scope) {
				continue
			}
			if parsed && ((provider != "mixed" && namespaceProvider != "mixed" &&
				canonicalLCPProvider(namespaceProvider) != canonicalLCPProvider(provider)) ||
				namespaceModel != modelKey) {
				continue
			}
			for _, authID := range authIDs {
				if authFilter == nil || authFilter(authID) {
					foundAuths[authID] = struct{}{}
				}
			}
		}
	}
	switch len(foundAuths) {
	case 0:
		return "", "unbound"
	case 1:
		for authID := range foundAuths {
			return authID, "bound"
		}
	default:
		return "", "ambiguous"
	}
	return "", "unbound"
}

func (s *SessionAffinitySelector) Stop() {
	if s == nil {
		return
	}
	if s.cache != nil {
		s.cache.Stop()
	}
	if s.matcher != nil {
		s.matcher.Clear()
	}
}

func availableAffinityAuths(
	auths []*Auth,
	provider, model string,
	opts cliproxyexecutor.Options,
	resolveModel func(*Auth, string) string,
) []*Auth {
	now := time.Now()
	if resolveModel == nil {
		available, _ := getAvailableAuths(auths, provider, model, opts, now)
		return available
	}
	// Manager 的会话绑定可跨优先级保留，候选按各自实际目标检查
	available := make([]*Auth, 0, len(auths))
	for _, auth := range auths {
		if blocked, _, _ := isAuthBlockedForModel(auth, resolveModel(auth, model), now); !blocked {
			available = append(available, auth)
		}
	}
	return available
}

func affinityCacheKey(provider, model, id, scope string) string {
	if scope == "" {
		return provider + "::" + id + "::" + model
	}
	// 会话名可以包含分隔符，带作用域的绑定按字段编码
	return fmt.Sprintf("caller:%q:%q:%q:%q", scope, provider, id, model)
}

func affinityCacheKeys(
	provider, model, primaryID, parentID string,
	isFork, isSubagent bool,
	metadata map[string]any,
) (string, string, bool) {
	scope := sessionMetadataString(metadata, cliproxyexecutor.CallerScopeMetadataKey)
	provider = strings.ToLower(strings.TrimSpace(provider))
	modelKey := canonicalModelKey(model)
	primaryKey := affinityCacheKey(provider, modelKey, primaryID, scope)
	if parentID == "" || parentID == primaryID {
		return primaryKey, "", false
	}
	parentKey := affinityCacheKey(provider, modelKey, parentID, scope)
	return primaryKey, parentKey, !isFork && !isSubagent
}

func authByID(auths []*Auth, authID string) *Auth {
	for _, auth := range auths {
		if auth != nil && auth.ID == authID {
			return auth
		}
	}
	return nil
}

func publishSessionAffinitySelection(
	opts cliproxyexecutor.Options,
	auth *Auth,
	provider,
	model,
	reason string,
) {
	publishAuthRouteTraceEvent(
		opts, auth, cliproxyexecutor.RouteTraceEvent{
			Provider: provider,
			Model:    model,
			Action:   "candidate.selected",
			Reason:   reason,
		},
	)
}

func extractExplicitSessionIDs(headers http.Header, payload []byte, metadata map[string]any) (string, string) {
	info, ok := cliproxysession.ExtractSessionInfo(headers, payload, metadata)
	if !ok || info.ClientType == "lcp" {
		return "", ""
	}
	if metadata != nil {
		if info.IsFork {
			metadata[cliproxyexecutor.IsForkMetadataKey] = true
		} else {
			delete(metadata, cliproxyexecutor.IsForkMetadataKey)
		}
		if info.ParentSessionID != "" {
			metadata[cliproxyexecutor.ParentSessionIDMetadataKey] = info.ParentSessionID
		} else {
			delete(metadata, cliproxyexecutor.ParentSessionIDMetadataKey)
		}
	}
	parentID := info.ParentSessionID
	if parentID == "" && strings.HasPrefix(info.SessionID, "pck:") {
		parentID = extractConversationAlias(payload)
	}
	return info.SessionID, parentID
}

func extractConversationAlias(payload []byte) string {
	if len(payload) == 0 {
		return ""
	}
	root := gjson.GetBytes(payload, "conversation")
	if !root.Exists() {
		request := gjson.GetBytes(payload, "request")
		if request.Exists() && !gjson.GetBytes(payload, "contents").Exists() {
			root = request.Get("conversation")
		}
	}
	if sessionID := normalizedSessionCandidate(root.Get("id").String()); sessionID != "" {
		return "conv:" + sessionID
	}
	if root.Type == gjson.String {
		if sessionID := normalizedSessionCandidate(root.String()); sessionID != "" {
			return "conv:" + sessionID
		}
	}
	return ""
}

func isSubagentSession(primaryID, parentID string) bool {
	if strings.Contains(primaryID, ":agent:") {
		return true
	}
	return isHierarchyParent(primaryID, parentID)
}

func canonicalLCPProvider(provider string) string {
	provider = strings.ToLower(strings.TrimSpace(provider))
	switch provider {
	case "google", "gemini", "vertex", "aistudio":
		return "google"
	case "codex", "openai":
		return "openai"
	case "claude", "anthropic":
		return "claude"
	default:
		return provider
	}
}

func lcpAffinityNamespace(provider, model string, metadata map[string]any) string {
	provider = canonicalLCPProvider(provider)
	callerScope := sessionMetadataString(metadata, cliproxyexecutor.CallerScopeMetadataKey)
	if provider == "" || callerScope == "" {
		return ""
	}
	return strings.Join([]string{"lcp:v1", provider, canonicalModelKey(model), callerScope}, "::")
}

func parseLCPNamespace(namespace string) (provider, model, callerScope string, ok bool) {
	if !strings.HasPrefix(namespace, "lcp:v1::") {
		return "", "", "", false
	}
	rest := strings.TrimPrefix(namespace, "lcp:v1::")
	provider, rest, found := strings.Cut(rest, "::")
	if !found {
		return "", "", "", false
	}
	lastSeparator := strings.LastIndex(rest, "::")
	if lastSeparator < 0 {
		return provider, rest, "", true
	}
	return provider, rest[:lastSeparator], rest[lastSeparator+2:], true
}

func lcpFingerprintsFromMetadata(metadata map[string]any) ([]string, bool) {
	if metadata == nil {
		return nil, false
	}
	switch value := metadata[cliproxyexecutor.LCPFingerprintMetadataKey].(type) {
	case []string:
		return value, len(value) > 0
	case []any:
		fingerprints := make([]string, 0, len(value))
		for _, raw := range value {
			if fingerprint, ok := raw.(string); ok && fingerprint != "" {
				fingerprints = append(fingerprints, fingerprint)
			}
		}
		return fingerprints, len(fingerprints) > 0
	default:
		return nil, false
	}
}

func setSessionAffinityNamespaceMetadata(metadata map[string]any, provider, model string) {
	if metadata == nil {
		return
	}
	metadata[cliproxyexecutor.SessionAffinityProviderMetadataKey] = provider
	metadata[cliproxyexecutor.SessionAffinityModelMetadataKey] = model
}

func setCanonicalSessionMetadata(metadata map[string]any, sessionID, parentID string) {
	if metadata == nil || sessionID == "" {
		return
	}
	metadata[cliproxyexecutor.CanonicalSessionIDMetadataKey] = sessionID
	if parentID != "" && parentID != sessionID {
		metadata[cliproxyexecutor.ParentSessionIDMetadataKey] = parentID
	} else {
		delete(metadata, cliproxyexecutor.ParentSessionIDMetadataKey)
	}
}

func setLCPMetadata(metadata map[string]any, fingerprints []string, minimum int, tails []string, envDigest string) {
	if metadata == nil {
		return
	}
	metadata[cliproxyexecutor.LCPFingerprintMetadataKey] = fingerprints
	metadata[cliproxyexecutor.LCPMinPrefixLengthMetadataKey] = minimum
	metadata[cliproxyexecutor.LCPTailFingerprintsMetadataKey] = tails
	metadata[cliproxyexecutor.LCPEnvironmentDigestMetadataKey] = envDigest
}

func setLCPMatchMetadata(
	metadata map[string]any,
	sessionID, parentID string,
	isFork, isCompaction bool,
	accessNumber uint64,
) {
	if metadata == nil {
		return
	}
	metadata[cliproxyexecutor.LCPAffinitySessionIDMetadataKey] = sessionID
	setCanonicalSessionMetadata(metadata, sessionID, parentID)
	metadata[cliproxyexecutor.LCPAccessGenerationMetadataKey] = accessNumber
	switch {
	case isFork:
		metadata[cliproxyexecutor.IsForkMetadataKey] = true
		delete(metadata, cliproxyexecutor.IsCompactionMetadataKey)
		metadata[cliproxyexecutor.NodeKindMetadataKey] = "fork"
	case isCompaction:
		delete(metadata, cliproxyexecutor.IsForkMetadataKey)
		metadata[cliproxyexecutor.IsCompactionMetadataKey] = true
		metadata[cliproxyexecutor.NodeKindMetadataKey] = "compaction"
	default:
		delete(metadata, cliproxyexecutor.IsForkMetadataKey)
		delete(metadata, cliproxyexecutor.IsCompactionMetadataKey)
		delete(metadata, cliproxyexecutor.NodeKindMetadataKey)
	}
}

func sessionMetadataString(metadata map[string]any, key string) string {
	if metadata == nil {
		return ""
	}
	value, _ := metadata[key].(string)
	return strings.TrimSpace(value)
}

func metadataBool(metadata map[string]any, key string) bool {
	if metadata == nil {
		return false
	}
	value, _ := metadata[key].(bool)
	return value
}

func metadataInt(metadata map[string]any, key string) int {
	if metadata == nil {
		return 0
	}
	switch value := metadata[key].(type) {
	case int:
		return value
	case int64:
		return int(value)
	case float64:
		return int(value)
	default:
		return 0
	}
}

func metadataUint64(metadata map[string]any, key string) uint64 {
	if metadata == nil {
		return 0
	}
	switch value := metadata[key].(type) {
	case uint64:
		return value
	case uint:
		return uint64(value)
	case int:
		if value > 0 {
			return uint64(value)
		}
	case int64:
		if value > 0 {
			return uint64(value)
		}
	case float64:
		if value > 0 {
			return uint64(value)
		}
	}
	return 0
}

// CanonicalSessionID returns the strongest bounded identity available for reporting.
func CanonicalSessionID(headers http.Header, payload []byte, metadata map[string]any) string {
	if explicitID, _ := extractExplicitSessionIDs(headers, payload, metadata); explicitID != "" {
		return cliproxysession.BoundSessionIdentity(explicitID)
	}
	for _, key := range []string{
		cliproxyexecutor.CanonicalSessionIDMetadataKey,
		cliproxyexecutor.LCPAffinitySessionIDMetadataKey,
	} {
		if value := sessionMetadataString(metadata, key); value != "" {
			return cliproxysession.BoundSessionIdentity(value)
		}
	}
	primary, _ := extractSessionIDs(headers, payload, metadata)
	return cliproxysession.BoundSessionIdentity(primary)
}

type blockReason int

const (
	blockReasonNone blockReason = iota
	blockReasonCooldown
	blockReasonDisabled
	blockReasonOther
)

type modelCooldownError struct {
	model    string
	resetIn  time.Duration
	provider string
	cause    error
}

// NewModelCooldownError creates an error representing model-level cooldown.
func NewModelCooldownError(model, provider string, resetIn time.Duration) error {
	return newModelCooldownErrorWithCause(model, provider, resetIn, nil)
}

func newModelCooldownErrorWithCause(
	model,
	provider string,
	resetIn time.Duration,
	cause error,
) *modelCooldownError {
	if resetIn < 0 {
		resetIn = 0
	}
	return &modelCooldownError{
		model:    model,
		provider: provider,
		resetIn:  resetIn,
		cause:    cause,
	}
}

//goland:noinspection GoUnnecessarilyExportedIdentifiers
func (e *modelCooldownError) IsModelCooldown() bool {
	return e != nil
}

//goland:noinspection GoUnnecessarilyExportedIdentifiers
func (e *modelCooldownError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

func (e *modelCooldownError) Error() string {
	modelName := e.model
	if modelName == "" {
		modelName = "requested model"
	}
	message := fmt.Sprintf("All credentials for model %s are cooling down", modelName)
	if e.provider != "" {
		message = fmt.Sprintf("%s via provider %s", message, e.provider)
	}
	resetSeconds := max(int(math.Ceil(e.resetIn.Seconds())), 0)
	displayDuration := e.resetIn
	if displayDuration > 0 && displayDuration < time.Second {
		displayDuration = time.Second
	} else {
		displayDuration = displayDuration.Round(time.Second)
	}
	errorBody := map[string]any{
		"code":          "model_cooldown",
		"message":       message,
		"model":         e.model,
		"reset_time":    displayDuration.String(),
		"reset_seconds": resetSeconds,
	}
	if e.provider != "" {
		errorBody["provider"] = e.provider
	}
	payload := map[string]any{"error": errorBody}
	data, err := json.Marshal(payload)
	if err != nil {
		return fmt.Sprintf(`{"error":{"code":"model_cooldown","message":"%s"}}`, message)
	}
	return string(data)
}

func (e *modelCooldownError) StatusCode() int {
	return http.StatusTooManyRequests
}

//goland:noinspection GoUnnecessarilyExportedIdentifiers
func (e *modelCooldownError) Headers() http.Header {
	headers := make(http.Header)
	headers.Set("Content-Type", "application/json")
	resetSeconds := max(int(math.Ceil(e.resetIn.Seconds())), 0)
	headers.Set("Retry-After", strconv.Itoa(resetSeconds))
	return headers
}

func authPriority(auth *Auth) int {
	if auth == nil || auth.Attributes == nil {
		return 0
	}
	raw := strings.TrimSpace(auth.Attributes["priority"])
	if raw == "" {
		return 0
	}
	parsed, err := strconv.Atoi(raw)
	if err != nil {
		return 0
	}
	return parsed
}

func authWeight(auth *Auth) int64 {
	if auth == nil {
		return credentialweight.Default
	}
	if rawWeight, ok := auth.Attributes[AttributeWeight]; ok && strings.TrimSpace(rawWeight) != "" {
		weight, errParse := credentialweight.ParseString(rawWeight)
		if errParse != nil {
			return 0
		}
		return weight
	}
	if rawWeight, ok := auth.Metadata[AttributeWeight]; ok {
		weight, errParse := credentialweight.ParseValue(rawWeight)
		if errParse != nil {
			return 0
		}
		return weight
	}
	return credentialweight.Default
}

func canonicalModelKey(model string) string {
	model = strings.TrimSpace(model)
	if model == "" {
		return ""
	}
	parsed := thinking.ParseSuffix(model)
	modelName := strings.TrimSpace(parsed.ModelName)
	if modelName == "" {
		return model
	}
	return modelName
}

func authWebsocketsEnabled(auth *Auth) bool {
	if auth == nil {
		return false
	}
	if len(auth.Attributes) > 0 {
		if raw := strings.TrimSpace(auth.Attributes["websockets"]); raw != "" {
			parsed, errParse := strconv.ParseBool(raw)
			if errParse == nil {
				return parsed
			}
		}
	}
	if len(auth.Metadata) == 0 {
		return false
	}
	raw, ok := auth.Metadata["websockets"]
	if !ok || raw == nil {
		return false
	}
	switch v := raw.(type) {
	case bool:
		return v
	case string:
		parsed, errParse := strconv.ParseBool(strings.TrimSpace(v))
		if errParse == nil {
			return parsed
		}
	default:
	}
	return false
}

func preferCodexWebsocketAuths(ctx context.Context, provider string, available []*Auth) []*Auth {
	if len(available) == 0 {
		return available
	}
	if !cliproxyexecutor.DownstreamWebsocket(ctx) {
		return available
	}
	if !strings.EqualFold(strings.TrimSpace(provider), "codex") {
		return available
	}

	wsEnabled := make([]*Auth, 0, len(available))
	for i := range available {
		candidate := available[i]
		if authWebsocketsEnabled(candidate) {
			wsEnabled = append(wsEnabled, candidate)
		}
	}
	if len(wsEnabled) > 0 {
		return wsEnabled
	}
	return available
}

func collectAvailableByPriority(
	auths []*Auth,
	provider,
	model string,
	opts cliproxyexecutor.Options,
	now time.Time,
) (available map[int][]*Auth, cooldownCount, unauthorizedCount int, earliest time.Time) {
	available = make(map[int][]*Auth)
	for i := range auths {
		candidate := auths[i]
		blocked, reason, next := isAuthBlockedForModel(candidate, model, now)
		if !blocked {
			priority := authPriority(candidate)
			available[priority] = append(available[priority], candidate)
			continue
		}
		if hasUnauthorizedAuthFailure(candidate) {
			unauthorizedCount++
		}
		reasonCode := "blocked"
		retryAfterMS := int64(0)
		if next.After(now) {
			if earliest.IsZero() || next.Before(earliest) {
				earliest = next
			}
			retryAfterMS = next.Sub(now).Milliseconds()
		}
		// None and other blocked reasons retain the generic blocked route reason.
		// noinspection GoSwitchMissingCasesForIotaConsts
		switch reason {
		case blockReasonCooldown:
			reasonCode = "cooldown"
			cooldownCount++
		case blockReasonDisabled:
			reasonCode = "disabled"
		}
		publishAuthRouteTraceEvent(
			opts, candidate, cliproxyexecutor.RouteTraceEvent{
				Provider:     provider,
				Model:        model,
				Action:       "candidate.excluded",
				Reason:       reasonCode,
				RetryAfterMS: retryAfterMS,
			},
		)
	}
	return available, cooldownCount, unauthorizedCount, earliest
}

func getAvailableAuths(
	auths []*Auth,
	provider,
	model string,
	opts cliproxyexecutor.Options,
	now time.Time,
) ([]*Auth, error) {
	if len(auths) == 0 {
		return nil, &Error{Code: "auth_not_found", Message: "no auth candidates"}
	}

	availableByPriority, cooldownCount, unauthorizedCount, earliest := collectAvailableByPriority(
		auths, provider, model, opts, now,
	)
	if len(availableByPriority) == 0 {
		lastCandidateErr := latestSelectionCandidateError(auths, model)
		if cooldownCount == len(auths) && !earliest.IsZero() {
			providerForError := provider
			if providerForError == "mixed" {
				providerForError = ""
			}
			resetIn := max(earliest.Sub(now), 0)
			return nil, newModelCooldownErrorWithCause(model, providerForError, resetIn, lastCandidateErr)
		}
		if unauthorizedCount == len(auths) {
			return nil, NewTerminalAuthError(
				&Error{
					Code: "auth_unavailable", Message: "no auth available", HTTPStatus: http.StatusServiceUnavailable,
				}, latestSelectionCandidateError(auths, ""),
			)
		}
		var reasons blockingReasons
		for _, candidate := range auths {
			blocked, reason, until := isAuthBlockedForModel(candidate, model, now)
			if blocked && reason != blockReasonDisabled {
				reasons.record(candidate, model, reason == blockReasonCooldown, until, now)
			}
		}
		return nil, newAuthUnavailableErrorWithCause(earliest, now, lastCandidateErr, reasons)
	}

	bestPriority := 0
	found := false
	for priority := range availableByPriority {
		if !found || priority > bestPriority {
			bestPriority = priority
			found = true
		}
	}

	available := availableByPriority[bestPriority]
	if len(available) > 1 {
		sort.Slice(available, func(i, j int) bool { return available[i].ID < available[j].ID })
	}
	return available, nil
}

func latestSelectionCandidateError(auths []*Auth, model string) error {
	var (
		latestModelErr    error
		latestModelTime   time.Time
		latestModelAuthID string
		latestAuthErr     error
		latestAuthTime    time.Time
		latestAuthID      string
	)
	for _, auth := range auths {
		if auth == nil {
			continue
		}
		modelCandidate := modelCandidateError(auth, model)
		if modelCandidate.err != nil &&
			(latestModelErr == nil || modelCandidate.observedAt.After(latestModelTime) ||
				modelCandidate.observedAt.Equal(latestModelTime) && auth.ID > latestModelAuthID) {
			latestModelErr = modelCandidate.err
			latestModelTime = modelCandidate.observedAt
			latestModelAuthID = auth.ID
		}
		authCandidate := credentialCandidateError(auth)
		if authCandidate.err != nil &&
			(latestAuthErr == nil || authCandidate.observedAt.After(latestAuthTime) ||
				authCandidate.observedAt.Equal(latestAuthTime) && auth.ID > latestAuthID) {
			latestAuthErr = authCandidate.err
			latestAuthTime = authCandidate.observedAt
			latestAuthID = auth.ID
		}
	}
	if latestModelErr != nil {
		return latestModelErr
	}
	return latestAuthErr
}

// Pick selects the next available auth for the provider in a round-robin manner.
// For gemini-cli virtual auths (identified by the gemini_virtual_parent attribute),
// a two-level round-robin is used: first cycling across credential groups (parent
// accounts), then cycling within each group's project auths.
func (s *RoundRobinSelector) Pick(
	ctx context.Context,
	provider, model string,
	opts cliproxyexecutor.Options,
	auths []*Auth,
) (*Auth, error) {
	now := time.Now()
	available, err := getAvailableAuths(auths, provider, model, opts, now)
	if err != nil {
		return nil, err
	}
	available = preferCodexWebsocketAuths(ctx, provider, available)
	key := provider + ":" + canonicalModelKey(model)
	s.mu.Lock()
	if s.cursors == nil {
		s.cursors = make(map[string]string)
	}
	limit := s.maxKeys
	if limit <= 0 {
		limit = 4096
	}

	// Check if any available auth has gemini_virtual_parent attribute,
	// indicating gemini-cli virtual auths that should use credential-level polling.
	groups, parentOrder := groupByVirtualParent(available)
	if len(parentOrder) > 1 {
		// Two-level round-robin: first select a credential group, then pick within it.
		groupKey := key + "::group"
		s.ensureCursorKey(groupKey, limit)
		groupIndex := 0
		if lastParent, exists := s.cursors[groupKey]; exists {
			groupIndex = nextSortedStringIndex(parentOrder, lastParent)
		} else {
			// Seed with a random initial offset so the starting credential is randomized.
			groupIndex = rand.IntN(len(parentOrder))
		}

		selectedParent := parentOrder[groupIndex]
		s.cursors[groupKey] = selectedParent
		group := groups[selectedParent]

		// Second level: round-robin within the selected credential group.
		innerKey := key + "::cred:" + selectedParent
		s.ensureCursorKey(innerKey, limit)
		innerIndex := nextSortedAuthIndex(group, s.cursors[innerKey])
		selected := group[innerIndex]
		s.cursors[innerKey] = selected.ID
		s.mu.Unlock()
		publishAuthRouteTraceEvent(
			opts, selected, cliproxyexecutor.RouteTraceEvent{
				Provider: provider,
				Model:    model,
				Action:   "candidate.selected",
				Reason:   "round_robin_group",
			},
		)
		return selected, nil
	}

	// Flat round-robin for non-grouped auths (original behavior).
	s.ensureCursorKey(key, limit)
	index := nextSortedAuthIndex(available, s.cursors[key])
	selected := available[index]
	s.cursors[key] = selected.ID
	s.mu.Unlock()
	publishAuthRouteTraceEvent(
		opts, selected, cliproxyexecutor.RouteTraceEvent{
			Provider: provider,
			Model:    model,
			Action:   "candidate.selected",
			Reason:   "round_robin",
		},
	)
	return selected, nil
}

func nextSortedStringIndex(values []string, lastPicked string) int {
	if len(values) == 0 || lastPicked == "" {
		return 0
	}
	index := sort.SearchStrings(values, lastPicked)
	if index < len(values) && values[index] == lastPicked {
		return (index + 1) % len(values)
	}
	if index < len(values) {
		return index
	}
	return 0
}

func nextSortedAuthIndex(auths []*Auth, lastPicked string) int {
	if len(auths) == 0 || lastPicked == "" {
		return 0
	}
	index := sort.Search(
		len(auths), func(index int) bool {
			return auths[index] != nil && auths[index].ID >= lastPicked
		},
	)
	if index < len(auths) && auths[index] != nil && auths[index].ID == lastPicked {
		return (index + 1) % len(auths)
	}
	if index < len(auths) {
		return index
	}
	return 0
}

// ensureCursorKey ensures the cursor map has capacity for the given key.
// Must be called with s.mu held.
func (s *RoundRobinSelector) ensureCursorKey(key string, limit int) {
	if _, ok := s.cursors[key]; !ok && len(s.cursors) >= limit {
		s.cursors = make(map[string]string)
	}
}

func selectorUsesPositiveWeights(selector Selector) bool {
	switch selector.(type) {
	case *WeightedRoundRobinSelector, *QuotaAwareSelector:
		return true
	default:
		return false
	}
}

func positiveWeightAuths(
	auths []*Auth,
	opts cliproxyexecutor.Options,
	model string,
) []*Auth {
	weightedCandidates := make([]*Auth, 0, len(auths))
	for _, auth := range auths {
		if authWeight(auth) > 0 {
			weightedCandidates = append(weightedCandidates, auth)
			continue
		}
		traceCandidateExcluded(opts, auth, model, "weight_non_positive")
	}
	return weightedCandidates
}

// Pick selects the next available auth using smooth weighted round-robin.
func (s *WeightedRoundRobinSelector) Pick(
	ctx context.Context,
	provider, model string,
	opts cliproxyexecutor.Options,
	auths []*Auth,
) (*Auth, error) {
	picked, err := s.pick(ctx, provider, model, opts, auths, pinnedAuthIDFromMetadata(opts.Metadata))
	if err != nil {
		return nil, err
	}
	publishAuthRouteTraceEvent(
		opts, picked, cliproxyexecutor.RouteTraceEvent{
			Provider: provider,
			Model:    model,
			Action:   "candidate.selected",
			Reason:   "weighted_round_robin",
		},
	)
	return picked, nil
}

func (s *WeightedRoundRobinSelector) pick(
	ctx context.Context,
	provider, model string,
	opts cliproxyexecutor.Options,
	auths []*Auth,
	boundID string,
) (*Auth, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	candidates := positiveWeightAuths(auths, opts, model)
	if boundID != "" {
		bound := authByID(candidates, boundID)
		if bound == nil {
			return nil, &Error{Code: "auth_unavailable", Message: "bound auth is not available with positive weight"}
		}
		priority := authPriority(bound)
		peers := candidates[:0]
		for _, candidate := range candidates {
			if authPriority(candidate) == priority {
				peers = append(peers, candidate)
			}
		}
		candidates = peers
	}
	available, err := getAvailableAuths(candidates, provider, model, opts, time.Now())
	if err != nil {
		return nil, err
	}
	if boundID != "" && authByID(available, boundID) == nil {
		return nil, &Error{Code: "auth_unavailable", Message: "bound auth is unavailable"}
	}
	transport := ""
	if cliproxyexecutor.DownstreamWebsocket(ctx) && providerPrefersWebsocketTransport(provider) {
		transport = "http"
		preferred := preferCodexWebsocketAuths(ctx, "codex", available)
		if authWebsocketsEnabled(preferred[0]) {
			if boundID == "" || authByID(preferred, boundID) != nil {
				available, transport = preferred, "ws"
			} else {
				httpOnly := available[:0]
				for _, candidate := range available {
					if !authWebsocketsEnabled(candidate) {
						httpOnly = append(httpOnly, candidate)
					}
				}
				available = httpOnly
			}
		}
	}
	key := fmt.Sprintf(
		"%s\x00%s\x00%d\x00%s",
		strings.ToLower(strings.TrimSpace(provider)), strings.ToLower(canonicalModelKey(model)),
		authPriority(available[0]), transport,
	)

	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if s.states == nil {
		s.states = make(map[string]*smoothWeightedState)
	}
	limit := s.maxKeys
	if limit <= 0 {
		limit = 4096
	}
	if _, ok := s.states[key]; !ok && len(s.states) >= limit {
		clear(s.states)
	}
	state := s.states[key]
	if state == nil {
		state = &smoothWeightedState{}
		s.states[key] = state
	}
	if picked := pickSmoothWeightedAuth(available, state, boundID); picked != nil {
		return picked, nil
	}
	return nil, &Error{Code: "auth_unavailable", Message: "no auth available with positive weight"}
}

func (s *QuotaAwareSelector) Pick(
	ctx context.Context,
	provider, model string,
	opts cliproxyexecutor.Options,
	auths []*Auth,
) (*Auth, error) {
	if s == nil {
		return (&WeightedRoundRobinSelector{}).Pick(ctx, provider, model, opts, auths)
	}
	return s.fallback.Pick(ctx, provider, model, opts, auths)
}

// maxSmoothWeightedStateEntries bounds stale credentials retained by one accumulator.
const maxSmoothWeightedStateEntries = 1024

// prepare preserves credits across temporary candidate subsets and resets them
// when a retained credential changes weight.
func (s *smoothWeightedState) prepare(weights map[string]int64) {
	if s.current == nil || weightsConfigChanged(s.weights, weights) {
		s.current = make(map[string]int64, len(weights))
		s.invalidatePending()
	}
	if s.weights == nil {
		s.weights = make(map[string]int64, len(weights))
	}
	maps.Copy(s.weights, weights)
	s.pruneStale(weights)
}

// Leave room for request subsets to change without erasing large-pool credits.
func (s *smoothWeightedState) overCapacity() bool {
	limit := max(maxSmoothWeightedStateEntries, 2*s.peak)
	return len(s.current) > limit || len(s.weights) > limit
}

func (s *smoothWeightedState) pruneStale(weights map[string]int64) {
	s.peak = max(s.peak, len(weights))
	if !s.overCapacity() {
		return
	}
	s.invalidatePending()
	for authID := range s.current {
		if _, ok := weights[authID]; !ok {
			delete(s.current, authID)
		}
	}
	for authID := range s.weights {
		if _, ok := weights[authID]; !ok {
			delete(s.weights, authID)
			delete(s.generations, authID)
		}
	}
}

// weightsConfigChanged ignores identities missing from either side because filtering changes membership.
func weightsConfigChanged(left, right map[string]int64) bool {
	if len(left) == 0 {
		return false
	}
	for authID, weight := range right {
		if previous, ok := left[authID]; ok && previous != weight {
			return true
		}
	}
	return false
}

func authWeightVector(auths []*Auth) map[string]int64 {
	weights := make(map[string]int64, len(auths))
	for _, auth := range auths {
		if auth == nil {
			continue
		}
		if weight := authWeight(auth); weight > 0 {
			weights[auth.ID] = weight
		}
	}
	return weights
}

func pickSmoothWeightedAuth(auths []*Auth, state *smoothWeightedState, binding ...string) *Auth {
	if state == nil {
		return nil
	}
	candidates := make([]weightedCandidate, 0, len(auths))
	for _, auth := range auths {
		if weight := authWeight(auth); auth != nil && weight > 0 {
			candidates = append(candidates, weightedCandidate{auth: auth, weight: weight})
		}
	}
	boundID := ""
	if len(binding) > 0 {
		boundID = binding[0]
	}
	round := state.choose(state.prepareCandidates(candidates), boundID)
	if round.selected.auth == nil {
		return nil
	}
	state.sequence++
	state.settle(round, state.sequence)
	return round.selected.auth
}

func saturatingAddInt64(value, delta int64) int64 {
	if delta > 0 && value > math.MaxInt64-delta {
		return math.MaxInt64
	}
	if delta < 0 && value < math.MinInt64-delta {
		return math.MinInt64
	}
	return value + delta
}

// groupByVirtualParent groups auths by their gemini_virtual_parent attribute.
// Returns a map of parentID -> auths and a sorted slice of parent IDs for stable iteration.
// Only auths with a non-empty gemini_virtual_parent are grouped; if any auth lacks
// this attribute, nil/nil is returned so the caller falls back to flat round-robin.
func groupByVirtualParent(auths []*Auth) (map[string][]*Auth, []string) {
	if len(auths) == 0 {
		return nil, nil
	}
	groups := make(map[string][]*Auth)
	for _, a := range auths {
		parent := ""
		if a.Attributes != nil {
			parent = strings.TrimSpace(a.Attributes["gemini_virtual_parent"])
		}
		if parent == "" {
			// Non-virtual auth present; fall back to flat round-robin.
			return nil, nil
		}
		groups[parent] = append(groups[parent], a)
	}
	// Collect parent IDs in sorted order for stable cursor indexing.
	parentOrder := make([]string, 0, len(groups))
	for p := range groups {
		parentOrder = append(parentOrder, p)
	}
	sort.Strings(parentOrder)
	return groups, parentOrder
}

// Pick selects the first available auth for the provider in a deterministic manner.
func (s *FillFirstSelector) Pick(
	ctx context.Context,
	provider, model string,
	opts cliproxyexecutor.Options,
	auths []*Auth,
) (*Auth, error) {
	now := time.Now()
	available, err := getAvailableAuths(auths, provider, model, opts, now)
	if err != nil {
		return nil, err
	}
	available = preferCodexWebsocketAuths(ctx, provider, available)
	selected := available[0]
	publishAuthRouteTraceEvent(
		opts, selected, cliproxyexecutor.RouteTraceEvent{
			Provider: provider,
			Model:    model,
			Action:   "candidate.selected",
			Reason:   "fill_first",
		},
	)
	return selected, nil
}

func headerValueIgnoreCase(headers http.Header, name string) string {
	if len(headers) == 0 {
		return ""
	}
	target := strings.ToLower(strings.TrimSpace(name))
	for key, values := range headers {
		if strings.ToLower(strings.TrimSpace(key)) != target || len(values) == 0 {
			continue
		}
		return strings.TrimSpace(values[0])
	}
	return ""
}

func normalizedSessionCandidate(raw string) string {
	return cliproxysession.NormalizeExplicitID(raw)
}

func sessionHeaderValue(headers http.Header, name string) string {
	return cliproxysession.ExplicitHeaderValue(headers, name)
}

func (s *SessionAffinitySelector) Pick(
	ctx context.Context,
	provider, model string,
	opts cliproxyexecutor.Options,
	auths []*Auth,
) (*Auth, error) {
	if s == nil {
		return (&RoundRobinSelector{}).Pick(ctx, provider, model, opts, auths)
	}
	if opts.Metadata == nil {
		opts.Metadata = make(map[string]any)
	}
	setSessionAffinityNamespaceMetadata(opts.Metadata, provider, model)
	weighted, _ := s.fallback.(*WeightedRoundRobinSelector)
	if weighted != nil && ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if weighted == nil || pinnedAuthIDFromMetadata(opts.Metadata) == "" {
		auth, _, err := s.pickStickyForModelWithRule(provider, model, opts, auths, nil, nil, nil)
		if err != nil {
			return nil, err
		}
		if auth != nil {
			if weighted != nil {
				return weighted.pick(ctx, provider, model, opts, auths, auth.ID)
			}
			return auth, nil
		}
	}
	auth, err := s.fallback.Pick(ctx, provider, model, opts, auths)
	if err != nil || auth == nil {
		return auth, err
	}
	s.Remember(provider, opts, auth)
	return auth, nil
}

// IsOrphanedAuthUnavailable identifies an unavailable flag without a matching failure or cooldown.
func IsOrphanedAuthUnavailable(auth *Auth, now time.Time) bool {
	if auth == nil || !auth.Unavailable || auth.Disabled || auth.Status != StatusActive ||
		strings.TrimSpace(auth.StatusMessage) != "" || auth.LastError != nil || auth.Quota.Exceeded ||
		!auth.Quota.NextRecoverAt.IsZero() || !auth.NextRetryAfter.IsZero() || auth.StateEffectScope != "" ||
		auth.ResetAuthority != "" || auth.hasRejectedAccessToken() || auth.refreshTokenExpired {
		return false
	}
	if expires, ok := auth.AccessTokenExpirationTime(); ok && !expires.IsZero() && !expires.After(now) {
		return false
	}
	return !hasModelError(auth, now)
}

func isAuthBlockedForModel(auth *Auth, model string, now time.Time) (bool, blockReason, time.Time) {
	if auth == nil {
		return true, blockReasonOther, time.Time{}
	}
	if auth.Disabled || auth.Status == StatusDisabled {
		return true, blockReasonDisabled, time.Time{}
	}
	if hasUnauthorizedAuthFailure(auth) || auth.hasRejectedAccessToken() {
		return true, blockReasonOther, time.Time{}
	}
	if expiresAt, ok := auth.AccessTokenExpirationTime(); ok && !expiresAt.IsZero() && !expiresAt.After(now) {
		return true, blockReasonOther, time.Time{}
	}
	credentialBlocked, credentialReason, credentialNext := credentialRoutingBlock(auth, now)
	if model != "" && len(auth.ModelStates) > 0 {
		state, _ := findModelState(auth, model)
		if state == nil {
			return credentialBlocked, credentialReason, credentialNext
		}
		if state.Status == StatusDisabled {
			return true, blockReasonDisabled, time.Time{}
		}
		blocked, reason, next := unavailableRoutingBlock(
			state.Unavailable, state.Quota.Exceeded, state.NextRetryAfter, state.Quota.NextRecoverAt, now,
		)
		if credentialBlocked && (!blocked || !credentialNext.After(now) ||
			(!next.IsZero() && !next.After(credentialNext))) {
			return true, credentialReason, credentialNext
		}
		return blocked, reason, next
	}
	return unavailableRoutingBlock(
		auth.Unavailable && !IsOrphanedAuthUnavailable(auth, now),
		auth.Quota.Exceeded,
		auth.NextRetryAfter,
		auth.Quota.NextRecoverAt,
		now,
	)
}

func credentialRoutingBlock(auth *Auth, now time.Time) (bool, blockReason, time.Time) {
	credentialScoped := auth.StateEffectScope == cliproxyexecutor.StateEffectScopeCredential ||
		auth.Quota.Exceeded && auth.Quota.Reason == "credential_quota"
	if !credentialScoped && auth.LastError != nil {
		credentialScoped = auth.LastError.executionState().EffectScope == cliproxyexecutor.StateEffectScopeCredential
	}
	if !credentialScoped {
		return false, blockReasonNone, time.Time{}
	}
	return unavailableRoutingBlock(
		auth.Unavailable, auth.Quota.Exceeded, auth.NextRetryAfter, auth.Quota.NextRecoverAt, now,
	)
}

func unavailableRoutingBlock(
	unavailable bool,
	quotaExceeded bool,
	nextRetryAfter,
	nextRecoverAt,
	now time.Time,
) (bool, blockReason, time.Time) {
	next := nextRetryAfter
	if quotaExceeded && nextRecoverAt.After(next) {
		next = nextRecoverAt
	}
	if !unavailable && (!quotaExceeded || !next.After(now)) {
		return false, blockReasonNone, time.Time{}
	}
	if next.IsZero() {
		return true, blockReasonOther, time.Time{}
	}
	if !next.After(now) {
		return false, blockReasonNone, time.Time{}
	}
	if quotaExceeded && (nextRecoverAt.IsZero() || nextRecoverAt.After(now)) {
		return true, blockReasonCooldown, next
	}
	return true, blockReasonOther, next
}
