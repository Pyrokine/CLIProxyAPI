package thinking

import (
	"encoding/json"
	"strings"

	log "github.com/sirupsen/logrus"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// Gemini-family path prefixes for thinkingConfig.
const (
	GeminiDirectPrefix = "generationConfig.thinkingConfig"
	GeminiCLIPrefix    = "request.generationConfig.thinkingConfig"
)

// ApplyGeminiLevelFormat applies level-based thinking configuration using the given JSON path prefix.
// Used by `gemini`, `gemini-cli`, and `antigravity` providers which share identical logic but differ in JSON paths.
//
//goland:noinspection GrazieInspection
func ApplyGeminiLevelFormat(body []byte, config Config, prefix string) ([]byte, error) {
	result := stripGeminiThinkingAliases(body, prefix)
	result, _ = sjson.DeleteBytes(result, prefix+".thinkingBudget")
	result, _ = sjson.DeleteBytes(result, prefix+".thinking_budget")
	result, _ = sjson.DeleteBytes(result, prefix+".thinking_level")
	result, _ = sjson.DeleteBytes(result, prefix+".includeThoughts")
	result, _ = sjson.DeleteBytes(result, prefix+".include_thoughts")

	if config.Mode == ModeNone {
		if config.Budget == 0 && config.Level == "" {
			result, _ = sjson.DeleteBytes(result, prefix)
			return result, nil
		}
		if config.Level != "" {
			result, _ = sjson.SetBytes(result, prefix+".thinkingLevel", string(config.Level))
		}
		return applyGeminiSummaryBool(result, body, prefix), nil
	}

	if config.Mode != ModeLevel {
		return body, nil
	}

	result, _ = sjson.SetBytes(result, prefix+".thinkingLevel", string(config.Level))
	return applyGeminiSummaryBool(result, body, prefix), nil
}

// ApplyGeminiBudgetFormat applies budget-based thinking configuration using the given JSON path prefix.
// The budget parameter allows callers to pre-process the budget before shared field normalization.
func ApplyGeminiBudgetFormat(body []byte, config Config, budget int, prefix string) ([]byte, error) {
	result := stripGeminiThinkingAliases(body, prefix)
	result, _ = sjson.DeleteBytes(result, prefix+".thinkingLevel")
	result, _ = sjson.DeleteBytes(result, prefix+".thinking_level")
	result, _ = sjson.DeleteBytes(result, prefix+".thinking_budget")
	result, _ = sjson.DeleteBytes(result, prefix+".includeThoughts")
	result, _ = sjson.DeleteBytes(result, prefix+".include_thoughts")

	if config.Mode == ModeNone && config.Budget == 0 && config.Level == "" {
		result, _ = sjson.DeleteBytes(result, prefix)
		return result, nil
	}

	result, _ = sjson.SetBytes(result, prefix+".thinkingBudget", budget)
	return applyGeminiSummaryBool(result, body, prefix), nil
}

func stripGeminiThinkingAliases(body []byte, prefix string) []byte {
	root := strings.TrimSuffix(prefix, GeminiDirectPrefix)
	canonical, snake := root+"generationConfig", root+"generation_config"
	alias := gjson.GetBytes(body, snake)
	if alias.IsObject() {
		fields := make(map[string]json.RawMessage)
		seen := make(map[string]bool)
		alternateSchemas := make(map[string]json.RawMessage)
		for index, container := range []gjson.Result{gjson.GetBytes(body, canonical), alias} {
			if !container.IsObject() {
				continue
			}
			container.ForEach(
				func(key, value gjson.Result) bool {
					name := strings.ReplaceAll(strings.ToLower(key.Str), "_", "")
					if root == "request." && index == 1 && (name == "responseschema" || name == "responsejsonschema") {
						alternateSchemas[key.Str] = json.RawMessage(value.Raw)
						return true
					}
					if name != "thinkingconfig" && !seen[name] {
						fields[key.Str] = json.RawMessage(value.Raw)
						seen[name] = true
					}
					return true
				},
			)
		}
		if thinking := gjson.GetBytes(body, prefix); thinking.IsObject() {
			fields["thinkingConfig"] = json.RawMessage(thinking.Raw)
		}
		updated, err := sjson.SetBytes(body, canonical, fields)
		if err == nil {
			if len(alternateSchemas) == 0 {
				updated, err = sjson.DeleteBytes(updated, snake)
			} else {
				updated, err = sjson.SetBytes(updated, snake, alternateSchemas)
			}
		}
		if err != nil {
			log.WithError(err).Warn("Gemini thinking configuration aliases could not be normalized")
			return body
		}
		body = updated
	}
	body, _ = sjson.DeleteBytes(body, canonical+".thinking_config")
	return body
}

func applyGeminiSummaryBool(result, original []byte, prefix string) []byte {
	root := strings.TrimSuffix(prefix, GeminiDirectPrefix)
	for _, parent := range []string{
		prefix, root + "generationConfig.thinking_config",
		root + "generation_config.thinkingConfig", root + "generation_config.thinking_config",
	} {
		for _, field := range []string{"includeThoughts", "include_thoughts"} {
			value := gjson.GetBytes(original, parent+"."+field)
			if value.Type == gjson.True || value.Type == gjson.False {
				result, _ = sjson.SetBytes(result, prefix+".includeThoughts", value.Bool())
				return result
			}
		}
	}
	return result
}

// ApplyGeminiCompatible applies thinking configuration for user-defined models using the given
// JSON path prefix and format applier functions. This handles the mode routing logic shared across
// gemini-family providers.
func ApplyGeminiCompatible(
	body []byte,
	config Config,
	levelFn func([]byte, Config) ([]byte, error),
	budgetFn func([]byte, Config) ([]byte, error),
) ([]byte, error) {
	body, ok := ValidateGeminiPreconditions(body, config)
	if !ok {
		return body, nil
	}

	if config.Mode == ModeAuto {
		return budgetFn(body, config)
	}

	if config.Mode == ModeLevel || (config.Mode == ModeNone && config.Level != "") {
		return levelFn(body, config)
	}

	return budgetFn(body, config)
}

// ValidateGeminiPreconditions validates the mode and body for Gemini-family thinking apply.
// Returns the possibly sanitized body and whether to continue.
func ValidateGeminiPreconditions(body []byte, config Config) ([]byte, bool) {
	if config.Mode != ModeBudget && config.Mode != ModeLevel && config.Mode != ModeNone && config.Mode != ModeAuto {
		return body, false
	}
	if len(body) == 0 || !gjson.ValidBytes(body) {
		body = []byte(`{}`)
	}
	return body, true
}

// ApplyGoogleChatThinkingFallback maps Google-specific Chat fields to the selected Gemini wire.
func ApplyGoogleChatThinkingFallback(out, source []byte, prefix string) []byte {
	if effort := gjson.GetBytes(
		source, "reasoning_effort",
	); effort.Type == gjson.String && strings.TrimSpace(effort.String()) != "" {
		return out
	}
	existing := gjson.GetBytes(out, prefix)
	if hasConfig(thinkingLevelFromNode(existing, "thinkingLevel", "thinking_level")) ||
		hasConfig(thinkingBudgetFromNode(existing, false, "thinkingBudget", "thinking_budget")) {
		return out
	}
	for _, parent := range []string{
		"generationConfig", "generation_config", "extra_body.google", "extra_body.extra_body.google",
	} {
		for _, name := range []string{"thinkingConfig", "thinking_config"} {
			config := gjson.GetBytes(source, parent+"."+name)
			if !config.IsObject() {
				continue
			}
			for _, key := range []string{"thinkingLevel", "thinking_level"} {
				if level := GeminiThinkingLevel(config.Get(key)); hasConfig(level) {
					switch level.Mode {
					case ModeAuto:
						out, _ = sjson.SetBytes(out, prefix+".thinkingBudget", -1)
					case ModeNone:
						out, _ = sjson.SetBytes(out, prefix+".thinkingBudget", 0)
					default:
						out, _ = sjson.SetBytes(out, prefix+".thinkingLevel", string(level.Level))
					}
					for _, field := range []string{"includeThoughts", "include_thoughts"} {
						if value := config.Get(field); value.IsBool() {
							out, _ = sjson.SetBytes(out, prefix+".includeThoughts", value.Bool())
							break
						}
					}
					return out
				}
			}
			for _, key := range []string{"thinkingBudget", "thinking_budget"} {
				if budget := config.Get(key); budget.Type == gjson.Number && !strings.ContainsAny(budget.Raw, ".eE") {
					out, _ = sjson.SetRawBytes(out, prefix+".thinkingBudget", []byte(budget.Raw))
					return out
				}
			}
		}
	}
	return out
}
