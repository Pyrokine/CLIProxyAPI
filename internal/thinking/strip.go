// Package thinking provides unified thinking configuration processing.
package thinking

import (
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

var geminiThinkingPaths = [...]string{
	"generationConfig.thinkingConfig",
	"generationConfig.thinking_config",
	"generation_config.thinking_config",
	"generation_config.thinkingConfig",
}

// stripThinkingConfig removes thinking configuration fields from request body.
//
// This function is used when a model doesn't support thinking but the request
// contains thinking configuration. The configuration is silently removed to
// prevent upstream API errors.
//
// Parameters:
//   - body: Original request body JSON
//   - provider: Provider name (determines which fields to strip)
//
// Returns:
//   - Modified request body JSON with thinking configuration removed
//   - Original body is returned unchanged if:
//   - body is empty or invalid JSON
//   - provider is unknown
//   - no thinking configuration found
func stripThinkingConfig(body []byte, provider string) []byte {
	if len(body) == 0 || !gjson.ValidBytes(body) {
		return body
	}

	var paths []string
	var aliasContainer string
	switch provider {
	case "claude":
		paths = []string{"thinking", "output_config.effort"}
	case "gemini":
		paths = geminiThinkingPaths[:]
		aliasContainer = "generation_config"
	case "gemini-cli", "antigravity":
		for _, path := range geminiThinkingPaths {
			paths = append(paths, "request."+path)
		}
		aliasContainer = "request.generation_config"
	case "interactions":
		for _, prefix := range []string{"generation_config.", "generationConfig."} {
			for _, key := range []string{
				"thinking_level", "thinkingLevel", "thinking_budget",
				"thinkingBudget", "thinking_summaries", "thinkingSummaries", "thinking_config", "thinkingConfig",
			} {
				paths = append(paths, prefix+key)
			}
		}
		aliasContainer = "generationConfig"
	case "openai":
		paths = []string{"reasoning_effort", "reasoning"}
	case "kimi":
		paths = []string{
			"reasoning_effort",
			"thinking",
		}
	case "codex", "xai":
		paths = []string{"reasoning"}
	case "iflow":
		paths = []string{
			"chat_template_kwargs.enable_thinking",
			"chat_template_kwargs.clear_thinking",
			"reasoning_split",
			"reasoning_effort",
		}
	default:
		return body
	}

	if provider == "claude" {
		aliasContainer = "output_config"
	}
	result := body
	aliasChanged := false
	for _, path := range paths {
		if gjson.GetBytes(result, path).Exists() {
			result, _ = sjson.DeleteBytes(result, path)
			aliasChanged = aliasChanged || (aliasContainer != "" && strings.HasPrefix(path, aliasContainer+"."))
		}
	}
	if aliasChanged {
		result = deleteEmptyThinkingContainer(result, aliasContainer)
	}
	return result
}

func deleteEmptyThinkingContainer(body []byte, path string) []byte {
	if container := gjson.GetBytes(body, path); container.IsObject() && len(container.Map()) == 0 {
		body, _ = sjson.DeleteBytes(body, path)
	}
	return body
}
