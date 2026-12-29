package management

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode"

	codexauth "github.com/Pyrokine/CLIProxyAPI/v6/internal/auth/codex"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/quota"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

const codexRateLimitResetCreditsConsumeDefaultURL = "https://chatgpt.com/backend-api/wham/" +
	"rate-limit-reset-credits/" +
	"consume"

var codexRateLimitResetCreditsConsumeURL = codexRateLimitResetCreditsConsumeDefaultURL

type codexResetSelection struct {
	CreditID  string
	RequestID string
	Target    quota.RefreshTarget
}

type codexResetAttemptKey struct{ AuthID, RequestID string }
type codexResetAttempt struct{ CreditID, Phase string }
type codexResetSubmissionError struct{ error }

func (e *codexResetSubmissionError) Unwrap() error { return e.error }

// Quota exceeded toggles

func (h *Handler) GetSwitchProject(c *gin.Context) {
	cfg := h.configSnapshot()
	// configSnapshot may be nil for a handler created without runtime configuration.
	// noinspection GoDfaConstantCondition
	c.JSON(200, gin.H{"switch-project": cfg != nil && cfg.QuotaExceeded.SwitchProject})
}
func (h *Handler) PutSwitchProject(c *gin.Context) {
	updateConfigField(h, c, func(cfg *config.Config, v bool) { cfg.QuotaExceeded.SwitchProject = v })
}

func (h *Handler) GetSwitchPreviewModel(c *gin.Context) {
	cfg := h.configSnapshot()
	// configSnapshot may be nil for a handler created without runtime configuration.
	// noinspection GoDfaConstantCondition
	c.JSON(200, gin.H{"switch-preview-model": cfg != nil && cfg.QuotaExceeded.SwitchPreviewModel})
}
func (h *Handler) PutSwitchPreviewModel(c *gin.Context) {
	updateConfigField(h, c, func(cfg *config.Config, v bool) { cfg.QuotaExceeded.SwitchPreviewModel = v })
}

// ResetQuota consumes a Codex reset credit before clearing local quota and cooldown state.
func (h *Handler) ResetQuota(c *gin.Context) {
	h.resetQuota(c, true)
}

// ResetCooldown clears only local quota and cooldown routing state.
func (h *Handler) ResetCooldown(c *gin.Context) {
	h.resetQuota(c, false)
}

func (h *Handler) resetQuota(c *gin.Context, consumeCodexCredit bool) {
	if h.authManager == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "core auth manager unavailable"})
		return
	}

	var req struct {
		AuthIndex string          `json:"auth_index"`
		CreditID  json.RawMessage `json:"credit_id"`
		RequestID json.RawMessage `json:"redeem_request_id"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(managementBodyErrorStatus(c, err), gin.H{"error": "invalid request body"})
		return
	}

	selected := len(req.CreditID) > 0 || len(req.RequestID) > 0
	var creditID, requestID string
	if selected && (json.Unmarshal(req.CreditID, &creditID) != nil || json.Unmarshal(
		req.RequestID, &requestID,
	) != nil ||
		strings.TrimSpace(creditID) == "" || strings.TrimSpace(requestID) == "" ||
		len(creditID) > 256 || len(requestID) > 256 ||
		strings.IndexFunc(creditID, unicode.IsControl) >= 0 || strings.IndexFunc(requestID, unicode.IsControl) >= 0) {
		rejectMutation(c.Request.Context())
		c.JSON(
			http.StatusBadRequest,
			gin.H{"error": "credit_id and redeem_request_id must be supplied together as non-empty identifiers"},
		)
		return
	}
	authIndex := strings.TrimSpace(req.AuthIndex)
	if authIndex == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "auth_index is required"})
		return
	}

	auth := h.authByIndex(authIndex)
	if auth == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "auth not found"})
		return
	}

	if selected && (!consumeCodexCredit || !strings.EqualFold(strings.TrimSpace(auth.Provider), "codex")) {
		rejectMutation(c.Request.Context())
		c.JSON(http.StatusBadRequest, gin.H{"error": "credit selection requires a Codex quota reset"})
		return
	}
	var attemptKey codexResetAttemptKey
	resetContext := c.Request.Context()
	consumed := false
	respondError := func(status int, message string) {
		body := gin.H{"error": message}
		if consumed {
			body["consumed"] = true
			body["phase"] = "local_cleanup"
			body["auth_index"] = authIndex
		}
		failMutation(c.Request.Context())
		c.JSON(status, body)
	}
	var expected *coreauth.Auth
	if consumeCodexCredit && strings.EqualFold(strings.TrimSpace(auth.Provider), "codex") {
		if _, busy := h.quotaResetInFlight.LoadOrStore(auth.ID, struct{}{}); busy {
			c.JSON(http.StatusConflict, gin.H{"error": "Codex reset is already in progress"})
			return
		}
		defer h.quotaResetInFlight.Delete(auth.ID)
		if selected {
			attemptKey = codexResetAttemptKey{auth.ID, requestID}
			if value, exists := h.quotaResetInFlight.Load(attemptKey); exists {
				attempt := value.(codexResetAttempt)
				if attempt.CreditID != creditID {
					c.JSON(
						http.StatusConflict,
						gin.H{"error": "redeem_request_id was already used for a different credit"},
					)
				} else if attempt.Phase == "completed" {
					c.JSON(
						http.StatusOK,
						gin.H{"status": "ok", "auth_index": authIndex, "consumed": true, "phase": "completed"},
					)
				} else {
					c.JSON(
						http.StatusConflict, gin.H{
							"error":      "the previous redemption must be reconciled without replay",
							"auth_index": authIndex, "phase": attempt.Phase,
							"consumed": attempt.Phase == "local_cleanup", "uncertain": attempt.Phase == "uncertain",
						},
					)
				}
				return
			}
		}
		expected = auth.Clone()
		cfg := h.configSnapshot()
		ctx, cancel := context.WithTimeout(resetContext, defaultAPICallTimeout)
		defer cancel()
		resetContext = ctx
		probe, errProbe := h.probeCodexResetCredits(ctx, cfg, expected)
		if errProbe != nil {
			c.JSON(
				http.StatusBadGateway,
				gin.H{"error": fmt.Sprintf("failed to check Codex reset credits: %v", errProbe)},
			)
			return
		}
		if probe.Availability != "available" {
			c.JSON(http.StatusConflict, gin.H{"error": "Codex reset credits are " + probe.Availability})
			return
		}
		var selection []codexResetSelection
		if selected {
			if err := quota.ValidateCodexResetCredit(probe.Data, creditID, time.Now().UTC()); err != nil {
				rejectMutation(c.Request.Context())
				c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
				return
			}
			selection = []codexResetSelection{{CreditID: creditID, RequestID: requestID, Target: probe.target}}
		}
		if err := h.consumeCodexResetCredit(ctx, cfg, expected, probe.Data, selection...); err != nil {
			response := gin.H{"error": fmt.Sprintf("failed to consume Codex reset credit: %v", err)}
			if _, uncertain := errors.AsType[*codexResetSubmissionError](err); uncertain {
				response["phase"], response["uncertain"] = "uncertain", true
				if selected {
					h.quotaResetInFlight.Store(attemptKey, codexResetAttempt{creditID, "uncertain"})
				}
			}
			c.JSON(http.StatusBadGateway, response)
			return
		}
		consumed = true
		// Terminal request records remain for this Handler's lifetime; duplicates never redeem again.
		if selected {
			h.quotaResetInFlight.Store(attemptKey, codexResetAttempt{creditID, "local_cleanup"})
		}
		if !h.codexResetBindingCurrent(expected, cfg) {
			respondError(
				http.StatusConflict,
				"credential or proxy changed after Codex reset; local cooldown was retained",
			)
			return
		}
	}

	var updated *coreauth.Auth
	var models []string
	var err error
	if consumeCodexCredit {
		if expected != nil {
			resetContext = coreauth.WithQuotaResetCredential(resetContext, expected)
		}
		updated, models, err = h.authManager.ResetQuota(resetContext, auth.ID)
	} else {
		updated, models, err = h.authManager.ResetCooldown(resetContext, auth.ID)
	}
	if err != nil {
		respondError(
			http.StatusInternalServerError,
			fmt.Sprintf("failed to clear local routing state: %v", err),
		)
		return
	}
	if updated == nil {
		respondError(http.StatusNotFound, "auth not found")
		return
	}
	updated.EnsureIndex()

	if len(models) > 0 || expected != nil && updated.Generation != expected.Generation {
		RecordMutationEffect(c.Request.Context(), "credential.published", "credential")
	}
	response := gin.H{"status": "ok", "auth_index": updated.Index, "models": models}
	if consumed {
		response["consumed"] = true
		response["phase"] = "completed"
	}
	if selected && consumed {
		h.quotaResetInFlight.Store(attemptKey, codexResetAttempt{creditID, "completed"})
	}
	CompleteMutation(c.Request.Context())
	c.JSON(http.StatusOK, response)
}

func (h *Handler) consumeCodexResetCredit(
	ctx context.Context,
	cfg *config.Config,
	auth *coreauth.Auth,
	creditData json.RawMessage,
	selected ...codexResetSelection,
) (retErr error) {
	submitted := false
	defer func() {
		if submitted && retErr != nil {
			retErr = &codexResetSubmissionError{retErr}
		}
	}()
	token, err := h.resolveTokenForAuth(ctx, cfg, auth)
	if err != nil {
		return err
	}
	if strings.TrimSpace(token) == "" {
		return fmt.Errorf("auth token not found")
	}
	if errContext := ctx.Err(); errContext != nil {
		return errContext
	}
	if !h.codexResetBindingCurrent(auth, cfg) {
		return fmt.Errorf("credential or proxy changed before Codex reset")
	}
	availability, err := quota.CodexResetCreditAvailability(creditData, time.Now().UTC())
	if err != nil {
		return fmt.Errorf("check Codex reset before submission: %w", err)
	}
	if availability != "available" {
		return fmt.Errorf("codex reset eligibility changed before submission: %s", availability)
	}

	payload := map[string]string{"redeem_request_id": uuid.NewString()}
	if len(selected) > 0 {
		selection := selected[0]
		if !h.codexResetQuotaTargetCurrent(selection.Target) {
			return fmt.Errorf("quota binding changed before Codex reset")
		}
		if err := quota.ValidateCodexResetCredit(creditData, selection.CreditID, time.Now().UTC()); err != nil {
			return err
		}
		payload["credit_id"], payload["redeem_request_id"] = selection.CreditID, selection.RequestID
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("encode reset request: %w", err)
	}

	req, err := http.NewRequestWithContext(
		ctx, http.MethodPost, codexRateLimitResetCreditsConsumeURL, bytes.NewReader(body),
	)
	if err != nil {
		return fmt.Errorf("build reset request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(token))
	if accountID := codexResetAccountID(auth); accountID != "" {
		req.Header.Set("Chatgpt-Account-Id", accountID)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set(
		"User-Agent",
		"codex-tui/0.149.1 (Mac OS 26.5.2; arm64) iTerm.app/3.6.11 (codex-tui; 0.149.1)",
	)

	client := &http.Client{Timeout: defaultAPICallTimeout, Transport: h.apiCallTransport(cfg, auth, "")}
	submitted = true
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("request reset credit: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("upstream returned status %d", resp.StatusCode)
	}
	var confirmation struct {
		Code string `json:"code"`
	}
	confirmationBody, err := io.ReadAll(io.LimitReader(resp.Body, (16<<10)+1))
	if err != nil {
		return fmt.Errorf("read reset credit confirmation: %w", err)
	}
	if len(confirmationBody) > 16<<10 {
		return fmt.Errorf("reset credit confirmation is too large")
	}
	if err = json.Unmarshal(confirmationBody, &confirmation); err != nil {
		return fmt.Errorf("decode reset credit confirmation: %w", err)
	}
	if confirmation.Code != "reset" && confirmation.Code != "already_redeemed" {
		return fmt.Errorf("upstream did not confirm reset credit consumption")
	}
	if confirmation.Code == "reset" {
		RecordMutationEffect(ctx, "quota.consumed", "quota")
	}
	return nil
}

type codexResetCreditProbe struct {
	Purpose      string          `json:"purpose"`
	AuthIndex    string          `json:"auth_index"`
	Generation   uint64          `json:"generation"`
	CheckedAt    time.Time       `json:"checked_at"`
	Availability string          `json:"availability"`
	Data         json.RawMessage `json:"data"`
	target       quota.RefreshTarget
}

func (h *Handler) probeCodexResetCredits(
	ctx context.Context,
	cfg *config.Config,
	auth *coreauth.Auth,
) (codexResetCreditProbe, error) {
	if h.quotaScheduler == nil {
		return codexResetCreditProbe{}, fmt.Errorf("native quota probe is unavailable")
	}
	if auth == nil || !strings.EqualFold(strings.TrimSpace(auth.Provider), "codex") ||
		auth.Disabled || auth.Status == coreauth.StatusDisabled || !h.codexResetBindingCurrent(auth, cfg) {
		return codexResetCreditProbe{}, fmt.Errorf("codex credential is unavailable or changed")
	}
	accountID := codexResetAccountID(auth)
	if len(accountID) > 256 || strings.IndexFunc(accountID, unicode.IsControl) >= 0 {
		return codexResetCreditProbe{}, fmt.Errorf("invalid Codex account identity")
	}
	targets, _ := h.quotaScheduler.ResolveRefreshTargets(nil)
	var target quota.RefreshTarget
	matched := false
	for _, candidate := range targets {
		if candidate.Type != quota.TypeCodex || candidate.AuthIndex != auth.Index {
			continue
		}
		if matched || candidate.Disabled {
			return codexResetCreditProbe{}, fmt.Errorf("codex quota target is ambiguous or disabled")
		}
		target, matched = candidate, true
	}
	if !matched {
		return codexResetCreditProbe{}, fmt.Errorf("codex quota target is unavailable")
	}
	probe := h.quotaScheduler.ProbeTarget(quota.WithCodexResetCreditProbe(ctx), target)
	if probe.Outcome != quota.ProbeOutcomePassed {
		return codexResetCreditProbe{}, fmt.Errorf("codex reset credit query did not complete: %s", probe.Error)
	}
	if !h.codexResetBindingCurrent(auth, cfg) {
		return codexResetCreditProbe{}, fmt.Errorf(
			"credential or proxy changed during Codex reset credit query",
		)
	}
	checkedAt := time.Now().UTC()
	availability, err := quota.CodexResetCreditAvailability(probe.Data, checkedAt)
	if err != nil {
		return codexResetCreditProbe{}, err
	}
	var payload map[string]json.RawMessage
	if err = json.Unmarshal(probe.Data, &payload); err != nil {
		return codexResetCreditProbe{}, err
	}
	data := make(map[string]json.RawMessage)
	for _, field := range []string{
		"rate_limit_reset_credits", "rateLimitResetCredits", "rate_limit_reset_credits_details",
		"rateLimitResetCreditsDetails",
	} {
		if value, exists := payload[field]; exists {
			data[field] = value
		}
	}
	encoded, err := json.Marshal(data)
	if err != nil {
		return codexResetCreditProbe{}, err
	}
	return codexResetCreditProbe{
		Purpose: quota.CodexResetCreditProbePurpose, AuthIndex: auth.Index,
		Generation: target.Generation, CheckedAt: checkedAt, Availability: availability, Data: encoded, target: target,
	}, nil
}

func (h *Handler) codexResetQuotaTargetCurrent(expected quota.RefreshTarget) bool {
	if h.quotaScheduler == nil {
		return false
	}
	targets, _ := h.quotaScheduler.ResolveRefreshTargets([]string{expected.EntryKey})
	return len(targets) == 1 && targets[0].EntryKey == expected.EntryKey &&
		targets[0].Generation == expected.Generation && targets[0].AuthIndex == expected.AuthIndex &&
		!targets[0].Disabled
}

func (h *Handler) codexResetBindingCurrent(expected *coreauth.Auth, cfg *config.Config) bool {
	if h.authManager == nil || expected == nil {
		return false
	}
	current, exists := h.authManager.GetByID(expected.ID)
	if !exists || current == nil {
		return false
	}
	current.EnsureIndex()
	if current.Generation != expected.Generation || current.Index != expected.Index ||
		current.Provider != expected.Provider || current.FileName != expected.FileName ||
		current.Disabled != expected.Disabled || current.Status == coreauth.StatusDisabled ||
		current.ProxyURL != expected.ProxyURL {
		return false
	}
	expectedRevision, _, expectedErr := coreauth.QuotaCredentialRevisions(expected)
	currentRevision, _, currentErr := coreauth.QuotaCredentialRevisions(current)
	if expectedErr != nil || currentErr != nil || expectedRevision != currentRevision {
		return false
	}
	expectedProxy, currentProxy := "", ""
	if cfg != nil {
		expectedProxy = strings.TrimSpace(cfg.ProxyURL)
	}
	if currentConfig := h.configSnapshot(); currentConfig != nil {
		currentProxy = strings.TrimSpace(currentConfig.ProxyURL)
	}
	return expectedProxy == currentProxy
}

func codexResetAccountID(auth *coreauth.Auth) string {
	if storage, ok := auth.Storage.(*codexauth.TokenStorage); ok {
		if accountID := strings.TrimSpace(storage.AccountID); accountID != "" {
			return accountID
		}
	}
	accountID, _ := auth.Metadata["account_id"].(string)
	return strings.TrimSpace(accountID)
}
