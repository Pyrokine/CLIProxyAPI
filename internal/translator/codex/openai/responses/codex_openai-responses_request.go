package responses

import (
	"bytes"
	"strconv"
	"strings"

	translatorcommon "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/common"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func ConvertOpenAIResponsesRequestToCodex(_ string, inputRawJSON []byte, _ bool) []byte {
	rawJSON := inputRawJSON

	inputResult := util.GetGJSONBytesNoCopy(rawJSON, "input")
	if inputResult.Type == gjson.String {
		input, _ := sjson.SetBytes(
			[]byte(`[{"type":"message","role":"user","content":[{"type":"input_text","text":""}]}]`),
			"0.content.0.text", inputResult.String(),
		)
		rawJSON, _ = sjson.SetRawBytes(rawJSON, "input", input)
	}

	rawJSON = setCodexRequiredBool(rawJSON, "stream", true)
	rawJSON = setCodexRequiredBool(rawJSON, "store", false)
	if gjson.GetBytes(rawJSON, "parallel_tool_calls").Type != gjson.False {
		rawJSON = setCodexRequiredBool(rawJSON, "parallel_tool_calls", true)
	}
	rawJSON = setCodexRequiredInclude(rawJSON)

	// An explicit Responses limit takes precedence over the legacy request fields.
	if limit := gjson.GetBytes(rawJSON, "max_output_tokens"); limit.Type == gjson.Null {
		if legacy := translatorcommon.CodexOutputTokenLimit(
			gjson.GetBytes(rawJSON, "max_completion_tokens"), gjson.GetBytes(rawJSON, "max_tokens"),
		); legacy != "" {
			rawJSON, _ = sjson.SetRawBytes(rawJSON, "max_output_tokens", []byte(legacy))
		}
	}
	rawJSON = deleteCodexRequestFields(rawJSON, "max_completion_tokens", "max_tokens", "temperature", "top_p")
	rawJSON = translatorcommon.NormalizeCodexStreamOptions(rawJSON)
	if serviceTier := gjson.GetBytes(rawJSON, "service_tier"); serviceTier.Exists() {
		tier := strings.ToLower(strings.TrimSpace(serviceTier.String()))
		if tier == "fast" {
			tier = "priority"
		}
		if serviceTier.Type == gjson.String && (tier == "priority" || tier == "ultrafast") {
			if serviceTier.String() != tier {
				rawJSON, _ = sjson.SetBytes(rawJSON, "service_tier", tier)
			}
		} else {
			rawJSON = deleteCodexRequestFields(rawJSON, "service_tier")
		}
	}

	rawJSON = deleteCodexRequestFields(
		rawJSON,
		"truncation",
		"prompt_cache_options",
		"prompt_cache_retention",
	)
	rawJSON = stripCodexResponsesCacheBreakpoints(rawJSON)
	rawJSON = applyResponsesCompactionCompatibility(rawJSON)

	// Delete the user field as it is not supported by the Codex upstream.
	rawJSON = deleteCodexRequestFields(rawJSON, "user")

	// Convert role "system" to "developer" in input array to comply with Codex API requirements.
	rawJSON = convertSystemRoleToDeveloperWithInput(rawJSON, util.GetGJSONBytesNoCopy(rawJSON, "input"))
	rawJSON = normalizeCodexBuiltinTools(rawJSON)
	for index, item := range util.GetGJSONBytesNoCopy(rawJSON, "input").Array() {
		arguments := item.Get("arguments")
		if item.Get("type").String() == "function_call" && arguments.Type == gjson.String &&
			strings.TrimSpace(arguments.String()) == "" {
			rawJSON, _ = sjson.SetBytes(rawJSON, "input."+strconv.Itoa(index)+".arguments", "{}")
		}
	}

	return rawJSON
}

func setCodexRequiredBool(rawJSON []byte, path string, value bool) []byte {
	current := gjson.GetBytes(rawJSON, path)
	if (value && current.Type == gjson.True) || (!value && current.Type == gjson.False) {
		return rawJSON
	}

	updated, err := sjson.SetBytes(rawJSON, path, value)
	if err != nil {
		return rawJSON
	}
	return updated
}

func setCodexRequiredInclude(rawJSON []byte) []byte {
	current := gjson.GetBytes(rawJSON, "include")
	values := current.Array()
	includeSources := false
	for _, value := range values {
		if current.IsArray() && value.Type == gjson.String && value.String() == "web_search_call.action.sources" {
			includeSources = true
			break
		}
	}
	expected := []string{"reasoning.encrypted_content"}
	if includeSources {
		expected = append(expected, "web_search_call.action.sources")
	}
	matches := current.IsArray() && len(values) == len(expected)
	if matches {
		for index, value := range values {
			if value.Type != gjson.String || value.String() != expected[index] {
				matches = false
				break
			}
		}
	}
	if matches {
		return rawJSON
	}

	updated, err := sjson.SetBytes(rawJSON, "include", expected)
	if err != nil {
		return rawJSON
	}
	return updated
}

func deleteCodexRequestFields(rawJSON []byte, paths ...string) []byte {
	for _, path := range paths {
		if !gjson.GetBytes(rawJSON, path).Exists() {
			continue
		}

		updated, err := sjson.DeleteBytes(rawJSON, path)
		if err == nil {
			rawJSON = updated
		}
	}
	return rawJSON
}

// stripCodexResponsesCacheBreakpoints removes unsupported cache hints from
// individual Responses content parts.
func stripCodexResponsesCacheBreakpoints(rawJSON []byte) []byte {
	if !bytes.Contains(rawJSON, []byte(`"prompt_cache_breakpoint"`)) {
		return rawJSON
	}

	input := util.GetGJSONBytesNoCopy(rawJSON, "input")
	if !input.IsArray() {
		return rawJSON
	}

	changed := false
	inputItems := make([][]byte, 0, len(input.Array()))
	for _, item := range input.Array() {
		itemRaw := []byte(item.Raw)
		for _, path := range []string{"content", "output"} {
			content := item.Get(path)
			if !content.IsArray() {
				continue
			}
			parts := make([][]byte, 0, len(content.Array()))
			contentChanged := false
			for _, part := range content.Array() {
				partRaw := []byte(part.Raw)
				if part.Get("prompt_cache_breakpoint").Exists() {
					if updated, err := sjson.DeleteBytes(partRaw, "prompt_cache_breakpoint"); err == nil {
						partRaw = updated
						contentChanged = true
					}
				}
				parts = append(parts, partRaw)
			}
			if contentChanged {
				if updated, err := sjson.SetRawBytes(itemRaw, path, translatorcommon.JoinRawArray(parts)); err == nil {
					itemRaw = updated
					changed = true
				}
			}
		}
		if item.Get("prompt_cache_breakpoint").Exists() {
			if updated, err := sjson.DeleteBytes(itemRaw, "prompt_cache_breakpoint"); err == nil {
				itemRaw = updated
				changed = true
			}
		}
		inputItems = append(inputItems, itemRaw)
	}
	if !changed {
		return rawJSON
	}

	updated, err := sjson.SetRawBytes(
		rawJSON,
		"input",
		translatorcommon.JoinRawArray(inputItems),
	)
	if err != nil {
		return rawJSON
	}
	return updated
}

// applyResponsesCompactionCompatibility handles OpenAI Responses context_management.compaction
// for Codex upstream compatibility.
//
// Codex /responses currently rejects context_management with:
// {"detail":"Unsupported parameter: context_management"}.
//
// Compatibility strategy:
// 1) Remove context_management before forwarding to Codex upstream.
func applyResponsesCompactionCompatibility(rawJSON []byte) []byte {
	if !gjson.GetBytes(rawJSON, "context_management").Exists() {
		return rawJSON
	}

	rawJSON, _ = sjson.DeleteBytes(rawJSON, "context_management")
	return rawJSON
}

func convertSystemRoleToDeveloperWithInput(
	rawJSON []byte,
	inputResult gjson.Result,
) []byte {
	if !inputResult.IsArray() {
		return rawJSON
	}

	inputItems := inputResult.Array()
	hasSystemRole := false
	for _, item := range inputItems {
		if item.IsObject() && item.Get("role").String() == "system" {
			hasSystemRole = true
			break
		}
	}
	if !hasSystemRole {
		return rawJSON
	}

	rebuiltInput := make([][]byte, 0, len(inputItems))
	for _, item := range inputItems {
		itemRaw := []byte(item.Raw)
		if item.IsObject() && item.Get("role").String() == "system" {
			updatedItem, err := sjson.SetBytes(itemRaw, "role", "developer")
			if err != nil {
				return rawJSON
			}
			itemRaw = updatedItem
		}
		rebuiltInput = append(rebuiltInput, itemRaw)
	}

	updated, err := sjson.SetRawBytes(
		rawJSON,
		"input",
		translatorcommon.JoinRawArray(rebuiltInput),
	)
	if err != nil {
		return rawJSON
	}
	return updated
}

func normalizeCodexBuiltinTools(rawJSON []byte) []byte {
	result := normalizeCodexBuiltinToolArray(rawJSON, "tools")
	result = normalizeCodexBuiltinToolAtPath(result, "tool_choice.type")
	return normalizeCodexBuiltinToolArray(result, "tool_choice.tools")
}

func normalizeCodexBuiltinToolArray(rawJSON []byte, path string) []byte {
	tools := util.GetGJSONBytesNoCopy(rawJSON, path)
	if !tools.IsArray() {
		return rawJSON
	}

	changed := false
	var toolItems [][]byte
	tools.ForEach(
		func(_, tool gjson.Result) bool {
			item := []byte(tool.Raw)
			currentType := tool.Get("type").String()
			normalizedType := normalizeCodexBuiltinToolType(currentType)
			if normalizedType != "" {
				updated, err := sjson.SetBytes(item, "type", normalizedType)
				if err != nil {
					log.WithError(err).Warnf(
						"codex responses: could not normalize builtin tool at %s.%d.type", path, len(toolItems),
					)
				} else {
					item = updated
					changed = true
					log.Debugf(
						"codex responses: normalized builtin tool type at %s.%d.type from %q to %q",
						path,
						len(toolItems),
						currentType,
						normalizedType,
					)
				}
			}
			toolItems = append(toolItems, item)
			return true
		},
	)
	if !changed {
		return rawJSON
	}

	updated, err := sjson.SetRawBytes(
		rawJSON,
		path,
		translatorcommon.JoinRawArray(toolItems),
	)
	if err != nil {
		log.WithError(err).Warnf("codex responses: could not write normalized builtin tools at %s", path)
		return rawJSON
	}
	return updated
}

func normalizeCodexBuiltinToolAtPath(rawJSON []byte, path string) []byte {
	currentType := gjson.GetBytes(rawJSON, path).String()
	normalizedType := normalizeCodexBuiltinToolType(currentType)
	if normalizedType == "" {
		return rawJSON
	}

	updated, err := sjson.SetBytes(rawJSON, path, normalizedType)
	if err != nil {
		log.WithError(err).Warnf("codex responses: could not normalize builtin tool at %s", path)
		return rawJSON
	}

	log.Debugf("codex responses: normalized builtin tool type at %s from %q to %q", path, currentType, normalizedType)
	return updated
}

func normalizeCodexBuiltinToolType(toolType string) string {
	switch toolType {
	case "web_search_preview", "web_search_preview_2025_03_11":
		return "web_search"
	default:
		return ""
	}
}
