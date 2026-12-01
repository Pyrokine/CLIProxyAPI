// Package claude provides request translation functionality for Claude Code API compatibility.
// It handles parsing and transforming Claude Code API requests into the internal client format,
// extracting model information, system instructions, message contents, and tool declarations.
// The package also performs JSON data cleaning and transformation to ensure compatibility
// between Claude Code API format and the internal client's expected format.
package claude

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	sigcompat "github.com/Pyrokine/CLIProxyAPI/v6/internal/signature"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/thinking"
	translatorcommon "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/common"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// ConvertClaudeRequestToCodex parses and transforms a Claude Code API request into the internal client format.
// It extracts the model name, system instruction, message contents, and tool declarations
// from the raw JSON request and returns them in the format expected by the internal client.
// The function performs the following transformations:
// 1. Sets the model name and empty instructions field
// 2. Processes system messages and converts them to developer input content
// 3. Transforms message contents (text, image, document, tool_use, tool_result) to appropriate formats
// 4. Convert tools declarations to the expected format
// 5. Adds additional configuration parameters for the Codex API
// 6. Maps Claude thinking configuration to Codex reasoning settings
//
// Parameters:
//   - modelName: The name of the model to use for the request
//   - rawJSON: The raw JSON request data from the Claude Code API
//   - stream: A boolean indicating if the request is for a streaming response (unused in current implementation)
//
// Returns:
//   - []byte: The transformed request data in internal client format
func ConvertClaudeRequestToCodex(modelName string, inputRawJSON []byte, stream bool) []byte {
	return convertClaudeRequestToCodex(modelName, inputRawJSON, stream, false)
}

// convertClaudeRequestToCodexWithCompat preserves assistant thinking blocks with
// empty or unknown-format signatures for configured compatibility endpoints.
func convertClaudeRequestToCodexWithCompat(modelName string, inputRawJSON []byte, stream bool) []byte {
	return convertClaudeRequestToCodex(modelName, inputRawJSON, stream, true)
}

func convertClaudeRequestToCodex(
	modelName string,
	inputRawJSON []byte,
	stream bool,
	preserveCompatThinkingBlocks bool,
) []byte {
	body, err := convertClaudeRequestToCodexChecked(
		modelName,
		inputRawJSON,
		stream,
		preserveCompatThinkingBlocks,
	)
	if err != nil {
		log.WithError(err).Warn("Claude to Codex request translation rejected")
		return nil
	}
	return body
}

// convertClaudeRequestToCodexWithCompatReturningError reports unsupported user attachments.
func convertClaudeRequestToCodexWithCompatReturningError(modelName string, inputRawJSON []byte, stream bool) (
	[]byte,
	error,
) {
	return convertClaudeRequestToCodexChecked(modelName, inputRawJSON, stream, true)
}

func convertClaudeRequestToCodexChecked(
	modelName string,
	inputRawJSON []byte,
	_ bool,
	preserveCompatThinkingBlocks bool,
) ([]byte, error) {
	return convertClaudeRequestToCodexWithContext(
		context.Background(), modelName, inputRawJSON, preserveCompatThinkingBlocks,
	)
}

func convertClaudeRequestToCodexWithContext(
	ctx context.Context, modelName string, inputRawJSON []byte, preserveCompatThinkingBlocks bool,
) ([]byte, error) {
	commentary := translatorcommon.CodexCommentaryFromContext(ctx)
	rootResult := gjson.ParseBytes(inputRawJSON)
	var drops translatorcommon.UserTurnDrops
	inputItems := translatorcommon.NewRawArrayItems(rootResult.Get("messages.#").Int())

	toolsResult := rootResult.Get("tools")
	toolResults := toolsResult.Array()
	tools := newCodexClaudeTools(rootResult)
	if isClaudeCatalogSearch(tools.definitions[tools.forced]) {
		return nil, &translatorcommon.UnsupportedPartError{Type: "Claude server tool search as tool_choice"}
	}
	hasTools := toolsResult.IsArray()
	var hasAdditionalTools bool
	additionalToolsItem := func(additions []gjson.Result) []byte {
		hasAdditionalTools = true
		converted := make([][]byte, 0, len(additions))
		for _, tool := range additions {
			converted = append(
				converted, convertClaudeFunctionToolToCodex(tool, tools.wireName(tool.Get("name").String())),
			)
		}
		item, _ := sjson.SetRawBytes(
			[]byte(`{"type":"additional_tools","role":"developer"}`), "tools", translatorcommon.JoinRawArray(converted),
		)
		return item
	}

	// Process system messages and convert them to input content format.
	systemsResult := rootResult.Get("system")
	if systemsResult.Exists() {
		message := []byte(`{"type":"message","role":"developer","content":[]}`)
		contentIndex := 0

		appendSystemText := func(text string) {
			if text == "" || util.IsClaudeCodeAttributionSystemText(text) {
				return
			}

			message, _ = sjson.SetBytes(message, fmt.Sprintf("content.%d.type", contentIndex), "input_text")
			message, _ = sjson.SetBytes(message, fmt.Sprintf("content.%d.text", contentIndex), text)
			contentIndex++
		}

		if systemsResult.Type == gjson.String {
			appendSystemText(systemsResult.String())
		} else if systemsResult.IsArray() {
			systemResults := systemsResult.Array()
			for i := range systemResults {
				systemResult := systemResults[i]
				if systemResult.Get("type").String() == "text" {
					appendSystemText(systemResult.Get("text").String())
				}
			}
		}

		if contentIndex > 0 {
			inputItems = append(inputItems, message)
		}
	}

	// Process messages and transform their contents to appropriate formats.
	messagesResult := rootResult.Get("messages")
	if messagesResult.IsArray() {
		messageResults := messagesResult.Array()
		var pendingToolUseIDs []string
		var pendingSystemReminders [][]byte
		var pendingCommentaryMirror string
		flushSystemReminders := func() {
			inputItems = append(inputItems, pendingSystemReminders...)
			pendingSystemReminders = nil
		}
		appendSystemItem := func(item []byte) {
			if len(pendingToolUseIDs) > 0 {
				pendingSystemReminders = append(pendingSystemReminders, item)
			} else {
				inputItems = append(inputItems, item)
			}
		}

		for i := range messageResults {
			messageResult := messageResults[i]
			messageRole := messageResult.Get("role").String()
			messageContentsResult := messageResult.Get("content")
			if messageRole != "assistant" ||
				(messageContentsResult.IsArray() && messageContentsResult.Get("#").Int() == 0) {
				pendingCommentaryMirror = ""
			}
			if messageRole == "system" {
				if reminderText, ok := translatorcommon.ClaudeMessageSystemReminderText(messageContentsResult); ok {
					message := []byte(
						`{"type":"message","role":"user","content":[{"type":"input_text","text":""}]}`,
					)
					message, _ = sjson.SetBytes(message, "content.0.text", reminderText)
					appendSystemItem(message)
				}
				additions, err := tools.systemChanges(messageContentsResult)
				if err != nil {
					return nil, err
				}
				if len(additions) > 0 {
					appendSystemItem(additionalToolsItem(additions))
				}
				continue
			}
			if messageRole == "user" && len(pendingToolUseIDs) > 0 {
				messageContentsResult = translatorcommon.AlignClaudeToolResults(
					messageContentsResult, pendingToolUseIDs,
				)
			}
			pendingToolUseIDs = nil

			newMessage := func() []byte {
				msg := []byte(`{"type":"message","role":"","content":[]}`)
				msg, _ = sjson.SetBytes(msg, "role", messageRole)
				return msg
			}

			turnSendable := 0
			message := newMessage()
			contentIndex := 0
			hasContent := false

			flushMessage := func() {
				if hasContent {
					inputItems = append(inputItems, message)
					message = newMessage()
					contentIndex = 0
					hasContent = false
				}
			}

			appendTextContent := func(text string) {
				flushSystemReminders()
				if strings.TrimSpace(text) != "" {
					turnSendable++
				}
				partType := "input_text"
				if messageRole == "assistant" {
					partType = "output_text"
				}
				message, _ = sjson.SetBytes(message, fmt.Sprintf("content.%d.type", contentIndex), partType)
				message, _ = sjson.SetBytes(message, fmt.Sprintf("content.%d.text", contentIndex), text)
				contentIndex++
				hasContent = true
			}

			appendImageContent := func(part []byte) {
				flushSystemReminders()
				turnSendable++
				message, _ = sjson.SetRawBytes(message, fmt.Sprintf("content.%d", contentIndex), part)
				contentIndex++
				hasContent = true
			}

			appendReasoningContent := func(part gjson.Result) {
				if messageRole != "assistant" {
					return
				}

				signatureValue := part.Get("signature")
				rawSignature := signatureValue.String()
				if sigcompat.IsCodexCommentaryMarker(rawSignature) {
					text := part.Get("thinking").Str
					parts, mirrored := commentary.Restore(rawSignature, text)
					if len(parts) != 0 {
						flushMessage()
						flushSystemReminders()
						item := []byte(`{"type":"message","role":"assistant","phase":"commentary","content":[]}`)
						for _, partText := range parts {
							part, _ := sjson.SetBytes([]byte(`{"type":"output_text"}`), "text", partText)
							item, _ = sjson.SetRawBytes(item, "content.-1", part)
						}
						inputItems = append(inputItems, item)
						if mirrored {
							pendingCommentaryMirror = text
						}
					}
					return
				}
				options := sigcompat.SignatureCompatibilityOptions{}
				if preserveCompatThinkingBlocks {
					options.PreserveUnknownNonEmpty = true
				}
				replaySignature, ok := "", false
				if signatureValue.Type == gjson.String {
					replaySignature, ok = sigcompat.CompatibleSignatureForProviderWithOptions(
						sigcompat.ProviderGPT,
						rawSignature,
						sigcompat.BlockKindClaudeThinking,
						options,
					)
				}
				if !ok && signatureValue.Type == gjson.String &&
					strings.Contains(strings.ToLower(thinking.ParseSuffix(modelName).ModelName), "grok") {
					if _, err := sigcompat.InspectGrokEncryptedContent(rawSignature); err == nil {
						replaySignature, ok = rawSignature, true
					}
				}
				if !ok && preserveCompatThinkingBlocks && strings.TrimSpace(rawSignature) == "" {
					replaySignature = rawSignature
					ok = true
				}
				if !ok {
					return
				}

				flushMessage()
				reasoningItem := []byte(`{"type":"reasoning","summary":[],"content":null}`)
				reasoningItem, _ = sjson.SetBytes(reasoningItem, "encrypted_content", replaySignature)
				inputItems = append(inputItems, reasoningItem)
			}

			if messageContentsResult.IsArray() {
				var discovered []gjson.Result
				flushDiscovered := func() {
					if len(discovered) > 0 {
						flushSystemReminders()
						inputItems = append(inputItems, additionalToolsItem(discovered))
						discovered = discovered[:0]
					}
				}
				for _, messageContentResult := range messageContentsResult.Array() {
					contentType := messageContentResult.Get("type").String()
					if pendingCommentaryMirror != "" {
						mirror := contentType == "text" &&
							messageContentResult.Get("text").Str == pendingCommentaryMirror
						pendingCommentaryMirror = ""
						if mirror {
							continue
						}
					}
					if contentType != "tool_result" {
						// Keep consecutive function results adjacent to their calls.
						flushDiscovered()
					}
					switch contentType {
					case "text":
						appendTextContent(messageContentResult.Get("text").String())
					case "thinking":
						appendReasoningContent(messageContentResult)
					case "image":
						if part, ok := claudeImageInputPart(messageContentResult.Get("source")); ok {
							appendImageContent(part)
						} else if messageRole == "user" {
							drops.Drop(contentType)
						}
					case "document", "container_upload":
						if text, ok := translatorcommon.ClaudeDocumentText(messageContentResult); ok {
							appendTextContent(text)
						} else if part := claudeDocumentInputPart(messageContentResult); part != nil {
							appendImageContent(part)
						} else if messageRole == "user" {
							drops.Drop(contentType)
						}
					case "tool_use":
						flushMessage()
						pendingToolUseIDs = append(pendingToolUseIDs, messageContentResult.Get("id").String())
						functionCallMessage := []byte(`{"type":"function_call"}`)
						functionCallMessage, _ = sjson.SetBytes(
							functionCallMessage, "call_id",
							shortenCodexCallIDIfNeeded(messageContentResult.Get("id").String()),
						)
						name := tools.historyCall(messageContentResult, messageRole)
						functionCallMessage, _ = sjson.SetBytes(functionCallMessage, "name", name)
						arguments := messageContentResult.Get("input").Raw
						if arguments == "" {
							arguments = `{}`
						}
						functionCallMessage, _ = sjson.SetBytes(functionCallMessage, "arguments", arguments)
						inputItems = append(inputItems, functionCallMessage)
					case "tool_result":
						flushMessage()
						discovered = tools.discover(discovered, messageContentResult)
						inputItems = append(inputItems, tools.functionOutput(messageContentResult))
						turnSendable++
					case "tool_reference", "tool_search_tool_result":
						if additions := tools.discover(nil, messageContentResult); len(additions) > 0 {
							flushMessage()
							flushSystemReminders()
							inputItems = append(inputItems, additionalToolsItem(additions))
							turnSendable++
						}
					}
				}
				flushMessage()
				flushDiscovered()
			} else {
				if messageContentsResult.Type == gjson.String &&
					(pendingCommentaryMirror == "" || messageContentsResult.Str != pendingCommentaryMirror) {
					appendTextContent(messageContentsResult.Str)
					flushMessage()
				}
				pendingCommentaryMirror = ""
			}
			flushSystemReminders()
			if messageRole == "user" {
				drops.EndTurn(turnSendable)
			}
		}
		flushSystemReminders()
	}

	// Convert tools declarations to the expected format for the Codex API.
	outputTools := make([][]byte, 0, len(toolResults))
	hasWebSearchTool := false
	webSearchToolNames := make(map[string]struct{})
	if hasTools {
		for i := range toolResults {
			toolResult := toolResults[i]
			if !isTopLevelClaudeTool(toolResult) &&
				!(tools.legacy[toolResult.Get("name").Str] && additionalClaudeFunction(toolResult)) {
				continue
			}
			if isClaudeWebSearch(toolResult) {
				hasWebSearchTool = true
				if name := toolResult.Get("name").String(); name != "" {
					webSearchToolNames[name] = struct{}{}
				}
				tool := []byte(`{"type":"web_search"}`)
				if domains := toolResult.Get("allowed_domains"); domains.IsArray() {
					tool, _ = sjson.SetRawBytes(tool, "filters.allowed_domains", []byte(domains.Raw))
				}
				if location := toolResult.Get("user_location"); location.IsObject() {
					tool, _ = sjson.SetRawBytes(tool, "user_location", []byte(location.Raw))
				}
				outputTools = append(outputTools, tool)
				continue
			}
			name := tools.wireName(toolResult.Get("name").String())
			outputTools = append(outputTools, convertClaudeFunctionToolToCodex(toolResult, name))
		}
		if tools.forcedDeclaration.Exists() {
			name := tools.wireName(tools.forced)
			outputTools = append(outputTools, convertClaudeFunctionToolToCodex(tools.forcedDeclaration, name))
		}
	}

	// Default to parallel tool calls unless tool_choice explicitly disables them.
	parallelToolCalls := true
	if disableParallelToolUse :=
		rootResult.Get("tool_choice.disable_parallel_tool_use"); disableParallelToolUse.Exists() {
		parallelToolCalls = !disableParallelToolUse.Bool()
	}

	// Convert thinking.budget_tokens to reasoning.effort.
	reasoningEffort := "medium"
	if thinkingConfig := rootResult.Get("thinking"); thinkingConfig.Exists() && thinkingConfig.IsObject() {
		switch thinkingConfig.Get("type").String() {
		case "enabled":
			if budgetTokens := thinkingConfig.Get("budget_tokens"); budgetTokens.Exists() {
				budget := int(budgetTokens.Int())
				if effort, ok := thinking.ConvertBudgetToLevel(budget); ok && effort != "" {
					reasoningEffort = effort
				}
			}
		case "adaptive", "auto":
			// Adaptive thinking can carry an explicit effort in output_config.effort (Claude 4.6).
			// Pass through directly; ApplyThinking handles clamping to target model's levels.
			effort := ""
			if v := rootResult.Get("output_config.effort"); v.Exists() && v.Type == gjson.String {
				effort = strings.ToLower(strings.TrimSpace(v.String()))
			}
			if effort != "" {
				reasoningEffort = effort
			} else {
				reasoningEffort = string(thinking.LevelXHigh)
			}
		case "disabled":
			if effort, ok := thinking.ConvertBudgetToLevel(0); ok && effort != "" {
				reasoningEffort = effort
			}
		}
	}

	serviceTier := normalizeCodexServiceTier(rootResult.Get("service_tier"))
	if speed := rootResult.Get("speed"); speed.Type == gjson.String && speed.String() == "fast" {
		serviceTier = "priority"
	}
	textFormat := mapClaudeOutputFormatToCodex(rootResult.Get("output_config.format"))
	limit := rootResult.Get("max_tokens")
	if !limit.Exists() {
		limit = rootResult.Get("max_output_tokens")
	}
	maxOutputTokens := translatorcommon.CodexOutputTokenLimit(limit)

	capacity := len(modelName) + len(reasoningEffort) + len(serviceTier) + len(textFormat) + len(maxOutputTokens) + 240
	for i := 0; i < len(inputItems); i++ {
		capacity += len(inputItems[i]) + 1
	}
	for i := 0; i < len(outputTools); i++ {
		capacity += len(outputTools[i]) + 1
	}
	output := make([]byte, 0, capacity)
	output = append(output, `{"model":`...)
	output = appendJSONString(output, modelName)
	output = append(output, `,"instructions":"","input":[`...)
	for i := 0; i < len(inputItems); i++ {
		if i > 0 {
			output = append(output, ',')
		}
		output = append(output, inputItems[i]...)
	}
	output = append(output, ']')
	if hasTools || hasAdditionalTools {
		output = append(output, `,"tools":[`...)
		for i := 0; i < len(outputTools); i++ {
			if i > 0 {
				output = append(output, ',')
			}
			output = append(output, outputTools[i]...)
		}
		output = append(output, `],"tool_choice":`...)
		choice := rootResult.Get("tool_choice")
		choiceType := choice.Get("type").String()
		if choice.Type == gjson.String {
			choiceType = choice.String()
		}
		switch choiceType {
		case "any":
			output = append(output, `"required"`...)
		case "none":
			output = append(output, `"none"`...)
		case "tool":
			name := choice.Get("name").String()
			if _, ok := webSearchToolNames[name]; ok {
				output = append(output, `{"type":"web_search"}`...)
			} else if name != "" {
				output = append(output, `{"type":"function","name":`...)
				output = appendJSONString(output, tools.wireName(name))
				output = append(output, '}')
			} else {
				output = append(output, `"auto"`...)
			}
		default:
			output = append(output, `"auto"`...)
		}
	}
	output = append(output, `,"parallel_tool_calls":`...)
	output = strconv.AppendBool(output, parallelToolCalls)
	output = append(output, `,"reasoning":{"effort":`...)
	output = appendJSONString(output, reasoningEffort)
	output = append(output, '}')
	if len(textFormat) > 0 {
		output = append(output, `,"text":{"format":`...)
		output = append(output, textFormat...)
		output = append(output, '}')
	}
	if serviceTier != "" {
		output = append(output, `,"service_tier":`...)
		output = appendJSONString(output, serviceTier)
	}
	if maxOutputTokens != "" {
		output = append(output, `,"max_output_tokens":`...)
		output = append(output, maxOutputTokens...)
	}
	output = append(output, `,"stream":true,"store":false,"include":["reasoning.encrypted_content"`...)
	if hasWebSearchTool {
		output = append(output, `,"web_search_call.action.sources"`...)
	}
	output = append(output, ']', '}')
	return output, drops.Err()
}

func mapClaudeOutputFormatToCodex(format gjson.Result) []byte {
	if !format.IsObject() || format.Get("type").String() != "json_schema" {
		return nil
	}
	schema := format.Get("schema")
	if !schema.IsObject() {
		return nil
	}

	normalizedSchema := util.NormalizeClaudeSchemaDialect([]byte(schema.Raw))
	name := strings.TrimSpace(format.Get("name").String())
	if name == "" {
		name = "cli_proxy_structured_output"
	}
	strict := true
	if value := format.Get("strict"); value.Exists() && value.Type == gjson.False {
		strict = false
	}
	if strict && util.ClaudeSchemaMissesRequired(normalizedSchema) {
		strict = false
	}

	translated := []byte(`{"type":"json_schema","name":"","strict":true,"schema":{}}`)
	translated, _ = sjson.SetBytes(translated, "name", name)
	translated, _ = sjson.SetBytes(translated, "strict", strict)
	translated, _ = sjson.SetRawBytes(translated, "schema", normalizedSchema)
	return translated
}

func normalizeCodexServiceTier(result gjson.Result) string {
	if !result.Exists() || result.Type != gjson.String {
		return ""
	}

	switch strings.ToLower(strings.TrimSpace(result.String())) {
	case "fast", "priority":
		return "priority"
	default:
		return ""
	}
}

func appendJSONString(dst []byte, value string) []byte {
	encoded, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return append(dst, encoded...)
}

func shortenCodexCallIDIfNeeded(id string) string {
	const limit = 64
	if len(id) <= limit {
		return id
	}

	sum := sha256.Sum256([]byte(id))
	suffix := "_" + hex.EncodeToString(sum[:8])
	prefixLen := limit - len(suffix)
	if prefixLen <= 0 {
		return suffix[len(suffix)-limit:]
	}
	return id[:prefixLen] + suffix
}

// shortenNameIfNeeded applies a simple shortening rule for a single name.
func shortenNameIfNeeded(name string) string {
	const limit = 64
	if len(name) <= limit {
		return name
	}
	if strings.HasPrefix(name, "mcp__") {
		idx := strings.LastIndex(name, "__")
		if idx > 0 {
			candidate := "mcp__" + name[idx+2:]
			if len(candidate) > limit {
				return candidate[:limit]
			}
			return candidate
		}
	}
	return name[:limit]
}

type codexClaudeTools struct {
	definitions       map[string]gjson.Result
	exposed           map[string]gjson.Result
	aliases           map[string]string
	used              map[string]struct{}
	legacy            map[string]bool
	forced            string
	forcedDeclaration gjson.Result
}

func newCodexClaudeTools(root gjson.Result) codexClaudeTools {
	tools := codexClaudeTools{
		definitions: make(map[string]gjson.Result),
		exposed:     make(map[string]gjson.Result),
		aliases:     make(map[string]string),
		used:        make(map[string]struct{}),
		legacy:      make(map[string]bool),
	}
	if root.Get("tool_choice.type").String() == "tool" {
		tools.forced = root.Get("tool_choice.name").String()
	}
	if declarations := root.Get("tools"); declarations.IsArray() {
		for _, tool := range declarations.Array() {
			if name := tool.Get("name").String(); name != "" {
				if _, exists := tools.definitions[name]; !exists || !isClaudeCatalogSearch(tool) {
					tools.definitions[name] = tool
				}
				if isTopLevelClaudeTool(tool) {
					tools.expose(name, tool)
				}
			}
		}
	}
	// Allocate the regular declarations first, so a forced deferred tool cannot rename them.
	if tool := tools.definitions[tools.forced]; tool.Exists() &&
		!isTopLevelClaudeTool(tool) && !isClaudeCatalogSearch(tool) {
		tools.forcedDeclaration = tool
		tools.expose(tools.forced, tool)
	}
	return tools
}

func isClaudeWebSearch(tool gjson.Result) bool {
	typ := tool.Get("type").String()
	return typ == "web_search_20250305" || typ == "web_search_20260209"
}

func isClaudeCatalogSearch(tool gjson.Result) bool {
	return strings.HasPrefix(tool.Get("type").String(), "tool_search_tool_")
}

func isTopLevelClaudeTool(tool gjson.Result) bool {
	return !isClaudeCatalogSearch(tool) && (isClaudeWebSearch(tool) || tool.Get("defer_loading").Type != gjson.True)
}

func (tools *codexClaudeTools) wireName(name string) string {
	if name == "" {
		return ""
	}
	if alias, ok := tools.aliases[name]; ok {
		return alias
	}
	base := shortenNameIfNeeded(name)
	alias := base
	for i := 1; ; i++ {
		if _, exists := tools.used[alias]; !exists {
			tools.aliases[name] = alias
			tools.used[alias] = struct{}{}
			return alias
		}
		suffix := "_" + strconv.Itoa(i)
		alias = base[:min(len(base), 64-len(suffix))] + suffix
	}
}

func (tools *codexClaudeTools) expose(name string, tool gjson.Result) {
	tools.exposed[name] = tool
	tools.wireName(name)
}

func (tools *codexClaudeTools) historyCall(part gjson.Result, role string) string {
	name := part.Get("name").String()
	if role == "assistant" && part.Get("id").Str != "" && !tools.exposed[name].Exists() {
		// Legacy replay can include a previously used declaration without its discovery block.
		if _, removed := tools.legacy[name]; !removed {
			if def := tools.definitions[name]; additionalClaudeFunction(def) {
				tools.legacy[name] = true
				tools.expose(name, def)
			}
		}
	}
	return tools.wireName(name)
}

func additionalClaudeFunction(tool gjson.Result) bool {
	if tool.Get("name").Str == "" || isClaudeWebSearch(tool) || isClaudeCatalogSearch(tool) {
		return false
	}
	switch tool.Get("type").String() {
	case "", "custom", "function":
		return true
	default:
		return tool.Get("input_schema").IsObject()
	}
}

func claudeToolReference(part gjson.Result) (name, field string) {
	if name := part.Get("tool_name").Str; name != "" {
		return name, "tool_name"
	}
	return part.Get("name").Str, "name"
}

func (tools *codexClaudeTools) systemChanges(content gjson.Result) ([]gjson.Result, error) {
	if !content.IsArray() {
		return nil, nil
	}
	var additions []gjson.Result
	var positions map[string]int
	for _, block := range content.Array() {
		spec := block.Get("tool")
		kind := spec.Get("type").String()
		name := spec.Get("name").Str
		if name == "" {
			name = spec.Get("tool_name").Str
		}
		switch block.Get("type").String() {
		case "tool_removal":
			if kind == "tool_reference" {
				if _, visible := tools.exposed[name]; visible {
					return nil, &translatorcommon.UnsupportedPartError{Type: "tool_removal"}
				}
				if tools.definitions[name].Exists() {
					tools.legacy[name] = false
				}
			}
		case "tool_addition":
			var definition gjson.Result
			switch kind {
			case "tool_reference":
				definition = tools.reveal(name)
			case "tool_definition", "":
				if def := spec.Get("definition"); additionalClaudeFunction(def) {
					name := def.Get("name").Str
					tools.definitions[name] = def
					tools.expose(name, def)
					definition = def
				}
			}
			if name := definition.Get("name").Str; name != "" {
				if positions == nil {
					positions = make(map[string]int)
				}
				if index, found := positions[name]; found {
					additions[index] = definition
				} else {
					positions[name] = len(additions)
					additions = append(additions, definition)
				}
			}
		}
	}
	return additions, nil
}

func (tools *codexClaudeTools) discover(additions []gjson.Result, block gjson.Result) []gjson.Result {
	content := block.Get("content")
	switch block.Get("type").String() {
	case "tool_reference":
		name, _ := claudeToolReference(block)
		if def := tools.reveal(name); def.Exists() {
			additions = append(additions, def)
		}
		return additions
	case "tool_result":
		if block.Get("is_error").Bool() {
			return additions
		}
	case "tool_search_tool_result":
		if content.Get("type").String() != "tool_search_tool_search_result" {
			return additions
		}
		content = content.Get("tool_references")
	default:
		return additions
	}
	if content.IsArray() {
		for _, part := range content.Array() {
			if part.Get("type").String() == "tool_reference" {
				name, _ := claudeToolReference(part)
				if def := tools.reveal(name); def.Exists() {
					additions = append(additions, def)
				}
			}
		}
	}
	return additions
}

func (tools *codexClaudeTools) reveal(name string) gjson.Result {
	if _, visible := tools.exposed[name]; !visible {
		if def := tools.definitions[name]; additionalClaudeFunction(def) {
			tools.expose(name, def)
			return def
		}
	}
	return gjson.Result{}
}

func convertClaudeFunctionToolToCodex(declaration gjson.Result, name string) []byte {
	tool := []byte(declaration.Raw)
	if declaration.Get("type").Str != "function" {
		tool, _ = sjson.SetBytes(tool, "type", "function")
	}
	if original := declaration.Get("name"); original.Exists() &&
		(original.Type != gjson.String || original.Str != name) {
		tool, _ = sjson.SetBytes(tool, "name", name)
	}
	tool, _ = sjson.SetRawBytes(
		tool, "parameters", []byte(normalizeToolParameters(declaration.Get("input_schema").Raw)),
	)
	for _, path := range []string{"input_schema", "parameters.$schema", "cache_control", "defer_loading"} {
		if gjson.GetBytes(tool, path).Exists() {
			tool, _ = sjson.DeleteBytes(tool, path)
		}
	}
	if gjson.GetBytes(tool, "strict").Type != gjson.False {
		tool, _ = sjson.SetBytes(tool, "strict", false)
	}
	return tool
}

func (tools *codexClaudeTools) functionOutput(result gjson.Result) []byte {
	out, _ := sjson.SetBytes(
		[]byte(`{"type":"function_call_output"}`), "call_id",
		shortenCodexCallIDIfNeeded(result.Get("tool_use_id").String()),
	)
	content := result.Get("content")
	textOutput := content.String()
	if content.IsArray() {
		items := content.Array()
		var parts [][]byte
		var rich, rewroteReference bool
		for i, item := range items {
			var part []byte
			kind := item.Get("type").String()
			switch kind {
			case "image":
				part, _ = claudeImageInputPart(item.Get("source"))
			case "document", "container_upload":
				if text, ok := translatorcommon.ClaudeDocumentText(item); ok {
					part, _ = sjson.SetBytes([]byte(`{"type":"input_text"}`), "text", text)
				} else {
					part = claudeDocumentInputPart(item)
				}
			case "text":
				part, _ = sjson.SetBytes([]byte(`{"type":"input_text"}`), "text", item.Get("text").String())
			case "tool_reference":
				name, field := claudeToolReference(item)
				ref := item.Raw
				if short := tools.aliases[name]; short != "" && short != name && tools.exposed[name].Exists() {
					ref, _ = sjson.Set(ref, field, short)
					items[i].Raw = ref
					rewroteReference = true
				}
				part, _ = sjson.SetBytes([]byte(`{"type":"input_text"}`), "text", ref)
			}
			if len(part) > 0 {
				parts = append(parts, part)
				rich = rich || kind != "tool_reference"
			}
		}
		if rich {
			out, _ = sjson.SetRawBytes(out, "output", translatorcommon.JoinRawArray(parts))
			return out
		}
		if rewroteReference {
			rawParts := make([][]byte, len(items))
			for i, item := range items {
				rawParts[i] = []byte(item.Raw)
			}
			textOutput = string(translatorcommon.JoinRawArray(rawParts))
		}
	}
	out, _ = sjson.SetBytes(out, "output", textOutput)
	return out
}

// normalizeToolParameters 保留 Schema 类型和字面值，移除不支持的方言元数据与正则转义
func normalizeToolParameters(raw string) string {
	raw = strings.TrimSpace(raw)
	if !gjson.Valid(raw) || !gjson.Parse(raw).IsObject() {
		return `{"type":"object","properties":{}}`
	}
	normalized := util.NormalizeClaudeSchemaDialect([]byte(raw))
	schema := gjson.ParseBytes(normalized)
	schemaType := schema.Get("type")
	isObject := schemaType.String() == "object"
	if !schemaType.Exists() || schemaType.Type == gjson.Null || schemaType.String() == "" {
		normalized, _ = sjson.SetBytes(normalized, "type", "object")
		isObject = true
	} else if schemaType.IsArray() {
		for _, item := range schemaType.Array() {
			if item.String() == "object" {
				isObject = true
				break
			}
		}
	}
	if properties := schema.Get("properties"); isObject &&
		(!properties.Exists() || properties.Type == gjson.Null) {
		normalized, _ = sjson.SetRawBytes(normalized, "properties", []byte(`{}`))
	}
	return string(normalized)
}

func claudeDocumentInputPart(document gjson.Result) []byte {
	source := document.Get("source")
	mimeType := strings.TrimSpace(source.Get("media_type").String())
	data := source.Get("data").String()
	if data == "" {
		data = source.Get("base64").String()
	}
	if source.Get("type").String() != "base64" || !strings.EqualFold(mimeType, "application/pdf") || data == "" {
		return nil
	}
	name := document.Get("filename").String()
	if name == "" {
		name = "document.pdf"
	}
	part, _ := sjson.SetBytes([]byte(`{"type":"input_file"}`), "filename", name)
	part, _ = sjson.SetBytes(part, "file_data", "data:"+mimeType+";base64,"+data)
	return part
}

func claudeImageInputPart(source gjson.Result) ([]byte, bool) {
	if !source.IsObject() {
		return nil, false
	}
	part := []byte(`{"type":"input_image"}`)
	data := source.Get("data")
	if data.Type != gjson.String || data.String() == "" {
		data = source.Get("base64")
	}
	switch {
	case data.Type == gjson.String && strings.TrimSpace(data.String()) != "":
		mediaType := source.Get("media_type").String()
		if mediaType == "" {
			mediaType = source.Get("mime_type").String()
		}
		if mediaType == "" {
			mediaType = "application/octet-stream"
		}
		part, _ = sjson.SetBytes(part, "image_url", fmt.Sprintf("data:%s;base64,%s", mediaType, data.String()))
	case source.Get("type").String() == "url":
		imageURL := source.Get("url")
		if imageURL.Type != gjson.String {
			return nil, false
		}
		value := strings.TrimSpace(imageURL.String())
		parsed, err := url.Parse(value)
		if err != nil || parsed.Hostname() == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
			return nil, false
		}
		part, _ = sjson.SetBytes(part, "image_url", value)
	case source.Get("type").String() == "file":
		fileID := source.Get("file_id")
		if fileID.Type != gjson.String || strings.TrimSpace(fileID.String()) == "" {
			return nil, false
		}
		part, _ = sjson.SetBytes(part, "file_id", fileID.String())
	default:
		return nil, false
	}
	return part, true
}
