package auth

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	credentialfile "github.com/Pyrokine/CLIProxyAPI/v6/internal/auth"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/home"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	log "github.com/sirupsen/logrus"
)

const (
	antigravityTOSCode      = "antigravity_tos_violation"
	antigravityTOSPauseCode = "antigravity_tos_pause"
	antigravityTOSMessage   = "credential suspended by Antigravity for a terms-of-service violation"
)

// IsNativeAntigravityOAuth checks the credential identity independently of the request target.
func IsNativeAntigravityOAuth(a *Auth) bool {
	return a != nil && strings.EqualFold(strings.TrimSpace(a.Provider), "antigravity") &&
		executorKeyFromAuth(a) == "antigravity" && authAttribute(a, "compat_name") == "" &&
		authAttribute(a, "provider_key") == "" && !IsPluginVirtualAuth(a) &&
		a.AuthSourceKind() != AuthSourceConfig && a.AuthKind() == AuthKindOAuth &&
		authAttribute(a, AttributeAPIKey) == "" && authMetadataString(a, AttributeAPIKey) == "" &&
		(authMetadataString(a, "access_token") != "" || authMetadataString(a, "refresh_token") != "")
}

// HasAntigravityTOSViolation reports a persisted stop bound to this OAuth grant.
func HasAntigravityTOSViolation(a *Auth) bool {
	if a == nil {
		return false
	}
	binding := authMetadataString(a, antigravityTOSCode)
	return binding != "" && IsNativeAntigravityOAuth(a) && binding == credentialBindingSHA256(a)
}

// restoreAntigravityTOSState preserves an administrator's independent disabled setting.
func restoreAntigravityTOSState(a *Auth) {
	if !HasAntigravityTOSViolation(a) {
		return
	}
	a.Status = StatusDisabled
	a.Unavailable = true
	a.NextRetryAfter = time.Time{}
	a.NextRefreshAfter = time.Time{}
	a.LastError = (&Error{Code: antigravityTOSCode, Message: antigravityTOSMessage, HTTPStatus: http.StatusForbidden}).
		WithExecutionDisposition(antigravityTOSViolation{}.ExecutionDisposition(), a.StateGeneration)
	a.StatusMessage = antigravityTOSMessage
	if a.Disabled {
		a.StatusMessage = "disabled via management API"
	}
	a.StateEffectScope = cliproxyexecutor.StateEffectScopeCredential
	a.StateEffectKey = a.ID
}

type antigravityTOSEnableKey struct{}

// WithAntigravityTOSReenable marks an explicit enable operation on the authorized status API.
func WithAntigravityTOSReenable(ctx context.Context) context.Context {
	return context.WithValue(ctx, antigravityTOSEnableKey{}, true)
}

func mergeAntigravityTOSState(previous, next *Auth) {
	if HasAntigravityTOSViolation(previous) && IsNativeAntigravityOAuth(next) &&
		authMetadataString(previous, antigravityTOSCode) == credentialBindingSHA256(next) {
		if next.Metadata == nil {
			next.Metadata = make(map[string]any)
		}
		next.Metadata[antigravityTOSCode] = previous.Metadata[antigravityTOSCode]
		if previous.Disabled {
			next.Disabled = true
		}
	}
	restoreAntigravityTOSState(next)
}

func clearAntigravityTOSOnEnable(ctx context.Context, next *Auth, requestedDisabled bool) bool {
	if requestedDisabled || ctx == nil || ctx.Value(antigravityTOSEnableKey{}) != true ||
		!HasAntigravityTOSViolation(next) {
		return false
	}
	delete(next.Metadata, antigravityTOSCode)
	next.Disabled = false
	next.NextRefreshAfter = time.Time{}
	next.ResetAuthority = ""
	next.Quota.ResetAuthority = ""
	clearAuthState(next, time.Now(), StateResetAuthorityOperator)
	return true
}

// antigravityTOSPause is guarded by Manager.mu. The generation belongs to the configured policy.
type antigravityTOSPause struct {
	generation uint64
	window     time.Duration
	until      time.Time
}

func (p *antigravityTOSPause) configure(cfg *config.Config) {
	window := time.Duration(0)
	if !cfg.Home.Enabled {
		var err error
		window, err = cfg.Antigravity.TOSPauseDuration()
		if err != nil {
			log.Warn(err)
		}
	}
	if p.window != window {
		p.window = window
		p.generation++
		p.until = time.Time{}
	}
}

func antigravityTOSHomeScoped(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	scope, scoped := home.ClientScopeFromContext(ctx)
	return scoped && scope.Enabled
}

// CheckAntigravityTOS returns the current pause generation for a trusted native dispatch.
func (a *Auth) CheckAntigravityTOS(ctx context.Context) (uint64, error) {
	if !IsNativeAntigravityOAuth(a) || antigravityTOSHomeScoped(ctx) {
		return 0, nil
	}
	m := a.creditsHintManager
	if m == nil {
		return 0, nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.HomeEnabled() {
		return 0, nil
	}
	current := m.auths[a.ID]
	if HasAntigravityTOSViolation(current) {
		err := &Error{Code: antigravityTOSCode, Message: antigravityTOSMessage, HTTPStatus: http.StatusForbidden}
		return 0, err.WithExecutionDisposition(antigravityTOSPreflightDisposition(), 0)
	}
	if m.antigravityPause.window > 0 && time.Now().Before(m.antigravityPause.until) {
		err := &Error{
			Code:       antigravityTOSPauseCode,
			Message:    "Antigravity requests are temporarily paused after a terms-of-service denial",
			HTTPStatus: http.StatusServiceUnavailable,
		}
		return 0, err.WithExecutionDisposition(antigravityTOSPreflightDisposition(), 0)
	}
	return m.antigravityPause.generation, nil
}

func isAntigravityTOSPreflightResult(result Result) bool {
	return !result.Success && result.Error != nil && strings.EqualFold(
		strings.TrimSpace(result.Provider), "antigravity",
	) &&
		result.Disposition.DispatchPhase == cliproxyexecutor.DispatchPhaseNotSent &&
		(result.Error.Code == antigravityTOSPauseCode || result.Error.Code == antigravityTOSCode)
}

func antigravityTOSPreflightDisposition() cliproxyexecutor.ExecutionDisposition {
	return cliproxyexecutor.ExecutionDisposition{
		DispatchPhase: cliproxyexecutor.DispatchPhaseNotSent,
		Outcome:       cliproxyexecutor.ExecutionOutcomeRejectedBeforeProcessing,
		EffectScope:   cliproxyexecutor.StateEffectScopeRequest, RetryDirective: cliproxyexecutor.RetryDirectiveNoRetry,
	}
}

// antigravityTOSViolation is issued only after validating a complete native 403 response.
type antigravityTOSViolation struct {
	error
	pauseGeneration uint64
}

func (e antigravityTOSViolation) Unwrap() error { return e.error }

func (e antigravityTOSViolation) ExecutionDisposition() cliproxyexecutor.ExecutionDisposition {
	return cliproxyexecutor.ExecutionDisposition{
		DispatchPhase:  cliproxyexecutor.DispatchPhaseResponseStarted,
		Outcome:        cliproxyexecutor.ExecutionOutcomeRejectedBeforeProcessing,
		EffectScope:    cliproxyexecutor.StateEffectScopeCredential,
		RetryDirective: cliproxyexecutor.RetryDirectiveNoRetry,
	}
}

// NewAntigravityTOSViolation wraps the provider's sanitized terms-of-service denial.
func NewAntigravityTOSViolation(err error, pauseGeneration uint64) error {
	return antigravityTOSViolation{error: err, pauseGeneration: pauseGeneration}
}

// ReportAntigravityTOSViolation records native probes and direct HTTP responses that have no routed Result.
func (a *Auth) ReportAntigravityTOSViolation(ctx context.Context, err error) {
	if a != nil && a.creditsHintManager != nil && !antigravityTOSHomeScoped(ctx) {
		a.creditsHintManager.MarkResult(
			ctx, executionResult(a, "antigravity", "", err, cliproxyexecutor.DispatchPhaseResponseStarted),
		)
	}
}

func antigravityTOSResult(result Result) (antigravityTOSViolation, bool) {
	if result.Success || !strings.EqualFold(strings.TrimSpace(result.Provider), "antigravity") ||
		statusCodeFromResult(result.Error) != http.StatusForbidden || !result.generationSnapshot.valid {
		return antigravityTOSViolation{}, false
	}
	if d := result.Disposition; d.DispatchPhase != cliproxyexecutor.DispatchPhaseResponseStarted ||
		d.Outcome != cliproxyexecutor.ExecutionOutcomeRejectedBeforeProcessing ||
		d.EffectScope != cliproxyexecutor.StateEffectScopeCredential ||
		d.RetryDirective != cliproxyexecutor.RetryDirectiveNoRetry {
		return antigravityTOSViolation{}, false
	}
	return errors.AsType[antigravityTOSViolation](result.Error)
}

func (m *Manager) markAntigravityTOSLocked(a *Auth, now time.Time) {
	a.Metadata[antigravityTOSCode] = credentialBindingSHA256(a)
	a.StateGeneration = nextStateGeneration(a.StateGeneration)
	restoreAntigravityTOSState(a)
	a.Generation = m.nextAuthGenerationLocked()
	a.credentialGeneration = a.Generation
	a.UpdatedAt = now
	m.notifyAuthChangeLocked(a.ID)
}

func (p *antigravityTOSPause) arm(generation uint64, now time.Time) {
	if p.window > 0 && p.generation == generation && !now.Before(p.until) {
		p.until = now.Add(p.window)
	}
}

func (m *Manager) persistAntigravityTOS(ctx context.Context, before, stopped *Auth) (bool, error) {
	if authPersistenceSkipped(ctx, stopped) {
		return false, nil
	}
	unlockPersistence, err := m.lockPersistence(ctx)
	if err != nil {
		return false, err
	}
	defer unlockPersistence()
	if path := authPersistedPath(before); path != "" {
		version := persistedVersionFromAuthAttributes(before)
		if version == nil {
			version = m.persistedAuthVersion(before.ID)
		}
		if version == nil || filepath.Clean(version.Path) != filepath.Clean(path) || version.SHA256 == [32]byte{} {
			expected, err := PersistedVersionForAuth(path, before)
			if err != nil {
				return false, err
			}
			version = &expected
		}
		fileCtx, unlockFile, err := credentialfile.LockTokenFileMutation(ctx, path)
		if err != nil {
			return false, err
		}
		defer unlockFile()
		current, err := ReadPersistedVersion(path)
		if err != nil {
			return false, err
		}
		if current.SHA256 != version.SHA256 {
			return false, errRefreshPersistedVersionChanged
		}
		return m.persistLocked(fileCtx, stopped, false, false, 0)
	}
	return m.persistLocked(ctx, stopped, false, false, 0)
}
