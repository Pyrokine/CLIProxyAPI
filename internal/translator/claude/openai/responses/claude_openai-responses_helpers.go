package responses

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/misc"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/thinking"
	translatorcommon "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/common"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func deriveClaudeResponsesUserID(root gjson.Result, modelName string) string {
	for _, path := range []string{"metadata.user_id", "user"} {
		value := root.Get(path)
		if value.Type == gjson.String && strings.TrimSpace(value.String()) != "" {
			return value.String()
		}
	}

	var seed string
	for _, path := range []string{
		"prompt_cache_key",
		"session_id",
		"sessionId",
		"conversation.id",
		"conversation",
		"conversation_id",
	} {
		if value := strings.TrimSpace(root.Get(path).String()); value != "" {
			seed = path + "\x00" + value
			break
		}
	}
	if seed == "" {
		if input := root.Get("input"); input.Type == gjson.String {
			if text := stableResponsesMessageText(input); text != "" {
				seed = "content\x00" + text
			}
		}
		for _, item := range root.Get("input").Array() {
			role := strings.ToLower(strings.TrimSpace(item.Get("role").String()))
			if role == "" && (item.Get("type").String() == "message" || item.Get("type").String() == "") {
				role = "user"
			}
			if role != "user" {
				continue
			}
			if text := stableResponsesMessageText(item.Get("content")); text != "" {
				seed = "content\x00" + text
				break
			}
		}
	}
	if seed == "" {
		seed = "model\x00" + strings.TrimSpace(modelName)
		for _, path := range []string{"instructions", "system"} {
			if value := root.Get(path); value.Exists() {
				seed += "\x00" + path + "\x00" + value.Raw
			}
		}
	}
	if strings.Trim(seed, "\x00") == "model" {
		return "unknown"
	}
	sum := sha256.Sum256([]byte(seed))
	return hex.EncodeToString(sum[:])
}

func stableResponsesMessageText(content gjson.Result) string {
	if content.Type == gjson.String {
		return strings.TrimSpace(content.String())
	}
	if !content.IsArray() {
		return ""
	}
	var texts []string
	content.ForEach(
		func(_, part gjson.Result) bool {
			switch part.Get("type").String() {
			case "text", "input_text", "output_text":
				if text := strings.TrimSpace(part.Get("text").String()); text != "" {
					texts = append(texts, text)
				}
			}
			return true
		},
	)
	return strings.Join(texts, "\n")
}

func dropUnsupportedClaudeAssistantPrefill(modelName string, messages [][]byte) [][]byte {
	if !claudeModelRejectsAssistantPrefill(modelName) || len(messages) == 0 {
		return messages
	}
	last := gjson.ParseBytes(messages[len(messages)-1])
	if !strings.EqualFold(strings.TrimSpace(last.Get("role").String()), "assistant") {
		return messages
	}
	return messages[:len(messages)-1]
}

func stripTrailingClaudeThinkingBlocks(messages [][]byte) [][]byte {
	if len(messages) == 0 {
		return messages
	}
	lastIndex := len(messages) - 1
	last := gjson.ParseBytes(messages[lastIndex])
	if !strings.EqualFold(strings.TrimSpace(last.Get("role").String()), "assistant") {
		return messages
	}
	content := last.Get("content")
	if !content.IsArray() {
		return messages
	}
	parts := content.Array()
	end := len(parts)
	for end > 0 {
		partType := strings.TrimSpace(parts[end-1].Get("type").String())
		if partType != "thinking" && partType != "redacted_thinking" {
			break
		}
		end--
	}
	if end == len(parts) {
		return messages
	}
	if end == 0 {
		return messages[:lastIndex]
	}
	remainingParts := make([][]byte, end)
	for index := range end {
		remainingParts[index] = []byte(parts[index].Raw)
	}
	var updated []byte
	if end == 1 && parts[0].Get("type").String() == "text" &&
		!parts[0].Get("cache_control").Exists() && !parts[0].Get("citations").Exists() {
		updated, _ = sjson.SetBytes(messages[lastIndex], "content", parts[0].Get("text").String())
	} else {
		updated, _ = sjson.SetRawBytes(messages[lastIndex], "content", translatorcommon.JoinRawArray(remainingParts))
	}
	messages[lastIndex] = updated
	return messages
}

var claudeResponsesModelID = regexp.MustCompile(
	`^(?:claude-)?(fable|opus|sonnet)(?:-([0-9]{1,2})(?:[-.]([0-9]{1,2}))?(?:-[0-9]{8})?(?:-thinking)?)?$`,
)

func claudeModelRejectsAssistantPrefill(modelName string) bool {
	normalized := strings.ToLower(strings.TrimSpace(thinking.ParseSuffix(modelName).ModelName))
	normalized = normalized[strings.LastIndex(normalized, "/")+1:]
	model := claudeResponsesModelID.FindStringSubmatch(normalized)
	if len(model) == 0 {
		return false
	}
	major, _ := strconv.Atoi(model[2])
	minor, _ := strconv.Atoi(model[3])
	return model[1] == "fable" || model[1] == "opus" && major >= 5 ||
		model[1] == "sonnet" && (major > 4 || major == 4 && minor >= 6)
}

func claudeResponsesFunctionNameMap(
	identity *translatorcommon.ResponsesToolIdentity,
	root gjson.Result,
) map[string]string {
	declarations := identity.Declarations()
	names := make([]string, 0, len(declarations))
	for _, declaration := range declarations {
		names = append(names, declaration.QualifiedName)
	}
	var historyNames []string
	for _, item := range root.Get("input").Array() {
		switch item.Get("type").String() {
		case "function_call", "custom_tool_call":
			historyNames = append(
				historyNames, identity.ResolveName(item.Get("name").String(), item.Get("namespace").String()),
			)
		}
	}
	return util.ChatFunctionNameMap(names, historyNames...)
}

func responsesClaudeInputImagePart(part gjson.Result) []byte {
	url := part.Get("image_url").String()
	if url == "" {
		url = part.Get("url").String()
	}
	if url == "" {
		return nil
	}
	var converted []byte
	if source, inline := strings.CutPrefix(url, "data:"); inline {
		mediaType, data, hasBase64Marker := strings.Cut(source, ";base64,")
		if !hasBase64Marker || data == "" {
			return nil
		}
		if mediaType == "" {
			mediaType = "application/octet-stream"
		}
		converted = []byte(`{"type":"image","source":{"type":"base64","media_type":"","data":""}}`)
		converted, _ = sjson.SetBytes(converted, "source.media_type", mediaType)
		converted, _ = sjson.SetBytes(converted, "source.data", data)
	} else {
		converted = []byte(`{"type":"image","source":{"type":"url","url":""}}`)
		converted, _ = sjson.SetBytes(converted, "source.url", url)
	}
	return translatorcommon.AttachCacheControl(converted, part)
}

func responsesClaudeDocumentPart(part gjson.Result) []byte {
	fileData := strings.TrimSpace(part.Get("file_data").String())
	if fileData == "" {
		fileData = strings.TrimSpace(part.Get("file.file_data").String())
	}
	if fileData == "" {
		for _, path := range []string{"file_url", "file.file_url"} {
			if value := strings.TrimSpace(part.Get(path).String()); len(value) >= 5 && strings.EqualFold(
				value[:5], "data:",
			) {
				fileData = value
				break
			}
		}
	}
	if fileData == "" {
		return nil
	}
	filename := strings.TrimSpace(part.Get("filename").String())
	if filename == "" {
		filename = strings.TrimSpace(part.Get("file.filename").String())
	}
	var fallback string
	for _, path := range []string{"mime_type", "file.mime_type", "format", "file.format"} {
		hint := strings.ToLower(strings.TrimSpace(part.Get(path).String()))
		if !strings.Contains(hint, "/") {
			hint = misc.MimeTypes[strings.TrimPrefix(hint, ".")]
		}
		if hint != "" && hint != "application/octet-stream" && hint != "binary/octet-stream" {
			fallback = hint
			break
		}
	}
	if fallback == "" {
		fallback = misc.MimeTypes[strings.ToLower(strings.TrimPrefix(filepath.Ext(filename), "."))]
	}
	if fallback == "" && strings.HasPrefix(fileData, "JVBERi0") {
		fallback = "application/pdf"
	}
	mime, data, ok := translatorcommon.NormalizeOpenAIFileData(filename, fallback, fileData)
	if !ok || strings.TrimSpace(data) == "" {
		return nil
	}
	mime = strings.ToLower(strings.TrimSpace(mime))
	if mime == "application/octet-stream" || mime == "binary/octet-stream" {
		mime = fallback
		if mime == "" && strings.HasPrefix(data, "JVBERi0") {
			mime = "application/pdf"
		}
	}
	sourceType := "base64"
	switch mime {
	case "application/pdf":
	case "text/plain":
		decoded, err := base64.StdEncoding.DecodeString(data)
		if err != nil {
			decoded, err = base64.RawStdEncoding.DecodeString(data)
		}
		if err != nil || len(decoded) == 0 || !utf8.Valid(decoded) {
			return nil
		}
		sourceType = "text"
		data = string(decoded)
	default:
		return nil
	}
	document := []byte(`{"type":"document","source":{"type":"","media_type":"","data":""}}`)
	document, _ = sjson.SetBytes(document, "source.type", sourceType)
	document, _ = sjson.SetBytes(document, "source.media_type", mime)
	document, _ = sjson.SetBytes(document, "source.data", data)
	return translatorcommon.AttachCacheControl(document, part)
}

func responsesClaudeToolOutputParts(output gjson.Result) ([][]byte, error) {
	var parts [][]byte
	appendText := func(text string, source gjson.Result) {
		if text == "" {
			return
		}
		part := []byte(`{"type":"text","text":""}`)
		part, _ = sjson.SetBytes(part, "text", text)
		parts = append(parts, translatorcommon.AttachCacheControl(part, source))
	}
	var items []gjson.Result
	if output.IsArray() {
		items = output.Array()
	} else {
		switch output.Get("type").String() {
		case "input_text",
			"output_text", "text", "input_image", "input_file", "file", "input_audio", "audio", "input_video", "video":
			items = []gjson.Result{output}
		default:
			appendText(translatorcommon.ResponsesToolOutputText(output), gjson.Result{})
			return parts, nil
		}
	}
	for _, part := range items {
		switch kind := part.Get("type").String(); kind {
		case "input_image":
			image := responsesClaudeInputImagePart(part)
			if len(image) == 0 {
				return nil, &translatorcommon.UnsupportedPartError{Type: kind}
			}
			parts = append(parts, image)
		case "input_file", "file":
			document := responsesClaudeDocumentPart(part)
			if len(document) == 0 {
				return nil, &translatorcommon.UnsupportedPartError{Type: kind}
			}
			parts = append(parts, document)
		case "input_audio", "audio", "input_video", "video":
			return nil, &translatorcommon.UnsupportedPartError{Type: kind}
		default:
			if part.Type == gjson.String {
				appendText(part.String(), gjson.Result{})
			} else if text := part.Get("text"); text.Type == gjson.String {
				appendText(text.String(), part)
			} else {
				appendText(part.Raw, part)
			}
		}
	}
	return parts, nil
}

func claudeThinkingSeparatorForToolUse(parts [][]byte) []byte {
	if len(parts) == 0 || gjson.GetBytes(parts[len(parts)-1], "type").String() != "web_search_tool_result" {
		return nil
	}
	for _, part := range slices.Backward(parts) {
		if gjson.GetBytes(part, "type").String() == "thinking" {
			return part
		}
	}
	return nil
}

func claudeMessageInvariantProblems(messages [][]byte) []string {
	var problems []string
	if len(messages) > 0 && gjson.GetBytes(messages[0], "role").String() != "user" {
		problems = append(problems, "first message is not user")
	}
	pending := make(map[string]struct{})
	for index, message := range messages {
		root := gjson.ParseBytes(message)
		content := root.Get("content")
		switch root.Get("role").String() {
		case "assistant":
			for id := range pending {
				problems = append(problems, "tool_use "+id+" has no following user tool_result")
			}
			clear(pending)
			for _, block := range content.Array() {
				if block.Get("type").String() == "tool_use" {
					pending[block.Get("id").String()] = struct{}{}
				}
			}
		case "user":
			leading := true
			for _, block := range content.Array() {
				if block.Get("type").String() != "tool_result" {
					leading = false
					continue
				}
				id := block.Get("tool_use_id").String()
				if !leading {
					problems = append(
						problems, "messages["+strconv.Itoa(index)+"] tool_result after non-tool_result block",
					)
				}
				if _, exists := pending[id]; !exists {
					problems = append(problems, "tool_result "+id+" has no tool_use in the previous message")
				}
				delete(pending, id)
			}
			for id := range pending {
				problems = append(
					problems,
					"tool_use "+id+" has no tool_result in messages["+strconv.Itoa(index)+"]",
				)
			}
			clear(pending)
		}
	}
	for id := range pending {
		problems = append(problems, "tool_use "+id+" has no following user tool_result")
	}
	return problems
}

func normalizeCodexAgentMessages(payload []byte) []byte {
	input := gjson.GetBytes(payload, "input")
	if !input.IsArray() {
		return payload
	}
	updated := payload
	changed := false
	for itemIndex, item := range input.Array() {
		if strings.TrimSpace(item.Get("type").String()) != "agent_message" {
			continue
		}
		itemPath := "input." + strconv.Itoa(itemIndex)
		if content := item.Get("content"); content.IsArray() {
			for partIndex, part := range content.Array() {
				if strings.TrimSpace(part.Get("type").String()) != "encrypted_content" {
					continue
				}
				encrypted := part.Get("encrypted_content")
				if encrypted.Type != gjson.String {
					continue
				}
				partPath := itemPath + ".content." + strconv.Itoa(partIndex)
				var err error
				updated, err = sjson.SetBytes(updated, partPath+".type", "input_text")
				if err != nil {
					return payload
				}
				updated, err = sjson.SetBytes(updated, partPath+".text", encrypted.String())
				if err != nil {
					return payload
				}
				updated, err = sjson.DeleteBytes(updated, partPath+".encrypted_content")
				if err != nil {
					return payload
				}
			}
		}
		var err error
		updated, err = sjson.SetBytes(updated, itemPath+".role", "user")
		if err != nil {
			return payload
		}
		updated, err = sjson.SetBytes(updated, itemPath+".type", "message")
		if err != nil {
			return payload
		}
		changed = true
	}
	if !changed {
		return payload
	}
	return updated
}
