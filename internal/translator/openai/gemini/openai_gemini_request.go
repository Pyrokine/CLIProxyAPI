// Package gemini provides request translation functionality for Gemini to OpenAI API.
// It handles parsing and transforming Gemini API requests into OpenAI Chat Completions API format,
// extracting model information, generation config, message contents, and tool declarations.
// The package performs JSON data transformation to ensure compatibility
// between Gemini API format and OpenAI API's expected format.
//
//goland:noinspection GrazieInspection
package gemini

import (
	"fmt"
	"strings"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/thinking"
	translatorcommon "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/common"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// ConvertGeminiRequestToOpenAI parses and transforms a Gemini API request into OpenAI Chat Completions API format.
// It extracts the model name, generation config, message contents, and tool declarations
// from the raw JSON request and returns them in the format expected by the OpenAI API.
func ConvertGeminiRequestToOpenAI(modelName string, inputRawJSON []byte, stream bool) []byte {
	rawJSON := inputRawJSON
	// Base OpenAI Chat Completions API template
	out := []byte(`{"model":"","messages":[]}`)

	root := gjson.ParseBytes(rawJSON)

	// Model mapping
	out, _ = sjson.SetBytes(out, "model", modelName)

	gen := translatorcommon.GeminiField(root, gjson.Result.IsObject, "generationConfig", "generation_config")
	for _, field := range []struct{ out, camel, snake string }{
		{"temperature", "temperature", ""}, {"top_p", "topP", "top_p"},
		{"top_k", "topK", "top_k"}, {"n", "candidateCount", "candidate_count"},
	} {
		if value := translatorcommon.GeminiField(
			gen, func(v gjson.Result) bool {
				return v.Type == gjson.Number
			}, field.camel, field.snake,
		); value.Exists() {
			out, _ = sjson.SetRawBytes(out, field.out, []byte(value.Raw))
		}
	}
	if tokenLimit := translatorcommon.CodexOutputTokenLimit(
		gen.Get("maxOutputTokens"), gen.Get(
			"max_output_tokens",
		),
	); tokenLimit != "" {
		out, _ = sjson.SetRawBytes(out, "max_tokens", []byte(tokenLimit))
	}
	stops := translatorcommon.GeminiField(gen, gjson.Result.IsArray, "stopSequences", "stop_sequences")
	if sequences := translatorcommon.ClaudeStopSequences(stops); len(sequences) > 0 {
		out, _ = sjson.SetBytes(out, "stop", sequences)
	}
	if effort := thinking.ExtractTranslatedReasoningEffort(rawJSON, "gemini"); effort != "" {
		out, _ = sjson.SetBytes(out, "reasoning_effort", effort)
	}

	// Stream parameter
	out, _ = sjson.SetBytes(out, "stream", stream)

	// Process contents (Gemini messages) -> OpenAI messages
	var toolCalls translatorcommon.GeminiToolCallQueue
	toolCallCounter := 0
	newToolCallID := func() string {
		toolCallCounter++
		return fmt.Sprintf("call_gemini_%016d", toolCallCounter)
	}

	// System instruction -> OpenAI system message
	// Gemini may provide `systemInstruction` or `system_instruction`; support both keys.
	systemInstruction := translatorcommon.GeminiField(
		root,
		gjson.Result.IsObject,
		"systemInstruction",
		"system_instruction",
	)
	if systemInstruction.Exists() {
		parts := systemInstruction.Get("parts")
		msg := []byte(`{"role":"system","content":[]}`)
		hasContent := false

		if parts.Exists() && parts.IsArray() {
			parts.ForEach(
				func(_, part gjson.Result) bool {
					if translatorcommon.IsGeminiThoughtPart(part) {
						return true
					}

					// Handle text parts
					if text := part.Get("text"); text.Exists() {
						contentPart := []byte(`{"type":"text","text":""}`)
						contentPart, _ = sjson.SetBytes(contentPart, "text", text.String())
						msg, _ = sjson.SetRawBytes(msg, "content.-1", contentPart)
						hasContent = true
					}

					// Handle inline data (e.g., images)
					if contentPart := geminiInlineDataContentPart(part); contentPart != nil {
						msg, _ = sjson.SetRawBytes(msg, "content.-1", contentPart)
						hasContent = true
					}
					return true
				},
			)
		}

		if hasContent {
			out, _ = sjson.SetRawBytes(out, "messages.-1", msg)
		}
	}

	if contents := root.Get("contents"); contents.Exists() && contents.IsArray() {
		contents.ForEach(
			func(_, content gjson.Result) bool {
				role := translatorcommon.GeminiContentRole(content)
				parts := content.Get("parts")
				switch role {
				case "model":
					role = "assistant"
				case "function", "tool":
					role = "user"
				}

				msg := []byte(`{"role":"","content":""}`)
				msg, _ = sjson.SetBytes(msg, "role", role)

				var textBuilder strings.Builder
				contentWrapper := []byte(`{"arr":[]}`)
				contentPartsCount := 0
				onlyTextContent := true
				toolCallsWrapper := []byte(`{"arr":[]}`)
				toolCallsCount := 0
				droppedThought := false

				if parts.Exists() && parts.IsArray() {
					parts.ForEach(
						func(_, part gjson.Result) bool {
							if translatorcommon.IsGeminiThoughtPart(part) {
								droppedThought = true
								return true
							}

							// Handle text parts
							if text := part.Get("text"); text.Exists() {
								formattedText := text.String()
								textBuilder.WriteString(formattedText)
								contentPart := []byte(`{"type":"text","text":""}`)
								contentPart, _ = sjson.SetBytes(contentPart, "text", formattedText)
								contentWrapper, _ = sjson.SetRawBytes(contentWrapper, "arr.-1", contentPart)
								contentPartsCount++
							}

							// Handle inline data (e.g., images)
							if contentPart := geminiInlineDataContentPart(part); contentPart != nil {
								onlyTextContent = false
								contentWrapper, _ = sjson.SetRawBytes(contentWrapper, "arr.-1", contentPart)
								contentPartsCount++
							}

							// Handle function calls (Gemini) -> tool calls (OpenAI)
							if functionCall := translatorcommon.GeminiFunctionCall(part); functionCall.IsObject() &&
								role == "assistant" {
								functionName := functionCall.Get("name").String()
								argumentsRaw := "{}"
								if args := functionCall.Get("args"); args.Exists() {
									argumentsRaw = args.Raw
								}
								toolCallID := translatorcommon.GeminiToolCallID(functionCall)
								if toolCallID == "" {
									toolCallID = newToolCallID()
								}
								toolCalls.Add(functionName, toolCallID)

								toolCall := []byte(`{"id":"","type":"function","function":{"name":"","arguments":""}}`)
								toolCall, _ = sjson.SetBytes(toolCall, "id", toolCallID)
								toolCall, _ = sjson.SetBytes(toolCall, "function.name", functionName)
								toolCall, _ = sjson.SetBytes(toolCall, "function.arguments", argumentsRaw)

								toolCallsWrapper, _ = sjson.SetRawBytes(toolCallsWrapper, "arr.-1", toolCall)
								toolCallsCount++
							}

							// Handle function responses (Gemini) -> tool role messages (OpenAI)
							if functionResponse := translatorcommon.GeminiFunctionResponse(
								part,
							); functionResponse.IsObject() {
								functionName := functionResponse.Get("name").String()
								toolMsg := []byte(`{"role":"tool","tool_call_id":"","content":""}`)

								responseRaw := ""
								if response := functionResponse.Get("response"); response.Exists() {
									if contentField := response.Get("content"); contentField.Exists() {
										responseRaw = contentField.Raw
									} else {
										responseRaw = response.Raw
									}
									toolMsg, _ = sjson.SetBytes(toolMsg, "content", responseRaw)
								}

								toolCallID := toolCalls.Match(
									functionName, translatorcommon.GeminiToolCallID(functionResponse),
								)
								if toolCallID == "" {
									toolCallID = newToolCallID()
								}
								toolMsg, _ = sjson.SetBytes(toolMsg, "tool_call_id", toolCallID)
								out, _ = sjson.SetRawBytes(out, "messages.-1", toolMsg)
							}

							return true
						},
					)
				}

				// Set content
				if contentPartsCount > 0 {
					if onlyTextContent {
						msg, _ = sjson.SetBytes(msg, "content", textBuilder.String())
					} else {
						msg, _ = sjson.SetRawBytes(msg, "content", []byte(gjson.GetBytes(contentWrapper, "arr").Raw))
					}
				}

				// Set tool calls if any
				if toolCallsCount > 0 {
					msg, _ = sjson.SetRawBytes(msg, "tool_calls", []byte(gjson.GetBytes(toolCallsWrapper, "arr").Raw))
				}

				if droppedThought && contentPartsCount == 0 && toolCallsCount == 0 {
					return true
				}

				out, _ = sjson.SetRawBytes(out, "messages.-1", msg)
				return true
			},
		)
	}

	// Tools mapping: Gemini tools -> OpenAI tools
	if tools := root.Get("tools"); tools.Exists() && tools.IsArray() {
		tools.ForEach(
			func(_, tool gjson.Result) bool {
				if functionDeclarations := translatorcommon.GeminiField(
					tool,
					gjson.Result.IsArray, "functionDeclarations", "function_declaration"+
						"s",
				); functionDeclarations.IsArray() {
					functionDeclarations.ForEach(
						func(_, funcDecl gjson.Result) bool {
							openAITool := []byte(`{"type":"function","function":{"name":"","description":""}}`)
							openAITool, _ = sjson.SetBytes(openAITool, "function.name", funcDecl.Get("name").String())
							openAITool, _ = sjson.SetBytes(
								openAITool, "function.description", funcDecl.Get("description").String(),
							)

							// Convert parameters schema
							if parameters := funcDecl.Get("parameters"); parameters.IsObject() {
								openAITool, _ = sjson.SetRawBytes(
									openAITool, "function.parameters",
									translatorcommon.NormalizeGeminiSchema(parameters, true),
								)
							} else if parameters := translatorcommon.GeminiField(
								funcDecl, gjson.Result.IsObject, "parametersJsonSchema",
								"parameters_json_schema",
							); parameters.IsObject() {
								openAITool, _ = sjson.SetRawBytes(
									openAITool, "function.parameters",
									translatorcommon.NormalizeGeminiSchema(parameters, false),
								)
							}

							out, _ = sjson.SetRawBytes(out, "tools.-1", openAITool)
							return true
						},
					)
				}
				return true
			},
		)
	}

	toolConfig := translatorcommon.GeminiField(root, gjson.Result.IsObject, "toolConfig", "tool_config")
	calling := translatorcommon.GeminiField(
		toolConfig,
		gjson.Result.IsObject,
		"functionCallingConfig",
		"function_calling_config",
	)
	switch strings.ToUpper(strings.TrimSpace(calling.Get("mode").String())) {
	case "NONE":
		out, _ = sjson.SetBytes(out, "tool_choice", "none")
	case "AUTO":
		out, _ = sjson.SetBytes(out, "tool_choice", "auto")
	case "ANY":
		names := translatorcommon.GeminiField(
			calling, gjson.Result.IsArray,
			"allowedFunctionNames", "allowed_function_names",
		).
			Array()
		if len(names) == 0 {
			out, _ = sjson.SetBytes(out, "tool_choice", "required")
			break
		}
		allowed := make(map[string]bool, len(names))
		for _, name := range names {
			if name.Type == gjson.String && name.String() != "" {
				allowed[name.String()] = true
			}
		}
		var selected [][]byte
		for _, tool := range gjson.GetBytes(out, "tools").Array() {
			if allowed[tool.Get("function.name").String()] {
				selected = append(selected, []byte(tool.Raw))
			}
		}
		switch len(selected) {
		case 0:
			out, _ = sjson.SetBytes(out, "tool_choice", "none")
		case 1:
			choice := []byte(`{"type":"function","function":{}}`)
			choice, _ = sjson.SetBytes(choice, "function.name", gjson.GetBytes(selected[0], "function.name").String())
			out, _ = sjson.SetRawBytes(out, "tool_choice", choice)
		default:
			out, _ = sjson.SetRawBytes(out, "tools", translatorcommon.JoinRawArray(selected))
			out, _ = sjson.SetBytes(out, "tool_choice", "required")
		}
	}

	return out
}

func geminiInlineDataContentPart(part gjson.Result) []byte {
	inline := part.Get("inlineData")
	if !inline.Exists() {
		inline = part.Get("inline_data")
	}
	if !inline.Exists() {
		file := part.Get("fileData")
		if !file.Exists() {
			file = part.Get("file_data")
		}
		mimeType := file.Get("mimeType").String()
		if mimeType == "" {
			mimeType = file.Get("mime_type").String()
		}
		uri := file.Get("fileUri").String()
		if uri == "" {
			uri = file.Get("file_uri").String()
		}
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(mimeType)), "image/") && strings.TrimSpace(uri) != "" {
			out, _ := sjson.SetBytes([]byte(`{"type":"image_url","image_url":{"url":""}}`), "image_url.url", uri)
			return out
		}
		return nil
	}
	mimeType := inline.Get("mimeType").String()
	if mimeType == "" {
		mimeType = inline.Get("mime_type").String()
	}
	mimeType = strings.ToLower(strings.TrimSpace(mimeType))
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	data := inline.Get("data").String()
	dataURL := fmt.Sprintf("data:%s;base64,%s", mimeType, data)
	var out []byte
	switch {
	case strings.HasPrefix(mimeType, "image/"):
		out = []byte(`{"type":"image_url","image_url":{"url":""}}`)
		out, _ = sjson.SetBytes(out, "image_url.url", dataURL)
	case strings.HasPrefix(mimeType, "audio/"):
		format := strings.TrimPrefix(mimeType, "audio/")
		switch format {
		case "wave", "x-wav":
			format = "wav"
		case "mpeg":
			format = "mp3"
		case "ogg":
			format = "opus"
		case "pcm", "l16":
			format = "pcm16"
		}
		out = []byte(`{"type":"input_audio","input_audio":{"data":"","format":""}}`)
		out, _ = sjson.SetBytes(out, "input_audio.data", data)
		out, _ = sjson.SetBytes(out, "input_audio.format", format)
	case strings.HasPrefix(mimeType, "video/"):
		out = []byte(`{"type":"video_url","video_url":{"url":""}}`)
		out, _ = sjson.SetBytes(out, "video_url.url", dataURL)
	default:
		filename := "document.bin"
		switch mimeType {
		case "application/pdf":
			filename = "document.pdf"
		case "text/plain":
			filename = "document.txt"
		case "text/csv":
			filename = "document.csv"
		case "application/json":
			filename = "document.json"
		}
		out = []byte(`{"type":"file","file":{"filename":"","file_data":""}}`)
		out, _ = sjson.SetBytes(out, "file.filename", filename)
		out, _ = sjson.SetBytes(out, "file.file_data", dataURL)
	}
	return out
}
