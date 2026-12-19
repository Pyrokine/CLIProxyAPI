package helps

import (
	"fmt"
	"strings"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/thinking"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const (
	openAIToolResultImageOmittedText    = "[image omitted: unsupported by upstream]"
	claudeToolResultImageRelayNotice    = "Images returned by the preceding tool call(s):"
	claudeToolResultImagePlaceholder    = "[Tool returned image content; the images follow in the next user message.]"
	claudeToolResultMediaRelayNotice    = "Media returned by the preceding tool call(s):"
	claudeToolResultDocumentRelayNotice = "Documents returned by the preceding tool call(s):"
	claudeToolResultMediaPlaceholder    = "[Tool returned media content; " +
		"the attachments follow in the next user message.]"
	claudeToolResultDocumentPlaceholder = "[Tool returned document content; " +
		"the documents follow in the next user message.]"
	responsesRelayPlaceholder = "[Tool attachments follow in the next user message.]"
	responsesRelayNotice      = "Attachments returned by the preceding tool calls:"
)

// ShouldNormalizeOpenAIToolResultsForModel reports whether the selected model
// explicitly excludes image input through its input-modalities configuration.
func ShouldNormalizeOpenAIToolResultsForModel(
	compat *config.OpenAICompatibility,
	upstreamModel, requestedModel string,
) bool {
	if compat == nil {
		return false
	}

	if normalize, matched := openAICompatibilityModelExcludesImages(compat.Models, upstreamModel); matched {
		return normalize
	}
	normalize, _ := openAICompatibilityModelExcludesImages(compat.Models, requestedModel)
	return normalize
}

// NormalizeOpenAIToolResultsTextOnly 保留工具文本，用省略提示替换工具图像与其合成转发消息
func NormalizeOpenAIToolResultsTextOnly(payload []byte) []byte {
	if !gjson.ValidBytes(payload) {
		return payload
	}
	messages := gjson.GetBytes(payload, "messages")
	if !messages.IsArray() {
		return payload
	}
	result := make([]string, 0, len(messages.Array()))
	lastTool := -1
	marked := false
	changed := false
	setText := func(raw, text string) string {
		updated, err := sjson.SetBytes([]byte(raw), "content", text)
		if err != nil {
			log.Warn("text-only tool result normalization failed")
			return raw
		}
		changed = true
		return string(updated)
	}
	for _, message := range messages.Array() {
		raw := message.Raw
		content := message.Get("content")
		switch message.Get("role").String() {
		case "tool":
			if content.Exists() && content.Type != gjson.String {
				raw = setText(raw, flattenOpenAIToolResultContent(content))
			} else if content.String() == claudeToolResultImagePlaceholder {
				raw = setText(raw, openAIToolResultImageOmittedText)
				marked = true
			}
			lastTool = len(result)
		case "user":
			if lastTool >= 0 && content.IsArray() {
				owners := make(map[string]int)
				first := lastTool
				for i := lastTool; i >= 0 && gjson.Get(result[i], "role").Str == "tool"; i-- {
					first = i
					if id := gjson.Get(result[i], "tool_call_id").Str; id != "" {
						owners["Tool call "+id+":"] = i
					}
				}
				parts, omitted := stripOpenAIToolRelayImages(content.Array(), owners, first < lastTool)
				if len(omitted) != 0 {
					if file, unlabelled := omitted[-1]; unlabelled && !marked {
						owner := lastTool
						for i := first; i <= lastTool; i++ {
							if gjson.Get(result[i], "content").Str == claudeToolResultMediaPlaceholder {
								owner = i
								break
							}
						}
						omitted[owner] = file
					}
					delete(omitted, -1)
					for owner, hasFile := range omitted {
						text := gjson.Get(result[owner], "content").Str
						if strings.Contains(text, openAIToolResultImageOmittedText) {
							continue
						}
						switch text {
						case claudeToolResultMediaPlaceholder, responsesRelayPlaceholder,
							"[Tool returned attachments; they follow in the next user message.]":
							text = ""
							if hasFile {
								text = claudeToolResultDocumentPlaceholder
							}
						}
						if text != "" {
							text += "\n\n"
						}
						result[owner] = setText(result[owner], text+openAIToolResultImageOmittedText)
					}
					lastTool, marked = -1, false
					if len(parts) == 0 {
						changed = true
						continue
					}
					updated, err := sjson.SetRawBytes([]byte(raw), "content", []byte("["+strings.Join(parts, ",")+"]"))
					if err != nil {
						log.Warn("text-only tool image relay normalization failed")
						return payload
					}
					raw = string(updated)
					changed = true
				}
			}
			lastTool, marked = -1, false
		default:
			lastTool, marked = -1, false
		}
		result = append(result, raw)
	}
	if !changed {
		return payload
	}
	updated, err := sjson.SetRawBytes(payload, "messages", []byte("["+strings.Join(result, ",")+"]"))
	if err != nil {
		log.Warn("text-only tool messages normalization failed")
		return payload
	}
	return updated
}

// Only consume the generated prefix. A user can append unrelated files and images to the same message.
func stripOpenAIToolRelayImages(parts []gjson.Result, owners map[string]int, parallel bool) ([]string, map[int]bool) {
	if len(parts) < 2 || parts[0].Get("type").Str != "text" {
		return nil, nil
	}
	label := parts[0].Get("text").Str
	mixed := label == claudeToolResultMediaRelayNotice || label == responsesRelayNotice ||
		label == "Attachments returned by the preceding tool call(s):"
	if !mixed && label != claudeToolResultImageRelayNotice {
		return nil, nil
	}
	omitted := make(map[int]bool)
	var documents []string
	i := 1
	for i < len(parts) {
		owner, start := -1, i
		label := parts[i].Get("text").Str
		if index, ok := owners[label]; parallel && ok && parts[i].Get("type").Str == "text" {
			owner = index
			delete(owners, label)
			i++
		}
		firstMedia := i
		var file, image bool
		for i < len(parts) {
			part := parts[i]
			if isOpenAIImageToolResultPart(part) {
				image = true
			} else if mixed && part.Get("type").Str == "file" {
				if !file && owner >= 0 {
					documents = append(documents, parts[start].Raw)
				}
				file = true
				documents = append(documents, part.Raw)
			} else {
				break
			}
			i++
		}
		if i == firstMedia {
			i = start
			break
		}
		if image {
			omitted[owner] = file
		}
	}
	var kept []string
	if len(documents) > 0 {
		kept = append(kept, `{"type":"text","text":"`+claudeToolResultDocumentRelayNotice+`"}`)
		kept = append(kept, documents...)
	}
	for _, part := range parts[i:] {
		kept = append(kept, part.Raw)
	}
	return kept, omitted
}

// NormalizeClaudeToolResultsTextOnly removes image parts before Claude requests
// are translated, preserving the omission marker on the originating tool result.
func NormalizeClaudeToolResultsTextOnly(payload []byte) []byte {
	messages := gjson.GetBytes(payload, "messages")
	if !messages.Exists() || !messages.IsArray() {
		return payload
	}

	out := payload
	for messageIndex, message := range messages.Array() {
		content := message.Get("content")
		if !content.IsArray() {
			continue
		}
		for partIndex, part := range content.Array() {
			if !strings.EqualFold(strings.TrimSpace(part.Get("type").String()), "tool_result") {
				continue
			}
			toolContent := part.Get("content")
			if !toolContent.Exists() || toolContent.Type == gjson.String {
				continue
			}
			path := fmt.Sprintf("messages.%d.content.%d.content", messageIndex, partIndex)
			updated, errSet := sjson.SetBytes(out, path, flattenOpenAIToolResultContent(toolContent))
			if errSet == nil {
				out = updated
			}
		}
	}
	return out
}

func openAICompatibilityModelExcludesImages(models []config.OpenAICompatibilityModel, model string) (bool, bool) {
	model = normalizeOpenAICompatibilityModelName(model)
	if model == "" {
		return false, false
	}

	for i := range models {
		if strings.EqualFold(model, normalizeOpenAICompatibilityModelName(models[i].Name)) {
			return inputModalitiesExcludeImages(models[i].InputModalities), true
		}
	}

	matched := false
	excludesImages := true
	for i := range models {
		if !strings.EqualFold(model, normalizeOpenAICompatibilityModelName(models[i].Alias)) {
			continue
		}
		matched = true
		if !inputModalitiesExcludeImages(models[i].InputModalities) {
			excludesImages = false
		}
	}
	return excludesImages && matched, matched
}

func inputModalitiesExcludeImages(modalities []string) bool {
	if len(modalities) == 0 {
		return false
	}

	hasText := false
	for _, rawModality := range modalities {
		switch strings.ToLower(strings.TrimSpace(rawModality)) {
		case "image":
			return false
		case "text":
			hasText = true
		}
	}
	return hasText
}

func normalizeOpenAICompatibilityModelName(model string) string {
	model = strings.TrimSpace(model)
	if model == "" {
		return ""
	}
	return strings.TrimSpace(thinking.ParseSuffix(model).ModelName)
}

func flattenOpenAIToolResultContent(content gjson.Result) string {
	if content.Type == gjson.String {
		return content.String()
	}

	if content.IsArray() {
		parts := make([]string, 0, 4)
		content.ForEach(
			func(_, item gjson.Result) bool {
				if part, ok := openAIToolResultPartText(item); ok {
					parts = append(parts, part)
				}
				return true
			},
		)
		return strings.Join(parts, "\n\n")
	}

	if content.IsObject() {
		if isOpenAIImageToolResultPart(content) {
			return openAIToolResultImageOmittedText
		}
		if text := content.Get("text"); text.Type == gjson.String {
			return text.String()
		}
	}

	return content.Raw
}

func openAIToolResultPartText(item gjson.Result) (string, bool) {
	if item.Type == gjson.String {
		return item.String(), true
	}
	if item.IsObject() {
		if isOpenAIImageToolResultPart(item) {
			return openAIToolResultImageOmittedText, true
		}
		if text := item.Get("text"); text.Type == gjson.String {
			return text.String(), true
		}
	}
	if item.Raw == "" {
		return "", false
	}
	return item.Raw, true
}

func isOpenAIImageToolResultPart(item gjson.Result) bool {
	if !item.IsObject() {
		return false
	}

	switch strings.ToLower(strings.TrimSpace(item.Get("type").String())) {
	case "image", "image_url", "input_image":
		return true
	}
	return item.Get("image_url").Exists() || item.Get("input_image").Exists()
}
