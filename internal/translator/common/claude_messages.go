package common

import (
	"sort"
	"strings"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// ClaudeDefaultMaxTokens selects the budget for an omitted compatibility request field.
func ClaudeDefaultMaxTokens(modelName string, info *registry.ModelInfo) int {
	wireModel := modelName
	if info == nil {
		info = registry.LookupModelInfo(modelName, "claude")
	} else if info.ID != "" {
		wireModel = info.ID
	}
	fable := strings.Contains(strings.ToLower(strings.TrimSpace(wireModel)), "fable")
	fallback := 32000
	if fable {
		fallback = 64000
	}
	if info == nil || info.MaxCompletionTokens <= 0 {
		return fallback
	}
	if fable {
		return min(info.MaxCompletionTokens, fallback)
	}
	return info.MaxCompletionTokens
}

// ClaudeMessageAccumulator groups consecutive Claude messages by role.
type ClaudeMessageAccumulator struct {
	messages     [][]byte
	role         string
	content      [][]byte
	toolUseParts [][]byte
}

// NewClaudeMessageAccumulator creates an accumulator sized for the expected messages.
func NewClaudeMessageAccumulator(capacity int) *ClaudeMessageAccumulator {
	return &ClaudeMessageAccumulator{
		messages: NewRawArrayItems(int64(capacity)),
	}
}

// Append adds one Claude-shaped message to the current role turn.
func (a *ClaudeMessageAccumulator) Append(message []byte) {
	if len(message) == 0 {
		return
	}
	root := gjson.ParseBytes(message)
	role := root.Get("role").String()
	if role != "user" && role != "assistant" {
		return
	}
	parts := claudeMessageContentParts(root.Get("content"))
	if len(parts) == 0 {
		return
	}
	if a.role != "" && a.role != role {
		a.Flush()
	}
	a.role = role
	for _, part := range parts {
		if role == "assistant" && gjson.GetBytes(part, "type").String() == "tool_use" {
			a.toolUseParts = append(a.toolUseParts, part)
			continue
		}
		a.content = append(a.content, part)
	}
}

// Flush closes the current role turn while keeping accumulated messages.
func (a *ClaudeMessageAccumulator) Flush() {
	if a.role == "" {
		return
	}
	parts := a.content
	if len(a.toolUseParts) > 0 {
		combined := make([][]byte, 0, len(a.content)+len(a.toolUseParts))
		combined = append(combined, a.content...)
		combined = append(combined, a.toolUseParts...)
		parts = combined
	}
	if len(parts) > 0 {
		message := []byte(`{"role":"","content":[]}`)
		message, _ = sjson.SetBytes(message, "role", a.role)
		message, _ = sjson.SetRawBytes(message, "content", JoinRawArray(parts))
		a.messages = append(a.messages, message)
	}
	a.role = ""
	a.content = nil
	a.toolUseParts = nil
}

// Messages flushes the final turn and returns all accumulated messages.
func (a *ClaudeMessageAccumulator) Messages() [][]byte {
	a.Flush()
	return a.messages
}

// AlignClaudeToolResults orders matched tool_result blocks by the preceding
// tool_use IDs. Partial matches are allowed, and only matched result slots are
// replaced, so text, image, and unmatched result blocks keep their positions.
func AlignClaudeToolResults(content gjson.Result, toolUseIDs []string) gjson.Result {
	return alignToolResults(content, toolUseIDs, "type", "tool_result", "tool_use_id")
}

// alignGeminiFunctionResponses 按调用 ID 排列结果，保留文本、图片和未匹配结果的位置
func alignGeminiFunctionResponses(parts gjson.Result, toolUseIDs []string) gjson.Result {
	return alignToolResults(parts, toolUseIDs, "functionResponse", "", "functionResponse.id")
}

func alignToolResults(content gjson.Result, toolUseIDs []string, typePath, typeName, idPath string) gjson.Result {
	if !content.IsArray() || len(toolUseIDs) == 0 {
		return content
	}

	orderByID := make(map[string]int, len(toolUseIDs))
	for index, toolUseID := range toolUseIDs {
		if toolUseID == "" {
			continue
		}
		if _, exists := orderByID[toolUseID]; !exists {
			orderByID[toolUseID] = index
		}
	}

	type matchedResult struct {
		part  gjson.Result
		order int
	}
	parts := content.Array()
	matchedSlots := make([]int, 0, len(parts))
	matchedResults := make([]matchedResult, 0, len(parts))
	for index, part := range parts {
		resultType := part.Get(typePath)
		if !resultType.Exists() || typeName != "" && resultType.String() != typeName {
			continue
		}
		order, exists := orderByID[part.Get(idPath).String()]
		if !exists {
			continue
		}
		matchedSlots = append(matchedSlots, index)
		matchedResults = append(matchedResults, matchedResult{part: part, order: order})
	}
	if len(matchedResults) < 2 {
		return content
	}

	sort.SliceStable(
		matchedResults, func(left, right int) bool {
			return matchedResults[left].order < matchedResults[right].order
		},
	)

	ordered := make([][]byte, len(parts))
	for index, part := range parts {
		ordered[index] = []byte(part.Raw)
	}
	for index, slot := range matchedSlots {
		ordered[slot] = []byte(matchedResults[index].part.Raw)
	}
	return gjson.ParseBytes(JoinRawArray(ordered))
}

// ClaudeDocumentText returns the contents of a plain-text Claude document.
func ClaudeDocumentText(part gjson.Result) (string, bool) {
	if part.Get("type").String() != "document" || part.Get("source.type").String() != "text" {
		return "", false
	}
	text := part.Get("source.text")
	if text.Type != gjson.String || strings.TrimSpace(text.String()) == "" {
		return "", false
	}
	var lines []string
	if title := strings.TrimSpace(part.Get("title").String()); title != "" {
		lines = append(lines, "Title: "+title)
	}
	if contextText := strings.TrimSpace(part.Get("context").String()); contextText != "" {
		lines = append(lines, "Context: "+contextText)
	}
	return strings.Join(append(lines, text.String()), "\n"), true
}

// ClaudeGeminiResultMedia translates inline media without following URLs or resolving file IDs.
func ClaudeGeminiResultMedia(part gjson.Result, preservePartialImage bool) []byte {
	typ := part.Get("type").String()
	if typ != "image" && typ != "document" {
		return nil
	}
	source := part.Get("source")
	mime, data := source.Get("media_type"), source.Get("data")
	if source.Get("type").String() != "base64" {
		return nil
	}
	validMIME := mime.Type == gjson.String && mime.String() != ""
	validData := data.Type == gjson.String && data.String() != ""
	if !(typ == "image" && preservePartialImage) && (!validMIME || !validData) {
		return nil
	}
	out := []byte(`{"inlineData":{}}`)
	if validMIME {
		out, _ = sjson.SetRawBytes(out, "inlineData.mimeType", []byte(mime.Raw))
	}
	if validData {
		out, _ = sjson.SetRawBytes(out, "inlineData.data", []byte(data.Raw))
	}
	return out
}

// ClaudeToolResultContent 提取工具结果中的内联媒体，合并文本并保留其他 JSON 内容
func ClaudeToolResultContent(content gjson.Result) (gjson.Result, []gjson.Result) {
	if !content.IsArray() || len(content.Array()) == 0 {
		return content, nil
	}

	var texts []string
	var media []gjson.Result
	var remaining [][]byte
	allText := true
	for _, part := range content.Array() {
		source := part.Get("source")
		kind := part.Get("type").String()
		mime, data := source.Get("media_type"), source.Get("data")
		if (kind == "image" || kind == "document") && source.Get("type").String() == "base64" &&
			mime.Type == gjson.String && mime.String() != "" && data.Type == gjson.String && data.String() != "" {
			media = append(media, source)
			continue
		}
		if text, ok := ClaudeDocumentText(part); ok {
			converted, _ := sjson.SetBytes([]byte(`{"type":"text"}`), "text", text)
			remaining = append(remaining, converted)
			texts = append(texts, text)
			continue
		}
		remaining = append(remaining, []byte(part.Raw))
		if part.Get("type").String() == "text" && part.Get("text").Type == gjson.String {
			texts = append(texts, part.Get("text").String())
		} else {
			allText = false
		}
	}
	if !allText {
		return gjson.ParseBytes(JoinRawArray(remaining)), media
	}
	result, _ := sjson.SetBytes([]byte(`{"text":""}`), "text", strings.Join(texts, "\n"))
	return gjson.ParseBytes(result), media
}

func claudeMessageContentParts(content gjson.Result) [][]byte {
	if !content.Exists() || content.Type == gjson.Null {
		return nil
	}
	if content.Type == gjson.String {
		if content.String() == "" {
			return nil
		}
		part := []byte(`{"type":"text","text":""}`)
		part, _ = sjson.SetBytes(part, "text", content.String())
		return [][]byte{part}
	}
	if !content.IsArray() {
		return nil
	}
	parts := make([][]byte, 0, len(content.Array()))
	content.ForEach(
		func(_, part gjson.Result) bool {
			if part.IsObject() {
				parts = append(parts, []byte(part.Raw))
			}
			return true
		},
	)
	return parts
}

// AlignClaudeGeminiUserRun merges adjacent content and pairs tool results to the preceding model turn.
func AlignClaudeGeminiUserRun(contents [][]byte, start int, pendingToolUseIDs []string) [][]byte {
	merged := MergeAdjacentGeminiContents(contents[start:])
	if len(merged) > 0 {
		parts := alignGeminiFunctionResponses(gjson.GetBytes(merged[0], "parts"), pendingToolUseIDs)
		merged[0], _ = sjson.SetRawBytes(merged[0], "parts", []byte(parts.Raw))
	}
	return append(contents[:start], merged...)
}

// ClaudeGeminiMessageRole returns both the source role and its Gemini equivalent.
func ClaudeGeminiMessageRole(message gjson.Result) (original, role string, ok bool) {
	value := message.Get("role")
	if value.Type != gjson.String {
		return "", "", false
	}
	switch value.Str {
	case "assistant":
		return value.Str, "model", true
	case "system", "developer":
		return value.Str, "user", true
	default:
		return value.Str, value.Str, true
	}
}

// ClaudeGeminiFunctionCall builds a Gemini tool call from validated object arguments.
func ClaudeGeminiFunctionCall(name, id, args, signature string) []byte {
	part := []byte(`{"thoughtSignature":"","functionCall":{"name":"","args":{}}}`)
	part, _ = sjson.SetBytes(part, "thoughtSignature", signature)
	part, _ = sjson.SetBytes(part, "functionCall.name", name)
	if id != "" {
		part, _ = sjson.SetBytes(part, "functionCall.id", id)
	}
	part, _ = sjson.SetRawBytes(part, "functionCall.args", []byte(args))
	return part
}
