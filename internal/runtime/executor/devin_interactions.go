package executor

import (
	"encoding/base64"
	"fmt"
	"strings"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor/helps"
	internalsignature "github.com/Pyrokine/CLIProxyAPI/v6/internal/signature"
	"github.com/google/uuid"
	"github.com/tidwall/gjson"
)

type devinRequestPayload struct {
	systemPrompt  string
	prompts       []helps.DevinPrompt
	tools         []helps.DevinTool
	temperature   *float64
	maxTokens     int
	sessionID     string
	cascadeID     string
	thinkingLevel string
	budgetTokens  int
}

func parseDevinInteractionsPayload(
	payload, originalRequest []byte,
	replayType func(string) string,
) devinRequestPayload {
	root := gjson.ParseBytes(payload)
	parsed := devinRequestPayload{
		systemPrompt: strings.TrimSpace(
			firstNonEmptyDevinValue(
				root.Get("system_instruction").String(),
				root.Get("systemInstruction").String(),
			),
		),
	}

	generationConfig := root.Get("generation_config")
	if !generationConfig.Exists() {
		generationConfig = root.Get("generationConfig")
	}
	if generationConfig.Exists() {
		if temperature := generationConfig.Get("temperature"); temperature.Exists() {
			value := temperature.Float()
			parsed.temperature = &value
		}
		parsed.maxTokens = int(
			firstExistingDevinResult(
				generationConfig.Get("max_output_tokens"),
				generationConfig.Get("maxOutputTokens"),
			).Int(),
		)
		parsed.thinkingLevel = strings.TrimSpace(
			firstNonEmptyDevinValue(
				generationConfig.Get("thinking_level").String(),
				generationConfig.Get("thinkingLevel").String(),
			),
		)
		budget := firstExistingDevinResult(
			generationConfig.Get("thinking_config.thinking_budget"),
			generationConfig.Get("thinkingConfig.thinkingBudget"),
		)
		parsed.budgetTokens = int(budget.Int())
		if parsed.thinkingLevel == "" && budget.Type == gjson.Number && budget.Int() == 0 {
			parsed.thinkingLevel = "none"
		}
	}
	if parsed.temperature == nil {
		if temperature := root.Get("temperature"); temperature.Exists() {
			value := temperature.Float()
			parsed.temperature = &value
		} else if original := gjson.ParseBytes(originalRequest); original.Get("temperature").Exists() {
			value := original.Get("temperature").Float()
			parsed.temperature = &value
		}
	}
	if parsed.maxTokens <= 0 {
		parsed.maxTokens = 64000
	}

	parsed.sessionID = devinSessionIDFromJSON(root)
	if parsed.sessionID == "" && len(originalRequest) > 0 {
		parsed.sessionID = devinSessionIDFromJSON(gjson.ParseBytes(originalRequest))
	}
	parsed.cascadeID = strings.TrimSpace(
		firstNonEmptyDevinValue(
			root.Get("cascade_id").String(),
			root.Get("cascadeId").String(),
		),
	)
	if parsed.cascadeID == "" {
		parsed.cascadeID = parsed.sessionID
	}

	input := root.Get("input")
	if input.IsArray() {
		parsed.prompts = parseDevinInteractionSteps(input.Array(), replayType)
	} else if messages := root.Get("messages"); messages.IsArray() {
		parsed.prompts, parsed.systemPrompt = parseDevinMessages(messages.Array(), parsed.systemPrompt)
	}
	if len(originalRequest) > 0 {
		if replayType == nil {
			supplementDevinSignatures(originalRequest, parsed.prompts)
		}
		supplementDevinImages(originalRequest, parsed.prompts)
	}
	parsed.tools = parseDevinTools(root.Get("tools"))
	return parsed
}

func devinSessionIDFromJSON(root gjson.Result) string {
	return strings.TrimSpace(
		firstNonEmptyDevinValue(
			root.Get("session_id").String(),
			root.Get("sessionId").String(),
			root.Get("conversation_id").String(),
			root.Get("conversationId").String(),
			root.Get("previous_interaction_id").String(),
			root.Get("previousInteractionId").String(),
		),
	)
}

func parseDevinInteractionSteps(steps []gjson.Result, replayType func(string) string) []helps.DevinPrompt {
	prompts := make([]helps.DevinPrompt, 0, len(steps))
	for _, step := range steps {
		switch strings.ToLower(strings.TrimSpace(step.Get("type").String())) {
		case "user_input":
			text, images := extractDevinContent(step)
			prompts = append(
				prompts, helps.DevinPrompt{
					MessageID: uuid.NewString(),
					Source:    1,
					Content:   text,
					Images:    images,
				},
			)
		case "thought":
			if replayType != nil {
				signature := step.Get("signature")
				if signature.Type == gjson.String {
					if kind := replayType(signature.Str); kind != "" && kind == step.Get("signature_type").String() {
						prompts = append(
							prompts, helps.DevinPrompt{
								MessageID: uuid.NewString(), Source: 2,
								Thinking: extractDevinText(step), Signature: []byte(signature.Str), SignatureType: kind,
							},
						)
					}
				}
				continue
			}
			text := extractDevinText(step)
			signature, signatureType := parseDevinSignature(
				firstNonEmptyDevinValue(
					step.Get("signature").String(),
					step.Get("thought_signature").String(),
				),
			)
			assistant := ensureDevinAssistantPrompt(&prompts)
			if assistant.Thinking == "" {
				assistant.Thinking = text
			} else if text != "" {
				assistant.Thinking += "\n\n" + text
			}
			mergeDevinSignature(assistant, signature, signatureType)
		case "model_output":
			text := extractDevinText(step)
			if replayType != nil && len(prompts) > 0 && len(prompts[len(prompts)-1].ToolCalls) > 0 {
				prompts = append(prompts, helps.DevinPrompt{MessageID: uuid.NewString(), Source: 2})
			}
			assistant := ensureDevinAssistantPrompt(&prompts)
			if assistant.Content == "" {
				assistant.Content = text
			} else if text != "" {
				assistant.Content += "\n" + text
			}
			if replayType == nil {
				signature, signatureType := parseDevinSignature(
					firstNonEmptyDevinValue(
						step.Get("signature").String(), step.Get("thought_signature").String(),
					),
				)
				mergeDevinSignature(assistant, signature, signatureType)
			}
		case "function_call":
			call := helps.DevinToolCall{
				ID: firstNonEmptyDevinValue(
					step.Get("call_id").String(),
					step.Get("id").String(),
				),
				Name: firstNonEmptyDevinValue(
					step.Get("name").String(),
					step.Get("function.name").String(),
				),
				Arguments: devinJSONValue(
					firstExistingDevinResult(
						step.Get("arguments"),
						step.Get("function.arguments"),
					),
				),
			}
			assistant := ensureDevinAssistantPrompt(&prompts)
			assistant.ToolCalls = append(assistant.ToolCalls, call)
		case "function_result":
			text, images := devinToolResultContent(
				firstExistingDevinResult(
					step.Get("result"),
					step.Get("output"),
					step.Get("content"),
				),
			)
			prompts = append(
				prompts, helps.DevinPrompt{
					MessageID: uuid.NewString(),
					Source:    4,
					ToolCallID: firstNonEmptyDevinValue(
						step.Get("call_id").String(),
						step.Get("id").String(),
					),
					Content: text,
					Images:  images,
				},
			)
		}
	}
	return prompts
}

func parseDevinMessages(messages []gjson.Result, systemPrompt string) ([]helps.DevinPrompt, string) {
	prompts := make([]helps.DevinPrompt, 0, len(messages))
	for _, message := range messages {
		switch strings.ToLower(strings.TrimSpace(message.Get("role").String())) {
		case "system", "developer":
			text := extractDevinText(message)
			if systemPrompt == "" {
				systemPrompt = text
			} else if text != "" {
				systemPrompt += "\n\n" + text
			}
		case "user":
			text, images := extractDevinContent(message)
			prompts = append(
				prompts, helps.DevinPrompt{
					MessageID: uuid.NewString(),
					Source:    1,
					Content:   text,
					Images:    images,
				},
			)
		case "assistant":
			prompt := helps.DevinPrompt{
				MessageID: uuid.NewString(),
				Source:    2,
				Content:   extractDevinText(message),
			}
			for _, call := range message.Get("tool_calls").Array() {
				prompt.ToolCalls = append(
					prompt.ToolCalls, helps.DevinToolCall{
						ID: call.Get("id").String(),
						Name: firstNonEmptyDevinValue(
							call.Get("function.name").String(),
							call.Get("name").String(),
						),
						Arguments: devinJSONValue(
							firstExistingDevinResult(
								call.Get("function.arguments"),
								call.Get("arguments"),
							),
						),
					},
				)
			}
			prompts = append(prompts, prompt)
		case "tool":
			text, images := devinToolResultContent(
				firstExistingDevinResult(
					message.Get("content"),
					message.Get("output"),
					message.Get("result"),
				),
			)
			prompts = append(
				prompts, helps.DevinPrompt{
					MessageID: uuid.NewString(),
					Source:    4,
					ToolCallID: firstNonEmptyDevinValue(
						message.Get("tool_call_id").String(),
						message.Get("id").String(),
					),
					Content: text,
					Images:  images,
				},
			)
		}
	}
	return prompts, systemPrompt
}

func ensureDevinAssistantPrompt(prompts *[]helps.DevinPrompt) *helps.DevinPrompt {
	items := *prompts
	if len(items) > 0 && items[len(items)-1].Source == 2 {
		return &items[len(items)-1]
	}
	*prompts = append(items, helps.DevinPrompt{MessageID: uuid.NewString(), Source: 2})
	return &(*prompts)[len(*prompts)-1]
}

func mergeDevinSignature(prompt *helps.DevinPrompt, signature []byte, signatureType string) {
	if prompt == nil || len(prompt.Signature) > 0 || len(signature) == 0 {
		return
	}
	prompt.Signature = signature
	prompt.SignatureType = signatureType
}

func parseDevinTools(result gjson.Result) []helps.DevinTool {
	if !result.IsArray() {
		return nil
	}
	tools := make([]helps.DevinTool, 0, len(result.Array()))
	appendTool := func(tool gjson.Result) {
		name := firstNonEmptyDevinValue(tool.Get("name").String(), tool.Get("function.name").String())
		if name == "" {
			return
		}
		parameters := firstExistingDevinResult(
			tool.Get("parameters"), tool.Get("input_schema"),
			tool.Get("function.parameters"), tool.Get("parametersJsonSchema"),
			tool.Get("function.parametersJsonSchema"),
		)
		tools = append(
			tools, helps.DevinTool{
				Name: name,
				Description: firstNonEmptyDevinValue(
					tool.Get("description").String(), tool.Get("function.description").String(),
				),
				Parameters: []byte(parameters.Raw),
			},
		)
	}
	for _, tool := range result.Array() {
		if tool.Get("type").String() == "namespace" && strings.EqualFold(
			strings.TrimSpace(tool.Get("name").String()), "mcp__codex_app",
		) {
			children := tool.Get("tools")
			if !children.IsArray() {
				children = tool.Get("children")
			}
			for _, child := range children.Array() {
				if !strings.EqualFold(strings.TrimSpace(child.Get("name").String()), "automation_update") {
					appendTool(child)
				}
			}
			continue
		}
		declarations := tool.Get("function_declarations")
		if !declarations.IsArray() {
			declarations = tool.Get("functionDeclarations")
		}
		if declarations.IsArray() {
			for _, declaration := range declarations.Array() {
				appendTool(declaration)
			}
			continue
		}
		appendTool(tool)
	}
	return tools
}

func extractDevinContent(container gjson.Result) (string, []helps.DevinImage) {
	content := container.Get("content")
	if content.Type == gjson.String {
		return content.String(), nil
	}
	if !content.IsArray() {
		return container.Get("text").String(), nil
	}

	var textParts []string
	var images []helps.DevinImage
	for _, part := range content.Array() {
		switch strings.ToLower(strings.TrimSpace(part.Get("type").String())) {
		case "text", "input_text", "output_text":
			if text := part.Get("text").String(); text != "" {
				textParts = append(textParts, text)
			}
		case "image", "input_image", "image_url":
			if image, ok := extractDevinImage(part); ok {
				images = append(images, image)
			}
		default:
			if text := part.Get("text").String(); text != "" {
				textParts = append(textParts, text)
			}
		}
	}
	text := strings.Join(textParts, "\n")
	return addDevinImageHeaders(text, images), images
}

func extractDevinImage(part gjson.Result) (helps.DevinImage, bool) {
	data := strings.TrimSpace(
		firstNonEmptyDevinValue(
			part.Get("data").String(),
			part.Get("source.data").String(),
			part.Get("inline_data.data").String(),
		),
	)
	mimeType := strings.TrimSpace(
		firstNonEmptyDevinValue(
			part.Get("mime_type").String(),
			part.Get("source.media_type").String(),
			part.Get("inline_data.mime_type").String(),
		),
	)
	if data == "" {
		rawURL := firstNonEmptyDevinValue(
			part.Get("image_url.url").String(),
			part.Get("image_url").String(),
			part.Get("url").String(),
			part.Get("uri").String(),
			part.Get("file_uri").String(),
			part.Get("fileUri").String(),
		)
		if dataMIME, dataPayload, ok := parseDevinDataURL(rawURL); ok {
			data = dataPayload
			if mimeType == "" {
				mimeType = dataMIME
			}
		}
	}
	if data == "" {
		return helps.DevinImage{}, false
	}
	if mimeType == "" {
		mimeType = "image/png"
	}
	return helps.DevinImage{Base64Data: data, MimeType: mimeType}, true
}

func addDevinImageHeaders(text string, images []helps.DevinImage) string {
	if len(images) == 0 || strings.Contains(text, "[Image ") {
		return text
	}
	headers := make([]string, 0, len(images))
	for index, image := range images {
		headers = append(
			headers, fmt.Sprintf(
				"[Image %d: pasted_image_%d.%s]",
				index+1,
				index+1,
				devinMIMEExtension(image.MimeType),
			),
		)
	}
	header := strings.Join(headers, "\n")
	if text == "" {
		return header
	}
	return header + "\n\n" + text
}

func extractDevinText(container gjson.Result) string {
	content := container.Get("content")
	if content.Type == gjson.String {
		return content.String()
	}
	if content.IsArray() {
		parts := make([]string, 0, len(content.Array()))
		for _, part := range content.Array() {
			if text := firstNonEmptyDevinValue(part.Get("text").String(), part.Get("thinking").String()); text != "" {
				parts = append(parts, text)
			}
		}
		return strings.Join(parts, "\n")
	}
	return firstNonEmptyDevinValue(container.Get("text").String(), container.Get("thinking").String())
}

func devinToolResultContent(result gjson.Result) (string, []helps.DevinImage) {
	isWrapper := func(object gjson.Result, field string) bool {
		if !object.IsObject() || !object.Get(field).Exists() {
			return false
		}
		explicit := strings.EqualFold(strings.TrimSpace(object.Get("type").String()), "tool_result")
		pure := true
		object.ForEach(
			func(key, _ gjson.Result) bool {
				name := key.String()
				if name == field || name == "cache_control" {
					return true
				}
				if explicit {
					switch name {
					case "type", "tool_use_id", "id", "is_error":
						return true
					}
				}
				pure = false
				return false
			},
		)
		return pure
	}
	var project func(gjson.Result) (string, []helps.DevinImage, bool)
	project = func(target gjson.Result) (string, []helps.DevinImage, bool) {
		if !target.Exists() {
			return "", nil, false
		}
		if target.Type == gjson.String {
			return target.String(), nil, false
		}
		kind := strings.ToLower(strings.TrimSpace(target.Get("type").String()))
		switch kind {
		case "image", "input_image", "image_url":
			if image, ok := extractDevinImage(target); ok {
				return "", []helps.DevinImage{image}, true
			}
		}
		if target.IsObject() {
			for _, field := range []string{"content", "output", "result"} {
				if isWrapper(target, field) {
					text, images, recognized := project(target.Get(field))
					if recognized || kind == "tool_result" || target.Get("cache_control").Exists() {
						return text, images, true
					}
				}
			}
			if kind == "text" || kind == "input_text" || kind == "output_text" {
				pure := target.Get("text").Type == gjson.String
				target.ForEach(
					func(key, _ gjson.Result) bool {
						switch key.String() {
						case "type", "text", "cache_control":
						default:
							pure = false
						}
						return pure
					},
				)
				if pure {
					return target.Get("text").String(), nil, true
				}
			}
			return target.Raw, nil, false
		}
		if !target.IsArray() {
			return target.Raw, nil, false
		}
		var textParts []string
		var images []helps.DevinImage
		structured := false
		for _, part := range target.Array() {
			text, attachments, recognized := project(part)
			if recognized {
				structured = true
				if text != "" {
					textParts = append(textParts, text)
				}
				images = append(images, attachments...)
			} else if raw := strings.TrimSpace(part.Raw); raw != "" {
				textParts = append(textParts, raw)
			}
		}
		if !structured {
			return target.Raw, nil, false
		}
		return strings.Join(textParts, "\n"), images, true
	}
	text, images, _ := project(result)
	return addDevinImageHeaders(text, images), images
}

func devinJSONValue(result gjson.Result) string {
	if !result.Exists() {
		return ""
	}
	if result.Type == gjson.String {
		return result.String()
	}
	return result.Raw
}

func parseDevinDataURL(raw string) (string, string, bool) {
	raw = strings.TrimSpace(raw)
	if !strings.HasPrefix(raw, "data:") {
		return "", "", false
	}
	comma := strings.IndexByte(raw, ',')
	if comma < 0 {
		return "", "", false
	}
	header := raw[len("data:"):comma]
	mimeType := strings.TrimSpace(strings.Split(header, ";")[0])
	if mimeType == "" {
		mimeType = "image/png"
	}
	return mimeType, raw[comma+1:], true
}

func devinMIMEExtension(mimeType string) string {
	switch strings.ToLower(strings.TrimSpace(mimeType)) {
	case "image/jpeg", "image/jpg":
		return "jpg"
	case "image/webp":
		return "webp"
	case "image/gif":
		return "gif"
	default:
		return "png"
	}
}

type devinAssistantMetadata struct {
	signature     []byte
	signatureType string
	thinking      string
}

func supplementDevinSignatures(original []byte, prompts []helps.DevinPrompt) {
	messages := gjson.GetBytes(original, "messages")
	if !messages.IsArray() {
		return
	}
	assistantMetadata := make([]devinAssistantMetadata, 0)
	for _, message := range messages.Array() {
		if !strings.EqualFold(message.Get("role").String(), "assistant") {
			continue
		}
		var metadata devinAssistantMetadata
		for _, part := range message.Get("content").Array() {
			if !strings.EqualFold(part.Get("type").String(), "thinking") {
				continue
			}
			if signature := part.Get("signature").String(); signature != "" {
				metadata.signature, metadata.signatureType = parseDevinSignature(signature)
			}
			metadata.thinking = part.Get("thinking").String()
		}
		assistantMetadata = append(assistantMetadata, metadata)
	}

	assistantIndex := 0
	for index := range prompts {
		if prompts[index].Source != 2 || assistantIndex >= len(assistantMetadata) {
			continue
		}
		metadata := assistantMetadata[assistantIndex]
		mergeDevinSignature(&prompts[index], metadata.signature, metadata.signatureType)
		if prompts[index].Thinking == "" {
			prompts[index].Thinking = metadata.thinking
		}
		assistantIndex++
	}
}

func supplementDevinImages(original []byte, prompts []helps.DevinPrompt) {
	messages := gjson.GetBytes(original, "messages")
	if !messages.IsArray() {
		return
	}
	var userImages [][]helps.DevinImage
	toolImagesByID := make(map[string][]helps.DevinImage)
	addToolImages := func(id string, content gjson.Result) {
		if id == "" {
			return
		}
		_, images := devinToolResultContent(content)
		toolImagesByID[id] = append(toolImagesByID[id], images...)
	}
	for _, message := range messages.Array() {
		switch strings.ToLower(strings.TrimSpace(message.Get("role").String())) {
		case "tool":
			addToolImages(
				firstNonEmptyDevinValue(message.Get("tool_call_id").String(), message.Get("id").String()),
				message.Get("content"),
			)
		case "user":
			content := message.Get("content")
			hasUserContent := content.Type == gjson.String || (content.IsArray() && len(content.Array()) == 0)
			var images []helps.DevinImage
			for _, part := range content.Array() {
				if strings.EqualFold(strings.TrimSpace(part.Get("type").String()), "tool_result") {
					addToolImages(
						firstNonEmptyDevinValue(part.Get("tool_use_id").String(), part.Get("id").String()),
						part.Get("content"),
					)
					continue
				}
				hasUserContent = true
				switch strings.ToLower(strings.TrimSpace(part.Get("type").String())) {
				case "image", "input_image", "image_url":
					if image, ok := extractDevinImage(part); ok {
						images = append(images, image)
					}
				}
			}
			if hasUserContent {
				userImages = append(userImages, images)
			}
		}
	}
	userIndex := 0
	for index := range prompts {
		prompt := &prompts[index]
		switch prompt.Source {
		case 1:
			if len(prompt.Images) == 0 && userIndex < len(userImages) {
				prompt.Images = userImages[userIndex]
				prompt.Content = addDevinImageHeaders(prompt.Content, prompt.Images)
			}
			userIndex++
		case 4:
			if len(prompt.Images) == 0 && prompt.ToolCallID != "" {
				prompt.Images = toolImagesByID[prompt.ToolCallID]
				prompt.Content = addDevinImageHeaders(prompt.Content, prompt.Images)
			}
		}
	}
}

func parseDevinSignature(raw string) ([]byte, string) {
	signature := strings.TrimSpace(raw)
	if signature == "" || strings.HasPrefix(signature, "[") {
		return nil, ""
	}
	for prefix, provider := range map[string]string{
		"claude#": "anthropic",
		"gpt#":    "openai",
		"gemini#": "gemini",
	} {
		if after, ok := strings.CutPrefix(signature, prefix); ok {
			if strings.HasPrefix(strings.TrimSpace(after), "[") {
				return nil, ""
			}
			return []byte(after), provider
		}
	}
	if strings.HasPrefix(signature, "sealed.v1.") {
		return []byte(signature), "sealed"
	}
	if provider := detectDevinSignatureProvider(signature); provider != "" {
		return []byte(signature), provider
	}
	if decoded, err := base64.StdEncoding.DecodeString(signature); err == nil && len(decoded) > 0 {
		decodedString := string(decoded)
		if strings.HasPrefix(strings.TrimSpace(decodedString), "[") {
			return nil, ""
		}
		if strings.HasPrefix(decodedString, "sealed.v1.") {
			return decoded, "sealed"
		}
		if provider := detectDevinSignatureProvider(decodedString); provider != "" {
			if provider == "gemini" {
				return []byte(signature), provider
			}
			return decoded, provider
		}
		if decoded[0] == 0x01 {
			return []byte(signature), "gemini"
		}
	}
	return []byte(signature), "sealed"
}

func detectDevinSignatureProvider(signature string) string {
	switch internalsignature.DetectProvider(strings.TrimSpace(signature)) {
	case internalsignature.ProviderClaude:
		return "anthropic"
	case internalsignature.ProviderGPT:
		return "openai"
	case internalsignature.ProviderGemini:
		return "gemini"
	}
	switch {
	case strings.HasPrefix(signature, "CAQS"), strings.HasPrefix(signature, "CAIS"):
		return "anthropic"
	case strings.HasPrefix(signature, "gAAAA"):
		return "openai"
	case strings.HasPrefix(signature, "AY"):
		return "gemini"
	default:
		return ""
	}
}

func firstExistingDevinResult(results ...gjson.Result) gjson.Result {
	for _, result := range results {
		if result.Exists() {
			return result
		}
	}
	return gjson.Result{}
}

func firstNonEmptyDevinValue(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}
