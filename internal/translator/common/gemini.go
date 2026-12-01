package common

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// NormalizeGeminiSchema converts types at schema positions, retaining exact numeric constraints.
// Only a protobuf Schema field assigns an enum meaning to numeric type values.
func NormalizeGeminiSchema(schema gjson.Result, proto bool) []byte {
	raw := []byte(schema.Raw)
	if !schema.IsObject() {
		return raw
	}
	var value map[string]any
	decoder := json.NewDecoder(strings.NewReader(schema.Raw))
	decoder.UseNumber()
	if decoder.Decode(&value) != nil || !normalizeGeminiSchemaNode(value, proto) {
		return raw
	}
	normalized, err := json.Marshal(value)
	if err != nil {
		return raw
	}
	return normalized
}

func normalizeGeminiSchemaNode(node any, proto bool) (changed bool) {
	types := [...]string{"", "string", "number", "integer", "boolean", "array", "object", "null"}
	switch value := node.(type) {
	case []any:
		for _, child := range value {
			if normalizeGeminiSchemaNode(child, proto) {
				changed = true
			}
		}
	case map[string]any:
		switch kind := value["type"].(type) {
		case string:
			normalized := strings.ToLower(kind)
			if normalized != kind && slices.Contains(types[1:], normalized) {
				value["type"] = normalized
				changed = true
			}
		case json.Number:
			if proto {
				if n, err := strconv.Atoi(string(kind)); err == nil && n > 0 && n < len(types) {
					value["type"] = types[n]
					changed = true
				}
			}
		}
		if proto {
			for _, key := range []string{
				"minItems", "maxItems", "minLength", "maxLength", "minProperties", "maxProperties",
			} {
				if raw, ok := value[key].(string); ok &&
					gjson.Valid(raw) && gjson.Parse(raw).Type == gjson.Number && !strings.ContainsAny(
					raw, ".eE- \t\r\n",
				) {
					value[key] = json.Number(raw)
					changed = true
				}
			}
		}
		for _, key := range util.SchemaMapKeywords {
			if children, ok := value[key].(map[string]any); ok {
				for _, child := range children {
					if _, isSchema := child.(map[string]any); isSchema && normalizeGeminiSchemaNode(child, proto) {
						changed = true
					}
				}
			}
		}
		for _, key := range util.SchemaValueKeywords {
			if normalizeGeminiSchemaNode(value[key], proto) {
				changed = true
			}
		}
	}
	return changed
}

const GeminiClaudeMalformedCallError = (`{"type":"error","error":{"type":"api_error","message":"Upstream Gemini ` +
	`returned a malformed function call"}}`)

// GeminiClaudeTerminalError projects a provider error or malformed call without a success terminal.
func GeminiClaudeTerminalError(root gjson.Result, emitted bool) []byte {
	reported := root.Get("error")
	if !reported.IsObject() {
		reported = root.Get("response.error")
	}
	candidate := root.Get("candidates.0")
	if !candidate.Exists() {
		candidate = root.Get("response.candidates.0")
	}
	message := reported.Get("message").String()
	if reported.IsObject() {
		if message == "" {
			message = "Upstream Gemini request failed"
		}
	} else {
		if emitted || !strings.EqualFold(candidate.Get("finishReason").String(), "MALFORMED_FUNCTION_CALL") {
			return nil
		}
		for _, part := range candidate.Get("content.parts").Array() {
			if strings.TrimSpace(part.Get("text").String()) != "" {
				return nil
			}
		}
		return []byte(GeminiClaudeMalformedCallError)
	}
	body, _ := sjson.SetBytes([]byte(`{"type":"error","error":{"type":"api_error"}}`), "error.message", message)
	return body
}

// GeminiClaudeStopReason keeps upstream outcomes ahead of tool-call defaults.
func GeminiClaudeStopReason(reason string, sawToolCall bool) string {
	switch strings.ToUpper(strings.TrimSpace(reason)) {
	case "MAX_TOKENS":
		return "max_tokens"
	case "SAFETY", "RECITATION", "PROHIBITED_CONTENT", "SPII", "BLOCKLIST", "IMAGE_SAFETY":
		return "refusal"
	}
	if sawToolCall {
		return "tool_use"
	}
	return "end_turn"
}

// HasAntigravityResponsePayload detects generated content and output accounting in an unwrapped response.
func HasAntigravityResponsePayload(root gjson.Result) bool {
	if slices.ContainsFunc(root.Get("candidates").Array(), AntigravityCandidateHasOutput) {
		return true
	}
	for _, key := range []string{"usageMetadata", "cpaUsageMetadata"} {
		usage := root.Get(key)
		if usage.Get("candidatesTokenCount").Int() > 0 || usage.Get("thoughtsTokenCount").Int() > 0 {
			return true
		}
	}
	return false
}

// AntigravityCandidateHasOutput distinguishes generated parts from blank placeholders.
func AntigravityCandidateHasOutput(candidate gjson.Result) bool {
	if len(candidate.Get("groundingMetadata.groundingChunks").Array()) > 0 {
		return true
	}
	for _, part := range candidate.Get("content.parts").Array() {
		if strings.TrimSpace(part.Get("text").Str) != "" || GeminiFunctionCall(part).Get("name").Str != "" {
			return true
		}
		for _, key := range []string{
			"fileData.fileUri", "file_data.file_uri", "executableCode.code", "executable_code.code",
			"codeExecutionResult.output", "code_execution_result.output",
		} {
			if part.Get(key).Str != "" {
				return true
			}
		}
		if !part.Get("thought").Bool() &&
			(part.Get("inlineData.data").Str != "" || part.Get("inline_data.data").Str != "") {
			return true
		}
	}
	return false
}

// NormalizeAntigravityMedia canonicalizes media only in part lists, leaving tool arguments and result values intact.
func NormalizeAntigravityMedia(body []byte) []byte {
	normalizePart := func(part gjson.Result, path string) {
		for _, container := range [][2]string{{"inline_data", "inlineData"}, {"file_data", "fileData"}} {
			snake, camel := container[0], container[1]
			media := part.Get(camel)
			if alias := part.Get(snake); alias.IsObject() {
				if !media.Exists() {
					media = alias
					body, _ = sjson.SetRawBytes(body, path+"."+camel, []byte(alias.Raw))
				}
				body, _ = sjson.DeleteBytes(body, path+"."+snake)
			}
			for _, field := range [][2]string{{"mime_type", "mimeType"}, {"file_uri", "fileUri"}} {
				if camel == "inlineData" && field[0] == "file_uri" {
					continue
				}
				if alias := media.Get(field[0]); alias.Exists() {
					if !media.Get(field[1]).Exists() {
						body, _ = sjson.SetRawBytes(body, path+"."+camel+"."+field[1], []byte(alias.Raw))
					}
					body, _ = sjson.DeleteBytes(body, path+"."+camel+"."+field[0])
				}
			}
		}
	}
	normalizeParts := func(path string) {
		for i, part := range util.GetGJSONBytesNoCopy(body, path).Array() {
			partPath := path + "." + strconv.Itoa(i)
			normalizePart(part, partPath)
			for _, field := range []string{"functionResponse", "function_response"} {
				for j, resultPart := range part.Get(field + ".parts").Array() {
					normalizePart(resultPart, partPath+"."+field+".parts."+strconv.Itoa(j))
				}
			}
		}
	}
	for i := range util.GetGJSONBytesNoCopy(body, "request.contents").Array() {
		normalizeParts(fmt.Sprintf("request.contents.%d.parts", i))
	}
	for _, path := range []string{"request.systemInstruction.parts", "request.system_instruction.parts"} {
		normalizeParts(path)
	}
	return body
}

// StripGeminiServerToolInvocations removes the Gemini-only capability before another wire consumes it.
func StripGeminiServerToolInvocations(payload []byte) []byte {
	const path = "toolConfig.includeServerSideToolInvocations"
	if !gjson.GetBytes(payload, path).Exists() {
		return payload
	}
	payload, _ = sjson.DeleteBytes(payload, path)
	if configuration := gjson.GetBytes(
		payload, "toolConfig",
	); configuration.IsObject() && len(configuration.Map()) == 0 {
		payload, _ = sjson.DeleteBytes(payload, "toolConfig")
	}
	return payload
}

// GeminiInteractionsError preserves a provider error in the Interactions stream format.
func GeminiInteractionsError(errorNode gjson.Result, id string) []byte {
	payload := []byte(
		`{"interaction":{"id":"","status":"failed","object":"interaction"},"event_type":"interaction.failed"}`,
	)
	payload, _ = sjson.SetBytes(payload, "interaction.id", id)
	payload, _ = sjson.SetRawBytes(payload, "interaction.error", []byte(errorNode.Raw))
	return SSEEventData("interaction.failed", payload)
}

// ReorderGeminiUserParts places trailing text before function responses within
// one user turn. Image and other part slots are left untouched.
func ReorderGeminiUserParts(parts [][]byte) [][]byte {
	seenFunctionResponse := false
	hasTrailingText := false
	textParts := make([][]byte, 0, len(parts))
	functionResponses := make([][]byte, 0, len(parts))
	reorderSlots := make([]int, 0, len(parts))

	for index, part := range parts {
		isText := gjson.GetBytes(part, "text").Exists()
		isFunctionResponse := geminiFunctionResponsePart(part)
		if !isText && !isFunctionResponse {
			continue
		}
		reorderSlots = append(reorderSlots, index)
		if isText {
			textParts = append(textParts, part)
			if seenFunctionResponse {
				hasTrailingText = true
			}
			continue
		}
		seenFunctionResponse = true
		functionResponses = append(functionResponses, part)
	}
	if !hasTrailingText {
		return parts
	}

	ordered := append([][]byte(nil), parts...)
	reordered := append(textParts, functionResponses...)
	for index, slot := range reorderSlots {
		ordered[slot] = reordered[index]
	}
	return ordered
}

// MergeAdjacentGeminiContents merges consecutive user turns at their existing
// user boundary. Function responses remain in result slots, trailing text is
// placed before them, and image or other part slots are not moved.
func MergeAdjacentGeminiContents(contents [][]byte) [][]byte {
	return mergeAdjacentGeminiContents(contents, false)
}

// MergeAdjacentGeminiUserContents merges consecutive plain user turns while
// preserving every function-response boundary and all part order within a turn.
func MergeAdjacentGeminiUserContents(contents [][]byte) [][]byte {
	return mergeAdjacentGeminiContents(contents, true)
}

func mergeAdjacentGeminiContents(contents [][]byte, preserveFunctionResponseBoundary bool) [][]byte {
	if len(contents) <= 1 {
		return contents
	}

	merged := make([][]byte, 0, len(contents))
	for _, content := range contents {
		if !validGeminiContent(content) {
			continue
		}
		if len(merged) == 0 || gjson.GetBytes(content, "role").String() != "user" {
			merged = append(merged, content)
			continue
		}

		lastIndex := len(merged) - 1
		last := merged[lastIndex]
		if gjson.GetBytes(last, "role").String() != "user" ||
			preserveFunctionResponseBoundary &&
				(ContentHasGeminiFunctionResponse(last) || ContentHasGeminiFunctionResponse(content)) {
			merged = append(merged, content)
			continue
		}

		parts := append(geminiContentParts(last), geminiContentParts(content)...)
		if !preserveFunctionResponseBoundary {
			parts = ReorderGeminiUserParts(parts)
		}
		updated, err := sjson.SetRawBytes(last, "parts", JoinRawArray(parts))
		if err != nil {
			merged = append(merged, content)
			continue
		}
		merged[lastIndex] = updated
	}
	return merged
}

func geminiFunctionResponsePart(part []byte) bool {
	return gjson.GetBytes(part, "functionResponse").Exists() ||
		gjson.GetBytes(part, "function_response").Exists()
}

func validGeminiContent(content []byte) bool {
	if len(content) == 0 {
		return false
	}
	parts := gjson.GetBytes(content, "parts")
	return parts.IsArray() && len(parts.Array()) > 0
}

func geminiContentParts(content []byte) [][]byte {
	parts := gjson.GetBytes(content, "parts").Array()
	rawParts := make([][]byte, 0, len(parts))
	for _, part := range parts {
		rawParts = append(rawParts, []byte(part.Raw))
	}
	return rawParts
}

// GeminiContentRole infers model turns from function calls when the wire omits its role.
func GeminiContentRole(content gjson.Result) string {
	if role := content.Get("role"); role.Type == gjson.String && strings.TrimSpace(role.String()) != "" {
		return role.String()
	}
	for _, part := range content.Get("parts").Array() {
		if GeminiFunctionCall(part).IsObject() {
			return "model"
		}
	}
	return "user"
}

// GeminiFunctionCall recognizes both Gemini wire field spellings.
func GeminiFunctionCall(part gjson.Result) gjson.Result {
	if call := part.Get("functionCall"); call.Exists() {
		return call
	}
	return part.Get("function_call")
}

// GeminiFunctionResponse recognizes both Gemini wire field spellings.
func GeminiFunctionResponse(part gjson.Result) gjson.Result {
	if result := part.Get("functionResponse"); result.Exists() {
		return result
	}
	return part.Get("function_response")
}

// contentHasGeminiFunctionCall reports whether a content turn contains a tool call.
func contentHasGeminiFunctionCall(content []byte) bool {
	for _, part := range gjson.GetBytes(content, "parts").Array() {
		if part.Get("functionCall").Exists() || part.Get("function_call").Exists() {
			return true
		}
	}
	return false
}

// SplitGeminiFunctionResponseTurns keeps tool results adjacent to their preceding model call.
func SplitGeminiFunctionResponseTurns(contents [][]byte) [][]byte {
	if len(contents) == 0 {
		return contents
	}

	split := make([][]byte, 0, len(contents))
	for _, content := range contents {
		if gjson.GetBytes(content, "role").String() != "user" || !ContentHasGeminiFunctionResponse(content) {
			split = append(split, content)
			continue
		}
		var responses, other [][]byte
		for _, part := range gjson.GetBytes(content, "parts").Array() {
			if part.Get("functionResponse").Exists() || part.Get("function_response").Exists() {
				responses = append(responses, []byte(part.Raw))
			} else {
				other = append(other, []byte(part.Raw))
			}
		}
		if len(other) == 0 {
			split = append(split, content)
			continue
		}
		responseTurn, responseErr := sjson.SetRawBytes(content, "parts", JoinRawArray(responses))
		otherTurn, otherErr := sjson.SetRawBytes(content, "parts", JoinRawArray(other))
		if responseErr != nil || otherErr != nil {
			log.WithFields(
				log.Fields{
					"response_error": responseErr, "other_error": otherErr,
				},
			).Warn("Gemini tool response turn could not be separated")
			split = append(split, content)
			continue
		}
		split = append(split, responseTurn, otherTurn)
	}

	ordered := make([][]byte, 0, len(split))
	for index := 0; index < len(split); {
		if gjson.GetBytes(split[index], "role").String() != "user" {
			ordered = append(ordered, split[index])
			index++
			continue
		}
		previousModelCalledTool := len(ordered) > 0 &&
			gjson.GetBytes(ordered[len(ordered)-1], "role").String() == "model" &&
			contentHasGeminiFunctionCall(ordered[len(ordered)-1])
		end := index
		for end < len(split) && gjson.GetBytes(split[end], "role").String() == "user" {
			end++
		}
		if !previousModelCalledTool {
			ordered = append(ordered, split[index:end]...)
			index = end
			continue
		}
		var responses, other [][]byte
		var responseTurn []byte
		for _, turn := range split[index:end] {
			if ContentHasGeminiFunctionResponse(turn) {
				if responseTurn == nil {
					responseTurn = turn
				}
				responses = append(responses, geminiContentParts(turn)...)
			} else {
				other = append(other, turn)
			}
		}
		if len(responses) > 0 && end-index > 1 {
			combined, err := sjson.SetRawBytes(responseTurn, "parts", JoinRawArray(responses))
			if err != nil {
				log.WithError(err).Warn("Gemini tool responses could not be combined")
				ordered = append(ordered, split[index:end]...)
			} else {
				ordered = append(ordered, combined)
				ordered = append(ordered, other...)
			}
		} else {
			ordered = append(ordered, split[index:end]...)
		}
		index = end
	}
	return ordered
}

// containsJSONRef reports whether a schema reference appears in a nested function result.
func containsJSONRef(value gjson.Result) bool {
	if !value.IsObject() && !value.IsArray() {
		return false
	}
	found := false
	value.ForEach(
		func(key, child gjson.Result) bool {
			if value.IsObject() && key.String() == "$ref" && child.Type == gjson.String {
				found = true
				return false
			}
			if containsJSONRef(child) {
				found = true
				return false
			}
			return true
		},
	)
	return found
}

// SetGeminiFunctionResponseResult keeps JSON Schema references opaque to Gemini's media parser.
func SetGeminiFunctionResponseResult(part []byte, path string, result gjson.Result) []byte {
	if !result.Exists() {
		part, _ = sjson.SetBytes(part, path, "")
		return part
	}
	if containsJSONRef(result) {
		target := path
		if strings.HasSuffix(path, "response") {
			target += ".result"
		}
		part, _ = sjson.SetBytes(part, target, result.Raw)
		return part
	}
	part, _ = sjson.SetRawBytes(part, path, []byte(result.Raw))
	return part
}

// SetGeminiFunctionResponseRaw converts a raw tool result using the same reference handling.
func SetGeminiFunctionResponseRaw(part []byte, path string, rawJSON string) []byte {
	if strings.TrimSpace(rawJSON) == "" {
		part, _ = sjson.SetBytes(part, path, "")
		return part
	}
	return SetGeminiFunctionResponseResult(part, path, gjson.Parse(rawJSON))
}
