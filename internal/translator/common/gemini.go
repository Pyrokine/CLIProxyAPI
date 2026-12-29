package common

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/signature"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

type claudeGeminiCompatKey struct{}

// WithClaudeGeminiCompat carries the selected model's compatibility setting through response translation.
func WithClaudeGeminiCompat(ctx context.Context, enabled bool) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if !enabled && !ClaudeGeminiCompat(ctx) {
		return ctx
	}
	return context.WithValue(ctx, claudeGeminiCompatKey{}, enabled)
}

func ClaudeGeminiCompat(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	enabled, _ := ctx.Value(claudeGeminiCompatKey{}).(bool)
	return enabled
}

// GeminiToolParameters selects a protobuf schema first, then the JSON Schema matching the declaration's spelling.
func GeminiToolParameters(declaration gjson.Result, field string) (gjson.Result, string, bool) {
	key, other := "parametersJsonSchema", "parameters_json_schema"
	if field == "function_declarations" {
		key, other = other, key
	}
	if params := declaration.Get("parameters"); params.IsObject() {
		return params, key, true
	}
	for _, alias := range []string{key, other} {
		if schema := declaration.Get(alias); schema.IsObject() || schema.IsBool() {
			return schema, alias, false
		}
	}
	return gjson.Result{}, "", false
}

// NormalizeGeminiDeclaration leaves provider-specific cleaning to the selected upstream.
func NormalizeGeminiDeclaration(declaration gjson.Result, field string, clean func(string) string) []byte {
	raw := []byte(declaration.Raw)
	if !declaration.IsObject() {
		return raw
	}
	schema, target, proto := GeminiToolParameters(declaration, field)
	if declaration.Get("parameters").Exists() {
		raw, _ = sjson.DeleteBytes(raw, "parameters")
	}
	if !schema.Exists() {
		return raw
	}
	for _, key := range []string{"parametersJsonSchema", "parameters_json_schema"} {
		if key != target && declaration.Get(key).Exists() {
			raw, _ = sjson.DeleteBytes(raw, key)
		}
	}
	normalized := string(NormalizeGeminiSchema(schema, proto))
	if clean != nil {
		normalized = clean(normalized)
	}
	if normalized != declaration.Get(target).Raw {
		raw, _ = sjson.SetRawBytes(raw, target, []byte(normalized))
	}
	return raw
}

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
	switch value := node.(type) {
	case []any:
		for _, child := range value {
			if normalizeGeminiSchemaNode(child, proto) {
				changed = true
			}
		}
	case map[string]any:
		changed = util.NormalizeGeminiSchemaFields(value, proto)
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
		if alternatives, ok := value["any_of"].([]any); ok && normalizeGeminiSchemaNode(alternatives, proto) {
			changed = true
		}
	}
	return changed
}

const GeminiClaudeMalformedCallError = `{"type":"error","error":{"type":"api_error","message":"Upstream Gemini ` +
	`returned a malformed function call"}}`

// GeminiClaudeTerminalError projects a provider error or malformed call without a success terminal.
func GeminiClaudeTerminalError(root gjson.Result, emitted bool) []byte {
	reported := root.Get("error")
	if !reported.IsObject() {
		reported = root.Get("response.error")
	}
	candidate := GeminiField(root, gjson.Result.IsArray, "response.candidates", "candidates").Get("0")
	message := reported.Get("message").String()
	if reported.IsObject() {
		if message == "" {
			message = "Upstream Gemini request failed"
		}
	} else {
		if emitted || GeminiTerminalFinish(root) != "MALFORMED_FUNCTION_CALL" {
			return nil
		}
		for _, part := range GeminiField(candidate, gjson.Result.IsArray, "content.parts").Array() {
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
	case "SAFETY", "RECITATION", "PROHIBITED_CONTENT", "SPII", "BLOCKLIST", "IMAGE_SAFETY", "IMAGE_PROHIBITED_CONTENT":
		return "refusal"
	}
	if sawToolCall {
		return "tool_use"
	}
	return "end_turn"
}

// HasAntigravityResponsePayload 优先检查 response 内的候选，输出用量可来自外层或内层
func HasAntigravityResponsePayload(root gjson.Result) bool {
	candidates := GeminiField(root, gjson.Result.IsArray, "response.candidates", "candidates")
	if slices.ContainsFunc(candidates.Array(), antigravityCandidateHasOutput) {
		return true
	}
	for _, container := range []gjson.Result{root, root.Get("response")} {
		for _, fields := range [][2]string{
			{"usageMetadata", "usage_metadata"}, {"cpaUsageMetadata", "cpa_usage_metadata"},
		} {
			usage := NormalizeGeminiUsage(GeminiField(container, gjson.Result.IsObject, fields[:]...))
			if usage.Get("candidatesTokenCount").Int() > 0 || usage.Get("thoughtsTokenCount").Int() > 0 {
				return true
			}
		}
	}
	return false
}

// antigravityCandidateHasOutput distinguishes generated parts from blank placeholders.
func antigravityCandidateHasOutput(candidate gjson.Result) bool {
	grounding := GeminiField(candidate, gjson.Result.IsObject, "groundingMetadata", "grounding_metadata")
	if len(GeminiField(grounding, gjson.Result.IsArray, "groundingChunks", "grounding_chunks").Array()) > 0 {
		return true
	}
	for _, part := range GeminiField(candidate, gjson.Result.IsArray, "content.parts").Array() {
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
				if !media.IsObject() {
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
					if media.Get(field[1]).Type != gjson.String || media.Get(field[1]).Str == "" {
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

// AppendInteractionsGeminiContent joins converted steps with the same role within a turn.
func AppendInteractionsGeminiContent(contents [][]byte, content gjson.Result, merge bool) [][]byte {
	if !merge || len(contents) == 0 {
		return append(contents, []byte(content.Raw))
	}
	last := len(contents) - 1
	previous := contents[last]
	if gjson.GetBytes(previous, "role").String() != content.Get("role").String() {
		return append(contents, []byte(content.Raw))
	}
	parts := geminiContentParts(previous)
	for _, part := range GeminiField(content, gjson.Result.IsArray, "parts").Array() {
		parts = append(parts, []byte(part.Raw))
	}
	contents[last], _ = sjson.SetRawBytes(previous, "parts", JoinRawArray(parts))
	return contents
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
		if len(merged) == 0 || GeminiContentRole(gjson.ParseBytes(content)) != "user" {
			merged = append(merged, content)
			continue
		}

		lastIndex := len(merged) - 1
		last := merged[lastIndex]
		if GeminiContentRole(gjson.ParseBytes(last)) != "user" ||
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
	return GeminiFunctionResponse(gjson.ParseBytes(part)).IsObject()
}

func validGeminiContent(content []byte) bool {
	if len(content) == 0 {
		return false
	}
	parts := gjson.GetBytes(content, "parts")
	return parts.IsArray() && len(parts.Array()) > 0
}

func geminiContentParts(content []byte) [][]byte {
	parts := GeminiField(gjson.ParseBytes(content), gjson.Result.IsArray, "parts").Array()
	rawParts := make([][]byte, 0, len(parts))
	for _, part := range parts {
		rawParts = append(rawParts, []byte(part.Raw))
	}
	return rawParts
}

// GeminiField selects the first alias with the expected wire type.
func GeminiField(parent gjson.Result, accepts func(gjson.Result) bool, aliases ...string) gjson.Result {
	for _, key := range aliases {
		if key == "" {
			continue
		}
		if value := parent.Get(key); accepts(value) {
			return value
		}
	}
	return gjson.Result{}
}

func numericGeminiField(value gjson.Result) bool {
	number, ok := util.GJSONInt64(value)
	return value.Type == gjson.Number && ok && number >= 0
}

// NormalizeGeminiUsage exposes typed canonical counters while preserving unrelated metadata.
func NormalizeGeminiUsage(metadata gjson.Result) gjson.Result {
	if !metadata.IsObject() {
		return gjson.Result{}
	}
	out := []byte(metadata.Raw)
	changed := false
	for _, names := range [][2]string{
		{"promptTokenCount", "prompt_token_count"}, {"candidatesTokenCount", "candidates_token_count"},
		{"thoughtsTokenCount", "thoughts_token_count"}, {"totalTokenCount", "total_token_count"},
		{"cachedContentTokenCount", "cached_content_token_count"},
	} {
		value := GeminiField(metadata, numericGeminiField, names[:]...)
		n, ok := util.GJSONInt64(value)
		if !ok {
			continue
		}
		current := metadata.Get(names[0])
		if current.Type != gjson.Number || current.Raw != strconv.FormatInt(n, 10) {
			out, _ = sjson.SetBytes(out, names[0], n)
			changed = true
		}
	}
	if !changed {
		return metadata
	}
	return gjson.ParseBytes(out)
}

// GeminiFunctionArguments preserves raw numbers in valid argument objects.
func GeminiFunctionArguments(value gjson.Result) string {
	raw := value.Raw
	if value.Type == gjson.String {
		raw = strings.TrimSpace(value.String())
	}
	if gjson.Valid(raw) && gjson.Parse(raw).IsObject() {
		return raw
	}
	return "{}"
}

// GeminiContentRole infers model turns from function calls when the wire omits its role.
func GeminiContentRole(content gjson.Result) string {
	if role := content.Get("role"); role.Type == gjson.String && strings.TrimSpace(role.String()) != "" {
		normalized := strings.ToLower(strings.TrimSpace(role.String()))
		if normalized == "assistant" {
			return "model"
		}
		return normalized
	}
	for _, part := range GeminiField(content, gjson.Result.IsArray, "parts").Array() {
		if GeminiFunctionCall(part).IsObject() {
			return "model"
		}
	}
	return "user"
}

// GeminiFunctionCall recognizes object-valued Gemini wire field spellings.
func GeminiFunctionCall(part gjson.Result) gjson.Result {
	if !part.IsObject() {
		return gjson.Result{}
	}
	return GeminiField(part, gjson.Result.IsObject, "functionCall", "function_call")
}

// GeminiFunctionResponse recognizes object-valued Gemini wire field spellings.
func GeminiFunctionResponse(part gjson.Result) gjson.Result {
	if !part.IsObject() {
		return gjson.Result{}
	}
	return GeminiField(part, gjson.Result.IsObject, "functionResponse", "function_response")
}

// GeminiFinishReason returns a real candidate terminal, ignoring continuation and unspecified values.
func GeminiFinishReason(candidate gjson.Result) string {
	if !candidate.IsObject() {
		return ""
	}
	for _, field := range []string{"finishReason", "finish_reason"} {
		value := candidate.Get(field)
		if value.Type != gjson.String && value.Type != gjson.Number {
			continue
		}
		reason := strings.ToUpper(strings.TrimSpace(value.String()))
		if number, ok := util.GJSONInt64(value); ok {
			if number == 0 {
				continue
			}

		}
		switch reason {
		case "", "0", "UNSPECIFIED", "FINISH_REASON_UNSPECIFIED", "CONTINUATION":
			continue
		}
		return reason
	}
	return ""
}

// GeminiTerminalFinish scans all candidates; an explicit nested empty array retains priority.
func GeminiTerminalFinish(root gjson.Result) string {
	for _, candidate := range GeminiField(root, gjson.Result.IsArray, "response.candidates", "candidates").Array() {
		if reason := GeminiFinishReason(candidate); reason != "" {
			return reason
		}
	}
	return ""
}

// contentHasGeminiFunctionCall reports whether a content turn contains a tool call.
func contentHasGeminiFunctionCall(content []byte) bool {
	for _, part := range GeminiField(gjson.ParseBytes(content), gjson.Result.IsArray, "parts").Array() {
		if GeminiFunctionCall(part).IsObject() {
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
		if GeminiContentRole(gjson.ParseBytes(content)) != "user" || !ContentHasGeminiFunctionResponse(content) {
			split = append(split, content)
			continue
		}
		var responses, other [][]byte
		for _, part := range GeminiField(gjson.ParseBytes(content), gjson.Result.IsArray, "parts").Array() {
			if GeminiFunctionResponse(part).IsObject() {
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
		if GeminiContentRole(gjson.ParseBytes(split[index])) != "user" {
			ordered = append(ordered, split[index])
			index++
			continue
		}
		previousModelCalledTool := len(ordered) > 0 &&
			GeminiContentRole(gjson.ParseBytes(ordered[len(ordered)-1])) == "model" &&
			contentHasGeminiFunctionCall(ordered[len(ordered)-1])
		end := index
		for end < len(split) && GeminiContentRole(gjson.ParseBytes(split[end])) == "user" {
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

// SetGeminiFunctionResponseResult keeps tool responses object-valued and schema references opaque.
func SetGeminiFunctionResponseResult(part []byte, path string, result gjson.Result) []byte {
	responseObject := path == "response" || strings.HasSuffix(path, ".functionResponse.response") ||
		strings.HasSuffix(path, ".function_response.response") || path == "functionResponse.response" ||
		path == "function_response.response"
	raw := result.Raw
	if !result.Exists() {
		raw = `""`
	}
	if containsJSONRef(result) && !geminiResultMediaReferences(part, path, result) {
		text, _ := json.Marshal(result.Raw)
		raw = string(text)
	}
	if responseObject && !gjson.Parse(raw).IsObject() {
		raw = `{"result":` + raw + `}`
	}
	updated, err := sjson.SetRawBytes(part, path, []byte(raw))
	if err != nil {
		log.WithError(err).Warn("Gemini function response could not be normalized")
		return part
	}
	return updated
}

// geminiResultMediaReferences accepts only references to attachments in this function response.
func geminiResultMediaReferences(part []byte, path string, result gjson.Result) bool {
	partsPath := "parts"
	if path != "response" {
		partsPath = strings.TrimSuffix(path, ".response") + ".parts"
	}
	attachments := gjson.GetBytes(part, partsPath)
	names := make(map[string]bool)
	for _, attachment := range attachments.Array() {
		for _, fields := range [][2]string{{"inlineData", "inline_data"}, {"fileData", "file_data"}} {
			media := GeminiField(attachment, gjson.Result.IsObject, fields[:]...)
			if media.Get("data").Str != "" || GeminiField(
				media, func(v gjson.Result) bool { return v.Type == gjson.String && v.Str != "" }, "fileUri",
				"file_uri",
			).Exists() {
				name := GeminiField(
					media, func(v gjson.Result) bool { return v.Type == gjson.String && v.Str != "" }, "displayName",
					"display_name",
				).Str
				if name != "" {
					names[name] = true
				}
			}
		}
	}
	var valid func(gjson.Result) bool
	valid = func(node gjson.Result) bool {
		if !node.IsObject() && !node.IsArray() {
			return true
		}
		ok := true
		node.ForEach(
			func(key, value gjson.Result) bool {
				if node.IsObject() && key.Str == "$ref" && value.Type == gjson.String {
					ok = names[value.Str]
				} else {
					ok = valid(value)
				}
				return ok
			},
		)
		return ok
	}
	return valid(result)
}

// SetGeminiFunctionResponseRaw converts a raw tool result using the same reference handling.
func SetGeminiFunctionResponseRaw(part []byte, path string, rawJSON string) []byte {
	if !gjson.Valid(rawJSON) {
		text, _ := json.Marshal(rawJSON)
		return SetGeminiFunctionResponseResult(part, path, gjson.ParseBytes(text))
	}
	return SetGeminiFunctionResponseResult(part, path, gjson.Parse(rawJSON))
}

// CopyGeminiSampling maps the numeric sampling controls to Gemini fields.
func CopyGeminiSampling(out, request []byte, path string) []byte {
	for _, field := range [...]struct{ source, target string }{
		{"temperature", "temperature"}, {"top_p", "topP"}, {"top_k", "topK"},
	} {
		if value := gjson.GetBytes(request, field.source); value.Type == gjson.Number {
			out, _ = sjson.SetBytes(out, path+"."+field.target, value.Num)
		}
	}
	return out
}

// CopyWrappedClaudeThinking writes thinking controls for a Gemini CLI-style request.
// ApplyThinking validates model support. Adaptive thinking defaults to "high" effort.
func CopyWrappedClaudeThinking(out, request []byte) []byte {
	thinking := gjson.GetBytes(request, "thinking")
	if !thinking.IsObject() {
		return out
	}
	const path = "request.generationConfig.thinkingConfig"
	switch thinking.Get("type").String() {
	case "enabled":
		if budget := thinking.Get("budget_tokens"); budget.Type == gjson.Number {
			out, _ = sjson.SetBytes(out, path+".thinkingBudget", int(budget.Int()))
		}
	case "adaptive", "auto":
		effort := "high"
		if value := gjson.GetBytes(request, "output_config.effort"); value.Type == gjson.String {
			if level := strings.ToLower(strings.TrimSpace(value.String())); level != "" {
				effort = level
			}
		}
		out, _ = sjson.SetBytes(out, path+".thinkingLevel", effort)
	}
	return out
}

// CopyWrappedOpenAIThinking maps Chat reasoning effort for a Gemini CLI-style request.
func CopyWrappedOpenAIThinking(out, request []byte) []byte {
	const path = "request.generationConfig.thinkingConfig"
	switch effort := strings.ToLower(strings.TrimSpace(gjson.GetBytes(request, "reasoning_effort").String())); effort {
	case "":
	case "auto":
		out, _ = sjson.SetBytes(out, path+".thinkingBudget", -1)
	default:
		out, _ = sjson.SetBytes(out, path+".thinkingLevel", effort)
	}
	return out
}

// AppendGeminiChatSystemInstruction appends Chat system text without changing part indexes.
func AppendGeminiChatSystemInstruction(
	out []byte, path string, content gjson.Result, index int,
) ([]byte, int) {
	appendText := func(text string) {
		out, _ = sjson.SetBytes(out, fmt.Sprintf("%s.parts.%d.text", path, index), text)
		index++
	}
	switch {
	case content.Type == gjson.String:
		out, _ = sjson.SetBytes(out, path+".role", "user")
		appendText(content.String())
	case content.IsObject() && content.Get("type").String() == "text":
		out, _ = sjson.SetBytes(out, path+".role", "user")
		appendText(content.Get("text").String())
	case content.IsArray():
		if parts := content.Array(); len(parts) > 0 {
			out, _ = sjson.SetBytes(out, path+".role", "user")
			for _, part := range parts {
				appendText(part.Get("text").String())
			}
		}
	}
	return out, index
}

// GeminiChatModelContent starts a model turn with optional Chat reasoning history.
func GeminiChatModelContent(reasoning gjson.Result) ([]byte, int) {
	out := []byte(`{"role":"model","parts":[]}`)
	if reasoning.Type != gjson.String || reasoning.String() == "" {
		return out, 0
	}
	out, _ = sjson.SetBytes(out, "parts.0.text", reasoning.String())
	out, _ = sjson.SetBytes(out, "parts.0.thought", true)
	out, _ = sjson.SetBytes(out, "parts.0.thoughtSignature", signature.GeminiSkipThoughtSignatureValidator)
	return out, 1
}

// GeminiChatFunctionSchema renames Chat parameters or supplies an empty object schema.
func GeminiChatFunctionSchema(function gjson.Result) []byte {
	name := function.Get("name").String()
	if function.Get("parameters").Exists() {
		renamed, err := util.RenameKey(function.Raw, "parameters", "parametersJsonSchema")
		if err == nil {
			return []byte(renamed)
		}
		log.Warnf("Failed to rename parameters for tool '%s': %v", name, err)
	}
	out, err := sjson.SetBytes([]byte(function.Raw), "parametersJsonSchema.type", "object")
	if err != nil {
		log.Warnf("Failed to set default schema type for tool '%s': %v", name, err)
		return nil
	}
	out, err = sjson.SetRawBytes(out, "parametersJsonSchema.properties", []byte(`{}`))
	if err != nil {
		log.Warnf("Failed to set default schema properties for tool '%s': %v", name, err)
		return nil
	}
	return out
}

// GeminiChatBuiltinTools groups Chat tools in the order used by Gemini requests.
type GeminiChatBuiltinTools [3][][]byte

// Add retains the input order within each group and skips remaining fields on a write error.
func (tools *GeminiChatBuiltinTools) Add(tool gjson.Result) {
	for i, field := range [...]struct{ source, target string }{
		{"google_search", "googleSearch"}, {"code_execution", "codeExecution"}, {"url_context", "urlContext"},
	} {
		if value := tool.Get(field.source); value.Exists() {
			node, err := sjson.SetRawBytes([]byte(`{}`), field.target, []byte(value.Raw))
			if err != nil {
				log.Warnf("Failed to set %s tool: %v", field.target, err)
				return
			}
			tools[i] = append(tools[i], node)
		}
	}
}

// WithFunctionDeclarations places the optional function declaration group first.
func (tools *GeminiChatBuiltinTools) WithFunctionDeclarations(declarations []byte) []byte {
	var items [][]byte
	if len(declarations) > 0 {
		items = append(items, declarations)
	}
	for _, group := range tools {
		items = append(items, group...)
	}
	if len(items) == 0 {
		return nil
	}
	return JoinRawArray(items)
}

// UnwrapGeminiCLIRequest promotes the request body and normalizes systemInstruction.
func UnwrapGeminiCLIRequest(input []byte, model string) []byte {
	out := []byte(gjson.GetBytes(input, "request").Raw)
	out, _ = sjson.SetBytes(out, "model", model)
	if system := gjson.GetBytes(out, "systemInstruction"); system.Exists() {
		out, _ = sjson.SetRawBytes(out, "system_instruction", []byte(system.Raw))
		out, _ = sjson.DeleteBytes(out, "systemInstruction")
	}
	return out
}

// ReplayGeminiCLIModelSignatures normalizes the camel-case signature field in model turns.
func ReplayGeminiCLIModelSignatures(out []byte, contentsPath string) []byte {
	gjson.GetBytes(out, contentsPath).ForEach(
		func(key, content gjson.Result) bool {
			if GeminiContentRole(content) != "model" {
				return true
			}
			GeminiField(content, gjson.Result.IsArray, "parts").ForEach(
				func(partKey, part gjson.Result) bool {
					rawSignature := GeminiField(
						part,
						func(value gjson.Result) bool {
							return value.Type == gjson.String && strings.TrimSpace(value.Str) != ""
						},
						"thoughtSignature", "thought_signature",
					)
					kind := signature.BlockKindGeminiModelPart
					if GeminiFunctionCall(part).IsObject() {
						kind = signature.BlockKindGeminiFunctionCall
					} else if !rawSignature.Exists() {
						return true
					}
					path := fmt.Sprintf("%s.%d.parts.%d.thoughtSignature", contentsPath, key.Int(), partKey.Int())
					out, _ = sjson.SetBytes(
						out, path, signature.GeminiReplaySignatureOrBypass(rawSignature.String(), kind),
					)
					return true
				},
			)
			return true
		},
	)
	return out
}

// SetGeminiClaudeUsage writes a usage delta, excluding cached input from Claude input tokens.
func SetGeminiClaudeUsage(out []byte, prompt, output, cached int64, hasCached bool) []byte {
	out, _ = sjson.SetBytes(out, "usage.input_tokens", max(prompt-cached, 0))
	out, _ = sjson.SetBytes(out, "usage.output_tokens", output)
	if hasCached {
		out, _ = sjson.SetBytes(out, "usage.cache_read_input_tokens", cached)
	}
	return out
}

// SetWrappedGeminiChatIdentity copies response identity and remembers the last valid timestamp.
func SetWrappedGeminiChatIdentity(out, response []byte, created *int64) []byte {
	root := gjson.ParseBytes(response)
	if wrapped := root.Get("response"); wrapped.IsObject() {
		root = wrapped
	}
	nonEmptyString := func(v gjson.Result) bool { return v.Type == gjson.String && strings.TrimSpace(v.Str) != "" }
	if model := GeminiField(root, nonEmptyString, "modelVersion", "model_version"); model.Exists() {
		out, _ = sjson.SetBytes(out, "model", model.Str)
	}
	if value := GeminiField(root, nonEmptyString, "createTime", "create_time"); value.Exists() {
		if stamp, err := time.Parse(time.RFC3339Nano, value.Str); err == nil {
			*created = stamp.Unix()
		}
	}
	out, _ = sjson.SetBytes(out, "created", *created)
	if id := GeminiField(root, nonEmptyString, "responseId", "response_id"); id.Exists() {
		out, _ = sjson.SetBytes(out, "id", id.Str)
	}
	return out
}

// SetGeminiChatUsageDetails copies the common counters for wrapped Gemini responses.
func SetGeminiChatUsageDetails(out []byte, usage gjson.Result) []byte {
	usage = NormalizeGeminiUsage(usage)
	if total := usage.Get("totalTokenCount"); total.Exists() {
		out, _ = sjson.SetBytes(out, "usage.total_tokens", total.Int())
	}
	out, _ = sjson.SetBytes(out, "usage.prompt_tokens", usage.Get("promptTokenCount").Int())
	if thoughts := usage.Get("thoughtsTokenCount").Int(); thoughts > 0 {
		out, _ = sjson.SetBytes(out, "usage.completion_tokens_details.reasoning_tokens", thoughts)
	}
	return out
}

// GeminiChatStreamToolCall builds a complete Chat tool-call delta for a wrapped Gemini response.
func GeminiChatStreamToolCall(id, name string, index int, arguments gjson.Result) []byte {
	out := []byte(`{"id":"","index":0,"type":"function","function":{"name":"","arguments":""}}`)
	out, _ = sjson.SetBytes(out, "id", id)
	out, _ = sjson.SetBytes(out, "index", index)
	out, _ = sjson.SetBytes(out, "function.name", name)
	if arguments.Exists() {
		out, _ = sjson.SetBytes(out, "function.arguments", arguments.Raw)
	}
	return out
}

// DecodeGeminiCarrier reads a marked reasoning envelope for the supplied wire format.
// The caller must still validate the decoded signature for its target block kind.
func DecodeGeminiCarrier(raw, prefix string, signatureLimit int) (value, direction, target string, marked, ok bool) {
	raw = strings.TrimSpace(raw)
	encoded, marked := strings.CutPrefix(raw, prefix)
	if !marked {
		return raw, "", "", false, true
	}
	if len(raw) > signatureLimit*4/3+1024 {
		return "", "", "", true, false
	}
	fields := strings.SplitN(encoded, ":", 3)
	if len(fields) != 3 {
		return "", "", "", true, false
	}
	direction, target = fields[0], fields[1]
	switch direction {
	case "next", "previous", "standalone":
	default:
		return "", "", "", true, false
	}
	switch target {
	case "text", "function", "any":
	default:
		return "", "", "", true, false
	}
	decoded, err := base64.RawStdEncoding.DecodeString(fields[2])
	if err != nil || len(decoded) == 0 || strings.HasPrefix(string(decoded), prefix) {
		return "", "", "", true, false
	}
	return string(decoded), direction, target, true, true
}

type claudeToolRef struct {
	turn, part      int
	field, id, name string
}

type claudeToolExchange struct{ calls, results []claudeToolRef }

// EnsureClaudeToolIDs pairs tool results within an exchange. Explicit IDs take priority over name and order.
func EnsureClaudeToolIDs(model string, body []byte) []byte {
	if !util.IsClaudeModel(model) {
		return body
	}
	var groups []claudeToolExchange
	used := make(map[string]bool)
	var group *claudeToolExchange
	missing := false
	turns := util.GetGJSONBytesNoCopy(body, "request.contents").Array()
	for i, turn := range turns {
		role := GeminiContentRole(turn)
		field, alias := "functionCall", "function_call"
		if role == "user" || role == "function" {
			field, alias = "functionResponse", "function_response"
		} else if role != "model" {
			group = nil
			continue
		}
		found := false
		for j, part := range turn.Get("parts").Array() {
			key := field
			if !part.Get(key).IsObject() {
				key = alias
			}
			object := part.Get(key)
			if !object.IsObject() {
				continue
			}
			if group == nil || role == "model" && len(group.results) > 0 {
				groups = append(groups, claudeToolExchange{})
				group = &groups[len(groups)-1]
			}
			found = true
			id := GeminiField(object, func(v gjson.Result) bool { return v.Str != "" }, "id", "call_id", "callId").Str
			if id == "" {
				missing = true
			} else {
				used[id] = true
			}
			ref := claudeToolRef{i, j, key, id, strings.TrimSpace(object.Get("name").Str)}
			if role == "model" {
				group.calls = append(group.calls, ref)
			} else {
				group.results = append(group.results, ref)
			}
		}
		if !found {
			group = nil
		}
	}
	if !missing {
		return body
	}
	sequence := 0
	newID := func() string {
		for {
			sequence++
			id := fmt.Sprintf("toolu_cpa_%d", sequence)
			if !used[id] {
				used[id] = true
				return id
			}
		}
	}
	// Rebuild each affected turn once, even for a long parallel batch.
	updates := make(map[int][][]byte)
	setID := func(ref claudeToolRef, id string) {
		parts := updates[ref.turn]
		if parts == nil {
			original := turns[ref.turn].Get("parts").Array()
			parts = make([][]byte, len(original))
			for i, part := range original {
				parts[i] = []byte(part.Raw)
			}
			updates[ref.turn] = parts
		}
		parts[ref.part], _ = sjson.SetBytes(parts[ref.part], ref.field+".id", id)
	}
	for _, group := range groups {
		group.pairIDs(newID, setID)
	}
	contents := make([][]byte, len(turns))
	for i, turn := range turns {
		contents[i] = []byte(turn.Raw)
		if parts := updates[i]; parts != nil {
			contents[i] = SetRawArrayItems(contents[i], "parts", parts)
		}
	}
	return SetRawArrayItems(body, "request.contents", contents)
}

func (group claudeToolExchange) pairIDs(newID func() string, setID func(claudeToolRef, string)) {
	paired := make(map[string]bool)
	needsID := make(map[string]int)
	for _, call := range group.calls {
		if call.id != "" {
			paired[call.id] = false
		} else {
			needsID[call.name]++
		}
	}
	// Keep two queues per name so a late explicit result cannot be stranded by an anonymous call.
	anonymous, identified := make(map[string][]int), make(map[string][]int)
	for j, result := range group.results {
		if result.id == "" {
			anonymous[result.name] = append(anonymous[result.name], j)
			continue
		}
		if _, ok := paired[result.id]; !ok {
			identified[result.name] = append(identified[result.name], j)
		}
		paired[result.id] = true
	}
	for _, call := range group.calls {
		if paired[call.id] {
			continue
		}
		name := call.name
		pick := func(queue map[string][]int) int {
			named, other := queue[name], queue[""]
			if len(named) > 0 && (len(other) == 0 || named[0] <= other[0]) {
				return named[0]
			}
			if len(other) > 0 {
				return other[0]
			}
			return -1
		}
		match := pick(anonymous)
		id := call.id
		if id == "" {
			n := pick(identified)
			pending := len(identified[name])
			if name != "" {
				pending += len(identified[""])
			}
			if n >= 0 && (match < 0 || n < match || needsID[name] <= pending) {
				match = n
				result := group.results[n]
				id = result.id
				identified[result.name] = identified[result.name][1:]
			} else {
				id = newID()
			}
			needsID[name]--
			setID(call, id)
		}
		if match >= 0 {
			result := group.results[match]
			if result.id == "" {
				setID(result, id)
				group.results[match].id = id
				anonymous[result.name] = anonymous[result.name][1:]
			}
		}
	}

	for _, result := range group.results {
		if result.id == "" {
			setID(result, newID())
		}
	}
}
