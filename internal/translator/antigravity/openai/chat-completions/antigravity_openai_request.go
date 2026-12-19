// Package chat_completions provides request translation functionality for OpenAI to Gemini CLI API compatibility.
// It converts OpenAI Chat Completions requests into Gemini CLI compatible JSON using gjson/sjson only.
package chat_completions

import (
	"fmt"
	"strings"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	sigcompat "github.com/Pyrokine/CLIProxyAPI/v6/internal/signature"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/thinking"
	antigravitygemini "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/antigravity/gemini"
	translatorcommon "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/common"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/gemini/common"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const geminiCLIFunctionThoughtSignature = "skip_thought_signature_validator"

func mapOpenAIFunctionNameToAntigravity(functionNameMap map[string]string, name string) string {
	return translatorcommon.AntigravityToolNameToUpstream(
		util.MapSanitizedFunctionName(functionNameMap, name),
	)
}

// ConvertOpenAIRequestToAntigravity converts an OpenAI Chat Completions request (raw JSON)
// into a complete Gemini CLI request JSON. All JSON construction uses sjson and lookups use gjson.
//
// Parameters:
//   - modelName: The name of the model to use for the request
//   - rawJSON: The raw JSON request data from the OpenAI API
//   - stream: A boolean indicating if the request is for a streaming response (unused in current implementation)
//
// Returns:
//   - []byte: The transformed request data in Gemini CLI API format
func ConvertOpenAIRequestToAntigravity(modelName string, inputRawJSON []byte, stream bool) []byte {
	out, _ := convertOpenAIRequestToAntigravityChecked(modelName, inputRawJSON, stream)
	return out
}

func convertOpenAIRequestToAntigravityChecked(
	modelName string,
	inputRawJSON []byte,
	_ bool,
	models ...*registry.ModelInfo,
) ([]byte, error) {
	var drops translatorcommon.UserTurnDrops
	modelProvider := sigcompat.ProviderFromModelName(modelName)
	rawJSON := inputRawJSON
	functionNameMap := util.SanitizedFunctionNameMap(rawJSON)
	// Base envelope (no default thinkingConfig)
	out := []byte(`{"project":"","request":{"contents":[]},"model":"gemini-2.5-pro"}`)

	// Model
	out, _ = sjson.SetBytes(out, "model", modelName)

	// Let user-provided generationConfig pass through
	genConfig := gjson.GetBytes(rawJSON, "generationConfig")
	if !genConfig.IsObject() {
		genConfig = gjson.GetBytes(rawJSON, "generation_config")
	}
	if genConfig.IsObject() {
		out, _ = sjson.SetRawBytes(out, "request.generationConfig", []byte(genConfig.Raw))
	}

	// Apply thinking configuration: convert OpenAI reasoning_effort to Gemini CLI thinkingConfig.
	// Inline translation-only mapping; capability checks happen later in ApplyThinking.
	out = translatorcommon.CopyWrappedOpenAIThinking(out, rawJSON)

	// Temperature/top_p/top_k/max_tokens/max_completion_tokens
	out = translatorcommon.CopyGeminiSampling(out, rawJSON, "request.generationConfig")
	if maxTok := gjson.GetBytes(rawJSON, "max_tokens"); maxTok.Exists() && maxTok.Type == gjson.Number {
		out, _ = sjson.SetBytes(out, "request.generationConfig.maxOutputTokens", maxTok.Num)
	} else if maxCompletionTokens := gjson.GetBytes(
		rawJSON, "max_completion_tokens",
	); maxCompletionTokens.Exists() && maxCompletionTokens.Type == gjson.Number {
		out, _ = sjson.SetBytes(out, "request.generationConfig.maxOutputTokens", maxCompletionTokens.Num)
	}
	if sequence := translatorcommon.OpenAIStopSequences(gjson.GetBytes(rawJSON, "stop")); len(sequence) > 0 {
		out, _ = sjson.SetBytes(out, "request.generationConfig.stopSequences", sequence)
	}
	out = applyOpenAIResponseFormatToAntigravity(out, rawJSON)

	out = translatorcommon.CopyGeminiImageOptions(
		out,
		gjson.ParseBytes(rawJSON),
		"request.generationConfig",
		modelName,
		gjson.Result{},
	)

	// messages -> systemInstruction + contents
	messages := gjson.GetBytes(rawJSON, "messages")
	if messages.IsArray() {
		arr := messages.Array()
		contentItems := make([][]byte, 0, len(arr))
		var toolResultParts [][]byte
		flushToolResults := func() {
			if len(toolResultParts) == 0 {
				return
			}
			node, _ := sjson.SetRawBytes(
				[]byte(`{"role":"user","parts":[]}`), "parts", translatorcommon.JoinRawArray(toolResultParts),
			)
			contentItems = append(contentItems, node)
			toolResultParts = nil
		}
		systemPartIndex := 0
		hasEncounteredConversation := false
		consumedToolMessages := make([]bool, len(arr))
		for i, m := range arr {
			role := m.Get("role").String()
			if role == "tool" {
				if consumedToolMessages[i] {
					continue
				}
				hasEncounteredConversation = true
			}
			if role != "user" {
				flushToolResults()
			}
			content := translatorcommon.OpenAIMessageContentWithImages(m)

			isSystemMessage := role == "system" || role == "developer"
			if isSystemMessage && len(arr) > 1 && !hasEncounteredConversation {
				// Leading system/developer messages become the global system instruction.
				out, systemPartIndex = translatorcommon.AppendGeminiChatSystemInstruction(
					out, "request.systemInstruction", content, systemPartIndex,
				)
			} else if role == "user" || isSystemMessage {
				isDemotedSystem := isSystemMessage && hasEncounteredConversation
				hasEncounteredConversation = true
				// Build one user content node without changing a mid-session
				// system/developer message into a global instruction.
				node := []byte(`{"role":"user","parts":[]}`)
				if isDemotedSystem {
					reminderContent := content
					if content.IsObject() && content.Get("type").String() == "text" {
						reminderContent = content.Get("text")
					}
					if reminder, ok := translatorcommon.ClaudeMessageSystemReminderText(reminderContent); ok {
						node, _ = sjson.SetBytes(node, "parts.0.text", reminder)
						contentItems = append(contentItems, node)
					}
					continue
				}
				if content.Type == gjson.String {
					node, _ = sjson.SetBytes(node, "parts.0.text", content.String())
				} else if content.IsObject() && content.Get("type").String() == "text" {
					node, _ = sjson.SetBytes(node, "parts.0.text", content.Get("text").String())
				} else if content.IsArray() {
					items := content.Array()
					p := 0
					for _, item := range items {
						switch item.Get("type").String() {
						case "text":
							text := item.Get("text").String()
							if text != "" {
								node, _ = sjson.SetBytes(node, "parts."+itoa(p)+".text", text)
								p++
							}
						case "image_url":
							if part, ok := antigravityOpenAIDataURLPart(
								item.Get("image_url.url").String(), "image/",
							); ok {
								part, _ = sjson.SetBytes(part, "thoughtSignature", geminiCLIFunctionThoughtSignature)
								node, _ = sjson.SetRawBytes(node, "parts."+itoa(p), part)
								p++
							} else if role == "user" {
								drops.Drop("image_url")
							}
						case "video_url":
							if part, ok := antigravityOpenAIDataURLPart(
								item.Get("video_url.url").String(), "video/",
							); ok {
								node, _ = sjson.SetRawBytes(node, "parts."+itoa(p), part)
								p++
							} else if role == "user" {
								drops.Drop("video_url")
							}
						case "file":
							filename := item.Get("file.filename").String()
							fileData := item.Get("file.file_data").String()
							if mimeType, data, ok := translatorcommon.NormalizeOpenAIFileData(
								filename, "", fileData,
							); ok {
								node, _ = sjson.SetBytes(node, "parts."+itoa(p)+".inlineData.mimeType", mimeType)
								node, _ = sjson.SetBytes(node, "parts."+itoa(p)+".inlineData.data", data)
								p++
							} else {
								if role == "user" {
									drops.Drop("file")
								}
								log.Warn("Invalid file data or unknown file name extension in user message, skip")
							}
						case "input_audio":
							audioData := item.Get("input_audio.data").String()
							audioFormat := item.Get("input_audio.format").String()
							if audioData != "" {
								audioMimeMap := map[string]string{
									"mp3":       "audio/mpeg",
									"wav":       "audio/wav",
									"ogg":       "audio/ogg",
									"flac":      "audio/flac",
									"aac":       "audio/aac",
									"webm":      "audio/webm",
									"pcm16":     "audio/pcm",
									"g711_ulaw": "audio/basic",
									"g711_alaw": "audio/basic",
								}
								mimeType := "audio/wav"
								if audioFormat != "" {
									if mapped, ok := audioMimeMap[audioFormat]; ok {
										mimeType = mapped
									} else {
										mimeType = "audio/" + audioFormat
									}
								}
								node, _ = sjson.SetBytes(node, "parts."+itoa(p)+".inlineData.mimeType", mimeType)
								node, _ = sjson.SetBytes(node, "parts."+itoa(p)+".inlineData.data", audioData)
								p++
							} else if role == "user" {
								drops.Drop("input_audio")
							}
						case "input_file", "audio", "video":
							if role == "user" {
								drops.Drop(item.Get("type").String())
							}
						}
					}
				}
				parts := gjson.GetBytes(node, "parts").Array()
				if role == "user" {
					sendable := 0
					for _, part := range parts {
						if translatorcommon.GeminiPartIsSendable([]byte(part.Raw)) {
							sendable++
						}
					}
					drops.EndTurn(sendable)
					if sendable > 0 && len(toolResultParts) > 0 {
						for _, part := range parts {
							toolResultParts = append(toolResultParts, []byte(part.Raw))
						}
						continue
					}
				}
				flushToolResults()
				if len(parts) > 0 {
					contentItems = append(contentItems, node)
				}
			} else if role == "assistant" {
				hasEncounteredConversation = true
				reasoning := m.Get("reasoning_content")
				if modelProvider == sigcompat.ProviderClaude {
					reasoning = gjson.Result{}
				}
				node, p := translatorcommon.GeminiChatModelContent(reasoning)
				if content.Type == gjson.String && content.String() != "" {
					node, _ = sjson.SetBytes(node, "parts.-1.text", content.String())
					p++
				} else if content.IsArray() {
					// Assistant multimodal content (e.g. text + image) -> single model content with parts
					for _, item := range content.Array() {
						switch item.Get("type").String() {
						case "text":
							text := item.Get("text").String()
							if text != "" {
								node, _ = sjson.SetBytes(node, "parts."+itoa(p)+".text", text)
								p++
							}
						case "image_url":
							// Preserve only inline image data; history translation never downloads URLs.
							if part, ok := antigravityOpenAIDataURLPart(
								item.Get("image_url.url").String(), "image/",
							); ok {
								signature := item.Get("extra_content.google.thought_signature").String()
								if signature == "" {
									signature = geminiCLIFunctionThoughtSignature
								}
								part, _ = sjson.SetBytes(part, "thoughtSignature", signature)
								node, _ = sjson.SetRawBytes(node, "parts."+itoa(p), part)
								p++
							}
						}
					}
				}

				// Tool calls -> single model content with functionCall parts
				tcs := m.Get("tool_calls")
				if tcs.IsArray() {
					type assistantToolCall struct{ rawID, id, name string }
					toolCalls := make([]assistantToolCall, 0, len(tcs.Array()))
					usedIDs := make(map[string]bool, len(tcs.Array()))
					for _, tc := range tcs.Array() {
						if tc.Get("type").String() != "function" {
							continue
						}
						rawID := tc.Get("id").String()
						fid := rawID
						if modelProvider == sigcompat.ProviderClaude {
							base := util.SanitizeClaudeToolID(rawID)
							fid = base
							for suffix := 1; usedIDs[fid]; suffix++ {
								fid = fmt.Sprintf("%s_%d", base, suffix)
							}
							usedIDs[fid] = true
						}
						functionName := mapOpenAIFunctionNameToAntigravity(
							functionNameMap,
							tc.Get("function.name").String(),
						)
						if functionName == "" {
							continue
						}
						arguments := tc.Get("function.arguments")
						args := strings.TrimSpace(arguments.String())
						node, _ = sjson.SetBytes(node, "parts."+itoa(p)+".functionCall.id", fid)
						node, _ = sjson.SetBytes(node, "parts."+itoa(p)+".functionCall.name", functionName)
						argsPath := "parts." + itoa(p) + ".functionCall.args"
						switch {
						case args == "" || args == "null":
							node, _ = sjson.SetRawBytes(node, argsPath, []byte(`{}`))
						case gjson.Valid(args) && gjson.Parse(args).IsObject():
							node, _ = sjson.SetRawBytes(node, argsPath, []byte(args))
						default:
							node, _ = sjson.SetBytes(node, argsPath+".params", arguments.String())
						}
						node, _ = sjson.SetBytes(
							node, "parts."+itoa(p)+".thoughtSignature", geminiCLIFunctionThoughtSignature,
						)
						p++
						if fid != "" {
							toolCalls = append(toolCalls, assistantToolCall{rawID: rawID, id: fid, name: functionName})
						}
					}
					if p > 0 {
						contentItems = append(contentItems, node)
					}
					if len(toolCalls) == 0 {
						continue
					}

					// Each tool message can satisfy one call from the preceding assistant turn.
					turnToolResponses := make(map[string][]int, len(toolCalls))
					for j := i + 1; j < len(arr); j++ {
						next := arr[j]
						role := next.Get("role").String()
						if role == "assistant" {
							body := translatorcommon.OpenAIMessageContentWithImages(next)
							emptyContent := body.Type == gjson.Null ||
								body.Type == gjson.String && strings.TrimSpace(body.Str) == ""
							if !emptyContent || len(next.Get("tool_calls").Array()) > 0 ||
								next.Get("reasoning_content").String() != "" || next.Get("refusal").String() != "" {
								break
							}
						}
						if role == "tool" {
							if callID := next.Get("tool_call_id").String(); callID != "" {
								turnToolResponses[callID] = append(turnToolResponses[callID], j)
							}
						}
					}
					hasMatchedResult := false
					for _, call := range toolCalls {
						part := []byte(`{"functionResponse":{"id":"","name":"","response":{}}}`)
						part, _ = sjson.SetBytes(part, "functionResponse.id", call.id)
						part, _ = sjson.SetBytes(part, "functionResponse.name", call.name)
						var response gjson.Result
						if indices := turnToolResponses[call.rawID]; len(indices) > 0 {
							j := indices[0]
							turnToolResponses[call.rawID] = indices[1:]
							consumedToolMessages[j] = true
							response = arr[j].Get("content")
							hasMatchedResult = hasMatchedResult || response.Exists()
						}
						toolResultParts = append(toolResultParts, setAntigravityOpenAIToolResponse(part, response))
					}
					if !hasMatchedResult {
						flushToolResults()
					}
				} else if p > 0 {
					contentItems = append(contentItems, node)
				}
			} else if role == "tool" {
				result := content.Raw
				if content.Type == gjson.String {
					result = content.String()
				}
				node := []byte(`{"role":"user","parts":[]}`)
				node, _ = sjson.SetBytes(
					node, "parts.0.text",
					fmt.Sprintf("Tool result (call_id=%s): %s", m.Get("tool_call_id").String(), result),
				)
				contentItems = append(contentItems, node)
			}
		}
		flushToolResults()
		out, _ = sjson.SetRawBytes(out, "request.contents", translatorcommon.JoinRawArray(contentItems))
	}

	choice := gjson.GetBytes(rawJSON, "tool_choice")
	allowed := parseAntigravityOpenAIAllowedTools(choice)
	out = applyOpenAIToolChoiceToAntigravity(out, choice, functionNameMap)
	callsDisabled := gjson.GetBytes(out, "request.toolConfig.functionCallingConfig.mode").String() == "NONE"
	// Gemini can retain declarations in NONE mode; the Claude executor sets VALIDATED later.
	tools := gjson.GetBytes(rawJSON, "tools")
	if tools.IsArray() && len(tools.Array()) > 0 && (!callsDisabled || modelProvider == sigcompat.ProviderGemini) {
		functionToolNode := []byte(`{}`)
		hasFunction := false
		var builtinTools translatorcommon.GeminiChatBuiltinTools
		for _, t := range tools.Array() {
			if t.Get("type").String() == "function" {
				fn := t.Get("function")
				if fn.Exists() && fn.IsObject() {
					fnRawBytes := translatorcommon.GeminiChatFunctionSchema(fn)
					if fnRawBytes == nil {
						continue
					}
					nameResult := fn.Get("name")
					originalName := nameResult.String()
					if allowed != nil && !allowed.functions[originalName] {
						continue
					}
					mappedName := mapOpenAIFunctionNameToAntigravity(functionNameMap, originalName)
					if nameResult.Type != gjson.String || mappedName != originalName {
						fnRawBytes, _ = sjson.SetBytes(fnRawBytes, "name", mappedName)
					}
					if gjson.GetBytes(fnRawBytes, "strict").Exists() {
						fnRawBytes, _ = sjson.DeleteBytes(fnRawBytes, "strict")
					}
					if !hasFunction {
						functionToolNode, _ = sjson.SetRawBytes(
							functionToolNode,
							"functionDeclarations",
							[]byte("[]"),
						)
					}
					tmp, errSet := sjson.SetRawBytes(functionToolNode, "functionDeclarations.-1", fnRawBytes)
					if errSet != nil {
						log.Warnf(
							"Failed to append tool declaration for '%s': %v",
							fn.Get("name").String(),
							errSet,
						)
						continue
					}
					functionToolNode = tmp
					hasFunction = true
				}
			}
			if callsDisabled {
				continue
			}
			if allowed == nil {
				builtinTools.Add(t)
			} else {
				for _, name := range []string{"google_search", "code_execution", "url_context"} {
					if value := t.Get(name); allowed.builtins[name] && value.IsObject() {
						filtered, _ := sjson.SetRawBytes([]byte(`{}`), name, []byte(value.Raw))
						builtinTools.Add(gjson.ParseBytes(filtered))
					}
				}
			}
		}
		if hasFunction {
			declarations := gjson.GetBytes(functionToolNode, "functionDeclarations")
			deduplicated := util.DeduplicateFunctionDeclarations([]byte(declarations.Raw))
			functionToolNode, _ = sjson.SetRawBytes(
				functionToolNode,
				"functionDeclarations",
				deduplicated,
			)
			hasFunction = len(gjson.ParseBytes(deduplicated).Array()) > 0
		}
		if !hasFunction {
			functionToolNode = nil
		}
		if tools := builtinTools.WithFunctionDeclarations(functionToolNode); len(tools) > 0 {
			out, _ = sjson.SetRawBytes(out, "request.tools", tools)
		}
	}

	if allowed != nil {
		functions := gjson.GetBytes(out, "request.tools.0.functionDeclarations").Array()
		mode := "NONE"
		switch allowed.mode {
		case "auto":
			if gjson.GetBytes(out, "request.tools.#").Int() > 0 {
				mode = "AUTO"
			}
		case "required", "any":
			if len(functions) > 0 {
				mode = "ANY"
				names := make([]string, 0, len(functions))
				for _, fn := range functions {
					names = append(names, fn.Get("name").String())
				}
				out, _ = sjson.SetBytes(out, "request.toolConfig.functionCallingConfig.allowedFunctionNames", names)
			} else if gjson.GetBytes(out, "request.tools.#").Int() > 0 {
				mode = "AUTO"
			}
		}
		out, _ = sjson.SetBytes(out, "request.toolConfig.functionCallingConfig.mode", mode)
		if mode == "NONE" {
			out, _ = sjson.DeleteBytes(out, "request.tools")
		}
	}
	out = antigravitygemini.SanitizeAntigravityClaudeGeminiRequestSignatures(modelName, out)
	out = common.AttachDefaultSafetySettings(out, "request.safetySettings")
	if err := drops.Err(); err != nil {
		return nil, err
	}
	var selected *registry.ModelInfo
	if len(models) > 0 {
		selected = models[0]
	}
	if search := standaloneChatGoogleSearch(rawJSON, allowed); search.IsObject() &&
		translatorcommon.AntigravityNativeSearch(
			modelName, selected,
		) {
		var err error
		out, err = translatorcommon.ApplyAntigravityWebSearch(out, search)
		if err != nil {
			return nil, err
		}
		out, _ = sjson.SetBytes(out, "request.generationConfig.candidateCount", 1)
	}
	return applyOpenAIThinkingCompatibilityToAntigravity(out, rawJSON), nil
}

func standaloneChatGoogleSearch(body []byte, allowed *antigravityOpenAIAllowedTools) gjson.Result {
	tools := gjson.GetBytes(body, "tools")
	if !tools.IsArray() || len(tools.Array()) != 1 {
		return gjson.Result{}
	}
	tool := tools.Get("0")
	if tool.Get("type").String() == "function" || tool.Get("function").Exists() ||
		tool.Get("code_execution").Exists() || tool.Get("url_context").Exists() {
		return gjson.Result{}
	}
	if allowed != nil {
		if allowed.builtins["google_search"] &&
			(allowed.mode == "auto" || allowed.mode == "required" || allowed.mode == "any") {
			return tool.Get("google_search")
		}
		return gjson.Result{}
	}
	choice := gjson.GetBytes(body, "tool_choice")
	if choice.Type != gjson.Null && choice.Type != gjson.String && !choice.IsObject() {
		return gjson.Result{}
	}
	if choice.IsObject() {
		choice = choice.Get("type")
	}
	switch strings.ToLower(strings.TrimSpace(choice.String())) {
	case "", "auto", "required", "any", "google_search":
		return tool.Get("google_search")
	default:
		return gjson.Result{}
	}
}

func antigravityOpenAIDataURLPart(dataURL, requiredMIMEPrefix string) ([]byte, bool) {
	mimeType, data, ok := translatorcommon.NormalizeOpenAIFileData("", "", dataURL)
	if !ok || !strings.HasPrefix(strings.ToLower(strings.TrimSpace(mimeType)), requiredMIMEPrefix) {
		return nil, false
	}
	part := []byte(`{"inlineData":{"mimeType":"","data":""}}`)
	part, _ = sjson.SetBytes(part, "inlineData.mimeType", mimeType)
	part, _ = sjson.SetBytes(part, "inlineData.data", data)
	return part, true
}

func setAntigravityOpenAIToolResponse(payload []byte, response gjson.Result) []byte {
	const path = "functionResponse.response.result"
	if response.IsArray() {
		var media [][]byte
		var text []string
		for _, item := range response.Array() {
			if item.Get("type").Str == "image_url" {
				if part := translatorcommon.InlineGeminiToolMedia(item); len(part) > 0 {
					media = append(media, part)
					continue
				}
			}
			switch {
			case item.Type == gjson.String:
				text = append(text, item.Str)
			case item.Get("type").Str == "text" && item.Get("text").Type == gjson.String:
				text = append(text, item.Get("text").Str)
			default:
				text = append(text, item.Raw)
			}
		}
		if len(media) > 0 {
			payload, _ = sjson.SetRawBytes(payload, "functionResponse.parts", translatorcommon.JoinRawArray(media))
			payload, _ = sjson.SetBytes(payload, path, strings.Join(text, "\n"))
			return payload
		}
	}
	if !response.Exists() {
		payload, _ = sjson.SetRawBytes(payload, path, []byte(`{}`))
		return payload
	}
	if response.Type == gjson.String {
		payload, _ = sjson.SetBytes(payload, path, response.String())
		return payload
	}
	if response.Raw != "" {
		payload, _ = sjson.SetRawBytes(payload, path, []byte(response.Raw))
	}
	return payload
}

func applyOpenAIResponseFormatToAntigravity(out, rawJSON []byte) []byte {
	responseFormat := gjson.GetBytes(rawJSON, "response_format")
	if !responseFormat.IsObject() {
		return out
	}
	responseFormatType := strings.ToLower(strings.TrimSpace(responseFormat.Get("type").String()))
	if responseFormatType != "json_object" && responseFormatType != "json_schema" {
		return out
	}

	for _, schemaKey := range []string{
		"responseSchema",
		"responseJsonSchema",
		"response_schema",
		"response_json_schema",
	} {
		out, _ = sjson.DeleteBytes(out, "request.generationConfig."+schemaKey)
	}
	out, _ = sjson.SetBytes(out, "request.generationConfig.responseMimeType", "application/json")
	if responseFormatType == "json_object" {
		return out
	}

	schema := responseFormat.Get("json_schema.schema")
	if !schema.IsObject() {
		log.Warn("OpenAI response_format json_schema requires an object schema")
		return out
	}
	cleanedSchema := util.CleanJSONSchemaForAntigravityResponse(schema.Raw)
	out, _ = sjson.SetRawBytes(
		out,
		"request.generationConfig.responseSchema",
		[]byte(cleanedSchema),
	)
	return out
}

func applyOpenAIThinkingCompatibilityToAntigravity(out, rawJSON []byte) []byte {
	out = normalizeAntigravityOpenAIThinkingConfig(out)
	out = thinking.ApplyGoogleChatThinkingFallback(out, rawJSON, thinking.GeminiCLIPrefix)
	config := thinking.ExtractSummaryConfig(rawJSON, "openai")
	return thinking.ApplySummaryConfig(out, "antigravity", config)
}

func normalizeAntigravityOpenAIThinkingConfig(out []byte) []byte {
	if !gjson.GetBytes(out, "request.generationConfig.thinkingConfig").Exists() {
		if value := gjson.GetBytes(out, "request.generationConfig.thinking_config"); value.Exists() {
			out, _ = sjson.SetRawBytes(out, "request.generationConfig.thinkingConfig", []byte(value.Raw))
		}
	}
	for _, prefix := range []string{"request.generationConfig.thinkingConfig"} {
		source := gjson.GetBytes(out, prefix)
		for _, field := range []string{"includeThoughts", "include_thoughts"} {
			value := source.Get(field)
			if !value.Exists() {
				continue
			}
			out = setAntigravityOpenAIBoolResultIfValid(
				out,
				"request.generationConfig.thinkingConfig.includeThoughts",
				value,
			)
			break
		}
		for _, field := range []string{"thinkingLevel", "thinking_level"} {
			if value := source.Get(field); value.Exists() {
				out = setAntigravityOpenAIRawIfDifferent(
					out,
					"request.generationConfig.thinkingConfig.thinkingLevel",
					value,
				)
				break
			}
		}
		for _, field := range []string{"thinkingBudget", "thinking_budget"} {
			if value := source.Get(field); value.Exists() {
				out = setAntigravityOpenAIRawIfDifferent(
					out,
					"request.generationConfig.thinkingConfig.thinkingBudget",
					value,
				)
				break
			}
		}
	}

	for _, path := range []string{
		"request.generationConfig.includeThoughts",
		"request.generationConfig.include_thoughts",
	} {
		if value := gjson.GetBytes(out, path); value.Exists() {
			out = setAntigravityOpenAIBoolResultIfValid(
				out,
				"request.generationConfig.thinkingConfig.includeThoughts",
				value,
			)
		}
	}

	for _, path := range []string{
		"request.generationConfig.thinking_config",
		"request.generationConfig.thinkingConfig.include_thoughts",
		"request.generationConfig.thinkingConfig.thinking_level",
		"request.generationConfig.thinkingConfig.thinking_budget",
		"request.generationConfig.includeThoughts",
		"request.generationConfig.include_thoughts",
	} {
		if gjson.GetBytes(out, path).Exists() {
			out, _ = sjson.DeleteBytes(out, path)
		}
	}
	if include := gjson.GetBytes(
		out, "request.generationConfig.thinkingConfig.includeThoughts",
	); include.Exists() && include.Type != gjson.True && include.Type != gjson.False {
		out, _ = sjson.DeleteBytes(out, "request.generationConfig.thinkingConfig.includeThoughts")
	}
	return out
}

func setAntigravityOpenAIBoolResultIfValid(out []byte, path string, value gjson.Result) []byte {
	switch value.Type {
	case gjson.True:
		return setAntigravityOpenAIBoolIfDifferent(out, path, true)
	case gjson.False:
		return setAntigravityOpenAIBoolIfDifferent(out, path, false)
	default:
		return out
	}
}

func setAntigravityOpenAIBoolIfDifferent(out []byte, path string, value bool) []byte {
	current := gjson.GetBytes(out, path)
	if value && current.Type == gjson.True || !value && current.Type == gjson.False {
		return out
	}
	updated, errSet := sjson.SetBytes(out, path, value)
	if errSet != nil {
		return out
	}
	return updated
}

func setAntigravityOpenAIRawIfDifferent(out []byte, path string, value gjson.Result) []byte {
	current := gjson.GetBytes(out, path)
	if current.Exists() && current.Raw == value.Raw {
		return out
	}
	updated, errSet := sjson.SetRawBytes(out, path, []byte(value.Raw))
	if errSet != nil {
		return out
	}
	return updated
}

type antigravityOpenAIAllowedTools struct {
	mode      string
	functions map[string]bool
	builtins  map[string]bool
}

func parseAntigravityOpenAIAllowedTools(choice gjson.Result) *antigravityOpenAIAllowedTools {
	if !strings.EqualFold(strings.TrimSpace(choice.Get("type").Str), "allowed_tools") {
		return nil
	}
	allowed := choice.Get("allowed_tools")
	if !allowed.IsObject() {
		allowed = choice
	}
	parsed := &antigravityOpenAIAllowedTools{
		mode:      strings.ToLower(strings.TrimSpace(allowed.Get("mode").Str)),
		functions: make(map[string]bool), builtins: make(map[string]bool),
	}
	if parsed.mode == "" {
		parsed.mode = "auto"
	}
	for _, tool := range allowed.Get("tools").Array() {
		switch kind := strings.ToLower(strings.TrimSpace(tool.Get("type").Str)); kind {
		case "google_search", "code_execution", "url_context":
			parsed.builtins[kind] = true
		case "function", "":
			name := strings.TrimSpace(tool.Get("function.name").Str)
			if name == "" {
				name = strings.TrimSpace(tool.Get("name").Str)
			}
			if name != "" {
				parsed.functions[name] = true
			}
		}
	}
	return parsed
}

func applyOpenAIToolChoiceToAntigravity(
	out []byte,
	toolChoice gjson.Result,
	functionNameMap map[string]string,
) []byte {
	if toolChoice.Type == gjson.Null {
		return out
	}

	mode := ""
	allowedName := ""
	if toolChoice.Type == gjson.String {
		switch strings.ToLower(strings.TrimSpace(toolChoice.String())) {
		case "none":
			mode = "NONE"
		case "auto":
			mode = "AUTO"
		case "required", "any":
			mode = "ANY"
		}
	} else if toolChoice.IsObject() {
		switch strings.ToLower(strings.TrimSpace(toolChoice.Get("type").String())) {
		case "none":
			mode = "NONE"
		case "auto":
			mode = "AUTO"
		case "required", "any":
			mode = "ANY"
		case "function", "tool":
			allowedName = strings.TrimSpace(toolChoice.Get("function.name").Str)
			if allowedName == "" {
				allowedName = strings.TrimSpace(toolChoice.Get("name").Str)
			}
			mode = "NONE"
			if allowedName != "" {
				mode = "ANY"
			}
		}
	}
	if mode == "" {
		return out
	}

	out, _ = sjson.SetBytes(out, "request.toolConfig.functionCallingConfig.mode", mode)
	if strings.TrimSpace(allowedName) != "" {
		mappedName := mapOpenAIFunctionNameToAntigravity(functionNameMap, allowedName)
		out, _ = sjson.SetBytes(
			out,
			"request.toolConfig.functionCallingConfig.allowedFunctionNames",
			[]string{mappedName},
		)
	}
	return out
}

// itoa converts int to string without strconv import for few usages.
func itoa(i int) string { return fmt.Sprintf("%d", i) }
