// Package chat_completions provides request translation functionality for OpenAI to Gemini CLI API compatibility.
// It converts OpenAI Chat Completions requests into Gemini CLI compatible JSON using gjson/sjson only.
package chat_completions

import (
	"fmt"
	"strings"

	translatorcommon "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/common"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/gemini/common"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const geminiCLIFunctionThoughtSignature = "skip_thought_signature_validator"

// convertOpenAIRequestToGeminiCLI converts an OpenAI Chat Completions request (raw JSON)
// into a complete Gemini CLI request JSON. All JSON construction uses sjson and lookups use gjson.
//
// Parameters:
//   - modelName: The name of the model to use for the request
//   - rawJSON: The raw JSON request data from the OpenAI API
//   - stream: A boolean indicating if the request is for a streaming response (unused in current implementation)
//
// Returns:
//   - []byte: The transformed request data in Gemini CLI API format
func convertOpenAIRequestToGeminiCLI(modelName string, inputRawJSON []byte, stream bool) []byte {
	out, _ := convertOpenAIRequestToGeminiCLIChecked(modelName, inputRawJSON, stream)
	return out
}

func convertOpenAIRequestToGeminiCLIChecked(modelName string, inputRawJSON []byte, _ bool) ([]byte, error) {
	var drops translatorcommon.UserTurnDrops
	rawJSON := inputRawJSON
	// Base envelope (no default thinkingConfig)
	out := []byte(`{"project":"","request":{"contents":[]},"model":"gemini-2.5-pro"}`)

	// Model
	out, _ = sjson.SetBytes(out, "model", modelName)

	// Let user-provided generationConfig pass through
	if genConfig := gjson.GetBytes(rawJSON, "generationConfig"); genConfig.Exists() {
		out, _ = sjson.SetRawBytes(out, "request.generationConfig", []byte(genConfig.Raw))
	}

	// Apply thinking configuration: convert OpenAI reasoning_effort to Gemini CLI thinkingConfig.
	// Inline translation-only mapping; capability checks happen later in ApplyThinking.
	out = translatorcommon.CopyWrappedOpenAIThinking(out, rawJSON)

	// Temperature/top_p/top_k
	out = translatorcommon.CopyGeminiSampling(out, rawJSON, "request.generationConfig")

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
		// First pass: assistant tool_calls id->name map
		tcID2Name := map[string]string{}
		for i := range arr {
			m := arr[i]
			if m.Get("role").String() == "assistant" {
				tcs := m.Get("tool_calls")
				if tcs.IsArray() {
					for _, tc := range tcs.Array() {
						if tc.Get("type").String() == "function" {
							id := tc.Get("id").String()
							name := tc.Get("function.name").String()
							if id != "" && name != "" {
								tcID2Name[id] = name
							}
						}
					}
				}
			}
		}

		// Second pass build systemInstruction/tool responses cache
		toolResponses := map[string]string{} // tool_call_id -> response text
		for i := range arr {
			m := arr[i]
			role := m.Get("role").String()
			if role == "tool" {
				toolCallID := m.Get("tool_call_id").String()
				if toolCallID != "" {
					c := m.Get("content")
					toolResponses[toolCallID] = c.Raw
				}
			}
		}

		systemPartIndex := 0
		for i := range arr {
			m := arr[i]
			role := m.Get("role").String()
			content := translatorcommon.OpenAIMessageContentWithImages(m)

			if (role == "system" || role == "developer") && len(arr) > 1 {
				// system -> request.systemInstruction as a user message style
				out, systemPartIndex = translatorcommon.AppendGeminiChatSystemInstruction(
					out, "request.systemInstruction", content, systemPartIndex,
				)
			} else if role == "user" || ((role == "system" || role == "developer") && len(arr) == 1) {
				// Build single user content node to avoid splitting into multiple contents
				node := []byte(`{"role":"user","parts":[]}`)
				if content.Type == gjson.String {
					if content.String() != "" {
						node, _ = sjson.SetBytes(node, "parts.0.text", content.String())
					}
				} else if content.IsArray() {
					partCount := 0
					for _, item := range content.Array() {
						partIndex := "parts." + itoa(partCount)
						switch item.Get("type").String() {
						case "text":
							if text := item.Get("text").String(); text != "" {
								node, _ = sjson.SetBytes(node, partIndex+".text", text)
								partCount++
							}
						case "image_url":
							mimeType, data, ok := translatorcommon.NormalizeOpenAIFileData(
								"", "", item.Get("image_url.url").String(),
							)
							if ok && strings.HasPrefix(mimeType, "image/") {
								node, _ = sjson.SetBytes(node, partIndex+".inlineData.mime_type", mimeType)
								node, _ = sjson.SetBytes(node, partIndex+".inlineData.data", data)
								node, _ = sjson.SetBytes(
									node, partIndex+".thoughtSignature", geminiCLIFunctionThoughtSignature,
								)
								partCount++
							} else {
								drops.Drop("image_url")
							}
						case "file":
							mimeType, data, ok := translatorcommon.NormalizeOpenAIFileData(
								item.Get("file.filename").String(), "", item.Get("file.file_data").String(),
							)
							if ok {
								node, _ = sjson.SetBytes(node, partIndex+".inlineData.mime_type", mimeType)
								node, _ = sjson.SetBytes(node, partIndex+".inlineData.data", data)
								partCount++
							} else {
								drops.Drop("file")
							}
						case "input_audio", "audio", "video", "video_url", "input_file":
							drops.Drop(item.Get("type").String())
						}
					}
				}
				if role == "user" {
					drops.EndTurn(len(gjson.GetBytes(node, "parts").Array()))
				}
				out, _ = sjson.SetRawBytes(out, "request.contents.-1", node)
			} else if role == "assistant" {
				p := 0
				node := []byte(`{"role":"model","parts":[]}`)
				if content.Type == gjson.String {
					// Assistant text -> single model content
					node, _ = sjson.SetBytes(node, "parts.-1.text", content.String())
					p++
				} else if content.IsArray() {
					// Assistant multimodal content (e.g. text + image) -> single model content with parts
					for _, item := range content.Array() {
						switch item.Get("type").String() {
						case "text":
							node, _ = sjson.SetBytes(node, "parts."+itoa(p)+".text", item.Get("text").String())
							p++
						case "image_url":
							// If the assistant returned an inline data URL, preserve it for history fidelity.
							imageURL := item.Get("image_url.url").String()
							if len(imageURL) > 5 { // expect data:...
								pieces := strings.SplitN(imageURL[5:], ";", 2)
								if len(pieces) == 2 && len(pieces[1]) > 7 {
									mime := pieces[0]
									data := pieces[1][7:]
									node, _ = sjson.SetBytes(node, "parts."+itoa(p)+".inlineData.mime_type", mime)
									node, _ = sjson.SetBytes(node, "parts."+itoa(p)+".inlineData.data", data)
									signature := item.Get("extra_content.google.thought_signature").String()
									if signature == "" {
										signature = geminiCLIFunctionThoughtSignature
									}
									node, _ = sjson.SetBytes(node, "parts."+itoa(p)+".thoughtSignature", signature)
									p++
								}
							}
						}
					}
				}

				// Tool calls -> single model content with functionCall parts
				tcs := m.Get("tool_calls")
				if tcs.IsArray() {
					fIDs := make([]string, 0)
					for _, tc := range tcs.Array() {
						if tc.Get("type").String() != "function" {
							continue
						}
						fid := tc.Get("id").String()
						functionName := tc.Get("function.name").String()
						functionArguments := tc.Get("function.arguments").String()
						node, _ = sjson.SetBytes(node, "parts."+itoa(p)+".functionCall.name", functionName)
						node, _ = sjson.SetRawBytes(
							node, "parts."+itoa(p)+".functionCall.args", []byte(functionArguments),
						)
						node, _ = sjson.SetBytes(
							node, "parts."+itoa(p)+".thoughtSignature", geminiCLIFunctionThoughtSignature,
						)
						p++
						if fid != "" {
							fIDs = append(fIDs, fid)
						}
					}
					out, _ = sjson.SetRawBytes(out, "request.contents.-1", node)

					// Append a single tool content combining name + response per function
					toolNode := []byte(`{"role":"user","parts":[]}`)
					pp := 0
					for _, fid := range fIDs {
						if name, ok := tcID2Name[fid]; ok {
							toolNode, _ = sjson.SetBytes(toolNode, "parts."+itoa(pp)+".functionResponse.name", name)
							resp := toolResponses[fid]
							if resp == "" {
								resp = "{}"
							}
							toolNode, _ = sjson.SetBytes(
								toolNode, "parts."+itoa(pp)+".functionResponse.response.result", []byte(resp),
							)
							pp++
						}
					}
					if pp > 0 {
						out, _ = sjson.SetRawBytes(out, "request.contents.-1", toolNode)
					}
				} else {
					out, _ = sjson.SetRawBytes(out, "request.contents.-1", node)
				}
			}
		}
	}

	// tools -> request.tools[].functionDeclarations + request.tools[].googleSearch/codeExecution/urlContext passthrough
	tools := gjson.GetBytes(rawJSON, "tools")
	if tools.IsArray() && len(tools.Array()) > 0 {
		functionToolNode := []byte(`{}`)
		hasFunction := false
		var builtinTools translatorcommon.GeminiChatBuiltinTools
		for _, t := range tools.Array() {
			if t.Get("type").String() == "function" {
				fn := t.Get("function")
				if fn.Exists() && fn.IsObject() {
					fnRaw := translatorcommon.GeminiChatFunctionSchema(fn)
					if fnRaw == nil {
						continue
					}
					fnRaw, _ = sjson.DeleteBytes(fnRaw, "strict")
					if !hasFunction {
						functionToolNode, _ = sjson.SetRawBytes(
							functionToolNode,
							"functionDeclarations",
							[]byte("[]"),
						)
					}
					tmp, errSet := sjson.SetRawBytes(functionToolNode, "functionDeclarations.-1", fnRaw)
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
			builtinTools.Add(t)
		}
		if !hasFunction {
			functionToolNode = nil
		}
		if tools := builtinTools.WithFunctionDeclarations(functionToolNode); len(tools) > 0 {
			out, _ = sjson.SetRawBytes(out, "request.tools", tools)
		}
	}

	if err := drops.Err(); err != nil {
		return nil, err
	}
	return common.AttachDefaultSafetySettings(out, "request.safetySettings"), nil
}

// itoa converts int to string without strconv import for few usages.
func itoa(i int) string { return fmt.Sprintf("%d", i) }
