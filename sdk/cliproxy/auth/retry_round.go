package auth

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/home"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
)

type poolCooldownTerminalError struct {
	cause         error
	retryAfter    time.Duration
	modelCooldown bool
}

func (e *poolCooldownTerminalError) Error() string         { return e.cause.Error() }
func (e *poolCooldownTerminalError) Unwrap() error         { return e.cause }
func (e *poolCooldownTerminalError) IsModelCooldown() bool { return e.modelCooldown }

func (e *poolCooldownTerminalError) RetryAfter() *time.Duration {
	wait := e.retryAfter
	return &wait
}

func isModelCapacityError(err error) bool {
	if statusCodeFromError(err) != http.StatusTooManyRequests {
		return false
	}
	if authErr, ok := errors.AsType[*Error](err); ok && authErr != nil && authErr.executionState().TransientRateLimit {
		return true
	}
	var marker interface{ IsModelCapacityError() bool }
	return errors.As(err, &marker) && marker.IsModelCapacityError()
}

func (m *Manager) annotatePoolCooldownTerminalError(
	ctx context.Context, opts cliproxyexecutor.Options, providers []string, model string, err error,
) error {
	if ctx == nil {
		ctx = context.Background()
	}
	status := statusCodeFromError(err)
	overload := (status == http.StatusBadGateway || status == http.StatusServiceUnavailable) &&
		retryAfterFromError(err) != nil
	failedID, _ := ctx.Value(poolFailedAuthKey{}).(string)
	unauthorizedProbe := status == http.StatusUnauthorized && failedID != ""
	if m == nil || m.HomeEnabled() || (status != http.StatusTooManyRequests && !overload && !unauthorizedProbe) ||
		isRequestStopError(err) || isRequestScopedError(err) || isRequestInvalidError(err) {
		return err
	}
	var cooldown interface{ IsModelCooldown() bool }
	if errors.As(err, &cooldown) && cooldown.IsModelCooldown() {
		return err
	}
	if !retryDirectiveAllowsRedispatch(executionDispositionForError(err, cliproxyexecutor.DispatchPhaseMaybeSent)) {
		return err
	}
	now := time.Now()
	var earliest time.Time
	ready, timed429 := false, false
	m.visitCooldownCandidates(
		ctx, opts, providers, model, func(auth *Auth, stateModel string) bool {
			blocked, reason, next := isAuthBlockedForModel(auth, stateModel, now)
			if (overload || unauthorizedProbe) && failedID != "" && auth.ID == failedID {
				if wait := retryAfterFromError(err); wait != nil && *wait > 0 && (!blocked || !next.IsZero()) {
					deadline := now.Add(*wait)
					if deadline.After(next) {
						next = deadline
					}
				}
				blocked = true
			}
			if !blocked {
				ready = true
				return false
			}
			if !next.After(now) {
				return true
			}
			if earliest.IsZero() || next.Before(earliest) {
				earliest = next
			}
			state, _ := findModelState(auth, stateModel)
			timed429 = timed429 || reason == blockReasonCooldown ||
				(state != nil &&
					state.Unavailable && state.NextRetryAfter.Equal(next) && isModelCapacityError(state.LastError))
			return true
		},
	)
	if unauthorizedProbe {
		if ready {
			return &poolCooldownTerminalError{cause: err}
		}
		return err
	}
	if overload {
		if ready {
			return &poolCooldownTerminalError{cause: err}
		}
		if !earliest.IsZero() {
			return &poolCooldownTerminalError{cause: err, retryAfter: earliest.Sub(now)}
		}
		return err
	}
	if ready || !timed429 || earliest.IsZero() {
		return err
	}
	return &poolCooldownTerminalError{cause: err, retryAfter: earliest.Sub(now), modelCooldown: true}
}

// AnnotatePoolRetryAfter applies pool timing to the execution target captured by the caller.
func (m *Manager) AnnotatePoolRetryAfter(
	ctx context.Context,
	opts cliproxyexecutor.Options,
	providers []string,
	model string,
	err error,
	failedAuthID ...string,
) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if len(failedAuthID) > 0 && failedAuthID[0] != "" {
		ctx = context.WithValue(ctx, poolFailedAuthKey{}, failedAuthID[0])
	}
	return m.annotatePoolCooldownTerminalError(ctx, opts, providers, model, err)
}

type poolFailedAuthKey struct{}
type poolRouteProvidersKey struct{}

func retryAfterFromHeaders(headers http.Header, now time.Time) *time.Duration {
	for _, entry := range []struct {
		name string
		unit time.Duration
	}{{"Retry-After", time.Second}, {"Retry-After-Ms", time.Millisecond}} {
		for name, values := range headers {
			if !strings.EqualFold(name, entry.name) {
				continue
			}
			for _, raw := range values {
				raw = strings.TrimSpace(raw)
				if value, err := strconv.ParseFloat(raw, 64); err == nil && value >= 0 &&
					value < float64(int64(1<<63-1))/float64(entry.unit) {
					return new(time.Duration(value * float64(entry.unit)))
				}
				if entry.unit == time.Second {
					if deadline, err := http.ParseTime(raw); err == nil {
						return new(max(deadline.Sub(now), 0))
					}
				}
			}
		}
	}
	return nil
}

type retryRoundContextKey struct{}

// retryRoundState belongs to one synchronous selection round, not an executor session.
type retryRoundState struct {
	round, defaultRetry, maxCredentials int
	attempted                           map[string]struct{}
	creditsEligible                     map[string]struct{}
	refused                             map[string]struct{}
	homeLimit                           int
	homeWait                            time.Duration
	upstreamErr                         error
	homeAuthority                       bool
	hasHomeWait                         bool
	homeStopped                         bool
}

func retryRoundFromContext(ctx context.Context) *retryRoundState {
	if ctx == nil {
		return nil
	}
	state, _ := ctx.Value(retryRoundContextKey{}).(*retryRoundState)
	return state
}

func (s *retryRoundState) observeUpstreamError(err error, disposition cliproxyexecutor.ExecutionDisposition) {
	if s != nil && err != nil && disposition.DispatchPhase != cliproxyexecutor.DispatchPhaseNotSent {
		s.upstreamErr = err
	}
}

func canReselectAfterCredentialRefusal(opts cliproxyexecutor.Options, err error) bool {
	termination, ok := errors.AsType[*cliproxyexecutor.RequestTerminatedError](err)
	return ok && termination != nil && termination.CredentialOnly && pinnedAuthIDFromMetadata(opts.Metadata) == ""
}

func (s *retryRoundState) rememberCredentialRefusal(id string, err error) error {
	if s == nil {
		return err
	}
	if s.refused == nil {
		s.refused = make(map[string]struct{})
	}
	s.refused[id] = struct{}{}
	if s.upstreamErr != nil {
		return s.upstreamErr
	}
	return err
}

func (s *retryRoundState) preferredError(err error) error {
	if s == nil || err == nil || s.upstreamErr == nil || errors.Is(err, s.upstreamErr) ||
		errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		isRequestStopError(err) || isRequestScopedError(err) || isRequestInvalidError(err) {
		return err
	}
	disposition := executionDispositionForError(err, cliproxyexecutor.DispatchPhaseNotSent)
	_, typed := errors.AsType[cliproxyexecutor.ExecutionDispositionError](err)
	current, _ := errors.AsType[*Error](err)
	if typed && disposition.DispatchPhase != cliproxyexecutor.DispatchPhaseNotSent &&
		(current == nil || current.executionState().DispatchPhase != "") {
		return err
	}
	// 返回上游原因，重放许可和当前等待时间仍由最后一次失败决定
	disposition.DispatchPhase = cliproxyexecutor.DispatchPhaseNotSent
	var preferred error
	if statusCodeFromError(s.upstreamErr) == 0 && current != nil {
		preferred = &errorWithCause{
			base: errorForResultWithDisposition(err, disposition, 0), cause: s.upstreamErr,
		}
	} else {
		upstream := errorForResultWithDisposition(s.upstreamErr, disposition, 0)
		upstream.executionState().cause = s.upstreamErr
		preferred = upstream
	}
	if IsTerminalAuthError(err) {
		preferred = NewTerminalAuthError(errorForResultWithDisposition(err, disposition, 0), preferred)
	}
	if remote, ok := errors.AsType[*homeDispatchRetryAfterError](err); ok {
		copyRemote := *remote
		copyRemote.cause = preferred
		return &copyRemote
	}
	if retryAfter := retryAfterFromError(err); retryAfter != nil {
		return &homeDispatchRetryAfterError{cause: preferred, retryAfter: *retryAfter}
	}
	return preferred
}

func effectiveRequestRetryLimit(auth *Auth, fallback int) int {
	if value, present := auth.RequestRetryOverride(); present {
		return value
	}
	return max(fallback, 0)
}

func (s *retryRoundState) observeHomeLimit(value *int, auth *Auth, pinned bool) {
	if s == nil {
		return
	}
	if pinned && auth != nil {
		if override, present := auth.RequestRetryOverride(); present {
			if value != nil {
				override = min(override, max(*value, 0))
			}
			value = &override
		}
	}
	if value != nil {
		s.homeLimit, s.homeAuthority = max(*value, 0), true
	} else if !s.homeAuthority && auth != nil {
		limit := effectiveRequestRetryLimit(auth, s.defaultRetry)
		if s.homeLimit < 0 || limit > s.homeLimit {
			s.homeLimit = limit
		}
	}
}

//goland:noinspection GoUnnecessarilyExportedIdentifiers
const ExcludedAuthIDsMetadataKey = "excluded_auth_ids"

func excludedAuthIDs(opts cliproxyexecutor.Options) map[string]struct{} {
	ids := make(map[string]struct{})
	add := func(id string) {
		if id = strings.TrimSpace(id); id != "" {
			ids[id] = struct{}{}
		}
	}
	switch value := opts.Metadata[ExcludedAuthIDsMetadataKey].(type) {
	case []string:
		for _, id := range value {
			add(id)
		}
	case []any:
		for _, id := range value {
			if text, ok := id.(string); ok {
				add(text)
			}
		}
	case map[string]struct{}:
		for id := range value {
			add(id)
		}
	case map[string]bool:
		for id, enabled := range value {
			if enabled {
				add(id)
			}
		}
	}
	return ids
}

func homeDispatchConstraints(ctx context.Context, opts cliproxyexecutor.Options) home.AuthDispatchConstraints {
	excluded := excludedAuthIDs(opts)
	constraints := home.AuthDispatchConstraints{
		PinnedAuthID: pinnedAuthIDFromMetadata(opts.Metadata), CredentialPolicy: credentialPolicyFromContext(ctx),
	}
	if ownerID := requestOwnerAuthID(ctx); ownerID != "" {
		constraints.PinnedAuthID = ownerID
	}
	if state := retryRoundFromContext(ctx); state != nil {
		constraints.RetryRound = state.round
		for id := range state.attempted {
			excluded[id] = struct{}{}
		}
		for id := range state.refused {
			excluded[id] = struct{}{}
		}
	}
	for id := range excluded {
		constraints.ExcludedAuthIDs = append(constraints.ExcludedAuthIDs, id)
	}
	sort.Strings(constraints.ExcludedAuthIDs)
	return constraints
}

type homeConstraintsDispatcher interface {
	RPopAuthWithConstraints(context.Context, string, string, http.Header, int, home.AuthDispatchConstraints) (
		[]byte,
		error,
	)
}

type homeDispatchRetryAfterError struct {
	modelCooldown bool
	cause         error
	requestRetry  *int
	retryAfter    time.Duration
}

func (e *homeDispatchRetryAfterError) IsModelCooldown() bool {
	return e != nil && e.modelCooldown && statusCodeFromError(e.cause) == http.StatusTooManyRequests
}

func (e *homeDispatchRetryAfterError) Error() string { return e.cause.Error() }

//goland:noinspection GoUnnecessarilyExportedIdentifiers
func (e *homeDispatchRetryAfterError) Unwrap() error { return e.cause }

//goland:noinspection GoUnnecessarilyExportedIdentifiers
func (e *homeDispatchRetryAfterError) RetryAfter() *time.Duration { return &e.retryAfter }

func (s *retryRoundState) observeHomeError(err error) {
	if s == nil {
		return
	}
	if remote, ok := errors.AsType[*homeDispatchRetryAfterError](err); ok {
		s.observeHomeLimit(remote.requestRetry, nil, false)
		if isHomeCooldownError(err) {
			s.homeWait, s.hasHomeWait = remote.retryAfter, true
		}
	}
	var authErr *Error
	if errors.As(err, &authErr) && authErr.Code == "auth_unavailable" {
		s.homeWait, s.hasHomeWait = 0, true
	}
}

func retryRoundStateEligible(auth *Auth, model string, now time.Time) (time.Time, bool) {
	blocked, reason, next := isAuthBlockedForModel(auth, model, now)
	if !blocked {
		return time.Time{}, true
	}
	if reason == blockReasonDisabled || next.IsZero() {
		return time.Time{}, false
	}
	eligible := func(err *Error, quota bool) bool {
		if err == nil {
			return quota
		}
		if err.executionState().DispatchPhase == "" && err.executionState().Outcome == "" &&
			err.executionState().RetryDirective == "" &&
			err.executionState().EffectScope == "" {
			switch err.HTTPStatus {
			case http.StatusBadRequest, http.StatusUnauthorized, http.StatusPaymentRequired, http.StatusNotFound:
				return false
			}
		}
		return retryDirectiveAllowsCooldownRetry(
			executionDispositionForError(
				err, cliproxyexecutor.DispatchPhaseMaybeSent,
			),
		)
	}
	if auth.Unavailable && auth.NextRetryAfter.After(now) {
		return next, eligible(auth.LastError, auth.Quota.Exceeded)
	}
	state, _ := findModelState(auth, model)
	if state != nil && state.Unavailable && state.NextRetryAfter.After(now) {
		return next, eligible(state.LastError, state.Quota.Exceeded)
	}
	return next, false
}

func isHomeCooldownError(err error) bool {
	var remote *homeDispatchRetryAfterError
	var cause *Error
	return errors.As(err, &remote) && errors.As(remote.cause, &cause) && cause.Code == "model_cooldown"
}

func (s *retryRoundState) observeHomeAttempt(err error) {
	if s == nil || err == nil {
		return
	}
	wait := time.Duration(0)
	if retryAfter := retryAfterFromError(err); retryAfter != nil {
		wait = *retryAfter
	}
	if !s.hasHomeWait || wait < s.homeWait {
		s.homeWait, s.hasHomeWait = wait, true
	}
}
