package executor

import (
	"bytes"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor/helps"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	"github.com/tidwall/gjson"
)

const (
	claudeTokenCountingBeta          = "token-counting-2024-11-01"
	claudeFastModeBeta               = "fast-mode-2026-02-01"
	claudeOAuthBeta                  = "oauth-2025-04-20"
	claudeCodeBeta                   = "claude-code-20250219"
	claudeContext1MBeta              = "context-1m-2025-08-07"
	claudeMidConvSystemBeta          = "mid-conversation-system-2026-04-07"
	claudePerTurnControlBeta         = "per-turn-control-2026-07-01"
	claudePerTurnTimingBeta          = "timing-2026-09-09"
	claudeMidConvToolChangesBeta     = "mid-conversation-tool-changes-2026-07-01"
	claudeInlineToolsBeta            = "inline-tools-2026-09-15"
	claudeMidConvSystemClearAtBeta   = "mid-conversation-system-clear-at-2026-08-21"
	claudeDangerousToolUseBeta       = "dangerous-tool-use-2026-09-03"
	claudeAdvisorToolBeta            = "advisor-tool-2026-03-01"
	claudeAdvancedToolUseBeta        = "advanced-tool-use-2025-11-20"
	claudeToolProvenanceBeta         = "tool-provenance-2026-10-26"
	claudeEffortBeta                 = "effort-2025-11-24"
	claudeServerSideFallbackBeta     = "server-side-fallback-2026-06-01"
	claudeDefaultFallbackBeta        = "server-side-fallback-2026-07-01"
	claudeFallbackCreditBeta         = "fallback-credit-2026-06-01"
	claudeStructuredOutputsBeta      = "structured-outputs-2025-12-15"
	claudeThinkingDisplayUpdatesBeta = "thinking-display-updates-2026-08-18"
	claudeThinkingBindingBeta        = "thinking-binding-controls-2026-08-01"
	claudeThinkingResumptionBeta     = "thinking-resumption-2026-07-17"
	claudeExtendedCacheTTLBeta       = "extended-cache-ttl-2025-04-11"
	claudePromptCachingEvictBeta     = "prompt-caching-evict-2026-05-12"
	claudeCacheDiagnosisBeta         = "cache-diagnosis-2026-04-07"
	claudeRedactThinkingBeta         = "redact-thinking-2026-02-12"
	claudeAFKModeBeta                = "afk-mode-2026-01-31"
)

var claudeCodeCLIConstantBetas = []string{
	"interleaved-thinking-2025-05-14",
	claudeRedactThinkingBeta,
	"context-management-2025-06-27",
	"prompt-caching-scope-2026-01-05",
}

var claudeCodeTrailingBetas = []string{
	claudeServerSideFallbackBeta,
	claudeFallbackCreditBeta,
	claudeStructuredOutputsBeta,
}

var claudeManagedBetaSet = func() map[string]bool {
	managed := []string{
		claudeTokenCountingBeta,
		"thinking-token-count-2026-05-13",
		claudeFastModeBeta,
		claudeOAuthBeta,
		claudeCodeBeta,
		claudeContext1MBeta,
		claudeMidConvSystemBeta,
		claudePerTurnControlBeta,
		claudePerTurnTimingBeta,
		claudeMidConvToolChangesBeta,
		claudeInlineToolsBeta,
		claudeMidConvSystemClearAtBeta,
		claudeDangerousToolUseBeta,
		claudeAdvisorToolBeta,
		claudeAdvancedToolUseBeta,
		claudeToolProvenanceBeta,
		claudeEffortBeta,
		claudeServerSideFallbackBeta,
		claudeFallbackCreditBeta,
		claudeStructuredOutputsBeta,
		claudeThinkingDisplayUpdatesBeta,
		claudeThinkingBindingBeta,
		claudeThinkingResumptionBeta,
		claudeExtendedCacheTTLBeta,
		claudePromptCachingEvictBeta,
		claudeCacheDiagnosisBeta,
		claudeRedactThinkingBeta,
		claudeAFKModeBeta,
	}
	managed = append(managed, claudeCodeCLIConstantBetas...)
	managed = append(managed, claudeCodeTrailingBetas...)
	set := make(map[string]bool, len(managed))
	for _, beta := range managed {
		set[beta] = true
	}
	return set
}()

func isManagedClaudeBeta(beta string) bool {
	return claudeManagedBetaSet[strings.TrimSpace(beta)]
}

func claudeCodeCLIBetas(body []byte, requested map[string]bool, oauthToken bool) string {
	betas := make([]string, 0, len(claudeCodeCLIConstantBetas)+len(claudeCodeTrailingBetas)+18)
	betas = append(betas, claudeCodeBeta)
	if oauthToken {
		betas = append(betas, claudeOAuthBeta)
	}
	if requested[claudeContext1MBeta] {
		betas = append(betas, claudeContext1MBeta)
	}
	for _, beta := range claudeCodeCLIConstantBetas {
		if beta == claudeRedactThinkingBeta && claudeThinkingDisplaySet(body) {
			continue
		}
		betas = append(betas, beta)
	}
	if !claudeUsesLegacySystemReminder(body) {
		betas = append(betas, claudeMidConvSystemBeta)
		if claudeIncludePerTurnControl(body, requested) {
			betas = append(betas, claudePerTurnControlBeta)
		}
		if claudeIncludePerTurnTiming(body, requested) {
			betas = append(betas, claudePerTurnTimingBeta)
		}
		if !isClaudeSonnet5Model(gjson.GetBytes(body, "model").String()) {
			betas = append(betas, claudeMidConvToolChangesBeta)
		}
		if claudeIncludeInlineTools(body, requested) {
			betas = append(betas, claudeInlineToolsBeta)
		}
	} else {
		if claudeIncludePerTurnControl(body, requested) {
			betas = append(betas, claudePerTurnControlBeta)
		}
		if claudeIncludePerTurnTiming(body, requested) {
			betas = append(betas, claudePerTurnTimingBeta)
		}
	}
	if requested[claudeAdvisorToolBeta] || claudeBodyHasAdvisorTool(body) {
		betas = append(betas, claudeAdvisorToolBeta)
	}
	betas = append(betas, "thinking-token-count-2026-05-13")
	if requested[claudeAdvancedToolUseBeta] || claudeBodyUsesAdvancedToolUse(body) {
		betas = append(betas, claudeAdvancedToolUseBeta)
	}
	if !helps.IsClaudeProbeOrHelperRequest(body) || requested[claudeToolProvenanceBeta] {
		betas = append(betas, claudeToolProvenanceBeta)
	}
	if !claudeUsesLegacySystemReminder(body) && claudeIncludeMidConvClearAt(body, requested) {
		betas = append(betas, claudeMidConvSystemClearAtBeta)
	}
	if requested[claudeDangerousToolUseBeta] || gjson.GetBytes(body, "safeguards").Exists() {
		betas = append(betas, claudeDangerousToolUseBeta)
	}
	if claudeRequestSupportsEffort(body, requested) {
		betas = append(betas, claudeEffortBeta)
	}
	probeOrHelper := helps.IsClaudeProbeOrHelperRequest(body)
	if !probeOrHelper && (requested[claudeServerSideFallbackBeta] || gjson.GetBytes(body, "fallbacks").Exists()) {
		betas = append(betas, claudeServerSideFallbackBeta)
	}
	if requested[claudeFallbackCreditBeta] || gjson.GetBytes(body, "fallback_credit_token").Exists() ||
		(oauthToken && gjson.GetBytes(body, "fallbacks").Exists()) {
		betas = append(betas, claudeFallbackCreditBeta)
	}
	if requested[claudeStructuredOutputsBeta] {
		betas = append(betas, claudeStructuredOutputsBeta)
	}
	thinkingType := strings.ToLower(strings.TrimSpace(gjson.GetBytes(body, "thinking.type").String()))
	if requested[claudeThinkingBindingBeta] || gjson.GetBytes(body, "thinking.block_binding").Exists() ||
		(!probeOrHelper && claudeModelUsesProgressDisplay(
			gjson.GetBytes(
				body, "model",
			).String(),
		) && thinkingType != "disabled") {
		betas = append(betas, claudeThinkingBindingBeta)
	}
	if !probeOrHelper && thinkingType != "disabled" &&
		(requested[claudeThinkingDisplayUpdatesBeta] || claudeThinkingDisplayUpdates(body)) {
		betas = append(betas, claudeThinkingDisplayUpdatesBeta)
	}
	if requested[claudeThinkingResumptionBeta] {
		betas = append(betas, claudeThinkingResumptionBeta)
	}
	if claudeRequestUsesFastMode(body, requested) {
		betas = append(betas, claudeFastModeBeta)
	}
	if requested[claudeAFKModeBeta] {
		betas = append(betas, claudeAFKModeBeta)
	}
	if !probeOrHelper {
		includeExtended := requested[claudeExtendedCacheTTLBeta] || helps.ClaudePayloadHas1hTTL(body)
		if includeExtended {
			betas = append(betas, claudeExtendedCacheTTLBeta)
		}
	}
	if requested[claudePromptCachingEvictBeta] || bytes.Contains(body, []byte(`"evict_on_complete"`)) {
		betas = append(betas, claudePromptCachingEvictBeta)
	}
	if diagnostics := gjson.GetBytes(body, "diagnostics"); diagnostics.IsObject() {
		betas = append(betas, claudeCacheDiagnosisBeta)
	}
	return strings.Join(betas, ",")
}

func mergeClaudeFirstPartyBetas(incoming, baseline string) string {
	parts := make([]string, 0, 24)
	seen := make(map[string]bool)
	for beta := range strings.SplitSeq(incoming, ",") {
		if beta = strings.TrimSpace(beta); beta != "" && !seen[beta] {
			parts = append(parts, beta)
			seen[beta] = true
		}
	}
	order := []string{
		claudeCodeBeta, claudeOAuthBeta, claudeContext1MBeta, "interleaved-thinking-2025-05-14",
		claudeRedactThinkingBeta,
		"context-management-2025-06-27", "prompt-caching-scope-2026-01-05", claudeMidConvSystemBeta,
		claudePerTurnControlBeta, claudePerTurnTimingBeta, claudeMidConvToolChangesBeta, claudeInlineToolsBeta,
		claudeAdvisorToolBeta, "thinking-token-count-2026-05-13", claudeAdvancedToolUseBeta, claudeToolProvenanceBeta,
		claudeMidConvSystemClearAtBeta, claudeEffortBeta, claudeDangerousToolUseBeta, claudeServerSideFallbackBeta,
		claudeFallbackCreditBeta, claudeStructuredOutputsBeta, claudeThinkingBindingBeta,
		claudeThinkingDisplayUpdatesBeta,
		claudeThinkingResumptionBeta, claudeFastModeBeta, claudeAFKModeBeta, claudeExtendedCacheTTLBeta,
		claudePromptCachingEvictBeta, claudeCacheDiagnosisBeta,
	}
	for beta := range strings.SplitSeq(baseline, ",") {
		if seen[beta] {
			continue
		}
		switch beta {
		case claudeOAuthBeta, "prompt-caching-scope-2026-01-05", claudeToolProvenanceBeta,
			claudeMidConvSystemClearAtBeta, claudeThinkingBindingBeta,
			claudeCacheDiagnosisBeta, claudeExtendedCacheTTLBeta:
		default:
			continue
		}
		rank := slices.Index(order, beta)
		insertAt := len(parts)
		for index, existing := range parts {
			if existingRank := slices.Index(order, existing); existingRank > rank {
				insertAt = index
				break
			}
		}
		parts = slices.Insert(parts, insertAt, beta)
		seen[beta] = true
	}
	return strings.Join(parts, ",")
}

func claudeThinkingDisplaySet(body []byte) bool {
	display := gjson.GetBytes(body, "thinking.display")
	return display.Type == gjson.String && strings.TrimSpace(display.String()) != ""
}

func claudeThinkingDisplayUpdates(body []byte) bool {
	display := gjson.GetBytes(body, "thinking.display")
	return display.Type == gjson.String && strings.EqualFold(strings.TrimSpace(display.String()), "updates")
}

func isClaudeHaikuModel(model string) bool {
	return strings.Contains(strings.ToLower(model), "haiku")
}

func isClaudeHaiku55Model(model string) bool {
	model = claudeCanonicalModel(model)
	return model == "claude-haiku-5-5" || strings.HasPrefix(model, "claude-haiku-5-5[") ||
		strings.HasPrefix(model, "claude-haiku-5-5-")
}

func claudeCanonicalModel(model string) string {
	model = strings.ToLower(strings.TrimSpace(model))
	if slash := strings.LastIndexByte(model, '/'); slash >= 0 {
		model = model[slash+1:]
	}
	return model
}

func isClaudeSonnet55Model(model string) bool {
	model = claudeCanonicalModel(model)
	return model == "claude-sonnet-5-5" || strings.HasPrefix(model, "claude-sonnet-5-5-") || strings.HasPrefix(
		model, "claude-sonnet-5-5[",
	)
}

func isClaude56Model(model string) bool {
	model = strings.TrimSuffix(claudeCanonicalModel(model), "[1m]")
	return model == "claude-opus-5-6" || model == "claude-sonnet-5-6"
}

func isClaudeSonnet5Model(model string) bool {
	model = claudeCanonicalModel(model)
	if isClaudeSonnet55Model(model) || isClaude56Model(model) {
		return false
	}
	return model == "claude-sonnet-5" || strings.HasPrefix(model, "claude-sonnet-5-") || strings.HasPrefix(
		model, "claude-sonnet-5[",
	)
}

func isClaudeOpus55Model(model string) bool {
	model = claudeCanonicalModel(model)
	return model == "claude-opus-5-5" || strings.HasPrefix(model, "claude-opus-5-5[")
}

func claudeModelUsesProgressDisplay(model string) bool {
	return isClaude56Model(model) || isClaudeOpus55Model(model) || isClaudeFableModel(model) ||
		isClaudeSonnet5Model(model) || isClaudeSonnet55Model(model)
}

func claudeModelHasPerTurnEffort(model string) bool {
	model = claudeCanonicalModel(model)
	return isClaude56Model(model) || isClaudeOpus55Model(model) ||
		isClaudeFableModel(model) || isClaudeHaiku55Model(model)
}

func claudeIncludePerTurnControl(body []byte, requested map[string]bool) bool {
	return requested[claudePerTurnControlBeta] || claudeModelHasPerTurnEffort(gjson.GetBytes(body, "model").String())
}

func claudeIncludePerTurnTiming(body []byte, requested map[string]bool) bool {
	if requested[claudePerTurnTimingBeta] {
		return true
	}
	model := claudeCanonicalModel(gjson.GetBytes(body, "model").String())
	if !claudeModelHasPerTurnEffort(model) && !strings.HasPrefix(model, "claude-mythos-5-1") {
		return false
	}
	if gjson.GetBytes(body, "output_config.timing").Exists() {
		return true
	}
	found := false
	gjson.GetBytes(body, "messages").ForEach(
		func(_, message gjson.Result) bool {
			if message.Get("output_config.timing").Exists() {
				found = true
				return false
			}
			return true
		},
	)
	return found
}

func claudeIncludeInlineTools(body []byte, requested map[string]bool) bool {
	if requested[claudeInlineToolsBeta] {
		return true
	}
	found := false
	gjson.GetBytes(body, "messages").ForEach(
		func(_, message gjson.Result) bool {
			message.Get("content").ForEach(
				func(_, block gjson.Result) bool {
					if strings.EqualFold(strings.TrimSpace(block.Get("type").String()), "tool_addition") &&
						block.Get("tool.definition").Exists() {
						found = true
						return false
					}
					return true
				},
			)
			return !found
		},
	)
	return found
}

func claudeIncludeMidConvClearAt(body []byte, requested map[string]bool) bool {
	if requested[claudeMidConvSystemClearAtBeta] ||
		claudeModelUsesProgressDisplay(gjson.GetBytes(body, "model").String()) {
		return true
	}
	found := false
	gjson.GetBytes(body, "messages").ForEach(
		func(_, message gjson.Result) bool {
			if message.Get("clear_at").Exists() {
				found = true
				return false
			}
			return true
		},
	)
	return found
}

func claudeRequestSupportsEffort(body []byte, _ map[string]bool) bool {
	if len(body) > 0 {
		if helps.IsClaudeProbeOrHelperRequest(body) {
			return false
		}
		if model := gjson.GetBytes(body, "model").String(); isClaudeHaikuModel(model) && !isClaudeHaiku55Model(model) {
			return false
		}
		if strings.EqualFold(strings.TrimSpace(gjson.GetBytes(body, "thinking.type").String()), "disabled") {
			return false
		}
	}
	return true
}

func claudeBodyUsesAdvancedToolUse(body []byte) bool {
	tools := gjson.GetBytes(body, "tools")
	if !tools.IsArray() {
		return false
	}
	for _, tool := range tools.Array() {
		toolType := strings.ToLower(strings.TrimSpace(tool.Get("type").String()))
		if strings.HasPrefix(toolType, "tool_search_tool_") ||
			tool.Get("defer_loading").Bool() ||
			tool.Get("input_examples").Exists() ||
			tool.Get("allowed_callers").Exists() {
			return true
		}
	}
	return false
}

func claudeBodyHasAdvisorTool(body []byte) bool {
	tools := gjson.GetBytes(body, "tools")
	if !tools.IsArray() {
		return false
	}
	return slices.ContainsFunc(tools.Array(), isClaudeAdvisorTool)
}

func claudeRequestUsesFastMode(body []byte, requested map[string]bool) bool {
	if requested[claudeFastModeBeta] {
		return true
	}
	speed := gjson.GetBytes(body, "speed")
	return speed.Type == gjson.String && strings.EqualFold(strings.TrimSpace(speed.String()), "fast")
}

var claudeCountTokensBetas = []string{
	claudeCodeBeta,
	"interleaved-thinking-2025-05-14",
	"context-management-2025-06-27",
	claudeTokenCountingBeta,
}

func claudeCountTokensBetasForCredential(oauthToken bool) string {
	betas := make([]string, 0, len(claudeCountTokensBetas)+1)
	betas = append(betas, claudeCodeBeta)
	if oauthToken {
		betas = append(betas, claudeOAuthBeta)
	}
	betas = append(betas, claudeCountTokensBetas[1:]...)
	return strings.Join(betas, ",")
}

func withClaudeCountTokensOAuthBeta(betas string) string {
	parts := make([]string, 0, len(claudeCountTokensBetas)+1)
	seen := make(map[string]bool)
	for beta := range strings.SplitSeq(betas, ",") {
		if beta = strings.TrimSpace(beta); beta != "" && !seen[beta] {
			parts = append(parts, beta)
			seen[beta] = true
		}
	}
	if seen[claudeOAuthBeta] {
		return strings.Join(parts, ",")
	}
	insertAt := 0
	if len(parts) > 0 && parts[0] == claudeCodeBeta {
		insertAt = 1
	}
	parts = append(parts[:insertAt], append([]string{claudeOAuthBeta}, parts[insertAt:]...)...)
	return strings.Join(parts, ",")
}

func withClaudeOAuthCredentialBetas(betas string, includeExtendedCacheTTL bool) string {
	parts := make([]string, 0, 16)
	seen := make(map[string]bool)
	for beta := range strings.SplitSeq(betas, ",") {
		if beta = strings.TrimSpace(beta); beta != "" && !seen[beta] {
			parts = append(parts, beta)
			seen[beta] = true
		}
	}
	if !seen[claudeOAuthBeta] {
		insertAt := 0
		if len(parts) > 0 && parts[0] == claudeCodeBeta {
			insertAt = 1
		}
		parts = append(parts[:insertAt], append([]string{claudeOAuthBeta}, parts[insertAt:]...)...)
	}
	if includeExtendedCacheTTL && !seen[claudeExtendedCacheTTLBeta] {
		parts = append(parts, claudeExtendedCacheTTLBeta)
	}
	return strings.Join(parts, ",")
}

func withoutClaudeBeta(betas, removeBeta string) string {
	parts := make([]string, 0, 16)
	for beta := range strings.SplitSeq(betas, ",") {
		if beta = strings.TrimSpace(beta); beta != "" && beta != removeBeta {
			parts = append(parts, beta)
		}
	}
	return strings.Join(parts, ",")
}

func withClaudeExtendedCacheTTLBeta(betas string) string {
	parts := make([]string, 0, 16)
	seen := make(map[string]bool)
	for beta := range strings.SplitSeq(betas, ",") {
		if beta = strings.TrimSpace(beta); beta != "" && !seen[beta] {
			parts = append(parts, beta)
			seen[beta] = true
		}
	}
	if !seen[claudeExtendedCacheTTLBeta] {
		parts = append(parts, claudeExtendedCacheTTLBeta)
	}
	return strings.Join(parts, ",")
}

func withClaudeAdvisorToolBeta(betas string) string {
	if strings.TrimSpace(betas) == "" {
		return claudeAdvisorToolBeta
	}
	parts := make([]string, 0, 16)
	seen := make(map[string]bool)
	for beta := range strings.SplitSeq(betas, ",") {
		if beta = strings.TrimSpace(beta); beta != "" && beta != claudeAdvisorToolBeta && !seen[beta] {
			parts = append(parts, beta)
			seen[beta] = true
		}
	}
	insertAt := len(parts)
	for index, beta := range parts {
		switch beta {
		case claudeAdvancedToolUseBeta,
			claudeMidConvSystemClearAtBeta,
			claudeDangerousToolUseBeta,
			claudeEffortBeta,
			claudeServerSideFallbackBeta,
			claudeFallbackCreditBeta,
			claudeStructuredOutputsBeta,
			claudeThinkingBindingBeta,
			claudeThinkingDisplayUpdatesBeta,
			claudeThinkingResumptionBeta,
			claudeFastModeBeta,
			claudeAFKModeBeta,
			claudeExtendedCacheTTLBeta,
			claudePromptCachingEvictBeta,
			claudeCacheDiagnosisBeta:
			insertAt = index
		}
		if insertAt != len(parts) {
			break
		}
	}
	parts = append(parts[:insertAt], append([]string{claudeAdvisorToolBeta}, parts[insertAt:]...)...)
	return strings.Join(parts, ",")
}

type claudeEntitlementError struct {
	statusErr
}

func (claudeEntitlementError) IsRequestScoped() bool {
	return true
}

func (claudeEntitlementError) ExecutionDisposition() cliproxyexecutor.ExecutionDisposition {
	return cliproxyexecutor.ExecutionDisposition{
		DispatchPhase:  cliproxyexecutor.DispatchPhaseResponseStarted,
		Outcome:        cliproxyexecutor.ExecutionOutcomeRejectedBeforeProcessing,
		RetryDirective: cliproxyexecutor.RetryDirectiveNoRetry,
		EffectScope:    cliproxyexecutor.StateEffectScopeRequest,
	}
}

type claudeRateLimitError struct {
	statusErr
	effectScope cliproxyexecutor.StateEffectScope
	headers     http.Header
}

func (e *claudeRateLimitError) Headers() http.Header {
	if e == nil {
		return nil
	}
	return e.headers.Clone()
}

func claudeRateLimitHeaders(headers http.Header) http.Header {
	var result http.Header
	for key, values := range headers {
		if strings.HasPrefix(strings.ToLower(key), "anthropic-ratelimit-") {
			if result == nil {
				result = make(http.Header)
			}
			canonical := http.CanonicalHeaderKey(key)
			result[canonical] = append(result[canonical], values...)
		}
	}
	return result
}

func (e *claudeRateLimitError) IsRequestScoped() bool {
	return false
}

//goland:noinspection GoUnnecessarilyExportedIdentifiers
func (e *claudeRateLimitError) IsCredentialScoped() bool {
	return e != nil && e.effectScope == cliproxyexecutor.StateEffectScopeCredential
}

func (e *claudeRateLimitError) ExecutionDisposition() cliproxyexecutor.ExecutionDisposition {
	if e == nil {
		return cliproxyexecutor.ExecutionDisposition{}
	}
	return cliproxyexecutor.ExecutionDisposition{
		DispatchPhase:  cliproxyexecutor.DispatchPhaseResponseStarted,
		Outcome:        cliproxyexecutor.ExecutionOutcomeRejectedBeforeProcessing,
		RetryDirective: cliproxyexecutor.RetryDirectiveRetryAfter,
		EffectScope:    e.effectScope,
	}
}

func classifyClaudeUpstreamError(statusCode int, body []byte, modelLevelCooling bool, headers ...http.Header) error {
	var responseHeaders http.Header
	if len(headers) > 0 {
		responseHeaders = headers[0]
	}
	err := newUpstreamStatusErr(statusCode, body, responseHeaders)
	if err.IsRequestScoped() {
		return err
	}
	if len(headers) > 0 {
		now := time.Now()
		if statusCode == http.StatusTooManyRequests {
			err.retryAfter = claudeExplicitMinuteRetry(responseHeaders, body, now)
		}
		// Keep explicit zero distinct; positive waits follow Claude's rate-limit rules.
		if err.retryAfter == nil || (statusCode != http.StatusTooManyRequests && *err.retryAfter > 0) {
			err.retryAfter = helps.ParseClaudeRateLimitReset(responseHeaders, now, statusCode)
		}
	}
	if statusCode != http.StatusTooManyRequests {
		return err
	}
	if helps.ClaudeHeadersIndicateUnifiedRateLimitRejection(responseHeaders) {
		scope := cliproxyexecutor.StateEffectScopeCredential
		if modelLevelCooling {
			scope = cliproxyexecutor.StateEffectScopeExactModel
		}
		return &claudeRateLimitError{
			statusErr:   err,
			effectScope: scope,
			headers:     claudeRateLimitHeaders(responseHeaders),
		}
	}
	if claudeBodyIndicatesFastModeCredits(body) {
		err.retryAfter = nil
		return claudeEntitlementError{err}
	}
	return &claudeRateLimitError{
		statusErr:   err,
		effectScope: cliproxyexecutor.StateEffectScopeExactModel,
		headers:     claudeRateLimitHeaders(responseHeaders),
	}
}

func claudeExplicitMinuteRetry(headers http.Header, body []byte, now time.Time) *time.Duration {
	if !gjson.ValidBytes(body) || gjson.GetBytes(body, "error.type").String() != "rate_limit_error" {
		return nil
	}
	switch strings.ToLower(strings.TrimSpace(gjson.GetBytes(body, "error.message").String())) {
	case "this request would exceed the requests per minute rate limit. please try again later.",
		"this request would exceed the input tokens per minute rate limit. please try again later.",
		"this request would exceed the output tokens per minute rate limit. please try again later.":
	default:
		return nil
	}
	var retry []string
	for k, values := range headers {
		key := strings.ToLower(k)
		if strings.HasPrefix(key, "anthropic-ratelimit-unified-") && strings.HasSuffix(key, "-status") {
			for _, value := range values {
				if strings.TrimSpace(value) != "" {
					return nil
				}
			}
		}
		if key == "retry-after" {
			if retry != nil || len(values) != 1 {
				return nil
			}
			retry = values
		}
	}
	// A limit per minute can use the explicit wait when no quota window is in force.
	return helps.ParseClaudeRateLimitReset(http.Header{"Retry-After": retry}, now, http.StatusTooManyRequests)
}

func claudeBodyIndicatesFastModeCredits(body []byte) bool {
	message := strings.ToLower(gjson.GetBytes(body, "error.message").String())
	if message == "" {
		message = strings.ToLower(string(body))
	}
	return strings.Contains(message, "fast request rejected") ||
		(strings.Contains(message, "fast") &&
			(strings.Contains(message, "usage credits") || strings.Contains(message, "credits are required")))
}

func claudeRequestedBetas(incomingBetas string, extraBetas []string) map[string]bool {
	requested := make(map[string]bool)
	for beta := range strings.SplitSeq(incomingBetas, ",") {
		if beta = strings.TrimSpace(beta); beta != "" {
			requested[beta] = true
		}
	}
	for _, beta := range extraBetas {
		if beta = strings.TrimSpace(beta); beta != "" {
			requested[beta] = true
		}
	}
	return requested
}
