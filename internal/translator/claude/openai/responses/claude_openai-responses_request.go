package responses

import (
	"context"
	"fmt"
	"strings"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/signature"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/thinking"
	translatorcommon "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/common"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// convertOpenAIResponsesRequestToClaudeDefault transforms an OpenAI Responses API request
// into a Claude Messages API request using only gjson/sjson for JSON handling.
// It supports:
// - instructions and leading system/developer inputs -> top-level system blocks
// - input[].type==message with input_text/output_text -> user/assistant messages
// - function_call -> assistant tool_use
// - function_call_output -> user tool_result
// - tools[].parameters -> tools[].input_schema
// - max_output_tokens -> max_tokens
// - stream passthrough via parameter
func convertOpenAIResponsesRequestToClaudeDefault(modelName string, inputRawJSON []byte, stream bool) []byte {
	return convertOpenAIResponsesRequestToClaude(modelName, inputRawJSON, stream, false)
}

// convertOpenAIResponsesRequestToClaudeWithCompat preserves reasoning items
// with empty or provider-specific encrypted content for compatibility endpoints.
func convertOpenAIResponsesRequestToClaudeWithCompat(
	modelName string,
	inputRawJSON []byte,
	stream bool,
) []byte {
	return convertOpenAIResponsesRequestToClaude(modelName, inputRawJSON, stream, true)
}

func convertOpenAIResponsesRequestToClaude(
	modelName string,
	inputRawJSON []byte,
	stream bool,
	preserveThinkingBlocks bool,
) []byte {
	body, err := convertOpenAIResponsesRequestToClaudeChecked(
		context.Background(), modelName,
		inputRawJSON,
		stream,
		preserveThinkingBlocks,
	)
	if err != nil {
		return nil
	}
	return body
}

// ConvertOpenAIResponsesRequestToClaudeWithCompatReturningError reports unsupported user attachments.
func ConvertOpenAIResponsesRequestToClaudeWithCompatReturningError(
	modelName string,
	inputRawJSON []byte,
	stream bool,
) ([]byte, error) {
	return convertOpenAIResponsesRequestToClaudeChecked(context.Background(), modelName, inputRawJSON, stream, true)
}

func convertOpenAIResponsesRequestToClaudeChecked(
	ctx context.Context,
	modelName string,
	inputRawJSON []byte,
	stream bool,
	preserveThinkingBlocks bool,
) ([]byte, error) {
	var drops translatorcommon.UserTurnDrops
	unmappedItemTypes := make(map[string]int)
	droppedPartTypes := make(map[string]int)
	rawJSON := normalizeCodexAgentMessages(inputRawJSON)
	root := gjson.ParseBytes(rawJSON)

	// Base Claude message payload with a deterministic request identity.
	out := []byte(`{"model":"","max_tokens":32000,"messages":[],"metadata":{}}`)
	out, _ = sjson.SetBytes(out, "metadata.user_id", deriveClaudeResponsesUserID(root, modelName))
	out, _ = sjson.SetBytes(out, "max_tokens", translatorcommon.ClaudeDefaultMaxTokens(modelName, nil))
	toolIdentity, functionNameMap, searchName, anchorName, searchHistory := prepareClaudeResponsesTools(
		ctx, rawJSON, root,
	)
	mapFunctionName := func(name string) string {
		if mapped := functionNameMap[name]; mapped != "" {
			return mapped
		}
		return util.SanitizeClaudeFunctionName(name)
	}

	// Convert OpenAI Responses reasoning.effort to Claude thinking config.
	if v := root.Get("reasoning.effort"); v.Exists() {
		effort := strings.ToLower(strings.TrimSpace(v.String()))
		if effort != "" {
			mi := registry.LookupModelInfo(modelName, "claude")

			// Claude 4.6 supports adaptive thinking with output_config.effort.
			// MapToClaudeEffort normalizes levels (e.g. minimal→low, xhigh→high) to avoid
			// validation errors since validate treats same-provider unsupported levels as errors.
			if mi != nil && mi.Thinking != nil && len(mi.Thinking.Levels) > 0 {
				switch effort {
				case "none":
					disableType := mi.Thinking.DisableType
					if disableType == "" {
						disableType = "disabled"
					}
					out, _ = sjson.SetBytes(out, "thinking.type", disableType)
					out, _ = sjson.DeleteBytes(out, "thinking.budget_tokens")
					out, _ = sjson.DeleteBytes(out, "output_config.effort")
				case "auto":
					out, _ = sjson.SetBytes(out, "thinking.type", "adaptive")
					out, _ = sjson.DeleteBytes(out, "thinking.budget_tokens")
					out, _ = sjson.DeleteBytes(out, "output_config.effort")
				default:
					supportsMax := thinking.HasLevel(mi.Thinking.Levels, string(thinking.LevelMax))
					if mapped, ok := thinking.MapToClaudeEffort(effort, supportsMax); ok {
						effort = mapped
					}
					out, _ = sjson.SetBytes(out, "thinking.type", "adaptive")
					out, _ = sjson.DeleteBytes(out, "thinking.budget_tokens")
					out, _ = sjson.SetBytes(out, "output_config.effort", effort)
				}
			} else {
				out = translatorcommon.SetClaudeLegacyThinking(out, effort)
			}
		}
	}

	reservedToolCallIDs := make(map[string]struct{})
	toolCallCounter := 0
	genToolCallID := func() string {
		for {
			toolCallCounter++
			callID := fmt.Sprintf("toolu_responses_%016d", toolCallCounter)
			if _, reserved := reservedToolCallIDs[callID]; !reserved {
				reservedToolCallIDs[callID] = struct{}{}
				return callID
			}
		}
	}

	// Model
	out, _ = sjson.SetBytes(out, "model", modelName)

	// Max tokens
	if mot := root.Get("max_output_tokens"); mot.Exists() && mot.Type != gjson.Null {
		maxTokens := mot.Int()
		if info := registry.LookupModelInfo(
			modelName, "claude",
		); info != nil && info.MaxCompletionTokens > 0 && maxTokens > int64(info.MaxCompletionTokens) {
			maxTokens = int64(info.MaxCompletionTokens)
		}
		out, _ = sjson.SetBytes(out, "max_tokens", maxTokens)
	}

	// Stream
	out, _ = sjson.SetBytes(out, "stream", stream)

	if serviceTier := root.Get("service_tier"); serviceTier.Type == gjson.String &&
		serviceTier.String() == "priority" {
		out, _ = sjson.SetBytes(out, "speed", "fast")
	}

	toolChoice := root.Get("tool_choice")
	allowedChoice := toolChoice.Get("type").String() == "allowed_tools"
	allowedMode := ""
	allowedNames := make(map[string]bool)
	allowedTypes := make(map[string]bool)
	if allowedChoice {
		choice := toolChoice
		if nested := choice.Get("allowed_tools"); nested.IsObject() {
			choice = nested
		}
		allowedMode = strings.TrimSpace(choice.Get("mode").String())
		switch allowedMode {
		case "auto", "required", "any", "none":
			if choice.Get("tools").IsArray() {
				for _, spec := range choice.Get("tools").Array() {
					kind := spec.Get("type").String()
					switch kind {
					case "function", "custom":
						name, namespace := responsesChoiceName(spec)
						declaration, err := toolIdentity.ResolveDeclaration(name, namespace)
						if err == nil && string(declaration.Kind) == kind {
							allowedNames[declaration.QualifiedName] = true
						}
					case "web_search", "tool_search":
						allowedTypes[kind] = true
					}
				}
			}
		default:
			allowedMode = "none"
		}
	}
	searchAllowed := searchName != "" && (!allowedChoice || allowedTypes["tool_search"])

	conversation, midSession := ctx.Value(midConversationKey{}).(*midConversation)
	inlineTools := midSession && conversation.inline && strings.Contains(root.Raw, `"additional_tools"`)
	if midSession {
		conversation.custom = nil
	}
	systemTurns := make(map[int][][]byte)
	systemBlocks := make([][]byte, 0, 4)
	appendSystemText := func(text string, cacheSource gjson.Result) {
		if text == "" {
			return
		}
		block := []byte(`{"type":"text","text":""}`)
		block, _ = sjson.SetBytes(block, "text", text)
		if cacheSource.Exists() {
			block = translatorcommon.AttachCacheControl(block, cacheSource)
		}
		systemBlocks = append(systemBlocks, block)
	}
	if instructions := root.Get("instructions"); instructions.Type == gjson.String {
		appendSystemText(instructions.String(), gjson.Result{})
	}
	if input := root.Get("input"); input.IsArray() {
		started := false
		input.ForEach(
			func(_, item gjson.Result) bool {
				if !isResponsesSystemLevelRole(item.Get("role").String()) {
					if item.Get("type").Str != "additional_tools" {
						started = true
					}
					return true
				}
				startIndex := len(systemBlocks)
				content := item.Get("content")
				if content.Type == gjson.String {
					appendSystemText(content.String(), gjson.Result{})
				} else if content.IsArray() {
					content.ForEach(
						func(_, part gjson.Result) bool {
							switch part.Get("type").String() {
							case "input_text", "output_text", "text":
								appendSystemText(part.Get("text").String(), part)
							default:
								if block := responsesSystemUnsupportedBlock(part); len(block) > 0 {
									systemBlocks = append(systemBlocks, block)
								}
							}
							return true
						},
					)
				}
				if item.Get("cache_control").Exists() && len(systemBlocks) > startIndex {
					lastIndex := len(systemBlocks) - 1
					if !gjson.GetBytes(systemBlocks[lastIndex], "cache_control").Exists() {
						systemBlocks[lastIndex] = translatorcommon.AttachCacheControl(
							systemBlocks[lastIndex],
							item,
						)
					}
				}
				if started && midSession && len(systemBlocks) > startIndex {
					systemTurns[item.Index] = systemBlocks[startIndex:]
					systemBlocks = systemBlocks[:startIndex:startIndex]
				}
				return true
			},
		)
	}

	formatResult := root.Get("text.format")
	if !formatResult.Exists() {
		formatResult = root.Get("response_format")
	}
	out, formatInstruction, err := translatorcommon.TranslateClaudeOutputFormat(ctx, out, formatResult)
	if err != nil {
		return nil, err
	}
	appendSystemText(formatInstruction, gjson.Result{})

	// input array processing
	var pendingRole string
	var pendingParts [][]byte
	var pendingToolUseParts [][]byte
	var pendingToolCallIDs []string
	pendingToolUses := make(map[string]string)
	answeredToolCalls := make(map[string]struct{})
	appendMessage := func(message []byte) {
		out, _ = sjson.SetRawBytes(out, "messages.-1", message)
	}
	var queued [][][]byte
	inline := make(map[string]bool)
	promoted := make(map[string][]byte)
	flushPendingMessage := func() {
		if pendingRole == "" {
			return
		}

		parts := pendingParts
		if pendingRole == "assistant" && len(pendingToolUseParts) > 0 {
			combined := make([][]byte, 0, len(pendingParts)+len(pendingToolUseParts))
			combined = append(combined, pendingParts...)
			if separator := claudeThinkingSeparatorForToolUse(pendingParts); len(separator) > 0 {
				combined = append(combined, separator)
			}
			combined = append(combined, pendingToolUseParts...)
			parts = combined
		}
		if pendingRole == "user" {
			var results, content [][]byte
			for _, part := range parts {
				if gjson.GetBytes(part, "type").String() == "tool_result" {
					results = append(results, part)
				} else {
					content = append(content, part)
				}
			}
			for _, rawID := range pendingToolCallIDs {
				if _, answered := answeredToolCalls[rawID]; answered {
					continue
				}
				result := []byte((`{"type":"tool_result","tool_use_id":"","content":"Tool call was ` +
					`interrupted before a result was returned.","is_error":true}`))
				result, _ = sjson.SetBytes(result, "tool_use_id", pendingToolUses[rawID])
				results = append(results, result)
			}
			parts = append(results, content...)
			pendingToolCallIDs = nil
			clear(pendingToolUses)
			clear(answeredToolCalls)
		}
		if len(parts) > 0 {
			message := []byte(`{"role":"","content":[]}`)
			message, _ = sjson.SetBytes(message, "role", pendingRole)
			if len(parts) == 1 {
				part := gjson.ParseBytes(parts[0])
				if part.Get("type").String() == "text" && !part.Get("cache_control").Exists() &&
					!part.Get("citations").Exists() {
					message, _ = sjson.SetBytes(message, "content", part.Get("text").String())
				} else {
					message, _ = sjson.SetRawBytes(message, "content", translatorcommon.JoinRawArray(parts))
				}
			} else {
				message, _ = sjson.SetRawBytes(message, "content", translatorcommon.JoinRawArray(parts))
			}
			appendMessage(message)
			if pendingRole == "user" {
				for _, blocks := range queued {
					if len(blocks) > 0 {
						turn, _ := sjson.SetRawBytes(
							[]byte(`{"role":"system"}`), "content", translatorcommon.JoinRawArray(blocks),
						)
						appendMessage(turn)
					}
				}
				queued = nil
			}
		}

		pendingRole = ""
		pendingParts = nil
		pendingToolUseParts = nil
	}
	appendParts := func(role string, parts ...[]byte) {
		if role == "" || len(parts) == 0 {
			return
		}
		if pendingRole != "" && pendingRole != role {
			flushPendingMessage()
		}
		pendingRole = role
		pendingParts = append(pendingParts, parts...)
	}
	appendToolUse := func(toolUse []byte) {
		if len(toolUse) == 0 {
			return
		}
		if pendingRole != "" && pendingRole != "assistant" {
			flushPendingMessage()
		}
		pendingRole = "assistant"
		pendingToolUseParts = append(pendingToolUseParts, toolUse)
	}
	appendReasoning := func(reasoningPart []byte) {
		if len(reasoningPart) == 0 {
			return
		}
		if pendingRole != "" && pendingRole != "assistant" {
			flushPendingMessage()
		}
		pendingRole = "assistant"

		// A later reasoning item must remain separated from preceding tool calls,
		// while adjacent reasoning items collapse to the latest signed block.
		if len(pendingToolUseParts) > 0 {
			pendingParts = append(pendingParts, pendingToolUseParts...)
			pendingToolUseParts = nil
		}
		if gjson.GetBytes(reasoningPart, "type").String() == "thinking" && len(pendingParts) > 0 {
			lastIndex := len(pendingParts) - 1
			if gjson.GetBytes(pendingParts[lastIndex], "type").String() == "thinking" {
				pendingParts[lastIndex] = reasoningPart
				return
			}
		}
		pendingParts = append(pendingParts, reasoningPart)
	}

	if input := root.Get("input"); input.Type == gjson.String {
		contentPart := []byte(`{"type":"text","text":""}`)
		contentPart, _ = sjson.SetBytes(contentPart, "text", input.String())
		appendParts("user", contentPart)
	} else if input.IsArray() {
		inputItems := translatorcommon.NormalizeResponsesToolCallOutputs(input.Array())
		lastUserTurn := reconcileResponsesWebSearchHistory(inputItems)
		toolCallIDs := make(map[string]string)
		usedToolCallIDs := make(map[string]struct{})
		toolCallID := func(item gjson.Result) (string, bool) {
			switch item.Get("type").String() {
			case "function_call", "custom_tool_call":
				return translatorcommon.ExtractResponsesCallID(item), true
			case "tool_search_call":
				id := nativeSearchCallID(item)
				return id, searchName != "" &&
					searchHistory.calls[id] && translatorcommon.IsResponsesClientToolSearchHistory(item)
			default:
				return "", false
			}
		}
		for _, item := range inputItems {
			if rawID, ok := toolCallID(item); ok {
				reservedToolCallIDs[util.SanitizeClaudeToolID(rawID)] = struct{}{}
			}
		}
		for _, item := range inputItems {
			rawID, ok := toolCallID(item)
			if !ok {
				continue
			}
			if _, exists := toolCallIDs[rawID]; exists {
				continue
			}
			callID := util.SanitizeClaudeToolID(rawID)
			if _, used := usedToolCallIDs[callID]; used {
				callID = genToolCallID()
			}
			toolCallIDs[rawID] = callID
			usedToolCallIDs[callID] = struct{}{}
		}
		lastToolResult := make(map[string]gjson.Result)
		for _, item := range inputItems {
			switch item.Get("type").String() {
			case "function_call_output", "custom_tool_call_output":
				if rawID := translatorcommon.ExtractResponsesCallID(item); rawID != "" {
					lastToolResult[rawID] = item
				}
			}
		}
		emittedToolResults := make(map[string]struct{})
		seenDefinitions := make(map[string]string)
		usedTools := make(map[string]bool)
		var aliases map[string]string
		if inlineTools {
			aliases = make(map[string]string)
			for _, d := range toolIdentity.Declarations() {
				if d.SourcePriority == 0 {
					rememberToolAlias(aliases, d)
				}
			}
		}
		for index, item := range inputItems {
			if isResponsesSystemLevelRole(item.Get("role").String()) || item.Get("type").Str == "additional_tools" {
				blocks := systemTurns[item.Index]
				if inlineTools && item.Get("type").Str == "additional_tools" {
					for _, d := range translatorcommon.NewResponsesToolIdentity([]byte(item.Raw)).Declarations() {
						name := d.QualifiedName
						winner, errLookup := toolIdentity.ResolveDeclaration(name, "")
						if errLookup != nil || winner.SourcePriority == 0 || seenDefinitions[name] == d.Raw ||
							allowedChoice && (!allowedNames[name] || winner.Kind != d.Kind) ||
							d.Name == "apply_patch" && winner.Kind != d.Kind {
							continue
						}
						rememberToolAlias(aliases, d)
						wireName := mapFunctionName(name)
						first := seenDefinitions[name] == ""
						seenDefinitions[name] = d.Raw
						block := inlineToolAddition(d, wireName)
						if block == nil {
							continue
						}
						if conversation.custom == nil {
							conversation.custom = make(map[string]bool)
						}
						conversation.custom[name] = d.Kind == translatorcommon.ResponsesCustomTool
						if pendingRole == "" && !gjson.GetBytes(out, "messages.0").Exists() ||
							first && usedTools[wireName] {
							promoted[wireName] = []byte(gjson.GetBytes(block, "tool.definition").Raw)
							continue
						}
						inline[wireName] = true
						blocks = append(blocks, block)
					}
				}
				if len(blocks) > 0 {
					queued = append(queued, blocks)
				}
				continue
			}
			if len(queued) > 0 && pendingRole == "user" && len(answeredToolCalls) == len(pendingToolCallIDs) {
				flushPendingMessage()
			}
			typ := item.Get("type").String()
			if typ == "" && item.Get("role").String() != "" {
				typ = "message"
			}
			switch typ {
			case "message":
				// Determine role and construct Claude-compatible content parts.
				var role string
				var partsJSON [][]byte
				if parts := item.Get("content"); parts.Exists() && parts.IsArray() {
					parts.ForEach(
						func(_, part gjson.Result) bool {
							partType := part.Get("type").String()
							switch partType {
							case "input_text", "output_text":
								if text := part.Get("text"); text.Exists() {
									contentPart := []byte(`{"type":"text","text":""}`)
									contentPart, _ = sjson.SetBytes(contentPart, "text", text.String())
									contentPart = attachClaudeCitations(contentPart, part.Get("annotations"))
									contentPart = translatorcommon.AttachCacheControl(contentPart, part)
									partsJSON = append(partsJSON, contentPart)
								}
								if partType == "input_text" {
									role = "user"
								} else {
									role = "assistant"
								}
							case "refusal":
								if refusal := part.Get("refusal"); refusal.Type ==
									gjson.String &&
									refusal.String() !=
										"" {
									contentPart := []byte(`{"type":"text","text":""}`)
									contentPart, _ = sjson.SetBytes(contentPart, "text", refusal.String())
									partsJSON = append(
										partsJSON, translatorcommon.AttachCacheControl(contentPart, part),
									)
									role = "assistant"
								}
							case "input_image":
								if contentPart := responsesClaudeInputImagePart(part); len(contentPart) > 0 {
									partsJSON = append(partsJSON, contentPart)
									if role == "" {
										role = "user"
									}
								} else if item.Get("role").String() != "assistant" {
									drops.Drop("input_image")
									droppedPartTypes["input_image"]++
								}
							case "input_file", "file":
								if document := responsesClaudeDocumentPart(part); len(document) > 0 {
									partsJSON = append(partsJSON, document)
									if role == "" {
										role = "user"
									}
								} else if item.Get("role").String() != "assistant" {
									drops.Drop(partType)
									droppedPartTypes[partType]++
								}
							case "input_audio":
								if item.Get("role").String() != "assistant" {
									drops.Drop("input_audio")
									droppedPartTypes["input_audio"]++
								}
							}
							return true
						},
					)
				} else if parts.Type == gjson.String && parts.String() != "" {
					contentPart := []byte(`{"type":"text","text":""}`)
					contentPart, _ = sjson.SetBytes(contentPart, "text", parts.String())
					partsJSON = append(partsJSON, contentPart)
				}

				// Fallback to given role if content types not decisive
				if role == "" {
					switch item.Get("role").String() {
					case "user", "assistant":
						role = item.Get("role").String()
					default:
						role = "user"
					}
				}

				if role == "user" {
					sendable := 0
					for _, part := range partsJSON {
						if gjson.GetBytes(part, "type").String() != "text" || strings.TrimSpace(
							gjson.GetBytes(
								part, "text",
							).String(),
						) != "" {
							sendable++
						}
					}
					drops.EndTurn(sendable)
				}
				if len(partsJSON) > 0 {
					lastIndex := len(partsJSON) - 1
					if !gjson.GetBytes(partsJSON[lastIndex], "cache_control").Exists() {
						partsJSON[lastIndex] = translatorcommon.AttachCacheControl(partsJSON[lastIndex], item)
					}
					appendParts(role, partsJSON...)
				}

			case "web_search_call":
				if blocks := convertResponsesWebSearchCallToClaudeBlocks(item, index > lastUserTurn); len(blocks) > 0 {
					appendParts("assistant", blocks...)
				}

			case "reasoning":
				appendReasoning(convertResponsesReasoningToClaudeThinking(item, preserveThinkingBlocks))

			case "function_call", "custom_tool_call", "tool_search_call":
				rawID, ok := toolCallID(item)
				if !ok {
					unmappedItemTypes[typ]++
					continue
				}
				callID := toolCallIDs[rawID]
				name := searchName
				if typ != "tool_search_call" {
					local, ns := item.Get("name").Str, item.Get("namespace").Str
					qualified := toolIdentity.ResolveName(local, ns)
					if earlier, known := aliases[local]; ns == "" && known {
						qualified = earlier
						if qualified == "" {
							qualified = local
						}
					}
					name = mapFunctionName(qualified)
					// A declaration between assistant text and its call cannot wait until the result.
					if inline[name] && len(queued) > 0 {
						for i, blocks := range queued {
							queued[i] = promoteInlineDefinition(blocks, name, promoted)
						}
					}
				}
				usedTools[name] = true
				toolUse := []byte(`{"type":"tool_use","id":"","name":"","input":{}}`)
				toolUse, _ = sjson.SetBytes(toolUse, "id", callID)
				toolUse, _ = sjson.SetBytes(toolUse, "name", name)
				if typ == "tool_search_call" {
					arguments := nativeSearchArguments(item.Get("arguments"))
					if !arguments.Exists() || nativeSearchFailed(item) {
						continue
					}
					toolUse, _ = sjson.SetRawBytes(toolUse, "input", []byte(arguments.Raw))
				} else if typ == "custom_tool_call" {
					toolUse, _ = sjson.SetRawBytes(
						toolUse, "input", []byte(translatorcommon.WrapResponsesCustomToolInput(item.Get("input"))),
					)
				} else {
					argsStr := item.Get("arguments").String()
					if argsStr != "" && gjson.Valid(argsStr) {
						argsJSON := gjson.Parse(argsStr)
						if argsJSON.IsObject() {
							toolUse, _ = sjson.SetRawBytes(toolUse, "input", []byte(argsJSON.Raw))
						}
					}
				}

				appendToolUse(toolUse)
				pendingToolUses[rawID] = callID
				pendingToolCallIDs = append(pendingToolCallIDs, rawID)

			case "tool_search_output":
				rawID := nativeSearchCallID(item)
				if searchName == "" || !translatorcommon.IsResponsesClientToolSearchHistory(item) {
					unmappedItemTypes[typ]++
					continue
				}
				if result := searchHistory.results[rawID]; result.Exists() &&
					result.Index == item.Index && pendingToolUses[rawID] != "" {
					answeredToolCalls[rawID] = struct{}{}
					appendParts(
						"user", nativeSearchResult(result, toolIdentity, functionNameMap, pendingToolUses[rawID]),
					)
				}
			case "function_call_output", "custom_tool_call_output":
				// Deduplicate using the raw call ID so sanitizer collisions remain distinct.
				rawID := translatorcommon.ExtractResponsesCallID(item)
				if rawID != "" {
					if _, exists := emittedToolResults[rawID]; exists {
						continue
					}
					emittedToolResults[rawID] = struct{}{}
				}
				if lastItem, exists := lastToolResult[rawID]; rawID != "" && exists {
					item = lastItem
				}
				outputParts, err := responsesClaudeToolOutputParts(item.Get("output"))
				if err != nil {
					return nil, err
				}
				if callID := pendingToolUses[rawID]; callID != "" {
					toolResult := []byte(`{"type":"tool_result","tool_use_id":"","content":""}`)
					toolResult, _ = sjson.SetBytes(toolResult, "tool_use_id", callID)
					if strings.EqualFold(strings.TrimSpace(item.Get("status").String()), "incomplete") {
						toolResult, _ = sjson.SetBytes(toolResult, "is_error", true)
					}
					var text strings.Builder
					var cacheSource gjson.Result
					structured := false
					for index, part := range outputParts {
						result := gjson.ParseBytes(part)
						if result.Get("cache_control").Exists() {
							cacheSource = result
							outputParts[index], _ = sjson.DeleteBytes(part, "cache_control")
						}
						structured = structured || result.Get("type").String() != "text"
						text.WriteString(result.Get("text").String())
					}
					if structured {
						toolResult, _ = sjson.SetRawBytes(
							toolResult, "content", translatorcommon.JoinRawArray(outputParts),
						)
					} else {
						toolResult, _ = sjson.SetBytes(toolResult, "content", text.String())
					}
					// Child content in a tool_result cannot carry cache control.
					toolResult = translatorcommon.AttachCacheControl(toolResult, cacheSource)
					toolResult = translatorcommon.AttachCacheControl(toolResult, item)
					answeredToolCalls[rawID] = struct{}{}
					appendParts("user", toolResult)
				} else {
					content := outputParts[:0]
					for _, part := range outputParts {
						if gjson.GetBytes(part, "type").String() != "text" || strings.TrimSpace(
							gjson.GetBytes(
								part, "text",
							).String(),
						) != "" {
							content = append(content, part)
						}
					}
					outputParts = content
					if len(outputParts) == 0 {
						outputParts = append(outputParts, []byte(`{"type":"text","text":"Tool result was empty."}`))
					}
					lastIndex := len(outputParts) - 1
					if !gjson.GetBytes(outputParts[lastIndex], "cache_control").Exists() {
						outputParts[lastIndex] = translatorcommon.AttachCacheControl(outputParts[lastIndex], item)
					}
					appendParts("user", outputParts...)
				}
			default:
				if typ != "" && typ != "additional_tools" {
					unmappedItemTypes[typ]++
				}
			}
		}
	}
	flushPendingMessage()
	if len(pendingToolCallIDs) > 0 {
		pendingRole = "user"
		flushPendingMessage()
	}
	var superseded map[string]bool
	for _, blocks := range queued {
		for _, block := range blocks {
			if def := gjson.GetBytes(block, "tool.definition"); def.Exists() {
				name := def.Get("name").Str
				promoted[name] = []byte(def.Raw)
				if superseded == nil {
					superseded = make(map[string]bool)
				}
				superseded[name] = true
			} else {
				systemBlocks = append(systemBlocks, block)
			}
		}
	}
	if len(unmappedItemTypes) > 0 {
		log.Warnf(
			"responses->claude: dropped unmapped input types %q (model=%q)",
			fmt.Sprint(unmappedItemTypes),
			modelName,
		)
	}
	if len(droppedPartTypes) > 0 {
		log.Warnf(
			"responses->claude: dropped unsupported user content types %q (model=%q)",
			fmt.Sprint(droppedPartTypes),
			modelName,
		)
	}
	messageResults := gjson.GetBytes(out, "messages").Array()
	messageBlocks := make([][]byte, 0, len(messageResults))
	for _, message := range messageResults {
		if superseded != nil && message.Get("role").Str == "system" {
			var parts [][]byte
			for _, part := range message.Get("content").Array() {
				if !superseded[part.Get("tool.definition.name").Str] {
					parts = append(parts, []byte(part.Raw))
				}
			}
			if len(parts) > 0 {
				updated := translatorcommon.SetRawArrayItems([]byte(message.Raw), "content", parts)
				messageBlocks = append(messageBlocks, updated)
			}
			continue
		}
		messageBlocks = append(messageBlocks, []byte(message.Raw))
	}
	hadMessages := len(messageBlocks) > 0
	if !preserveThinkingBlocks {
		messageBlocks = stripTrailingClaudeThinkingBlocks(messageBlocks)
		messageBlocks = dropUnsupportedClaudeAssistantPrefill(modelName, messageBlocks)
	}
	if problems := claudeMessageInvariantProblems(messageBlocks); len(problems) > 0 {
		log.Warnf("responses->claude: message invariants violated (model=%q): %q", modelName, problems)
	}
	if len(messageBlocks) == 0 && (len(systemBlocks) > 0 || hadMessages || gjson.GetBytes(
		out, translatorcommon.ClaudeOutputFormatPath,
	).Exists()) {
		messageBlocks = append(messageBlocks, []byte(`{"role":"user","content":[{"type":"text","text":""}]}`))
	}
	out = translatorcommon.SetRawArrayItems(out, "messages", messageBlocks)
	if len(systemBlocks) > 0 {
		out, _ = sjson.SetRawBytes(out, "system", translatorcommon.JoinRawArray(systemBlocks))
	}

	includedToolNames := map[string]struct{}{}
	toolsJSON := []byte("[]")
	var deferredTools [][]byte
	for _, declaration := range toolIdentity.Declarations() {
		if declaration.Kind == translatorcommon.ResponsesClientToolSearch {
			if searchAllowed {
				toolsJSON, _ = sjson.SetRawBytes(toolsJSON, "-1", nativeToolSearchFromContext(ctx).declaration)
			}
			continue
		}
		if allowedChoice && !allowedNames[declaration.QualifiedName] {
			continue
		}
		tJSON, ok := convertResponsesDeclarationToClaude(declaration)
		if !ok {
			continue
		}
		tJSON, _ = sjson.SetBytes(tJSON, "name", mapFunctionName(declaration.QualifiedName))
		includedToolNames[declaration.QualifiedName] = struct{}{}
		wireName := mapFunctionName(declaration.QualifiedName)
		if replacement := promoted[wireName]; replacement != nil {
			tJSON = replacement
		} else if inline[wireName] {
			continue
		}
		if declaration.FromToolSearch() && searchAllowed {
			tJSON, _ = sjson.DeleteBytes(tJSON, "cache_control")
			tJSON, _ = sjson.SetBytes(tJSON, "defer_loading", true)
			deferredTools = append(deferredTools, tJSON)
			continue
		}
		toolsJSON, _ = sjson.SetRawBytes(toolsJSON, "-1", tJSON)
	}
	appendBuiltinTools := func(tools gjson.Result) {
		if !tools.IsArray() {
			return
		}
		for _, tool := range tools.Array() {
			toolType := strings.TrimSpace(tool.Get("type").String())
			if allowedChoice && !allowedTypes[toolType] {
				continue
			}
			if toolType == "" || toolType == "function" || toolType == "custom" || toolType == "namespace" ||
				(searchName != "" && toolType == "tool_search") {
				continue
			}
			for _, tJSON := range convertResponsesToolToClaudeTools(tool) {
				toolName := gjson.GetBytes(tJSON, "name").String()
				if toolName != "" {
					if _, duplicate := includedToolNames[toolName]; duplicate {
						continue
					}
					includedToolNames[toolName] = struct{}{}
				}
				toolsJSON, _ = sjson.SetRawBytes(toolsJSON, "-1", tJSON)
			}
		}
	}
	appendBuiltinTools(root.Get("tools"))
	if input := root.Get("input"); input.IsArray() {
		for _, item := range input.Array() {
			if item.Get("type").String() == "additional_tools" {
				appendBuiltinTools(item.Get("tools"))
			}
		}
	}
	if searchAllowed {
		anchor := []byte(
			(`{"name":"","description":"Reserved deferred tool.","input_schema":{"type":"object","properties":{}}` +
				`,"defer_loading":true}`),
		)
		anchor, _ = sjson.SetBytes(anchor, "name", anchorName)
		toolsJSON, _ = sjson.SetRawBytes(toolsJSON, "-1", anchor)
		for _, tool := range deferredTools {
			toolsJSON, _ = sjson.SetRawBytes(toolsJSON, "-1", tool)
		}
	}
	hasTools := len(inline) != 0
	if gjson.GetBytes(toolsJSON, "#").Int() > 0 {
		out, _ = sjson.SetRawBytes(out, "tools", toolsJSON)
		hasTools = true
	}

	if hasTools {
		choiceType := toolChoice.Get("type").String()
		if toolChoice.Type == gjson.String {
			choiceType = toolChoice.String()
		}
		if allowedChoice {
			choiceType = allowedMode
		}
		switch choiceType {
		case "auto", "none":
			out, _ = sjson.SetBytes(out, "tool_choice.type", choiceType)
		case "required", "any":
			out, _ = sjson.SetBytes(out, "tool_choice.type", "any")
		case "function", "custom":
			fn, namespace := responsesChoiceName(toolChoice)
			fn = toolIdentity.ResolveName(fn, namespace)
			if _, ok := includedToolNames[fn]; ok {
				out, _ = sjson.SetRawBytes(out, "tool_choice", []byte(`{"type":"tool"}`))
				out, _ = sjson.SetBytes(out, "tool_choice.name", mapFunctionName(fn))
			}
		}
	}

	if hasTools && root.Get("parallel_tool_calls").Type == gjson.False {
		if choice := gjson.GetBytes(out, "tool_choice.type").String(); choice != "" && choice != "none" {
			out, _ = sjson.SetBytes(out, "tool_choice.disable_parallel_tool_use", true)
		} else if toolChoice.Type == gjson.Null || toolChoice.Get("type").String() == "auto" {
			out, _ = sjson.SetRawBytes(out, "tool_choice", []byte(`{"type":"auto","disable_parallel_tool_use":true}`))
		}
	}
	if err := drops.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

type midConversationKey struct{}

type midConversation struct {
	inline bool
	custom map[string]bool
}

func WithMidConversation(ctx context.Context, inlineTools bool) context.Context {
	return context.WithValue(ctx, midConversationKey{}, &midConversation{inline: inlineTools})
}

func rememberToolAlias(aliases map[string]string, d translatorcommon.ResponsesToolDeclaration) {
	old, exists := aliases[d.Name]
	switch {
	case !exists || d.Direct:
		aliases[d.Name] = d.QualifiedName
	case old != d.QualifiedName && old != d.Name:
		aliases[d.Name] = ""
	}
}

func promoteInlineDefinition(blocks [][]byte, name string, promoted map[string][]byte) [][]byte {
	kept := blocks[:0]
	for _, block := range blocks {
		if def := gjson.GetBytes(block, "tool.definition"); def.Exists() && def.Get("name").Str == name {
			promoted[name] = []byte(def.Raw)
		} else {
			kept = append(kept, block)
		}
	}
	return kept
}

func inlineToolAddition(declaration translatorcommon.ResponsesToolDeclaration, name string) []byte {
	definition, ok := convertResponsesDeclarationToClaude(declaration)
	if !ok {
		return nil
	}
	definition, _ = sjson.SetBytes(definition, "name", name)
	definition, _ = sjson.DeleteBytes(definition, "cache_control")
	addition := []byte(`{"type":"tool_addition","tool":{"type":"tool_definition"}}`)
	addition, _ = sjson.SetRawBytes(addition, "tool.definition", definition)
	return addition
}

func responsesChoiceName(choice gjson.Result) (name, namespace string) {
	for _, path := range []string{"function.name", "custom.name", "name"} {
		if name = choice.Get(path).String(); name != "" {
			break
		}
	}
	for _, path := range []string{"namespace", "function.namespace", "custom.namespace"} {
		if namespace = choice.Get(path).String(); namespace != "" {
			break
		}
	}
	return name, namespace
}

func isResponsesSystemLevelRole(role string) bool {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "system", "developer":
		return true
	default:
		return false
	}
}

func responsesSystemUnsupportedBlock(part gjson.Result) []byte {
	partType := strings.TrimSpace(part.Get("type").String())
	if partType == "" {
		return nil
	}
	block := []byte(`{"type":""}`)
	block, _ = sjson.SetBytes(block, "type", partType)
	return block
}

func convertResponsesDeclarationToClaude(declaration translatorcommon.ResponsesToolDeclaration) ([]byte, bool) {
	tool := gjson.Parse(declaration.Raw)
	if declaration.Kind == translatorcommon.ResponsesCustomTool {
		tJSON := []byte((`{"name":"","description":"","input_schema":{"type":"object","properties":{"input":{"` +
			`type":"string"}},"required":["input"]}}`))
		tJSON, _ = sjson.SetBytes(tJSON, "name", declaration.QualifiedName)
		if description := util.ResponsesCustomToolDescription(tool); description != "" {
			tJSON, _ = sjson.SetBytes(tJSON, "description", description)
		}
		return translatorcommon.AttachCacheControl(tJSON, tool), true
	}
	return convertResponsesFunctionToolToClaude(tool, declaration.QualifiedName)
}

func convertResponsesToolToClaudeTools(tool gjson.Result) [][]byte {
	toolType := strings.TrimSpace(tool.Get("type").String())
	switch toolType {
	case "web_search":
		if tJSON, ok := convertResponsesWebSearchToolToClaude(tool); ok {
			return [][]byte{tJSON}
		}
	default:
		if isUnsupportedOpenAIBuiltinToolType(toolType) {
			return nil
		}
		if tool.Get("name").String() != "" {
			return [][]byte{[]byte(tool.Raw)}
		}
	}
	return nil
}

func convertResponsesFunctionToolToClaude(tool gjson.Result, overrideName string) ([]byte, bool) {
	name := strings.TrimSpace(overrideName)
	if name == "" {
		name = responsesToolName(tool)
	}
	if name == "" {
		return nil, false
	}

	tJSON := []byte(`{"name":"","description":"","input_schema":{}}`)
	tJSON, _ = sjson.SetBytes(tJSON, "name", name)
	if d := responsesToolDescription(tool); d != "" {
		tJSON, _ = sjson.SetBytes(tJSON, "description", d)
	}
	tJSON, _ = sjson.SetRawBytes(
		tJSON,
		"input_schema",
		util.NormalizeClaudeToolInputSchema([]byte(responsesToolParameters(tool).Raw)),
	)
	return translatorcommon.AttachCacheControl(tJSON, tool), true
}

func convertResponsesWebSearchToolToClaude(tool gjson.Result) ([]byte, bool) {
	if externalWebAccess := tool.Get("external_web_access"); externalWebAccess.Exists() &&
		!externalWebAccess.Bool() {
		return nil, false
	}

	name := strings.TrimSpace(tool.Get("name").String())
	if name == "" {
		name = "web_search"
	}
	tJSON := []byte(`{"type":"web_search_20250305","name":""}`)
	tJSON, _ = sjson.SetBytes(tJSON, "name", name)
	if maxUses := tool.Get("max_uses"); maxUses.Exists() {
		tJSON, _ = sjson.SetBytes(tJSON, "max_uses", maxUses.Int())
	}
	if domains := nonEmptyStringArrayRaw(tool.Get("filters.allowed_domains")); len(domains) > 0 {
		tJSON, _ = sjson.SetRawBytes(tJSON, "allowed_domains", domains)
	}
	if domains := nonEmptyStringArrayRaw(tool.Get("filters.blocked_domains")); len(domains) > 0 {
		tJSON, _ = sjson.SetRawBytes(tJSON, "blocked_domains", domains)
	}
	if userLocation := tool.Get("user_location"); userLocation.Exists() && userLocation.IsObject() {
		tJSON, _ = sjson.SetRawBytes(tJSON, "user_location", []byte(userLocation.Raw))
	}
	return translatorcommon.AttachCacheControl(tJSON, tool), true
}

func nonEmptyStringArrayRaw(value gjson.Result) []byte {
	if !value.Exists() || !value.IsArray() {
		return nil
	}
	out := []byte(`[]`)
	count := 0
	for _, item := range value.Array() {
		text := strings.TrimSpace(item.String())
		if text == "" {
			continue
		}
		updated, errSet := sjson.SetBytes(out, "-1", text)
		if errSet != nil {
			return nil
		}
		out = updated
		count++
	}
	if count == 0 {
		return nil
	}
	return out
}

func responsesToolName(tool gjson.Result) string {
	if name := strings.TrimSpace(tool.Get("name").String()); name != "" {
		return name
	}
	return strings.TrimSpace(tool.Get("function.name").String())
}

func responsesToolDescription(tool gjson.Result) string {
	if description := tool.Get("description").String(); description != "" {
		return description
	}
	return tool.Get("function.description").String()
}

func responsesToolParameters(tool gjson.Result) gjson.Result {
	for _, path := range []string{
		"parameters",
		"parametersJsonSchema",
		"input_schema",
		"function.parameters",
		"function.parametersJsonSchema",
	} {
		if parameters := tool.Get(path); parameters.Exists() {
			return parameters
		}
	}
	return gjson.Result{}
}

func isUnsupportedOpenAIBuiltinToolType(toolType string) bool {
	switch toolType {
	case "image_generation", "file_search", "code_interpreter", "computer_use_preview":
		return true
	default:
		return false
	}
}

func convertResponsesReasoningToClaudeThinking(
	item gjson.Result,
	preserveThinkingBlocks ...bool,
) []byte {
	encryptedContent := item.Get("encrypted_content").String()
	if data, redacted := strings.CutPrefix(encryptedContent, claudeResponsesRedactedThinkingPrefix); redacted {
		if data == "" {
			return nil
		}
		part := []byte(`{"type":"redacted_thinking","data":""}`)
		part, _ = sjson.SetBytes(part, "data", data)
		return part
	}
	normalizedSignature, ok := signature.CompatibleSignatureForProvider(
		signature.ProviderClaude,
		encryptedContent,
		signature.BlockKindClaudeThinking,
	)
	preserveThinking := len(preserveThinkingBlocks) > 0 && preserveThinkingBlocks[0]
	if !ok {
		if !preserveThinking {
			return nil
		}
		normalizedSignature = encryptedContent
	}

	thinkingPart := []byte(`{"type":"thinking","thinking":"","signature":""}`)
	thinkingPart, _ = sjson.SetBytes(thinkingPart, "thinking", responsesReasoningSummaryText(item))
	thinkingPart, _ = sjson.SetBytes(thinkingPart, "signature", normalizedSignature)
	return thinkingPart
}

func responsesReasoningSummaryText(item gjson.Result) string {
	var builder strings.Builder
	if summary := item.Get("summary"); summary.Exists() && summary.IsArray() {
		summary.ForEach(
			func(_, part gjson.Result) bool {
				if text := part.Get("text"); text.Exists() {
					builder.WriteString(text.String())
				} else if part.Type == gjson.String {
					builder.WriteString(part.String())
				}
				return true
			},
		)
	}
	if builder.Len() == 0 {
		for _, part := range item.Get("content").Array() {
			if part.Get("type").String() == "reasoning_text" {
				builder.WriteString(part.Get("text").String())
			}
		}
	}
	return builder.String()
}
