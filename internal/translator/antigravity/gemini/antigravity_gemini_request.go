// Package gemini provides request translation functionality for Gemini CLI to Gemini API compatibility.
// It handles parsing and transforming Gemini CLI API requests into Gemini API format,
// extracting model information, system instructions, message contents, and tool declarations.
// The package performs JSON data transformation to ensure compatibility
// between Gemini CLI API format and Gemini API's expected format.
//
//goland:noinspection GrazieInspection
package gemini

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/signature"
	translatorcommon "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/common"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/gemini/common"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// ConvertGeminiRequestToAntigravity parses and transforms a Gemini CLI API request into Gemini API format.
// It extracts the model name, system instruction, message contents, and tool declarations
// from the raw JSON request and returns them in the format expected by the Gemini API.
// The function performs the following transformations:
// 1. Extracts the model information from the request
// 2. Restructures the JSON to match Gemini API format
// 3. Converts system instructions to the expected format
// 4. Fixes CLI tool response format and grouping
//
// Parameters:
//   - modelName: The name of the model to use for the request (unused in current implementation)
//   - rawJSON: The raw JSON request data from the Gemini CLI API
//   - stream: A boolean indicating if the request is for a streaming response (unused in current implementation)
//
// Returns:
//   - []byte: The transformed request data in Gemini API format
func ConvertGeminiRequestToAntigravity(modelName string, inputRawJSON []byte, _ bool) []byte {
	rawJSON := inputRawJSON
	functionNameMap := util.SanitizedFunctionNameMap(inputRawJSON)
	// Keep the envelope in []byte form. Round-tripping through string copies the
	// entire request, which dominates allocations for large inline data. Fill the
	// small envelope fields first so the payload is only spliced in once.
	envelope, _ := sjson.SetBytes([]byte(`{"project":"","request":{},"model":""}`), "model", modelName)
	rawJSON, _ = sjson.SetRawBytes(envelope, "request", rawJSON)
	if util.GetGJSONBytesNoCopy(rawJSON, "request.model").Exists() {
		rawJSON, _ = sjson.DeleteBytes(rawJSON, "request.model")
	}

	rawJSON = translatorcommon.EnsureClaudeToolIDs(modelName, rawJSON)
	fixedJSON, errFixCLIToolResponse := fixCLIToolResponse(rawJSON)
	if errFixCLIToolResponse != nil {
		return []byte{}
	}
	rawJSON = fixedJSON

	canonicalSystem := util.GetGJSONBytesNoCopy(rawJSON, "request.systemInstruction")
	if alternate := util.GetGJSONBytesNoCopy(rawJSON, "request.system_instruction"); alternate.Exists() {
		if !canonicalSystem.IsObject() && alternate.IsObject() {
			rawJSON, _ = sjson.SetRawBytes(rawJSON, "request.systemInstruction", []byte(alternate.Raw))
			canonicalSystem = alternate
		}
		rawJSON, _ = sjson.DeleteBytes(rawJSON, "request.system_instruction")
	}
	if canonicalSystem.Exists() && canonicalSystem.Type == gjson.Null {
		rawJSON, _ = sjson.DeleteBytes(rawJSON, "request.systemInstruction")
	}

	rawJSON = normalizeGeminiGenerationConfigResponseSchema(rawJSON)

	// Normalize roles in request.contents: default to valid values if missing/invalid.
	// The contents array is only materialized when a role actually changes; copying
	// every content up front duplicates the whole payload for large inline data.
	contents := util.GetGJSONBytesNoCopy(rawJSON, "request.contents")
	if contents.IsArray() && geminiContentRolesNeedNormalization(contents) {
		contentItems := translatorcommon.NewRawArrayItems(contents.Get("#").Int())
		previousRole := ""
		contents.ForEach(
			func(_, value gjson.Result) bool {
				role := strings.ToLower(strings.TrimSpace(value.Get("role").String()))
				if role == "assistant" {
					role = "model"
				}
				content := []byte(value.Raw)
				if role != "user" && role != "model" {
					if translatorcommon.ContentHasGeminiFunctionResponse(content) {
						role = "user"
					} else if previousRole == "" || previousRole == "model" {
						role = "user"
					} else {
						role = "model"
					}
				}
				if role != value.Get("role").String() {
					content, _ = sjson.SetBytes(content, "role", role)
				}
				previousRole = role
				contentItems = append(contentItems, content)
				return true
			},
		)
		rawJSON, _ = sjson.SetRawBytes(
			rawJSON,
			"request.contents",
			translatorcommon.JoinRawArray(contentItems),
		)
	}

	toolsResult := util.GetGJSONBytesNoCopy(rawJSON, "request.tools")
	if toolsResult.IsArray() {
		seenFunctionNames := make(map[string]struct{})
		toolsChanged := false
		var toolItems [][]byte
		toolsResult.ForEach(
			func(toolIndex, tool gjson.Result) bool {
				toolJSON := []byte(tool.Raw)
				toolChanged := false
				for _, key := range []string{"functionDeclarations", "function_declarations"} {
					declarations := tool.Get(key)
					if !declarations.IsArray() {
						continue
					}

					declarationsChanged := false
					var declarationItems [][]byte
					declarations.ForEach(
						func(_, declaration gjson.Result) bool {
							nameResult := declaration.Get("name")
							originalName := nameResult.String()
							mappedName := mapGeminiFunctionNameToAntigravity(functionNameMap, originalName)
							if mappedName != "" {
								if _, exists := seenFunctionNames[mappedName]; exists {
									declarationsChanged = true
									return true
								}
								seenFunctionNames[mappedName] = struct{}{}
							}

							declarationJSON := []byte(declaration.Raw)
							if nameResult.Type != gjson.String || mappedName != originalName {
								declarationJSON, _ = sjson.SetBytes(declarationJSON, "name", mappedName)
								declarationsChanged = true
							}
							if parameters := declaration.Get("parameters"); parameters.IsObject() {
								declarationJSON, _ = sjson.DeleteBytes(declarationJSON, "parameters_json_schema")
								declarationJSON, _ = sjson.SetRawBytes(
									declarationJSON,
									"parametersJsonSchema",
									translatorcommon.NormalizeGeminiSchema(parameters, true),
								)
								declarationJSON, _ = sjson.DeleteBytes(declarationJSON, "parameters")
								declarationsChanged = true
							}
							declarationItems = append(declarationItems, declarationJSON)
							return true
						},
					)
					if declarationsChanged {
						var errSet error
						toolJSON, errSet = sjson.SetRawBytes(
							toolJSON,
							key,
							translatorcommon.JoinRawArray(declarationItems),
						)
						if errSet != nil {
							log.Warnf(
								"failed to normalize function declarations in tool %d: %v", toolIndex.Int(), errSet,
							)
						} else {
							toolChanged = true
						}
					}
				}
				toolsChanged = toolsChanged || toolChanged
				toolItems = append(toolItems, toolJSON)
				return true
			},
		)
		if toolsChanged {
			rawJSON, _ = sjson.SetRawBytes(
				rawJSON,
				"request.tools",
				translatorcommon.JoinRawArray(toolItems),
			)
		}
		rawJSON = removeEmptyGeminiFunctionTools(rawJSON)
	}
	rawJSON = rewriteGeminiFunctionNames(rawJSON, functionNameMap)
	rawJSON = translatorcommon.NormalizeAntigravityMedia(rawJSON)
	rawJSON = sanitizeAntigravityGeminiSignaturesForModel(rawJSON, modelName)

	return common.AttachDefaultSafetySettings(rawJSON, "request.safetySettings")
}

func normalizeGeminiGenerationConfigResponseSchema(rawJSON []byte) []byte {
	containers := []string{"request.generationConfig", "request.generation_config"}
	schemaKeys := []string{"responseSchema", "response_schema", "responseJsonSchema", "response_json_schema"}

	selectedContainer := ""
	selectedSchema := gjson.Result{}
	var protoSchema bool
	for _, container := range containers {
		if !util.GetGJSONBytesNoCopy(rawJSON, container).Exists() {
			continue
		}
		for _, schemaKey := range schemaKeys {
			if schema := util.GetGJSONBytesNoCopy(rawJSON, container+"."+schemaKey); schema.Type != gjson.Null {
				selectedContainer = container
				selectedSchema = schema
				protoSchema = schemaKey == "responseSchema" || schemaKey == "response_schema"
				break
			}
		}
		if selectedSchema.Exists() {
			break
		}
	}
	if !selectedSchema.Exists() {
		return rawJSON
	}

	targetContainer := selectedContainer
	if util.GetGJSONBytesNoCopy(rawJSON, containers[0]).Exists() {
		targetContainer = containers[0]
	}
	cleanedSchema := util.CleanJSONSchemaForAntigravityResponse(
		string(
			translatorcommon.NormalizeGeminiSchema(
				selectedSchema, protoSchema,
			),
		),
	)
	rawJSON, _ = sjson.SetRawBytes(rawJSON, targetContainer+".responseSchema", []byte(cleanedSchema))
	for _, container := range containers {
		for _, schemaKey := range schemaKeys {
			path := container + "." + schemaKey
			if path != targetContainer+".responseSchema" {
				rawJSON, _ = sjson.DeleteBytes(rawJSON, path)
			}
		}
	}
	return rawJSON
}

func geminiContentRolesNeedNormalization(contents gjson.Result) bool {
	needsNormalization := false
	contents.ForEach(
		func(_, value gjson.Result) bool {
			role := value.Get("role").String()
			if role != "user" && role != "model" {
				needsNormalization = true
				return false
			}
			return true
		},
	)
	return needsNormalization
}

func removeEmptyGeminiFunctionTools(rawJSON []byte) []byte {
	tools := util.GetGJSONBytesNoCopy(rawJSON, "request.tools")
	if tools.IsArray() && len(tools.Array()) == 0 {
		rawJSON, _ = sjson.DeleteBytes(rawJSON, "request.tools")
		return rawJSON
	}
	changed := false
	var cleanedTools [][]byte
	for _, tool := range tools.Array() {
		toolJSON := []byte(tool.Raw)
		if tool.IsObject() {
			for _, key := range []string{"functionDeclarations", "function_declarations"} {
				if declarations := tool.Get(key); declarations.IsArray() && len(declarations.Array()) == 0 {
					toolJSON, _ = sjson.DeleteBytes(toolJSON, key)
					changed = true
				}
			}
			if len(util.ParseGJSONBytesNoCopy(toolJSON).Map()) == 0 {
				changed = true
				continue
			}
		}
		cleanedTools = append(cleanedTools, toolJSON)
	}
	if !changed {
		return rawJSON
	}
	if len(cleanedTools) == 0 {
		rawJSON, _ = sjson.DeleteBytes(rawJSON, "request.tools")
		return rawJSON
	}
	rawJSON, _ = sjson.SetRawBytes(
		rawJSON,
		"request.tools",
		translatorcommon.JoinRawArray(cleanedTools),
	)
	return rawJSON
}

var geminiFunctionNameFields = []string{
	"functionCall",
	"functionResponse",
	"function_call",
	"function_response",
}

func mapGeminiFunctionNameToAntigravity(functionNameMap map[string]string, name string) string {
	return translatorcommon.AntigravityToolNameToUpstream(
		util.MapSanitizedFunctionName(functionNameMap, name),
	)
}

func geminiFunctionNamesNeedRewrite(contents gjson.Result, functionNameMap map[string]string) bool {
	needsRewrite := false
	contents.ForEach(
		func(_, content gjson.Result) bool {
			translatorcommon.GeminiField(content, gjson.Result.IsArray, "parts").ForEach(
				func(_, part gjson.Result) bool {
					for _, field := range geminiFunctionNameFields {
						nameResult := part.Get(field + ".name")
						name := nameResult.String()
						if name == "" {
							continue
						}
						if nameResult.Type == gjson.String && mapGeminiFunctionNameToAntigravity(
							functionNameMap, name,
						) == name {
							continue
						}
						needsRewrite = true
						return false
					}
					return true
				},
			)
			return !needsRewrite
		},
	)
	return needsRewrite
}

func rewriteGeminiFunctionNames(rawJSON []byte, functionNameMap map[string]string) []byte {
	contents := util.GetGJSONBytesNoCopy(rawJSON, "request.contents")
	canBatchContents := contents.IsArray()
	if canBatchContents {
		contents.ForEach(
			func(_, content gjson.Result) bool {
				parts := content.Get("parts")
				if parts.Exists() && !parts.IsArray() {
					canBatchContents = false
					return false
				}
				return true
			},
		)
	}
	if canBatchContents && geminiFunctionNamesNeedRewrite(contents, functionNameMap) {
		contentItems := translatorcommon.NewRawArrayItems(contents.Get("#").Int())
		contents.ForEach(
			func(_, content gjson.Result) bool {
				contentJSON := []byte(content.Raw)
				partsChanged := false
				partItems := make([][]byte, 0, 4)
				translatorcommon.GeminiField(content, gjson.Result.IsArray, "parts").ForEach(
					func(_, part gjson.Result) bool {
						partJSON := []byte(part.Raw)
						for _, field := range geminiFunctionNameFields {
							nameResult := part.Get(field + ".name")
							name := nameResult.String()
							if name == "" {
								continue
							}
							mappedName := mapGeminiFunctionNameToAntigravity(functionNameMap, name)
							if nameResult.Type == gjson.String && mappedName == name {
								continue
							}
							partJSON, _ = sjson.SetBytes(partJSON, field+".name", mappedName)
							partsChanged = true
						}
						partItems = append(partItems, partJSON)
						return true
					},
				)
				if partsChanged {
					contentJSON, _ = sjson.SetRawBytes(
						contentJSON,
						"parts",
						translatorcommon.JoinRawArray(partItems),
					)
				}
				contentItems = append(contentItems, contentJSON)
				return true
			},
		)
		rawJSON, _ = sjson.SetRawBytes(
			rawJSON,
			"request.contents",
			translatorcommon.JoinRawArray(contentItems),
		)
	} else if !canBatchContents {
		for contentIndex, content := range contents.Array() {
			for partIndex, part := range translatorcommon.GeminiField(content, gjson.Result.IsArray, "parts").Array() {
				for _, field := range geminiFunctionNameFields {
					nameResult := part.Get(field + ".name")
					name := nameResult.String()
					if name == "" {
						continue
					}
					mappedName := mapGeminiFunctionNameToAntigravity(functionNameMap, name)
					if nameResult.Type == gjson.String && mappedName == name {
						continue
					}
					path := fmt.Sprintf(
						"request.contents.%d.parts.%d.%s.name",
						contentIndex,
						partIndex,
						field,
					)
					rawJSON, _ = sjson.SetBytes(rawJSON, path, mappedName)
				}
			}
		}
	}

	for _, allowedPath := range []string{
		"request.toolConfig.functionCallingConfig.allowedFunctionNames",
		"request.tool_config.function_calling_config.allowed_function_names",
	} {
		allowedNames := util.GetGJSONBytesNoCopy(rawJSON, allowedPath)
		if !allowedNames.IsArray() {
			continue
		}
		namesChanged := false
		nameItems := make([][]byte, 0, len(allowedNames.Array()))
		allowedNames.ForEach(
			func(_, name gjson.Result) bool {
				mappedName := mapGeminiFunctionNameToAntigravity(functionNameMap, name.String())
				namesChanged = namesChanged || name.Type != gjson.String || mappedName != name.String()
				mappedNameJSON, _ := json.Marshal(mappedName)
				nameItems = append(nameItems, mappedNameJSON)
				return true
			},
		)
		if namesChanged {
			rawJSON, _ = sjson.SetRawBytes(
				rawJSON,
				allowedPath,
				translatorcommon.JoinRawArray(nameItems),
			)
		}
	}
	return rawJSON
}

func sanitizeAntigravityGeminiSignaturesForModel(rawJSON []byte, modelName string) []byte {
	switch signature.ProviderFromModelName(modelName) {
	case signature.ProviderClaude:
		return SanitizeAntigravityClaudeGeminiRequestSignatures(modelName, rawJSON)
	default:
		return signature.SanitizeGeminiRequestThoughtSignatures(rawJSON, "request.contents")
	}
}

func SanitizeAntigravityClaudeGeminiRequestSignatures(modelName string, rawJSON []byte) []byte {
	if signature.ProviderFromModelName(modelName) != signature.ProviderClaude {
		return rawJSON
	}
	contents := util.GetGJSONBytesNoCopy(rawJSON, "request.contents")
	if !contents.IsArray() {
		return rawJSON
	}

	contentsChanged := false
	droppedModel := false
	contentItems := translatorcommon.NewRawArrayItems(contents.Get("#").Int())
	contents.ForEach(
		func(_, content gjson.Result) bool {
			parts := content.Get("parts")
			if !parts.IsArray() {
				contentItems = append(contentItems, []byte(content.Raw))
				return true
			}

			isModelTurn := translatorcommon.GeminiContentRole(content) == "model"
			partsChanged := false
			partItems := translatorcommon.NewRawArrayItems(parts.Get("#").Int())
			parts.ForEach(
				func(_, part gjson.Result) bool {
					partJSON := []byte(part.Raw)
					rawSignature, _ := antigravityGeminiSignatureField(part)
					if translatorcommon.GeminiFunctionResponse(part).IsObject() || !isModelTurn {
						partJSON = deleteAntigravityGeminiSignatureFields(partJSON)
						partsChanged = partsChanged || string(partJSON) != part.Raw
						partItems = append(partItems, partJSON)
						return true
					}

					if part.Get("thought").Bool() {
						normalized, compatible := signature.CompatibleAntigravityClaudeThinkingSignature(rawSignature)
						if !compatible || strings.TrimSpace(part.Get("text").String()) == "" {
							partsChanged = true
							return true
						}
						if !hasNormalizedAntigravityGeminiSignature(part, normalized) {
							partJSON = deleteAntigravityGeminiSignatureFields(partJSON)
							partJSON, _ = sjson.SetBytes(partJSON, "thoughtSignature", normalized)
							partsChanged = true
						}
						partItems = append(partItems, partJSON)
						return true
					}

					partJSON = deleteAntigravityGeminiSignatureFields(partJSON)
					partsChanged = partsChanged || string(partJSON) != part.Raw
					if hasAntigravityGeminiContentPart(gjson.ParseBytes(partJSON)) {
						partItems = append(partItems, partJSON)
						return true
					}
					partsChanged = true
					return true
				},
			)

			if len(partItems) == 0 {
				contentsChanged = true
				droppedModel = droppedModel || isModelTurn
				return true
			}
			contentJSON := []byte(content.Raw)
			if partsChanged {
				contentJSON, _ = sjson.SetRawBytes(contentJSON, "parts", translatorcommon.JoinRawArray(partItems))
				contentsChanged = true
			}
			if droppedModel && len(contentItems) > 0 && translatorcommon.GeminiContentRole(content) == "user" &&
				!translatorcommon.ContentHasGeminiFunctionResponse(contentJSON) {
				previous := gjson.ParseBytes(contentItems[len(contentItems)-1])
				plain := true
				content.ForEach(
					func(key, _ gjson.Result) bool {
						plain = plain && (key.Str == "role" || key.Str == "parts")
						return plain
					},
				)
				if plain && translatorcommon.GeminiContentRole(previous) == "user" && previous.Get("parts").IsArray() &&
					!translatorcommon.ContentHasGeminiFunctionResponse([]byte(previous.Raw)) {
					merged := translatorcommon.MergeAdjacentGeminiUserContents(
						[][]byte{
							[]byte(previous.Raw), contentJSON,
						},
					)
					if len(merged) == 1 {
						contentItems[len(contentItems)-1] = merged[0]
						droppedModel = false
						return true
					}
				}
			}
			droppedModel = false
			contentItems = append(contentItems, contentJSON)
			return true
		},
	)

	if !contentsChanged {
		return rawJSON
	}
	updated, errSet := sjson.SetRawBytes(rawJSON, "request.contents", translatorcommon.JoinRawArray(contentItems))
	if errSet != nil {
		return rawJSON
	}
	return updated
}

var antigravityGeminiSignaturePaths = []string{
	"thoughtSignature",
	"thought_signature",
	"functionCall.thoughtSignature",
	"functionCall.thought_signature",
	"function_call.thoughtSignature",
	"function_call.thought_signature",
	"functionResponse.thoughtSignature",
	"functionResponse.thought_signature",
	"function_response.thoughtSignature",
	"function_response.thought_signature",
	"extra_content.google.thought_signature",
	"extra_content.google.thoughtSignature",
	"extraContent.google.thought_signature",
	"extraContent.google.thoughtSignature",
}

func antigravityGeminiSignatureField(part gjson.Result) (string, bool) {
	hasField := false
	first := ""
	for _, path := range antigravityGeminiSignaturePaths {
		value := part.Get(path)
		hasField = hasField || value.Exists()
		if value.Type != gjson.String || strings.TrimSpace(value.Str) == "" {
			continue
		}
		if first == "" {
			first = value.Str
		}
		if _, compatible := signature.CompatibleAntigravityClaudeThinkingSignature(value.Str); compatible {
			return value.Str, true
		}
	}
	return first, hasField
}

func hasNormalizedAntigravityGeminiSignature(part gjson.Result, signatureValue string) bool {
	canonicalCount := 0
	part.ForEach(
		func(key, _ gjson.Result) bool {
			if key.String() == "thoughtSignature" {
				canonicalCount++
			}
			return true
		},
	)
	if canonicalCount != 1 || part.Get("thoughtSignature").String() != signatureValue {
		return false
	}
	for _, path := range antigravityGeminiSignaturePaths[1:] {
		if antigravityGeminiSignaturePathExists(part, path) {
			return false
		}
	}
	return true
}

func antigravityGeminiSignaturePathExists(object gjson.Result, path string) bool {
	if !object.IsObject() {
		return false
	}
	head, next, nested := strings.Cut(path, ".")
	found := false
	object.ForEach(
		func(key, value gjson.Result) bool {
			found = key.Str == head && (!nested || antigravityGeminiSignaturePathExists(value, next))
			return !found
		},
	)
	return found
}

func hasAntigravityGeminiContentPart(part gjson.Result) bool {
	for _, path := range []string{
		"text", "inlineData", "inline_data", "fileData", "file_data", "functionCall", "function_call",
		"functionResponse", "function_response", "executableCode", "executable_code", "codeExecutionResult",
		"code_execution_result",
	} {
		if part.Get(path).Exists() {
			return true
		}
	}
	return false
}

func deleteAntigravityGeminiSignatureFields(part []byte) []byte {
	var strip func(gjson.Result, []string) []byte
	strip = func(object gjson.Result, paths []string) []byte {
		if !object.IsObject() {
			return []byte(object.Raw)
		}
		var fields [][]byte
		changed := false
		object.ForEach(
			func(key, value gjson.Result) bool {
				var nested []string
				for _, path := range paths {
					head, rest, hasRest := strings.Cut(path, ".")
					if key.String() != head {
						continue
					}
					if !hasRest {
						changed = true
						return true
					}
					nested = append(nested, rest)
				}
				raw := []byte(value.Raw)
				if len(nested) > 0 {
					raw = strip(value, nested)
					if string(raw) != value.Raw {
						changed = true
						if string(raw) == "{}" &&
							(key.Str == "google" || key.Str == "extra_content" || key.Str == "extraContent") {
							return true
						}
					}
				}
				field := append([]byte(key.Raw), ':')
				fields = append(fields, append(field, raw...))
				return true
			},
		)
		if !changed {
			return []byte(object.Raw)
		}
		out := []byte{'{'}
		for index, field := range fields {
			if index > 0 {
				out = append(out, ',')
			}
			out = append(out, field...)
		}
		return append(out, '}')
	}
	return strip(gjson.ParseBytes(part), antigravityGeminiSignaturePaths)
}

type functionCallRef struct {
	id   string
	name string
}

func normalizeAntigravityInlineDataPart(part gjson.Result) ([]byte, bool) {
	inlineData := translatorcommon.GeminiField(part, gjson.Result.IsObject, "inlineData", "inline_data")
	if !inlineData.Exists() {
		return nil, false
	}
	data := inlineData.Get("data").String()
	if data == "" {
		return nil, false
	}
	mimeType := inlineData.Get("mimeType").String()
	if mimeType == "" {
		mimeType = inlineData.Get("mime_type").String()
	}
	if mimeType == "" {
		mimeType = "image/png"
	}
	out := []byte(`{"inlineData":{"mimeType":"","data":""}}`)
	out, _ = sjson.SetBytes(out, "inlineData.mimeType", mimeType)
	out, _ = sjson.SetBytes(out, "inlineData.data", data)
	return out, true
}

func attachInlineDataToFunctionResponse(response gjson.Result, images [][]byte) gjson.Result {
	if len(images) == 0 {
		return response
	}
	path := "functionResponse.parts.-1"
	if !response.Get("functionResponse").IsObject() {
		path = "function_response.parts.-1"
	}
	target := []byte(response.Raw)
	for _, image := range images {
		target, _ = sjson.SetRawBytes(target, path, image)
	}
	return gjson.ParseBytes(target)
}

func collectFunctionResponsesWithSiblingInlineData(parts gjson.Result) ([]gjson.Result, [][]byte) {
	var responses []gjson.Result
	var otherParts, leadingImages [][]byte
	parts.ForEach(
		func(_, part gjson.Result) bool {
			if translatorcommon.GeminiFunctionResponse(part).Exists() {
				responses = append(responses, attachInlineDataToFunctionResponse(part, leadingImages))
				leadingImages = nil
				return true
			}
			if image, ok := normalizeAntigravityInlineDataPart(part); ok {
				if last := len(responses) - 1; last >= 0 {
					responses[last] = attachInlineDataToFunctionResponse(responses[last], [][]byte{image})
				} else {
					leadingImages = append(leadingImages, image)
				}
			} else {
				otherParts = append(otherParts, []byte(part.Raw))
			}
			return true
		},
	)
	return responses, otherParts
}

func selectFunctionResponses(calls []functionCallRef, responses []gjson.Result) []gjson.Result {
	if len(calls) == 0 || len(responses) < len(calls) {
		return nil
	}
	byID := make(map[string][]gjson.Result)
	byName := make(map[string][]gjson.Result)
	for _, call := range calls {
		if call.id != "" {
			byID[call.id] = nil
		}
	}
	for _, response := range responses {
		ref := translatorcommon.GeminiFunctionResponse(response)
		if id := translatorcommon.GeminiToolCallID(ref); id != "" {
			if queue, exists := byID[id]; exists {
				byID[id] = append(queue, response)
				continue
			}
		}
		name := strings.TrimSpace(ref.Get("name").String())
		byName[name] = append(byName[name], response)
	}

	// ID-bearing calls only accept their own results. Legacy ID-less calls use names and then unnamed results.
	ordered := make([]gjson.Result, 0, len(calls))
	for _, call := range calls {
		queue, key := byID, call.id
		if key == "" {
			queue, key = byName, strings.TrimSpace(call.name)
			if len(queue[key]) == 0 {
				key = ""
			}
		}
		items := queue[key]
		if len(items) == 0 {
			return nil
		}
		ordered = append(ordered, items[0])
		queue[key] = items[1:]
	}
	return ordered
}

// parseFunctionResponseRaw attempts to normalize a function response part into a JSON object string.
// Falls back to a minimal "functionResponse" object when parsing fails.
// fallbackName is used when the response's own name is empty.
func parseFunctionResponseRaw(response gjson.Result, fallbackName string) string {
	field := "functionResponse"
	funcResp := response.Get(field)
	if !funcResp.IsObject() {
		field = "function_response"
		funcResp = response.Get(field)
	}
	if response.IsObject() && gjson.Valid(response.Raw) {
		raw := response.Raw
		if strings.TrimSpace(funcResp.Get("name").String()) == "" && fallbackName != "" {
			updated, _ := sjson.SetBytes([]byte(raw), field+".name", fallbackName)
			raw = string(updated)
		}
		return string(
			translatorcommon.SetGeminiFunctionResponseResult(
				[]byte(raw), field+".response", funcResp.Get("response"),
			),
		)
	}

	log.Debugf("parse function response failed, using fallback")
	if funcResp.Exists() {
		fr := []byte(`{"functionResponse":{"name":"","response":{"result":""}}}`)
		name := funcResp.Get("name").String()
		if strings.TrimSpace(name) == "" {
			name = fallbackName
		}
		fr, _ = sjson.SetBytes(fr, "functionResponse.name", name)
		fr, _ = sjson.SetBytes(fr, "functionResponse.response.result", funcResp.Get("response").String())
		if id := funcResp.Get("id").String(); id != "" {
			fr, _ = sjson.SetBytes(fr, "functionResponse.id", id)
		}
		return string(fr)
	}

	useName := fallbackName
	if useName == "" {
		useName = "unknown"
	}
	fr := []byte(`{"functionResponse":{"name":"","response":{"result":""}}}`)
	fr, _ = sjson.SetBytes(fr, "functionResponse.name", useName)
	fr, _ = sjson.SetBytes(fr, "functionResponse.response.result", response.String())
	return string(fr)
}

func hasFunctionResponseParts(parts gjson.Result) bool {
	if !parts.IsArray() {
		return false
	}
	for _, part := range parts.Array() {
		if translatorcommon.GeminiFunctionResponse(part).IsObject() {
			return true
		}
	}
	return false
}

// fixCLIToolResponse groups each model turn's results before its ordinary user parts.
func fixCLIToolResponse(input []byte) ([]byte, error) {
	contents := util.GetGJSONBytesNoCopy(input, "request.contents")
	if !contents.IsArray() {
		return input, fmt.Errorf("contents must be an array")
	}

	needsGrouping := false
	contents.ForEach(
		func(_, content gjson.Result) bool {
			needsGrouping = !content.IsObject() || hasFunctionResponseParts(content.Get("parts"))
			return !needsGrouping
		},
	)
	if contents.IsArray() && !needsGrouping {
		return input, nil
	}

	contentItems := translatorcommon.NewRawArrayItems(contents.Get("#").Int())
	var pendingCalls []functionCallRef
	var collectedResponses []gjson.Result
	var deferredUserContents [][]byte
	flush := func() {
		ordered := selectFunctionResponses(pendingCalls, collectedResponses)
		if len(ordered) > 0 {
			parts := make([][]byte, 0, len(ordered))
			for i, response := range ordered {
				parts = append(parts, []byte(parseFunctionResponseRaw(response, pendingCalls[i].name)))
			}
			turn, _ := sjson.SetRawBytes(
				[]byte(`{"parts":[],"role":"function"}`), "parts", translatorcommon.JoinRawArray(parts),
			)
			contentItems = append(contentItems, turn)
		}
		contentItems = append(contentItems, deferredUserContents...)
		pendingCalls = nil
		collectedResponses = nil
		deferredUserContents = nil
	}

	contents.ForEach(
		func(_, value gjson.Result) bool {
			if !value.IsObject() {
				flush()
				log.Warn("failed to parse content")
				return true
			}
			role := translatorcommon.GeminiContentRole(value)
			parts := value.Get("parts")
			content := []byte(value.Raw)
			if hasFunctionResponseParts(parts) {
				responses, otherParts := collectFunctionResponsesWithSiblingInlineData(parts)
				if len(pendingCalls) > 0 {
					collectedResponses = append(collectedResponses, responses...)
				}
				if len(otherParts) == 0 {
					return true
				}
				var err error
				content, err = sjson.SetBytes(content, "role", "user")
				if err == nil {
					content, err = sjson.SetRawBytes(content, "parts", translatorcommon.JoinRawArray(otherParts))
				}
				if err != nil {
					log.WithError(err).Warn("failed to preserve ordinary parts beside function responses")
					return true
				}
			} else if role == "model" || (role != "user" && role != "") || parts.Get("#").Int() == 0 ||
				(role == "" && (parts.Get("#(functionCall)").Exists() || parts.Get("#(function_call)").Exists())) {
				flush()
				if role != "user" {
					parts.ForEach(
						func(_, part gjson.Result) bool {
							if call := translatorcommon.GeminiFunctionCall(part); call.IsObject() {
								pendingCalls = append(
									pendingCalls, functionCallRef{
										id: translatorcommon.GeminiToolCallID(call), name: call.Get("name").String(),
									},
								)
							}
							return true
						},
					)
					if len(pendingCalls) > 0 && role != "model" {
						content, _ = sjson.SetBytes(content, "role", "model")
					}
				}
				contentItems = append(contentItems, content)
				return true
			}
			if len(pendingCalls) > 0 {
				deferredUserContents = append(deferredUserContents, content)
			} else {
				contentItems = append(contentItems, content)
			}
			return true
		},
	)
	flush()

	return sjson.SetRawBytes(input, "request.contents", translatorcommon.JoinRawArray(contentItems))
}
