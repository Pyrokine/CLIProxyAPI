// Package claude provides request translation functionality for Claude Code API compatibility.
// This package handles the conversion of Claude Code API requests into Gemini CLI-compatible
// JSON format, transforming message contents, system instructions, and tool declarations
// into the format expected by Gemini CLI API clients. It performs JSON data transformation
// to ensure compatibility between Claude Code API format and Gemini CLI API's expected format.
package claude

import (
	"strings"

	translatorcommon "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/common"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/gemini/common"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const geminiCLIClaudeThoughtSignature = "skip_thought_signature_validator"

// convertClaudeRequestToCLI converts a Claude request to the Gemini CLI request schema.
// It maps system instructions, messages, tools, and generation settings; stream is currently unused.
func convertClaudeRequestToCLI(modelName string, inputRawJSON []byte, stream bool) []byte {
	out, _ := convertClaudeRequestToCLIChecked(modelName, inputRawJSON, stream)
	return out
}

func convertClaudeRequestToCLIChecked(modelName string, inputRawJSON []byte, _ bool) ([]byte, error) {
	var drops translatorcommon.UserTurnDrops
	rawJSON := inputRawJSON
	nameMap := util.SanitizedFunctionNameMap(rawJSON)

	// Build output Gemini CLI request JSON
	out := []byte(`{"model":"","request":{"contents":[]}}`)
	out, _ = sjson.SetBytes(out, "model", modelName)

	// system instruction
	out = translatorcommon.CopyGeminiClaudeSystemInstruction(
		out, "request.systemInstruction", gjson.GetBytes(rawJSON, "system"),
	)

	// contents
	if messagesResult := gjson.GetBytes(rawJSON, "messages"); messagesResult.IsArray() {
		var contentItems [][]byte
		toolNameByID := make(map[string]string)
		var pendingToolUseIDs []string
		userRunStart := 0
		flushUserRun := func() {
			contentItems = translatorcommon.AlignClaudeGeminiUserRun(contentItems, userRunStart, pendingToolUseIDs)
			userRunStart = len(contentItems)
		}
		messagesResult.ForEach(
			func(_, messageResult gjson.Result) bool {
				roleResult := messageResult.Get("role")
				if roleResult.Type != gjson.String {
					return true
				}
				originalRole := roleResult.String()
				role := translatorcommon.ClaudeGeminiMessageRole(originalRole)
				if role != "user" {
					flushUserRun()
					clear(toolNameByID)
					pendingToolUseIDs = nil
				}

				contentJSON := []byte(`{"role":"","parts":[]}`)
				contentJSON, _ = sjson.SetBytes(contentJSON, "role", role)

				contentsResult := messageResult.Get("content")
				if contentsResult.IsArray() {
					contentsResult.ForEach(
						func(_, contentResult gjson.Result) bool {
							switch contentResult.Get("type").String() {
							case "text":
								part := []byte(`{"text":""}`)
								part, _ = sjson.SetBytes(part, "text", contentResult.Get("text").String())
								contentJSON, _ = sjson.SetRawBytes(contentJSON, "parts.-1", part)

							case "tool_use":
								functionName := util.MapSanitizedFunctionName(
									nameMap, contentResult.Get("name").String(),
								)
								toolUseID := contentResult.Get("id").String()
								functionArgs := contentResult.Get("input").String()
								argsResult := gjson.Parse(functionArgs)
								if argsResult.IsObject() && gjson.Valid(functionArgs) {
									part := translatorcommon.ClaudeGeminiFunctionCall(
										functionName, toolUseID, functionArgs, geminiCLIClaudeThoughtSignature,
									)
									if toolUseID != "" && originalRole == "assistant" {
										toolNameByID[toolUseID] = functionName
										pendingToolUseIDs = append(pendingToolUseIDs, toolUseID)
									}
									contentJSON, _ = sjson.SetRawBytes(contentJSON, "parts.-1", part)
								}

							case "tool_result":
								toolCallID := contentResult.Get("tool_use_id").String()
								if toolCallID == "" {
									return true
								}
								funcName := toolNameByID[toolCallID]
								if funcName == "" {
									funcName = toolCallID
									toolCallIDs := strings.Split(toolCallID, "-")
									if len(toolCallIDs) > 1 {
										funcName = strings.Join(toolCallIDs[:len(toolCallIDs)-1], "-")
									}
								}
								result, media := translatorcommon.ClaudeToolResultContent(contentResult.Get("content"))
								part := []byte(`{"functionResponse":{"name":"","response":{}}}`)
								part, _ = sjson.SetBytes(part, "functionResponse.id", toolCallID)
								part, _ = sjson.SetBytes(
									part, "functionResponse.name", util.MapSanitizedFunctionName(nameMap, funcName),
								)
								resultPath := "functionResponse.response.result"
								if contentResult.Get("is_error").Type == gjson.True {
									resultPath = "functionResponse.response.error"
								}
								part = translatorcommon.SetGeminiFunctionResponseRaw(part, resultPath, result.Raw)
								contentJSON, _ = sjson.SetRawBytes(contentJSON, "parts.-1", part)
								for _, source := range media {
									mediaPart := []byte(`{"inlineData":{"mime_type":"","data":""}}`)
									mediaPart, _ = sjson.SetRawBytes(
										mediaPart, "inlineData.mime_type", []byte(source.Get("media_type").Raw),
									)
									mediaPart, _ = sjson.SetRawBytes(
										mediaPart, "inlineData.data", []byte(source.Get("data").Raw),
									)
									contentJSON, _ = sjson.SetRawBytes(contentJSON, "parts.-1", mediaPart)
								}

							case "image", "document", "container_upload":
								source := contentResult.Get("source")
								mimeType := source.Get("media_type").String()
								data := source.Get("data").String()
								if source.Get("type").String() == "base64" && mimeType != "" && data != "" {
									part := []byte(`{"inlineData":{"mime_type":"","data":""}}`)
									part, _ = sjson.SetBytes(part, "inlineData.mime_type", mimeType)
									part, _ = sjson.SetBytes(part, "inlineData.data", data)
									contentJSON, _ = sjson.SetRawBytes(contentJSON, "parts.-1", part)
								} else if role == "user" {
									drops.Drop(contentResult.Get("type").String())
								}
							}
							return true
						},
					)
					parts := gjson.GetBytes(contentJSON, "parts").Array()
					if role == "user" {
						rawParts := make([][]byte, 0, len(parts))
						for _, part := range parts {
							rawParts = append(rawParts, []byte(part.Raw))
						}
						drops.EndTurn(translatorcommon.CountSendableGeminiParts(rawParts))
						contentJSON, _ = sjson.SetRawBytes(
							contentJSON, "parts",
							translatorcommon.JoinRawArray(translatorcommon.ReorderGeminiUserParts(rawParts)),
						)
					}
					if len(parts) > 0 {
						contentItems = append(contentItems, contentJSON)
					}
				} else if contentsResult.Type == gjson.String {
					part := []byte(`{"text":""}`)
					part, _ = sjson.SetBytes(part, "text", contentsResult.String())
					contentJSON, _ = sjson.SetRawBytes(contentJSON, "parts.-1", part)
					contentItems = append(contentItems, contentJSON)
				}
				if role != "user" {
					userRunStart = len(contentItems)
				}
				return true
			},
		)
		flushUserRun()
		out, _ = sjson.SetRawBytes(out, "request.contents", translatorcommon.JoinRawArray(contentItems))
	}

	// tools
	if toolsResult := gjson.GetBytes(rawJSON, "tools"); toolsResult.IsArray() {
		hasTools := false
		toolsResult.ForEach(
			func(_, toolResult gjson.Result) bool {
				inputSchemaResult := toolResult.Get("input_schema")
				if inputSchemaResult.Exists() && inputSchemaResult.IsObject() {
					inputSchema := util.CleanJSONSchemaForGemini(inputSchemaResult.Raw)
					tool, _ := sjson.DeleteBytes([]byte(toolResult.Raw), "input_schema")
					tool, _ = sjson.SetRawBytes(tool, "parametersJsonSchema", []byte(inputSchema))
					tool, _ = sjson.DeleteBytes(tool, "strict")
					tool, _ = sjson.DeleteBytes(tool, "input_examples")
					tool, _ = sjson.DeleteBytes(tool, "type")
					tool, _ = sjson.DeleteBytes(tool, "cache_control")
					tool, _ = sjson.DeleteBytes(tool, "defer_loading")
					tool, _ = sjson.DeleteBytes(tool, "eager_input_streaming")
					tool, _ = sjson.SetBytes(
						tool, "name", util.MapSanitizedFunctionName(nameMap, toolResult.Get("name").String()),
					)
					if gjson.ValidBytes(tool) && gjson.ParseBytes(tool).IsObject() {
						if !hasTools {
							out, _ = sjson.SetRawBytes(out, "request.tools", []byte(`[{"functionDeclarations":[]}]`))
							hasTools = true
						}
						out, _ = sjson.SetRawBytes(out, "request.tools.0.functionDeclarations.-1", tool)
					}
				}
				return true
			},
		)
		if !hasTools {
			out, _ = sjson.DeleteBytes(out, "request.tools")
		}
	}

	// tool_choice
	toolChoiceResult := gjson.GetBytes(rawJSON, "tool_choice")
	if toolChoiceResult.Exists() {
		toolChoiceType := ""
		toolChoiceName := ""
		if toolChoiceResult.IsObject() {
			toolChoiceType = toolChoiceResult.Get("type").String()
			toolChoiceName = toolChoiceResult.Get("name").String()
		} else if toolChoiceResult.Type == gjson.String {
			toolChoiceType = toolChoiceResult.String()
		}

		switch toolChoiceType {
		case "auto":
			out, _ = sjson.SetBytes(out, "request.toolConfig.functionCallingConfig.mode", "AUTO")
		case "none":
			out, _ = sjson.SetBytes(out, "request.toolConfig.functionCallingConfig.mode", "NONE")
		case "any":
			out, _ = sjson.SetBytes(out, "request.toolConfig.functionCallingConfig.mode", "ANY")
		case "tool":
			out, _ = sjson.SetBytes(out, "request.toolConfig.functionCallingConfig.mode", "ANY")
			if toolChoiceName != "" {
				out, _ = sjson.SetBytes(
					out, "request.toolConfig.functionCallingConfig.allowedFunctionNames",
					[]string{util.MapSanitizedFunctionName(nameMap, toolChoiceName)},
				)
			}
		}
	}

	// Map Anthropic thinking -> Gemini CLI thinkingConfig when enabled
	// Translator only does format conversion, ApplyThinking handles model capability validation.
	out = translatorcommon.CopyWrappedClaudeThinking(out, rawJSON)
	out = translatorcommon.CopyGeminiSampling(out, rawJSON, "request.generationConfig")

	out = common.AttachDefaultSafetySettings(out, "request.safetySettings")
	if err := drops.Err(); err != nil {
		return nil, err
	}
	return out, nil
}
