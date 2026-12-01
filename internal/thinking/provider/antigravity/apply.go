// Package antigravity implements thinking configuration for Antigravity API format.
//
// Antigravity uses request.generationConfig.thinkingConfig.* path (same as gemini-cli)
// but requires additional normalization for Claude models:
//   - Ensure thinking budget < max_tokens
//   - Remove thinkingConfig if budget < minimum allowed
package antigravity

import (
	"strings"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/thinking"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// applier applies thinking configuration for Antigravity API format.
type applier struct{}

var _ thinking.ProviderApplier = (*applier)(nil)

// newApplier creates a new Antigravity thinking applier.
func newApplier() *applier {
	return &applier{}
}

func init() {
	thinking.RegisterProvider("antigravity", newApplier())
}

// Apply applies thinking configuration to Antigravity request body.
//
// For Claude models, additional constraints are applied:
//   - Ensure thinking budget < max_tokens
//   - Remove thinkingConfig if budget < minimum allowed
func (a *applier) Apply(body []byte, config thinking.Config, modelInfo *registry.ModelInfo) ([]byte, error) {
	if thinking.IsUserDefinedModel(modelInfo) {
		return a.applyCompatible(body, config, modelInfo)
	}
	if modelInfo.Thinking == nil {
		return body, nil
	}

	var ok bool
	if body, ok = thinking.ValidateGeminiPreconditions(body, config); !ok {
		return body, nil
	}
	body = normalizeThinkingConfigAlias(body)

	isClaude := strings.Contains(strings.ToLower(modelInfo.ID), "claude")

	// ModeAuto/ModeBudget: Always use Budget format
	if config.Mode == thinking.ModeAuto || config.Mode == thinking.ModeBudget {
		return a.applyBudgetFormat(body, config, modelInfo, isClaude)
	}

	// For non-auto modes, choose format based on model capabilities
	support := modelInfo.Thinking
	if len(support.Levels) > 0 {
		return thinking.ApplyGeminiLevelFormat(body, config, thinking.GeminiCLIPrefix)
	}
	return a.applyBudgetFormat(body, config, modelInfo, isClaude)
}

func (a *applier) applyCompatible(body []byte, config thinking.Config, modelInfo *registry.ModelInfo) (
	[]byte,
	error,
) {
	var ok bool
	if body, ok = thinking.ValidateGeminiPreconditions(body, config); !ok {
		return body, nil
	}
	body = normalizeThinkingConfigAlias(body)

	isClaude := false
	if modelInfo != nil {
		isClaude = strings.Contains(strings.ToLower(modelInfo.ID), "claude")
	}

	if config.Mode == thinking.ModeAuto {
		return a.applyBudgetFormat(body, config, modelInfo, isClaude)
	}

	if config.Mode == thinking.ModeLevel || (config.Mode == thinking.ModeNone && config.Level != "") {
		return thinking.ApplyGeminiLevelFormat(body, config, thinking.GeminiCLIPrefix)
	}

	return a.applyBudgetFormat(body, config, modelInfo, isClaude)
}

func normalizeThinkingConfigAlias(body []byte) []byte {
	const aliasPath = "request.generationConfig.thinking_config"
	alias := gjson.GetBytes(body, aliasPath)
	if !alias.Exists() {
		return body
	}
	canonical := gjson.GetBytes(body, thinking.GeminiCLIPrefix)
	if alias.IsObject() {
		if !canonical.IsObject() {
			body, _ = sjson.SetRawBytes(body, thinking.GeminiCLIPrefix, []byte(alias.Raw))
		} else if !canonical.Get("includeThoughts").IsBool() && !canonical.Get("include_thoughts").IsBool() {
			include := alias.Get("includeThoughts")
			if !include.IsBool() {
				include = alias.Get("include_thoughts")
			}
			if include.IsBool() {
				body, _ = sjson.SetBytes(body, thinking.GeminiCLIPrefix+".includeThoughts", include.Bool())
			}
		}
	}
	body, _ = sjson.DeleteBytes(body, aliasPath)
	return body
}

// applyBudgetFormat applies Claude-specific budget normalization then delegates to shared logic.
func (a *applier) applyBudgetFormat(
	body []byte,
	config thinking.Config,
	modelInfo *registry.ModelInfo,
	isClaude bool,
) ([]byte, error) {
	budget := config.Budget

	// Apply Claude-specific constraints before shared budget logic
	if isClaude && modelInfo != nil {
		budget, body = a.normalizeClaudeBudget(budget, body, modelInfo)
		// Sentinel: thinkingConfig was removed entirely
		if budget == -2 {
			return body, nil
		}
	}

	return thinking.ApplyGeminiBudgetFormat(body, config, budget, thinking.GeminiCLIPrefix)
}

// normalizeClaudeBudget applies Claude-specific constraints to thinking budget.
//
// It handles:
//   - Ensuring thinking budget < max_tokens
//   - Removing thinkingConfig if budget < minimum allowed
//
// Returns the normalized budget and updated payload.
// Returns budget=-2 as a sentinel indicating thinkingConfig was removed entirely.
func (a *applier) normalizeClaudeBudget(budget int, payload []byte, modelInfo *registry.ModelInfo) (int, []byte) {
	if modelInfo == nil {
		return budget, payload
	}

	// Get effective max tokens
	effectiveMax, setDefaultMax := a.effectiveMaxTokens(payload, modelInfo)
	if effectiveMax > 0 && budget >= effectiveMax {
		budget = effectiveMax - 1
	}

	// Check minimum budget
	minBudget := 0
	if modelInfo.Thinking != nil {
		minBudget = modelInfo.Thinking.Min
	}
	if minBudget > 0 && budget >= 0 && budget < minBudget {
		// Budget is below minimum, remove thinking config entirely
		payload, _ = sjson.DeleteBytes(payload, thinking.GeminiCLIPrefix)
		return -2, payload
	}

	// Set default max tokens if needed
	if setDefaultMax && effectiveMax > 0 {
		payload, _ = sjson.SetBytes(payload, "request.generationConfig.maxOutputTokens", effectiveMax)
	}

	return budget, payload
}

// effectiveMaxTokens returns the max tokens to cap thinking:
// prefer request-provided maxOutputTokens; otherwise fall back to model default.
// The boolean indicates whether the value came from the model default (and thus should be written back).
func (a *applier) effectiveMaxTokens(payload []byte, modelInfo *registry.ModelInfo) (max int, fromModel bool) {
	if maxTok := gjson.GetBytes(
		payload, "request.generationConfig.maxOutputTokens",
	); maxTok.Exists() && maxTok.Int() > 0 {
		return int(maxTok.Int()), false
	}
	if modelInfo != nil && modelInfo.MaxCompletionTokens > 0 {
		return modelInfo.MaxCompletionTokens, true
	}
	return 0, false
}
