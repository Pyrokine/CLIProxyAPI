// Package thinking provides unified thinking configuration processing.
package thinking

import (
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
)

type pluginProviderApplier struct {
	owner    string
	priority int
	applier  ProviderApplier
}

// providerAppliers maps native provider names to their ProviderApplier implementations.
var providerAppliers = map[string]ProviderApplier{
	"gemini":      nil,
	"gemini-cli":  nil,
	"claude":      nil,
	"openai":      nil,
	"codex":       nil,
	"xai":         nil,
	"iflow":       nil,
	"antigravity": nil,
	"kimi":        nil,
}

var (
	providerAppliersMu     sync.RWMutex
	pluginProviderAppliers = map[string]pluginProviderApplier{}
)

// getProviderApplier prefers an applier registered for the selected route.
func getProviderApplier(format, provider string) (applier ProviderApplier, fromPlugin bool) {
	providerAppliersMu.RLock()
	defer providerAppliersMu.RUnlock()
	if selected := pluginProviderAppliers[provider].applier; selected != nil {
		return selected, true
	}
	if selected := pluginProviderAppliers[format].applier; selected != nil {
		return selected, true
	}
	return providerAppliers[format], false
}

// RegisterProvider registers a provider applier by name.
func RegisterProvider(name string, applier ProviderApplier) {
	providerAppliersMu.Lock()
	defer providerAppliersMu.Unlock()
	providerAppliers[name] = applier
}

// RegisterPluginProvider registers a plugin-owned provider applier.
func RegisterPluginProvider(owner string, name string, priority int, applier ProviderApplier) bool {
	owner = strings.TrimSpace(owner)
	name = strings.ToLower(strings.TrimSpace(name))
	if owner == "" || name == "" || applier == nil {
		return false
	}
	providerAppliersMu.Lock()
	defer providerAppliersMu.Unlock()
	if _, native := providerAppliers[name]; native {
		return false
	}
	current, exists := pluginProviderAppliers[name]
	if exists && current.priority > priority {
		return false
	}
	pluginProviderAppliers[name] = pluginProviderApplier{owner: owner, priority: priority, applier: applier}
	return true
}

// UnregisterPluginProviders removes all thinking providers owned by a plugin.
func UnregisterPluginProviders(owner string) {
	owner = strings.TrimSpace(owner)
	providerAppliersMu.Lock()
	defer providerAppliersMu.Unlock()
	for provider, record := range pluginProviderAppliers {
		if record.owner == owner {
			delete(pluginProviderAppliers, provider)
		}
	}
}

// ClearPluginProviders removes all plugin-owned thinking providers.
func ClearPluginProviders() {
	providerAppliersMu.Lock()
	defer providerAppliersMu.Unlock()
	pluginProviderAppliers = map[string]pluginProviderApplier{}
}

// IsUserDefinedModel reports whether the model is a user-defined model that should
// have thinking configuration passed through without validation.
//
// User-defined models are configured via config file's models[] array
// (e.g., openai-compatibility.*.models[], *-api-key.models[]). These models
// are marked with UserDefined=true at registration time.
//
// User-defined models should have their thinking configuration applied directly,
// letting the upstream service validate the configuration.
func IsUserDefinedModel(modelInfo *registry.ModelInfo) bool {
	if modelInfo == nil {
		return true
	}
	return modelInfo.UserDefined
}

// ApplyThinking applies thinking configuration to a request body.
//
// This is the unified entry point for all providers. It follows the processing
// order defined in FR25: route check → model capability query → config extraction
// → validation → application.
//
// Suffix Priority: When the model name includes a thinking suffix (e.g., "gemini-2.5-pro(8192)"),
// the suffix configuration takes priority over any thinking parameters in the request body.
// This enables users to override thinking settings via the model name without modifying their
// request payload.
//
// Parameters:
//   - body: Original request body JSON
//   - model: Model name, optionally with thinking suffix (e.g., "claude-sonnet-4-5(16384)")
//   - fromFormat: Source request format, such as OpenAI, Codex, or Gemini
//   - toFormat: Target provider format for the request body
//   - providerKey: Provider identifier used for registry model lookups; it may differ from toFormat
//
// Returns:
//   - Modified request body JSON with thinking configuration applied
//   - Error if validation fails (Error). On error, the original body
//     is returned (not nil) to enable defensive programming patterns.
//
// Passthrough behavior (returns original body without error):
//   - Unknown provider (not in providerAppliers map)
//   - modelInfo.Thinking is nil (model doesn't support thinking)
//
// Note: Unknown models (modelInfo is nil) are treated as user-defined models: we skip
// validation and still apply the thinking config so the upstream can validate it.
//
// Example:
//
//	// With suffix - suffix config takes priority
//	result, err := thinking.ApplyThinking(body, "gemini-2.5-pro(8192)", "gemini", "gemini", "gemini")
//
//	// Without suffix - uses body config
//	result, err := thinking.ApplyThinking(body, "gemini-2.5-pro", "gemini", "gemini", "gemini")
func ApplyThinking(
	body []byte,
	model string,
	fromFormat string,
	toFormat string,
	providerKey string,
) ([]byte, error) {
	summaryConfig := ExtractSummaryConfig(body, toFormat)
	return applyThinking(body, nil, model, fromFormat, toFormat, providerKey, nil, false, summaryConfig, false)
}

// ApplyThinkingWithSummary applies canonical thinking effort while preserving
// summary visibility extracted from the original source request.
func ApplyThinkingWithSummary(
	body []byte,
	model string,
	fromFormat string,
	toFormat string,
	providerKey string,
	summaryConfig SummaryConfig,
) ([]byte, error) {
	return applyThinking(body, nil, model, fromFormat, toFormat, providerKey, nil, false, summaryConfig, false)
}

// ApplyThinkingWithModelInfoAndSummary applies the exact configured model
// definition selected for an API-key execution attempt.
func ApplyThinkingWithModelInfoAndSummary(
	body []byte,
	sourceBody []byte,
	model string,
	fromFormat string,
	toFormat string,
	providerKey string,
	modelInfo *registry.ModelInfo,
	summaryConfig SummaryConfig,
	normalizedUpdatesChanged ...bool,
) ([]byte, error) {
	updatesChanged := len(normalizedUpdatesChanged) > 0 && normalizedUpdatesChanged[0]
	return applyThinking(
		body,
		sourceBody,
		model,
		fromFormat,
		toFormat,
		providerKey,
		modelInfo,
		true,
		summaryConfig,
		updatesChanged,
	)
}

func applyThinking(
	body []byte,
	sourceBody []byte,
	model string,
	fromFormat string,
	toFormat string,
	providerKey string,
	resolvedModelInfo *registry.ModelInfo,
	modelInfoResolved bool,
	summaryConfig SummaryConfig,
	updatesChanged bool,
) ([]byte, error) {
	providerFormat := strings.ToLower(strings.TrimSpace(toFormat))
	if providerFormat == "openai-response" {
		providerFormat = "codex"
	}
	providerKey = strings.ToLower(strings.TrimSpace(providerKey))
	if providerKey == "" {
		providerKey = providerFormat
	}
	fromFormat = strings.ToLower(strings.TrimSpace(fromFormat))
	if fromFormat == "" {
		fromFormat = providerFormat
	}
	// 1. Parse suffix and get modelInfo
	suffixResult := ParseSuffix(model)
	baseModel := suffixResult.ModelName
	// Use provider-specific lookup unless the auth scheduler bound the exact
	// configured API-key model selected for this execution attempt.
	modelInfo := resolvedModelInfo
	if !modelInfoResolved {
		modelInfo = registry.LookupModelInfo(baseModel, providerKey)
	}
	responsesSource := fromFormat == "codex" || fromFormat == "openai-response"
	responsesTarget := providerFormat == "codex" || providerFormat == "xai"
	supportsUpdates := modelInfo != nil && modelInfo.SupportConfigurationUpdate
	var sourceConfig Config
	if responsesSource && !suffixResult.HasSuffix {
		sourceRequest := body
		if !updatesChanged && len(sourceBody) > 0 {
			sourceRequest = sourceBody
		}
		if !updatesChanged || responsesTarget {
			sourceConfig = extractCodexUsageConfig(sourceRequest)
		}
	}
	if !hasConfig(sourceConfig) && !updatesChanged && len(sourceBody) == 0 &&
		fromFormat != providerFormat && !hasConfig(extractConfigForUsage(body, providerFormat)) {
		sourceConfig = extractSourceConfig(body, fromFormat, providerFormat)
	}
	if responsesTarget && !supportsUpdates {
		var err error
		body, err = stripConfigurationUpdates(body)
		if err != nil {
			return body, err
		}
	}
	nativeResponses := responsesTarget && responsesSource && supportsUpdates
	// 2. Route check: Get provider applier
	applier, fromPlugin := getProviderApplier(providerFormat, providerKey)
	if applier == nil {
		log.WithFields(
			log.Fields{
				"provider": providerFormat, "model": model,
			},
		).Debug("thinking: unknown provider, passthrough |")
		return body, nil
	}
	if !suffixResult.HasSuffix && len(sourceBody) > 0 && responsesSource && !gjson.ValidBytes(body) &&
		hasConfig(extractConfigurationUpdateConfig(sourceBody)) {
		return body, nil
	}
	if nativeResponses {
		skipBaseline := suffixResult.HasSuffix && hasConfig(
			parseSuffixToConfig(
				suffixResult.RawSuffix, providerFormat, model,
			),
		)
		var err error
		body, err = normalizeNativeResponsesEffort(body, modelInfo, applier, fromFormat, providerFormat, skipBaseline)
		if err != nil {
			return body, err
		}
	}
	if nativeResponses && !suffixResult.HasSuffix {
		if modelInfo != nil && log.IsLevelEnabled(log.DebugLevel) &&
			(modelInfo.Thinking != nil || modelInfo.UserDefined) {
			if config := extractCodexUsageConfig(body); hasConfig(config) {
				fields := log.Fields{
					"provider": providerKey, "model": modelInfo.ID,
					"mode": config.Mode, "budget": config.Budget, "level": config.Level,
				}
				if baseline := extractCodexConfig(body); baseline.Mode == ModeLevel {
					fields["baseline_level"] = baseline.Level
				}
				entry := log.WithFields(fields)
				entry.Debug("thinking: original config from request |")
				entry.Debug("thinking: processed config to apply |")
			}
		}
		return body, nil
	}

	// 3. Model capability check
	// Unknown models are treated as user-defined so thinking config can still be applied.
	// The upstream service is responsible for validating the configuration.
	if modelInfo == nil || modelInfo.UserDefined {
		return applyUserDefinedModel(
			body,
			modelInfo,
			providerFormat,
			providerKey,
			suffixResult,
			sourceConfig,
			nativeResponses,
			summaryConfig,
		)
	}
	if modelInfo.Thinking == nil {
		var err error
		stripped := body
		if responsesTarget {
			stripped, err = stripResponsesEffort(body)
		} else if hasConfig(sourceConfig) || hasConfig(extractConfig(body, providerFormat)) ||
			summaryConfig.Mode != SummaryUnspecified ||
			(providerFormat == "claude" && gjson.GetBytes(body, "thinking").Exists()) ||
			(providerFormat == "openai" && gjson.GetBytes(body, "reasoning_effort").Exists()) ||
			providerFormat == "gemini" || providerFormat == "gemini-cli" ||
			providerFormat == "antigravity" || providerFormat == "interactions" {
			stripped = stripThinkingConfig(body, providerFormat)
		}
		if len(stripped) != len(body) {
			log.WithFields(log.Fields{"model": baseModel, "provider": providerKey}).
				Debug("thinking: model does not support thinking, stripping config |")
		}
		return stripped, err
	}

	// 4. Get config: suffix priority over body
	var config Config
	if suffixResult.HasSuffix {
		config = parseSuffixToConfig(suffixResult.RawSuffix, providerFormat, model)
		log.WithFields(
			log.Fields{
				"provider": providerKey,
				"model":    model,
				"mode":     config.Mode,
				"budget":   config.Budget,
				"level":    config.Level,
			},
		).Debug("thinking: config from model suffix |")
	} else {
		config = sourceConfig
		nativeKimiThinking := providerFormat == "kimi" && gjson.GetBytes(body, "thinking").IsObject()
		if nativeKimiThinking {
			config = extractKimiConfig(body)
		}
		if !hasConfig(config) && !nativeKimiThinking && !updatesChanged && modelInfoResolved && len(sourceBody) > 0 {
			config = extractSourceConfig(sourceBody, fromFormat, providerFormat)
		}
		if !hasConfig(config) {
			config = extractConfig(body, providerFormat)
		}
		if hasConfig(config) {
			log.WithFields(
				log.Fields{
					"provider": providerKey,
					"model":    modelInfo.ID,
					"mode":     config.Mode,
					"budget":   config.Budget,
					"level":    config.Level,
				},
			).Debug("thinking: original config from request |")
		}
	}

	if !hasConfig(config) {
		log.WithFields(
			log.Fields{
				"provider": providerFormat,
				"model":    modelInfo.ID,
			},
		).Debug("thinking: no config found, passthrough |")
		if nativeResponses {
			return body, nil
		}
		if modelInfoResolved && providerFormat == "claude" && fromFormat != providerFormat &&
			ExtractSummaryConfig(sourceBody, fromFormat).Mode == SummaryEnabled {
			body = stripInferredClaudeSummaryActivation(body, modelInfo)
		}
		return applySummaryConfigForProvider(
			body,
			providerFormat,
			baseModel,
			providerKey,
			modelInfo,
			summaryConfig,
		), nil
	}

	if modelInfoResolved && config.Mode == ModeLevel {
		modelType := strings.ToLower(strings.TrimSpace(modelInfo.Type))
		if fromFormat != providerFormat || modelType != "" && !isSameProviderFamily(providerFormat, modelType) {
			level := Level(strings.ToLower(strings.TrimSpace(string(config.Level))))
			if level == levelMinimal && !isLevelSupported(
				"minimal", modelInfo.Thinking.Levels,
			) && isLevelSupported("low", modelInfo.Thinking.Levels) {
				config.Level = levelLow
			}
			if level == LevelXHigh || level == LevelMax {
				candidates := []Level{level, LevelMax, LevelHigh}
				if level == LevelMax {
					candidates[1] = LevelXHigh
				}
				for _, candidate := range candidates {
					if isLevelSupported(string(candidate), modelInfo.Thinking.Levels) {
						config.Level = candidate
						break
					}
				}
			}
		}
	}

	// Preserve Interactions' explicit off value as zero on budget-only targets.
	if fromFormat == "interactions" && !suffixResult.HasSuffix && config.Mode == ModeNone &&
		modelInfo.Thinking.ZeroAllowed && len(modelInfo.Thinking.Levels) == 0 {
		config.Level = LevelNone
	}

	// Chat 只接受离散档位，模型目录仍保留原生协议的预算范围
	validationModel := modelInfo
	if providerFormat == "openai" && !fromPlugin && detectModelCapability(modelInfo) == capabilityHybrid {
		levelSupport := *modelInfo.Thinking
		levelSupport.Min, levelSupport.Max = 0, 0
		levelModel := *modelInfo
		levelModel.Thinking = &levelSupport
		validationModel = &levelModel
	}
	validated, err := validateConfig(config, validationModel, fromFormat, providerFormat, suffixResult.HasSuffix)
	if err != nil {
		log.WithFields(
			log.Fields{
				"provider": providerFormat,
				"model":    modelInfo.ID,
				"error":    err.Error(),
			},
		).Warn("thinking: validation failed |")
		// Return original body on validation failure (defensive programming).
		// This ensures callers who ignore the error won't receive nil body.
		// The upstream service will decide how to handle the unmodified request.
		return body, err
	}

	// Defensive check: ValidateConfig should never return (nil, nil)
	if validated == nil {
		log.WithFields(
			log.Fields{
				"provider": providerFormat,
				"model":    modelInfo.ID,
			},
		).Warn("thinking: ValidateConfig returned nil config without error, passthrough |")
		return body, nil
	}

	log.WithFields(
		log.Fields{
			"provider": providerKey,
			"model":    modelInfo.ID,
			"mode":     validated.Mode,
			"budget":   validated.Budget,
			"level":    validated.Level,
		},
	).Debug("thinking: processed config to apply |")

	// 6. Apply the provider-specific thinking amount, then restore the explicit
	// summary visibility selected independently of effort
	applied, err := applier.Apply(body, *validated, modelInfo)
	if err != nil {
		return applied, err
	}
	if thinkingIsFullyDisabled(*validated) || nativeResponses {
		return applied, nil
	}
	if providerFormat == "antigravity" && validated.Mode == ModeBudget &&
		util.IsClaudeModel(modelInfo.ID) && !gjson.GetBytes(
		applied, GeminiCLIPrefix,
	).Exists() {
		return applied, nil
	}
	return applySummaryConfigForProvider(
		applied,
		providerFormat,
		baseModel,
		providerKey,
		modelInfo,
		summaryConfig,
	), nil
}

func thinkingIsFullyDisabled(config Config) bool {
	return config.Mode == ModeNone && config.Budget == 0 && config.Level == ""
}

// parseSuffixToConfig converts a raw suffix string to Config.
//
// Parsing priority:
//  1. Special values: "none" → ModeNone, "auto"/"-1" → ModeAuto
//  2. Level names: "minimal", "low", "medium", "high", "xhigh", "max" → ModeLevel
//  3. Numeric values: positive integers → ModeBudget, 0 → ModeNone
//
// If none of the above match, returns empty Config (treated as no config).
func parseSuffixToConfig(rawSuffix, provider, model string) Config {
	// 1. Try special values first (none, auto, -1)
	if mode, ok := parseSpecialSuffix(rawSuffix); ok {
		// parseSpecialSuffix only returns ModeNone or ModeAuto on success.
		// noinspection GoSwitchMissingCasesForIotaConsts
		switch mode {
		case ModeNone:
			return Config{Mode: ModeNone, Budget: 0}
		case ModeAuto:
			return Config{Mode: ModeAuto, Budget: -1}
		default:
			// parseSpecialSuffix only returns ModeNone or ModeAuto on success; unreachable.
		}
	}

	// 2. Try level parsing (minimal, low, medium, high, xhigh, max)
	if level, ok := parseLevelSuffix(rawSuffix); ok {
		return Config{Mode: ModeLevel, Level: level}
	}

	// 3. Try numeric parsing
	if budget, ok := parseNumericSuffix(rawSuffix); ok {
		if budget == 0 {
			return Config{Mode: ModeNone, Budget: 0}
		}
		return Config{Mode: ModeBudget, Budget: budget}
	}

	// Unknown suffix format - return empty config
	log.WithFields(
		log.Fields{
			"provider":   provider,
			"model":      model,
			"raw_suffix": rawSuffix,
		},
	).Debug("thinking: unknown suffix format, treating as no config |")
	return Config{}
}

// applyUserDefinedModel applies thinking configuration for user-defined models
// without ThinkingSupport validation.
func applyUserDefinedModel(
	body []byte,
	modelInfo *registry.ModelInfo,
	toFormat, providerKey string,
	suffixResult SuffixResult,
	sourceConfig Config,
	nativeResponses bool,
	summaryConfig SummaryConfig,
) ([]byte, error) {
	// Get model ID for logging
	modelID := ""
	if modelInfo != nil {
		modelID = modelInfo.ID
	} else {
		modelID = suffixResult.ModelName
	}

	// Get config: suffix priority over body
	var config Config
	if suffixResult.HasSuffix {
		config = parseSuffixToConfig(suffixResult.RawSuffix, toFormat, modelID)
	} else {
		config = sourceConfig
		if !hasConfig(config) {
			config = extractConfig(body, toFormat)
		}
	}

	if !hasConfig(config) {
		log.WithFields(
			log.Fields{
				"model":    modelID,
				"provider": toFormat,
			},
		).Debug("thinking: user-defined model, passthrough (no config) |")
		if nativeResponses {
			return body, nil
		}
		return applySummaryConfigForProvider(
			body,
			toFormat,
			modelID,
			providerKey,
			modelInfo,
			summaryConfig,
		), nil
	}

	applier, _ := getProviderApplier(toFormat, providerKey)
	if applier == nil {
		log.WithFields(
			log.Fields{
				"model":    modelID,
				"provider": toFormat,
			},
		).Debug("thinking: user-defined model, passthrough (unknown provider) |")
		return body, nil
	}

	log.WithFields(
		log.Fields{
			"provider": providerKey,
			"model":    modelID,
			"mode":     config.Mode,
			"budget":   config.Budget,
			"level":    config.Level,
		},
	).Debug("thinking: applying config for user-defined model (skip validation)")

	config = normalizeUserDefinedConfig(config, toFormat)
	applied, err := applier.Apply(body, config, modelInfo)
	if err != nil {
		return applied, err
	}
	if thinkingIsFullyDisabled(config) || nativeResponses {
		return applied, nil
	}
	return applySummaryConfigForProvider(
		applied,
		toFormat,
		modelID,
		providerKey,
		modelInfo,
		summaryConfig,
	), nil
}

func normalizeUserDefinedConfig(config Config, toFormat string) Config {
	if config.Mode != ModeLevel || toFormat == "claude" {
		return config
	}
	if !isBudgetCapableProvider(toFormat) {
		return config
	}
	budget, ok := ConvertLevelToBudget(string(config.Level))
	if !ok {
		return config
	}
	config.Mode = ModeBudget
	config.Budget = budget
	config.Level = ""
	return config
}

// extractConfig extracts provider-specific thinking config from request body.
func extractSourceConfig(body []byte, provider, target string) Config {
	provider = strings.ToLower(strings.TrimSpace(provider))
	if provider == "openai-response" {
		provider = "codex"
	}
	if provider == "claude" && target != "claude" {
		return extractClaudeUsageConfig(body)
	}
	config := extractConfig(body, provider)
	if provider == "openai" && !hasConfig(config) &&
		(target == "gemini" || target == "antigravity" || target == "gemini-cli") {
		translated := ApplyGoogleChatThinkingFallback([]byte(`{}`), body, GeminiDirectPrefix)
		return extractGeminiConfig(translated, "gemini")
	}
	return config
}

func extractConfig(body []byte, provider string) Config {
	if len(body) == 0 || !gjson.ValidBytes(body) {
		return Config{}
	}

	switch provider {
	case "claude":
		return extractClaudeConfig(body)
	case "gemini", "gemini-cli", "antigravity":
		return extractGeminiConfig(body, provider)
	case "openai":
		return extractOpenAIConfig(body)
	case "interactions":
		root := gjson.ParseBytes(body)
		var budget Config
		for _, generation := range []string{"generation_config", "generationConfig"} {
			for _, key := range []string{"", ".thinking_config", ".thinkingConfig"} {
				node := root.Get(generation + key)
				if level := thinkingLevelFromNode(node, "thinking_level", "thinkingLevel"); hasConfig(level) {
					return level
				}
				if !hasConfig(budget) {
					budget = thinkingBudgetFromNode(node, true, "thinking_budget", "thinkingBudget")
				}
			}
		}
		if hasConfig(budget) {
			return budget
		}
		return extractCodexConfig(body)
	case "codex", "xai":
		return extractCodexConfig(body)
	case "iflow":
		config := extractIFlowConfig(body)
		if hasConfig(config) {
			return config
		}
		return extractOpenAIConfig(body)
	case "kimi", "kimi-ai", "kimi.ai", "kimi.com":
		return extractKimiConfig(body)
	default:
		return Config{}
	}
}

func hasConfig(config Config) bool {
	return config.Mode != ModeBudget || config.Budget != 0 || config.Level != ""
}

// ExtractReasoningEffort returns the request's thinking setting as a canonical reasoning_effort label.
func ExtractReasoningEffort(body []byte, provider, model string) string {
	provider = strings.ToLower(strings.TrimSpace(provider))
	if provider == "codex" || provider == "xai" || provider == "openai-response" {
		if effort := reasoningEffortFromConfig(extractConfigurationUpdateConfig(body)); effort != "" {
			return effort
		}
	}
	if effort := reasoningEffortFromSuffix(ParseSuffix(model)); effort != "" {
		return effort
	}

	return ExtractTranslatedReasoningEffort(body, provider)
}

// ExtractTranslatedReasoningEffort returns the final provider payload's thinking setting.
func ExtractTranslatedReasoningEffort(body []byte, provider string) string {
	provider = strings.ToLower(strings.TrimSpace(provider))
	config := extractConfigForUsage(body, provider)
	if !hasConfig(config) {
		switch provider {
		case "openai", "openai-response":
			config = extractCodexUsageConfig(body)
			if !hasConfig(config) {
				config = extractOpenAIConfig(body)
			}
		}
	}
	return reasoningEffortFromConfig(config)
}

func extractConfigForUsage(body []byte, provider string) Config {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "codex", "xai", "openai-response":
		return extractCodexUsageConfig(body)
	case "claude":
		return extractClaudeUsageConfig(body)
	default:
		return extractConfig(body, provider)
	}
}

func reasoningEffortFromSuffix(suffix SuffixResult) string {
	if !suffix.HasSuffix {
		return ""
	}
	return reasoningEffortFromConfig(parseSuffixToConfig(suffix.RawSuffix, "", suffix.ModelName))
}

func reasoningEffortFromConfig(config Config) string {
	if !hasConfig(config) {
		return ""
	}
	switch config.Mode {
	case ModeNone:
		return string(LevelNone)
	case ModeAuto:
		return string(LevelAuto)
	case ModeLevel:
		return strings.ToLower(strings.TrimSpace(string(config.Level)))
	case ModeBudget:
		level, ok := ConvertBudgetToLevel(config.Budget)
		if !ok {
			return ""
		}
		return level
	default:
		return ""
	}
}

// extractClaudeConfig extracts thinking configuration from Claude format request body.
//
// Claude API format:
//   - thinking.type: "enabled", "adaptive", "auto", or "disabled"
//   - thinking.budget_tokens: integer (-1=auto, 0=disabled, >0=budget)
//   - output_config.effort: discrete effort for adaptive thinking
//
// 显式禁用优先于其他字段，enabled 的预算优先于 effort
// enabled 未给预算时保留显式 effort，未给 effort 时使用 ModeAuto
func extractClaudeUsageConfig(body []byte) Config {
	mode := gjson.GetBytes(body, "thinking.type").String()
	if mode == "between_tools" {
		return Config{Mode: ModeNone}
	}
	if config := extractClaudeConfig(body); hasConfig(config) {
		return config
	}
	if mode == "" {
		if effort := gjson.GetBytes(body, "output_config.effort"); effort.Type == gjson.String {
			switch value := strings.ToLower(strings.TrimSpace(effort.String())); value {
			case "none":
				return Config{Mode: ModeNone}
			case "auto":
				return Config{Mode: ModeAuto, Budget: -1}
			case "":
			default:
				return Config{Mode: ModeLevel, Level: Level(value)}
			}
		}
	}
	return Config{}
}

func extractClaudeConfig(body []byte) Config {
	thinkingType := gjson.GetBytes(body, "thinking.type").String()
	if thinkingType == "disabled" {
		return Config{Mode: ModeNone, Budget: 0}
	}
	budget := gjson.GetBytes(body, "thinking.budget_tokens")
	if thinkingType == "adaptive" || thinkingType == "auto" ||
		thinkingType == "enabled" && budget.Type != gjson.Number {
		effort := gjson.GetBytes(body, "output_config.effort")
		if !effort.Exists() || effort.Type != gjson.String || strings.TrimSpace(effort.String()) == "" {
			if thinkingType == "enabled" {
				return Config{Mode: ModeAuto, Budget: -1}
			}
			return Config{}
		}
		switch value := strings.ToLower(strings.TrimSpace(effort.String())); value {
		case "none":
			return Config{Mode: ModeNone, Budget: 0}
		case "auto":
			return Config{Mode: ModeAuto, Budget: -1}
		default:
			return Config{Mode: ModeLevel, Level: Level(value)}
		}
	}

	// Check budget_tokens
	if budget.Type == gjson.Number && !strings.ContainsAny(budget.Raw, ".eE") {
		value := int(budget.Int())
		switch value {
		case 0:
			return Config{Mode: ModeNone, Budget: 0}
		case -1:
			return Config{Mode: ModeAuto, Budget: -1}
		default:
			return Config{Mode: ModeBudget, Budget: value}
		}
	}

	return Config{}
}

// extractGeminiConfig extracts thinking configuration from Gemini format request body.
//
// Gemini API format:
//   - generationConfig.thinkingConfig.thinkingLevel: "none", "auto", or level name (Gemini 3)
//   - generationConfig.thinkingConfig.thinkingBudget: integer (Gemini 2.5)
//
// For gemini-cli and antigravity providers, the path is prefixed with `request.`.
//
// Priority: thinkingLevel is checked first (Gemini 3 format), then thinkingBudget (Gemini 2.5 format).
// This allows newer Gemini 3 level-based configs to take precedence.
func extractGeminiConfig(body []byte, provider string) Config {
	prefix := ""
	if provider == "gemini-cli" || provider == "antigravity" {
		prefix = "request."
	}
	root := gjson.ParseBytes(body)
	var budget Config
	for _, path := range geminiThinkingPaths {
		node := root.Get(prefix + path)
		if level := thinkingLevelFromNode(node, "thinkingLevel", "thinking_level"); hasConfig(level) {
			return level
		}
		if !hasConfig(budget) {
			budget = thinkingBudgetFromNode(node, false, "thinkingBudget", "thinking_budget")
		}
	}
	return budget
}

func thinkingLevelFromNode(node gjson.Result, keys ...string) Config {
	for _, key := range keys {
		if config := GeminiThinkingLevel(node.Get(key)); hasConfig(config) {
			return config
		}
	}
	return Config{}
}

// GeminiThinkingLevel parses a Gemini wire enum or text effort without changing other provider formats.
func GeminiThinkingLevel(level gjson.Result) Config {
	if number, ok := util.GJSONInt64(level); ok {
		var value Level
		switch number {
		case 1:
			value = "low"
		case 2:
			value = "medium"
		case 3:
			value = "high"
		case 4:
			value = "minimal"
		case 5, 7, 100:
			value = "xhigh"
		case 6:
			value = "max"
		default:
			return Config{}
		}
		return Config{Mode: ModeLevel, Level: value}
	}
	if level.Type == gjson.Number || level.Type == gjson.String &&
		gjson.Valid(strings.TrimSpace(level.Str)) && gjson.Parse(strings.TrimSpace(level.Str)).Type == gjson.Number {
		return Config{}
	}
	if level.Type == gjson.String {
		value := strings.TrimPrefix(strings.ToUpper(strings.TrimSpace(level.Str)), "THINKING_LEVEL_")
		switch value {
		case "UNSPECIFIED":
			return Config{}
		case "EXTRA_HIGH":
			value = "XHIGH"
		}
		level.Str = value
	}
	return thinkingLevelConfig(level)
}

func thinkingLevelConfig(level gjson.Result) Config {
	if level.Type != gjson.String {
		return Config{}
	}
	switch value := strings.ToLower(strings.TrimSpace(level.String())); value {
	case "":
		return Config{}
	case "none":
		return Config{Mode: ModeNone}
	case "auto":
		return Config{Mode: ModeAuto, Budget: -1}
	default:
		return Config{Mode: ModeLevel, Level: Level(value)}
	}
}

func thinkingBudgetFromNode(node gjson.Result, allowString bool, keys ...string) Config {
	for _, key := range keys {
		budget := node.Get(key)
		if budget.Type != gjson.Number && !(allowString && budget.Type == gjson.String) {
			continue
		}
		value, err := strconv.Atoi(strings.TrimSpace(budget.String()))
		if err != nil {
			continue
		}
		switch value {
		case 0:
			return Config{Mode: ModeNone}
		case -1:
			return Config{Mode: ModeAuto, Budget: -1}
		default:
			return Config{Mode: ModeBudget, Budget: value}
		}
	}
	return Config{}
}

// extractOpenAIConfig extracts thinking configuration from OpenAI format request body.
//
// OpenAI API format:
//   - reasoning_effort: "none", "low", "medium", "high" (discrete levels)
//
// OpenAI uses level-based thinking configuration only, no numeric budget support.
// The "none" value is treated specially to return ModeNone.
func extractOpenAIConfig(body []byte) Config {
	return thinkingLevelConfig(gjson.GetBytes(body, "reasoning_effort"))
}

// extractKimiConfig extracts Kimi's native thinking object while retaining
// reasoning_effort as a legacy input fallback. Native fields take precedence.
func extractKimiConfig(body []byte) Config {
	thinkingType := gjson.GetBytes(body, "thinking.type")
	if thinkingType.Exists() {
		switch strings.ToLower(strings.TrimSpace(thinkingType.String())) {
		case "disabled":
			return Config{Mode: ModeNone, Budget: 0}
		case "enabled":
			if !gjson.GetBytes(body, "thinking.effort").Exists() {
				return Config{}
			}
		}
	}

	if effort := gjson.GetBytes(body, "thinking.effort"); effort.Exists() {
		value := strings.ToLower(strings.TrimSpace(effort.String()))
		switch value {
		case "":
			return Config{}
		case "none":
			return Config{Mode: ModeNone, Budget: 0}
		case "auto":
			return Config{Mode: ModeAuto, Budget: -1}
		default:
			return Config{Mode: ModeLevel, Level: Level(value)}
		}
	}

	if thinkingType.Exists() {
		return Config{}
	}
	return extractOpenAIConfig(body)
}

// extractCodexConfig extracts thinking configuration from Codex format request body.
//
// Codex API format (OpenAI Responses API):
//   - reasoning.effort: "none", "low", "medium", "high"
//
// This is similar to OpenAI but uses nested field "reasoning.effort" instead of "reasoning_effort".
func extractCodexConfig(body []byte) Config {
	return thinkingLevelConfig(gjson.GetBytes(body, "reasoning.effort"))
}

// extractCodexUsageConfig reads the last applicable configuration_update
// reasoning effort, falling back to the request-level value when no update sets it.
func extractCodexUsageConfig(body []byte) Config {
	config, _ := codexUsageConfigWithSource(body)
	return config
}

// ExtractCodexUsageEffort distinguishes persistent updates from per-request defaults.
func ExtractCodexUsageEffort(body []byte) (string, bool) {
	config, updated := codexUsageConfigWithSource(body)
	return reasoningEffortFromConfig(config), updated
}

func codexUsageConfigWithSource(body []byte) (Config, bool) {
	if !gjson.ValidBytes(body) {
		return Config{}, false
	}
	if config := extractConfigurationUpdateConfig(body); hasConfig(config) {
		return config, true
	}
	return extractCodexConfig(body), false
}

func extractConfigurationUpdateConfig(body []byte) Config {
	if !gjson.ValidBytes(body) {
		return Config{}
	}
	input := gjson.GetBytes(body, "input")
	if !input.IsArray() {
		return Config{}
	}
	items := input.Array()
	for _, item := range slices.Backward(items) {
		if item.Get("type").String() != "configuration_update" {
			continue
		}
		effort := item.Get("reasoning.effort")
		if effort.Type != gjson.String {
			continue
		}
		value := strings.ToLower(strings.TrimSpace(effort.String()))
		switch value {
		case "none":
			return Config{Mode: ModeNone, Budget: 0}
		case "auto":
			return Config{Mode: ModeAuto, Budget: -1}
		case "max", "disabled":
			return Config{Mode: ModeLevel, Level: Level(value)}
		default:
			if level, ok := parseLevelSuffix(value); ok {
				return Config{Mode: ModeLevel, Level: level}
			}
		}
	}
	return Config{}
}

// extractIFlowConfig extracts thinking configuration from iFlow format request body.
//
// iFlow API format (supports multiple model families):
//   - GLM format: chat_template_kwargs.enable_thinking (boolean)
//   - MiniMax format: reasoning_split (boolean)
//
// Returns ModeBudget with Budget=1 as a sentinel value indicating "enabled".
// The actual budget/configuration is determined by the iFlow applier based on model capabilities.
// Budget=1 is used because iFlow models don't use numeric budgets; they only support on/off.
func extractIFlowConfig(body []byte) Config {
	// GLM format: chat_template_kwargs.enable_thinking
	if enabled := gjson.GetBytes(body, "chat_template_kwargs.enable_thinking"); enabled.Exists() {
		if enabled.Bool() {
			// Budget=1 is a sentinel meaning "enabled" (iFlow doesn't use numeric budgets)
			return Config{Mode: ModeBudget, Budget: 1}
		}
		return Config{Mode: ModeNone, Budget: 0}
	}

	// MiniMax format: reasoning_split
	if split := gjson.GetBytes(body, "reasoning_split"); split.Exists() {
		if split.Bool() {
			// Budget=1 is a sentinel meaning "enabled" (iFlow doesn't use numeric budgets)
			return Config{Mode: ModeBudget, Budget: 1}
		}
		return Config{Mode: ModeNone, Budget: 0}
	}

	return Config{}
}
