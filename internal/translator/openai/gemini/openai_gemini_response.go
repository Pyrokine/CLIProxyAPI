// Package gemini provides response translation functionality for OpenAI to Gemini API.
// This package handles the conversion of OpenAI Chat Completions API responses into Gemini API-compatible
// JSON format, transforming streaming events and non-streaming responses into the format
// expected by Gemini API clients. It supports both streaming and non-streaming modes,
// handling text content, tool calls, and usage metadata appropriately.
//
//goland:noinspection GrazieInspection
package gemini

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	translatorcommon "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/common"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// convertOpenAIResponseToGeminiParams holds parameters for response conversion
type convertOpenAIResponseToGeminiParams struct {
	toolCalls map[int]map[int]*toolCallAccumulator
}

// toolCallAccumulator holds the state for accumulating tool call data
type toolCallAccumulator struct {
	ID        string
	Name      string
	Arguments strings.Builder
}

// ConvertOpenAIResponseToGemini converts OpenAI Chat Completions streaming response format to Gemini API format.
// This function processes OpenAI streaming chunks and transforms them into Gemini-compatible JSON responses.
// It handles text content, tool calls, and usage metadata, outputting responses that match the Gemini API format.
//
// Parameters:
//   - ctx: The context for the request.
//   - modelName: The name of the model.
//   - rawJSON: The raw JSON response from the OpenAI API.
//   - param: A pointer to a parameter object for the conversion.
//
// Returns:
//   - [][]byte: A slice of Gemini-compatible JSON responses.
func ConvertOpenAIResponseToGemini(_ context.Context, _ string, _, _, rawJSON []byte, param *any) [][]byte {
	if *param == nil {
		*param = &convertOpenAIResponseToGeminiParams{toolCalls: make(map[int]map[int]*toolCallAccumulator)}
	}

	// Handle [DONE] marker
	if bytes.Equal(bytes.TrimSpace(rawJSON), []byte("[DONE]")) {
		return [][]byte{}
	}

	if bytes.HasPrefix(rawJSON, []byte("data:")) {
		rawJSON = bytes.TrimSpace(rawJSON[5:])
	}

	root := gjson.ParseBytes(rawJSON)

	state := (*param).(*convertOpenAIResponseToGeminiParams)

	// Process choices
	if choices := root.Get("choices"); choices.Exists() && choices.IsArray() {
		// Handle empty choices array (usage-only chunk)
		if len(choices.Array()) == 0 {
			// This is a usage-only chunk, handle usage and return
			if usage := root.Get("usage"); usage.IsObject() {
				template := []byte(`{"candidates":[],"usageMetadata":{}}`)

				// Set model if available
				if model := root.Get("model"); model.Exists() {
					template, _ = sjson.SetBytes(template, "model", model.String())
				}

				template, _ = sjson.SetBytes(
					template, "usageMetadata.promptTokenCount", usage.Get("prompt_tokens").Int(),
				)
				template, _ = sjson.SetBytes(
					template, "usageMetadata.candidatesTokenCount", usage.Get("completion_tokens").Int(),
				)
				template, _ = sjson.SetBytes(
					template,
					"usageMetadata.totalTokenCount",
					usage.Get("total_tokens").Int(),
				)
				if reasoningTokens := reasoningTokensFromUsage(usage); reasoningTokens > 0 {
					template, _ = sjson.SetBytes(template, "usageMetadata.thoughtsTokenCount", reasoningTokens)
				}
				return [][]byte{template}
			}
			return [][]byte{}
		}

		var results [][]byte

		choices.ForEach(
			func(choiceIndex, choice gjson.Result) bool {
				// Base Gemini response template without finishReason; set when known
				template := []byte(`{"candidates":[{"content":{"parts":[],"role":"model"},"index":0}]}`)

				// Set model if available
				if model := root.Get("model"); model.Exists() {
					template, _ = sjson.SetBytes(template, "model", model.String())
				}

				candidateIndex := openAIChoiceIndex(choice, int(choiceIndex.Int()))
				template, _ = sjson.SetBytes(template, "candidates.0.index", candidateIndex)
				delta := choice.Get("delta")
				toolCallsForChoice := state.toolCalls[candidateIndex]

				// Handle reasoning/thinking delta
				if reasoning := delta.Get("reasoning_content"); reasoning.Exists() {
					for _, reasoningText := range extractReasoningTexts(reasoning) {
						if reasoningText == "" {
							continue
						}
						reasoningTemplate := append([]byte(nil), template...)
						reasoningTemplate, _ = sjson.SetBytes(
							reasoningTemplate, "candidates.0.content.parts.0.thought", true,
						)
						reasoningTemplate, _ = sjson.SetBytes(
							reasoningTemplate, "candidates.0.content.parts.0.text", reasoningText,
						)
						results = append(results, reasoningTemplate)
					}
				}

				for _, text := range openAIContentTexts(delta.Get("content")) {
					contentTemplate, _ := sjson.SetBytes(template, "candidates.0.content.parts.0.text", text)
					results = append(results, contentTemplate)
				}

				// Handle tool calls delta
				if toolCalls := delta.Get("tool_calls"); toolCalls.Exists() && toolCalls.IsArray() &&
					len(toolCalls.Array()) > 0 {
					toolCalls.ForEach(
						func(_, toolCall gjson.Result) bool {
							toolIndex := int(toolCall.Get("index").Int())
							toolID := toolCall.Get("id").String()
							toolType := toolCall.Get("type").String()
							function := toolCall.Get("function")

							// Skip non-function tool calls explicitly marked as other types.
							if toolType != "" && toolType != "function" {
								return true
							}

							// OpenAI streaming deltas may omit the type field while still carrying function data.
							if !function.Exists() {
								return true
							}

							functionName := function.Get("name").String()
							functionArgs := function.Get("arguments").String()

							if toolCallsForChoice == nil {
								toolCallsForChoice = make(map[int]*toolCallAccumulator)
								state.toolCalls[candidateIndex] = toolCallsForChoice
							}
							acc := toolCallsForChoice[toolIndex]
							if acc == nil || (acc.ID != "" && toolID != "" && toolID != acc.ID) {
								acc = &toolCallAccumulator{}
								toolCallsForChoice[toolIndex] = acc
							}

							// Update ID if provided
							if toolID != "" {
								acc.ID = toolID
							}

							// Update name if provided
							if functionName != "" {
								acc.Name = functionName
							}

							// Accumulate arguments
							if functionArgs != "" {
								acc.Arguments.WriteString(functionArgs)
							}

							return true
						},
					)
				}

				// Handle finish reason
				if finishReason := choice.Get("finish_reason"); finishReason.Type == gjson.String &&
					finishReason.String() != "" {
					geminiFinishReason := mapOpenAIFinishReasonToGemini(finishReason.String())
					template, _ = sjson.SetBytes(template, "candidates.0.finishReason", geminiFinishReason)

					// If we have accumulated tool calls, output them now
					if len(toolCallsForChoice) > 0 {
						for partIndex, toolIndex := range slices.Sorted(maps.Keys(toolCallsForChoice)) {
							accumulator := toolCallsForChoice[toolIndex]
							namePath := fmt.Sprintf(
								"candidates.0.content.parts.%d.functionCall.name",
								partIndex,
							)
							argsPath := fmt.Sprintf(
								"candidates.0.content.parts.%d.functionCall.args",
								partIndex,
							)
							template, _ = sjson.SetBytes(template, namePath, accumulator.Name)
							if accumulator.ID != "" {
								template, _ = sjson.SetBytes(
									template,
									fmt.Sprintf("candidates.0.content.parts.%d.functionCall.id", partIndex),
									accumulator.ID,
								)
							}
							template, _ = sjson.SetRawBytes(
								template,
								argsPath,
								[]byte(parseArgsToObjectRaw(accumulator.Arguments.String())),
							)
						}
						delete(state.toolCalls, candidateIndex)
					}
				}

				// Handle usage information
				if usage := root.Get("usage"); usage.IsObject() {
					template, _ = sjson.SetBytes(
						template, "usageMetadata.promptTokenCount", usage.Get("prompt_tokens").Int(),
					)
					template, _ = sjson.SetBytes(
						template, "usageMetadata.candidatesTokenCount", usage.Get("completion_tokens").Int(),
					)
					template, _ = sjson.SetBytes(
						template, "usageMetadata.totalTokenCount", usage.Get("total_tokens").Int(),
					)
					if reasoningTokens := reasoningTokensFromUsage(usage); reasoningTokens > 0 {
						template, _ = sjson.SetBytes(
							template,
							"usageMetadata.thoughtsTokenCount",
							reasoningTokens,
						)
					}
					results = append(results, template)
					return true
				}
				if gjson.GetBytes(template, "candidates.0.finishReason").Exists() {
					results = append(results, template)
				}
				return true
			},
		)
		return results
	}
	return [][]byte{}
}

// mapOpenAIFinishReasonToGemini maps OpenAI finish reasons to Gemini finish reasons
func mapOpenAIFinishReasonToGemini(openAIReason string) string {
	switch openAIReason {
	case "stop":
		return "STOP"
	case "length":
		return "MAX_TOKENS"
	case "tool_calls":
		return "STOP" // Gemini doesn't have a specific tool_calls finish reason
	case "content_filter":
		return "SAFETY"
	default:
		return "STOP"
	}
}

// parseArgsToObjectRaw safely parses a JSON string of function arguments into an object JSON string.
// It returns "{}" if the input is empty or cannot be parsed as a JSON object.
func parseArgsToObjectRaw(argsStr string) string {
	trimmed := strings.TrimSpace(argsStr)
	if trimmed == "" || trimmed == "{}" {
		return "{}"
	}

	// First try strict JSON
	if gjson.Valid(trimmed) {
		strict := gjson.Parse(trimmed)
		if strict.IsObject() {
			return strict.Raw
		}
	}

	// Tolerant parse: handle streams where values are barewords (e.g., 北京, Celsius)
	tolerant := tolerantParseJSONObjectRaw(trimmed)
	if tolerant != "{}" {
		return tolerant
	}

	// Fallback: return empty object when parsing fails
	return "{}"
}

func escapeSjsonPathKey(key string) string {
	key = strings.ReplaceAll(key, `\`, `\\`)
	key = strings.ReplaceAll(key, `.`, `\.`)
	return key
}

// tolerantParseJSONObjectRaw attempts to parse a JSON-like object string into a JSON object string, tolerating
// bareword values (unquoted strings) commonly seen during streamed tool calls.
// Example input: {"location": 北京, "unit": Celsius}
func tolerantParseJSONObjectRaw(s string) string {
	// Ensure we operate within the outermost braces if present
	start := strings.Index(s, "{")
	end := strings.LastIndex(s, "}")
	if start == -1 || end == -1 || start >= end {
		return "{}"
	}
	content := s[start+1 : end]

	runes := []rune(content)
	n := len(runes)
	i := 0
	result := []byte(`{}`)

	for i < n {
		// Skip whitespace and commas
		for i < n && (runes[i] == ' ' || runes[i] == '\n' || runes[i] == '\r' || runes[i] == '\t' || runes[i] == ',') {
			i++
		}
		if i >= n {
			break
		}

		// Expect quoted key
		if runes[i] != '"' {
			// Unable to parse this segment reliably; skip to next comma
			for i < n && runes[i] != ',' {
				i++
			}
			continue
		}

		// Parse JSON string for key
		keyToken, nextIdx := parseJSONStringRunes(runes, i)
		if nextIdx == -1 {
			break
		}
		keyName := jsonStringTokenToRawString(keyToken)
		sjsonKey := escapeSjsonPathKey(keyName)
		i = nextIdx

		// Skip whitespace
		for i < n && (runes[i] == ' ' || runes[i] == '\n' || runes[i] == '\r' || runes[i] == '\t') {
			i++
		}
		if i >= n || runes[i] != ':' {
			break
		}
		i++ // skip ':'
		// Skip whitespace
		for i < n && (runes[i] == ' ' || runes[i] == '\n' || runes[i] == '\r' || runes[i] == '\t') {
			i++
		}
		if i >= n {
			break
		}

		// Parse value (string, number, object/array, bareword)
		switch runes[i] {
		case '"':
			// JSON string
			valToken, ni := parseJSONStringRunes(runes, i)
			if ni == -1 {
				// Malformed; treat as empty string
				result, _ = sjson.SetBytes(result, sjsonKey, "")
				i = n
			} else {
				result, _ = sjson.SetBytes(result, sjsonKey, jsonStringTokenToRawString(valToken))
				i = ni
			}
		case '{', '[':
			// Bracketed value: attempt to capture balanced structure
			seg, ni := captureBracketed(runes, i)
			if ni == -1 {
				i = n
			} else {
				if gjson.Valid(seg) {
					result, _ = sjson.SetRawBytes(result, sjsonKey, []byte(seg))
				} else {
					result, _ = sjson.SetBytes(result, sjsonKey, seg)
				}
				i = ni
			}
		default:
			// Bare token until next comma or end
			j := i
			for j < n && runes[j] != ',' {
				j++
			}
			token := strings.TrimSpace(string(runes[i:j]))
			// Interpret common JSON atoms and numbers; otherwise treat as string
			if token == "true" {
				result, _ = sjson.SetBytes(result, sjsonKey, true)
			} else if token == "false" {
				result, _ = sjson.SetBytes(result, sjsonKey, false)
			} else if token == "null" {
				result, _ = sjson.SetBytes(result, sjsonKey, nil)
			} else if numVal, ok := tryParseNumber(token); ok {
				result, _ = sjson.SetBytes(result, sjsonKey, numVal)
			} else {
				result, _ = sjson.SetBytes(result, sjsonKey, token)
			}
			i = j
		}

		// Skip trailing whitespace and optional comma before next pair
		for i < n && (runes[i] == ' ' || runes[i] == '\n' || runes[i] == '\r' || runes[i] == '\t') {
			i++
		}
		if i < n && runes[i] == ',' {
			i++
		}
	}

	return string(result)
}

// parseJSONStringRunes returns the JSON string token (including quotes) and the index just after it.
func parseJSONStringRunes(runes []rune, start int) (string, int) {
	if start >= len(runes) || runes[start] != '"' {
		return "", -1
	}
	i := start + 1
	escaped := false
	for i < len(runes) {
		r := runes[i]
		if r == '\\' && !escaped {
			escaped = true
			i++
			continue
		}
		if r == '"' && !escaped {
			return string(runes[start : i+1]), i + 1
		}
		escaped = false
		i++
	}
	return string(runes[start:]), -1
}

// jsonStringTokenToRawString converts a JSON string token (including quotes) to a raw Go string value.
func jsonStringTokenToRawString(token string) string {
	r := gjson.Parse(token)
	if r.Type == gjson.String {
		return r.String()
	}
	// Fallback: strip surrounding quotes if present
	if len(token) >= 2 && token[0] == '"' && token[len(token)-1] == '"' {
		return token[1 : len(token)-1]
	}
	return token
}

// captureBracketed captures a balanced JSON object/array starting at index i.
// Returns the segment string and the index just after it; -1 if malformed.
func captureBracketed(runes []rune, i int) (string, int) {
	if i >= len(runes) {
		return "", -1
	}
	startRune := runes[i]
	var endRune rune
	if startRune == '{' {
		endRune = '}'
	} else if startRune == '[' {
		endRune = ']'
	} else {
		return "", -1
	}
	depth := 0
	j := i
	inStr := false
	escaped := false
	for j < len(runes) {
		r := runes[j]
		if inStr {
			if r == '\\' && !escaped {
				escaped = true
				j++
				continue
			}
			if r == '"' && !escaped {
				inStr = false
			} else {
				escaped = false
			}
			j++
			continue
		}
		if r == '"' {
			inStr = true
			j++
			continue
		}
		if r == startRune {
			depth++
		} else if r == endRune {
			depth--
			if depth == 0 {
				return string(runes[i : j+1]), j + 1
			}
		}
		j++
	}
	return string(runes[i:]), -1
}

// tryParseNumber attempts to parse a string as an int or float.
func tryParseNumber(s string) (any, bool) {
	if s == "" {
		return nil, false
	}
	// Try integer
	if i64, errParseInt := strconv.ParseInt(s, 10, 64); errParseInt == nil {
		return i64, true
	}
	if u64, errParseUInt := strconv.ParseUint(s, 10, 64); errParseUInt == nil {
		return u64, true
	}
	if f64, errParseFloat := strconv.ParseFloat(s, 64); errParseFloat == nil {
		return f64, true
	}
	return nil, false
}

// ConvertOpenAIResponseToGeminiNonStream converts a non-streaming OpenAI response to a non-streaming Gemini response.
//
// Parameters:
//   - ctx: The context for the request.
//   - modelName: The name of the model.
//   - rawJSON: The raw JSON response from the OpenAI API.
//   - param: A pointer to a parameter object for the conversion.
//
// Returns:
//   - []byte: A Gemini-compatible JSON response.
func ConvertOpenAIResponseToGeminiNonStream(_ context.Context, _ string, _, _, rawJSON []byte, _ *any) []byte {
	root := gjson.ParseBytes(rawJSON)

	// Base Gemini response template without finishReason; set when known
	out := []byte(`{"candidates":[{"content":{"parts":[],"role":"model"},"index":0}]}`)

	// Set model if available
	if model := root.Get("model"); model.Exists() {
		out, _ = sjson.SetBytes(out, "model", model.String())
	}

	// Each choice has its own parts, index, and finish reason.
	if choices := root.Get("choices"); choices.IsArray() {
		for position, choice := range choices.Array() {
			candidate := []byte(`{"content":{"parts":[],"role":"model"},"index":0}`)
			candidate, _ = sjson.SetBytes(candidate, "index", openAIChoiceIndex(choice, position))
			message := choice.Get("message")
			partIndex := 0

			// Handle reasoning content before visible text.
			for _, reasoning := range extractReasoningTexts(message.Get("reasoning_content")) {
				if reasoning == "" {
					continue
				}
				path := fmt.Sprintf("content.parts.%d", partIndex)
				candidate, _ = sjson.SetBytes(candidate, path+".thought", true)
				candidate, _ = sjson.SetBytes(candidate, path+".text", reasoning)
				partIndex++
			}
			for _, text := range openAIContentTexts(message.Get("content")) {
				candidate, _ = sjson.SetBytes(candidate, fmt.Sprintf("content.parts.%d.text", partIndex), text)
				partIndex++
			}
			if toolCalls := message.Get("tool_calls"); toolCalls.IsArray() {
				for _, toolCall := range toolCalls.Array() {
					if toolCall.Get("type").String() != "function" {
						continue
					}
					function := toolCall.Get("function")
					path := fmt.Sprintf("content.parts.%d.functionCall.", partIndex)
					candidate, _ = sjson.SetBytes(candidate, path+"name", function.Get("name").String())
					if id := toolCall.Get("id").String(); id != "" {
						candidate, _ = sjson.SetBytes(candidate, path+"id", id)
					}
					candidate, _ = sjson.SetRawBytes(
						candidate, path+"args", []byte(parseArgsToObjectRaw(function.Get("arguments").String())),
					)
					partIndex++
				}
			}
			if reason := choice.Get("finish_reason"); reason.Type == gjson.String && reason.String() != "" {
				candidate, _ = sjson.SetBytes(candidate, "finishReason", mapOpenAIFinishReasonToGemini(reason.String()))
			}
			out, _ = sjson.SetRawBytes(out, fmt.Sprintf("candidates.%d", position), candidate)
		}
	}

	// Handle usage information
	if usage := root.Get("usage"); usage.IsObject() {
		out, _ = sjson.SetBytes(out, "usageMetadata.promptTokenCount", usage.Get("prompt_tokens").Int())
		out, _ = sjson.SetBytes(out, "usageMetadata.candidatesTokenCount", usage.Get("completion_tokens").Int())
		out, _ = sjson.SetBytes(out, "usageMetadata.totalTokenCount", usage.Get("total_tokens").Int())
		if reasoningTokens := reasoningTokensFromUsage(usage); reasoningTokens > 0 {
			out, _ = sjson.SetBytes(out, "usageMetadata.thoughtsTokenCount", reasoningTokens)
		}
	}

	return out
}

func tokenCount(_ context.Context, count int64) []byte {
	return translatorcommon.GeminiTokenCountJSON(count)
}

func openAIChoiceIndex(choice gjson.Result, position int) int {
	if index := choice.Get("index"); index.Type == gjson.Number {
		return int(index.Int())
	}
	return position
}

func openAIContentTexts(content gjson.Result) []string {
	if content.Type == gjson.String && content.Str != "" {
		return []string{content.Str}
	}
	var texts []string
	for _, part := range content.Array() {
		kind := part.Get("type").String()
		if kind == "text" || kind == "output_text" {
			if text := part.Get("text"); text.Type == gjson.String && text.Str != "" {
				texts = append(texts, text.Str)
			}
		}
	}
	return texts
}

func reasoningTokensFromUsage(usage gjson.Result) int64 {
	if usage.Exists() {
		if v := usage.Get("completion_tokens_details.reasoning_tokens"); v.Exists() {
			return v.Int()
		}
		if v := usage.Get("output_tokens_details.reasoning_tokens"); v.Exists() {
			return v.Int()
		}
	}
	return 0
}

func extractReasoningTexts(node gjson.Result) []string {
	var texts []string
	if !node.Exists() {
		return texts
	}

	if node.IsArray() {
		node.ForEach(
			func(_, value gjson.Result) bool {
				texts = append(texts, extractReasoningTexts(value)...)
				return true
			},
		)
		return texts
	}

	// noinspection GoSwitchMissingCasesForIotaConsts — only String and JSON carry extractable text.
	switch node.Type {
	case gjson.String:
		texts = append(texts, node.String())
	case gjson.JSON:
		if text := node.Get("text"); text.Exists() {
			texts = append(texts, text.String())
		} else if raw := strings.TrimSpace(node.Raw); raw != "" && !strings.HasPrefix(
			raw, "{",
		) && !strings.HasPrefix(raw, "[") {
			texts = append(texts, raw)
		}
	}

	return texts
}
