// Package gemini provides in-provider request normalization for Gemini API.
// It ensures incoming requests for API version 1 beta meet minimal schema requirements
// expected by Google's Generative Language API.
//
//goland:noinspection GrazieInspection
//goland:noinspection GrazieInspection
package gemini

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/signature"
	translatorcommon "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/common"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/gemini/common"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// convertGeminiRequestToGemini normalizes requests for Gemini API version 1 beta.
//   - Adds a default role for each content if missing or invalid.
//     The first message defaults to "user", then alternates user/model when needed.
//
// It keeps the payload otherwise unchanged.
//
//goland:noinspection GrazieInspection
func convertGeminiRequestToGemini(_ string, inputRawJSON []byte, _ bool) []byte {
	rawJSON := inputRawJSON
	// Fast path: if no contents field, only attach safety settings
	contents := util.GetGJSONBytesNoCopy(rawJSON, "contents")
	if !contents.Exists() {
		return common.AttachDefaultSafetySettings(rawJSON, "safetySettings")
	}

	toolsResult := util.GetGJSONBytesNoCopy(rawJSON, "tools")
	if toolsResult.IsArray() {
		var toolItems [][]byte
		toolsChanged := false
		toolsResult.ForEach(
			func(_, toolResult gjson.Result) bool {
				tool := []byte(toolResult.Raw)
				toolChanged := false
				if declarations := toolResult.Get("functionDeclarations"); declarations.Exists() {
					tool, _ = sjson.SetRawBytes(tool, "function_declarations", []byte(declarations.Raw))
					tool, _ = sjson.DeleteBytes(tool, "functionDeclarations")
					toolChanged = true
				}

				declarations := util.GetGJSONBytesNoCopy(tool, "function_declarations")
				if declarations.IsArray() {
					var declarationItems [][]byte
					declarationsChanged := false
					declarations.ForEach(
						func(_, declarationResult gjson.Result) bool {
							declaration := []byte(declarationResult.Raw)
							if parameters := declarationResult.Get("parameters"); parameters.Exists() {
								declaration, _ = sjson.SetRawBytes(
									declaration,
									"parametersJsonSchema",
									translatorcommon.NormalizeGeminiSchema(parameters, true),
								)
								declaration, _ = sjson.DeleteBytes(declaration, "parameters")
								declarationsChanged = true
							}
							declarationItems = append(declarationItems, declaration)
							return true
						},
					)
					if declarationsChanged {
						tool, _ = sjson.SetRawBytes(
							tool,
							"function_declarations",
							translatorcommon.JoinRawArray(declarationItems),
						)
						toolChanged = true
					}
				}
				toolsChanged = toolsChanged || toolChanged
				toolItems = append(toolItems, tool)
				return true
			},
		)
		if toolsChanged {
			rawJSON, _ = sjson.SetRawBytes(rawJSON, "tools", translatorcommon.JoinRawArray(toolItems))
		}
	}

	// Walk contents and fix roles
	out := rawJSON
	previousRole := ""
	if contents.IsArray() {
		rolesChanged := false
		contents.ForEach(
			func(_, value gjson.Result) bool {
				role := normalizedGeminiContentRole(value, previousRole)
				rolesChanged = rolesChanged || role != value.Get("role").Str
				previousRole = role
				return true
			},
		)
		if rolesChanged {
			previousRole = ""
			contentItems := translatorcommon.NewRawArrayItems(contents.Get("#").Int())
			contents.ForEach(
				func(_, value gjson.Result) bool {
					role := normalizedGeminiContentRole(value, previousRole)
					item := []byte(value.Raw)
					if role != value.Get("role").Str {
						item, _ = sjson.SetBytes(item, "role", role)
					}
					previousRole = role
					contentItems = append(contentItems, item)
					return true
				},
			)
			out, _ = sjson.SetRawBytes(out, "contents", translatorcommon.JoinRawArray(contentItems))
		}
	} else {
		index := 0
		contents.ForEach(
			func(_ gjson.Result, value gjson.Result) bool {
				role := normalizedGeminiContentRole(value, previousRole)
				if role != value.Get("role").Str {
					out, _ = sjson.SetBytes(out, fmt.Sprintf("contents.%d.role", index), role)
				}
				previousRole = role
				index++
				return true
			},
		)
	}

	out = groupGeminiFunctionResponses(out)
	out = signature.SanitizeGeminiRequestThoughtSignatures(out, "contents")

	root := util.ParseGJSONBytesNoCopy(out)
	hasSchema := false
	for _, container := range []string{"generationConfig", "generation_config"} {
		for _, field := range []string{
			"responseSchema", "response_schema", "responseJsonSchema", "response_json_schema",
		} {
			hasSchema = hasSchema || root.Get(container+"."+field).Exists()
		}
	}
	if hasSchema {
		jsonSchema := translatorcommon.GeminiField(
			root, func(v gjson.Result) bool { return v.IsObject() || v.IsBool() },
			"generationConfig.responseJsonSchema", "generationConfig.response_json_schema",
			"generation_config.responseJsonSchema", "generation_config.response_json_schema",
		)
		protoSchema := translatorcommon.GeminiField(
			root, gjson.Result.IsObject,
			"generationConfig.responseSchema", "generationConfig.response_schema",
			"generation_config.responseSchema", "generation_config.response_schema",
		)
		fields := make(map[string]json.RawMessage)
		seen := make(map[string]bool)
		for _, container := range []string{"generationConfig", "generation_config"} {
			if node := root.Get(container); node.IsObject() {
				node.ForEach(
					func(key, value gjson.Result) bool {
						name := strings.ReplaceAll(strings.ToLower(key.Str), "_", "")
						if name != "responseschema" && name != "responsejsonschema" && !seen[name] {
							fields[key.Str] = json.RawMessage(value.Raw)
							seen[name] = true
						}
						return true
					},
				)
			}
		}
		if jsonSchema.Exists() {
			fields["responseJsonSchema"] = json.RawMessage(jsonSchema.Raw)
		} else if protoSchema.IsObject() {
			fields["responseJsonSchema"] = translatorcommon.NormalizeGeminiSchema(protoSchema, true)
		}
		updated, err := sjson.SetBytes(out, "generationConfig", fields)
		if err == nil {
			updated, err = sjson.DeleteBytes(updated, "generation_config")
		}
		if err != nil {
			log.WithError(err).Warn("Gemini response schema aliases could not be normalized")
		} else {
			out = updated
		}
	}

	// Backfill empty functionResponse.name from the preceding functionCall.name.
	// Amp may send function responses with empty names; the Gemini API rejects these.
	out = backfillEmptyFunctionResponseNames(out)
	for contentIndex, content := range translatorcommon.GeminiField(
		util.ParseGJSONBytesNoCopy(out), gjson.Result.IsArray, "contents",
	).Array() {
		for partIndex, part := range translatorcommon.GeminiField(content, gjson.Result.IsArray, "parts").Array() {
			if field := geminiFunctionResponseField(part); field != "" {
				path := fmt.Sprintf("contents.%d.parts.%d.%s.response", contentIndex, partIndex, field)
				out = translatorcommon.SetGeminiFunctionResponseResult(out, path, part.Get(field+".response"))
			}
		}
	}
	out = common.CleanToolSchemas(out)

	out = common.AttachDefaultSafetySettings(out, "safetySettings")
	return out
}

// groupGeminiFunctionResponses keeps parallel results together without crossing an invalid content boundary.
func groupGeminiFunctionResponses(body []byte) []byte {
	root := util.GetGJSONBytesNoCopy(body, "contents")
	if !root.IsArray() {
		return body
	}
	contents := root.Array()
	var output [][]byte
	copied := 0
	for i := 0; i < len(contents); i++ {
		model := contents[i]
		if model.Get("role").Str != "model" {
			continue
		}
		var calls []gjson.Result
		for _, part := range translatorcommon.GeminiField(model, gjson.Result.IsArray, "parts").Array() {
			if call := translatorcommon.GeminiFunctionCall(part); call.IsObject() {
				calls = append(calls, call)
			}
		}
		if len(calls) == 0 {
			continue
		}
		end := i + 1
		hasResponse := false
		for ; end < len(contents); end++ {
			content := contents[end]
			parts := content.Get("parts")
			if content.Get("role").Str != "user" || !parts.IsArray() || !parts.Get("0").Exists() ||
				slices.ContainsFunc(
					parts.Array(), func(part gjson.Result) bool {
						return translatorcommon.GeminiFunctionCall(part).Exists()
					},
				) {
				break
			}
			hasResponse = hasResponse || translatorcommon.ContentHasGeminiFunctionResponse([]byte(content.Raw))
		}
		if !hasResponse {
			continue
		}
		run := contents[i:end]
		raw := make([][]byte, 0, len(run))
		for _, content := range run {
			raw = append(raw, []byte(content.Raw))
		}
		aligned := translatorcommon.SplitGeminiFunctionResponseTurns(raw)
		if len(aligned) > 1 {
			parts := gjson.GetBytes(aligned[1], "parts").Array()
			if ordered := orderGeminiFunctionResponses(parts, calls); ordered != nil {
				aligned[1], _ = sjson.SetRawBytes(aligned[1], "parts", translatorcommon.JoinRawArray(ordered))
			}
		}
		changed := len(aligned) != len(run)
		if !changed {
			for j, content := range aligned {
				if string(content) != run[j].Raw {
					changed = true
					break
				}
			}
		}
		if changed {
			for _, content := range contents[copied:i] {
				output = append(output, []byte(content.Raw))
			}
			output = append(output, aligned...)
			copied = end
		}
		i = end - 1
	}
	if copied == 0 {
		return body
	}
	for _, content := range contents[copied:] {
		output = append(output, []byte(content.Raw))
	}
	if updated, err := sjson.SetRawBytes(body, "contents", translatorcommon.JoinRawArray(output)); err == nil {
		return updated
	}
	return body
}

func orderGeminiFunctionResponses(parts, calls []gjson.Result) [][]byte {
	if len(parts) < 2 || len(calls) < 2 {
		return nil
	}
	type identity struct{ id, name string }
	key := func(node gjson.Result) identity {
		return identity{translatorcommon.GeminiToolCallID(node), strings.TrimSpace(node.Get("name").Str)}
	}
	byIdentity := make(map[identity][]int, len(parts))
	byID := make(map[identity][]int, len(parts))
	byName := make(map[identity][]int, len(parts))
	for i, part := range parts {
		response := translatorcommon.GeminiFunctionResponse(part)
		if !response.IsObject() {
			return nil
		}
		k := key(response)
		if k.id != "" && k.name != "" {
			byIdentity[k] = append(byIdentity[k], i)
		}
		if k.id != "" {
			id := identity{id: k.id}
			byID[id] = append(byID[id], i)
		}
		if k.name != "" {
			name := identity{name: k.name}
			byName[name] = append(byName[name], i)
		}
	}
	used := make([]bool, len(parts))
	ordered := make([]int, len(calls))
	for i := range ordered {
		ordered[i] = -1
	}
	for pass, pool := range []map[identity][]int{byIdentity, byID, byName} {
		for i, call := range calls {
			if ordered[i] >= 0 {
				continue
			}
			k := key(call)
			switch pass {
			case 1:
				k.name = ""
			case 2:
				k.id = ""
			}
			queue := pool[k]
			for len(queue) > 0 && used[queue[0]] {
				queue = queue[1:]
			}
			if len(queue) > 0 {
				ordered[i], used[queue[0]] = queue[0], true
				pool[k] = queue[1:]
			}
		}
	}
	pos := 0
	for i := range parts {
		if used[i] {
			continue
		}
		for pos < len(calls) && ordered[pos] >= 0 {
			pos++
		}
		if pos == len(calls) {
			ordered = append(ordered, i)
		} else {
			ordered[pos] = i
		}
	}
	var result [][]byte
	index := 0
	for _, partIndex := range ordered {
		if partIndex < 0 {
			continue
		}
		if result == nil && partIndex != index {
			result = make([][]byte, 0, len(parts))
			for _, part := range parts[:index] {
				result = append(result, []byte(part.Raw))
			}
		}
		if result != nil {
			result = append(result, []byte(parts[partIndex].Raw))
		}
		index++
	}
	return result
}

// backfillEmptyFunctionResponseNames walks the contents array and for each
// model turn containing functionCall parts, records the call names in order.
// For the immediately following user/function turn containing functionResponse
// parts, any empty name is replaced with the corresponding call name.
func backfillEmptyFunctionResponseNames(data []byte) []byte {
	contents := util.GetGJSONBytesNoCopy(data, "contents")
	if !contents.IsArray() {
		return data
	}
	canBatch := contents.IsArray()
	if canBatch {
		contents.ForEach(
			func(_, content gjson.Result) bool {
				parts := content.Get("parts")
				if parts.Exists() && !parts.IsArray() {
					canBatch = false
					return false
				}
				return true
			},
		)
	}
	if !canBatch {
		return backfillEmptyFunctionResponseNamesLegacy(data, contents)
	}
	needsBackfill, excessResponseIndexes := geminiFunctionResponseNamesNeedBackfill(contents)
	if !needsBackfill {
		for _, contentIndex := range excessResponseIndexes {
			log.Debugf("more function responses than calls at contents[%d], skipping name backfill", contentIndex)
		}
		return data
	}

	changed := false
	contentItems := translatorcommon.NewRawArrayItems(contents.Get("#").Int())
	var pendingCallNames []string
	var pendingCallNamesByID map[string]string
	contents.ForEach(
		func(contentIdx, content gjson.Result) bool {
			role := translatorcommon.GeminiContentRole(content)
			contentRaw := []byte(content.Raw)
			if role == "model" {
				pendingCallNames, pendingCallNamesByID = geminiFunctionCallNames(content.Get("parts"))
				contentItems = append(contentItems, contentRaw)
				return true
			}

			if len(pendingCallNames) > 0 {
				responseIndex := 0
				partsChanged := false
				partItems := make([][]byte, 0, 4)
				translatorcommon.GeminiField(content, gjson.Result.IsArray, "parts").ForEach(
					func(_, part gjson.Result) bool {
						partRaw := []byte(part.Raw)
						if field := geminiFunctionResponseField(part); field != "" {
							name := part.Get(field + ".name").String()
							if strings.TrimSpace(name) == "" {
								nameToUse := ""
								if id := translatorcommon.GeminiToolCallID(part.Get(field)); id != "" {
									nameToUse = pendingCallNamesByID[id]
								} else if responseIndex < len(pendingCallNames) {
									nameToUse = pendingCallNames[responseIndex]
								}
								if nameToUse != "" {
									partRaw, _ = sjson.SetBytes(
										partRaw,
										field+".name",
										nameToUse,
									)
									partsChanged = true
								} else {
									log.Debugf(
										"more function responses than calls at contents[%d], skipping name backfill",
										contentIdx.Int(),
									)
								}
							}
							responseIndex++
						}
						partItems = append(partItems, partRaw)
						return true
					},
				)
				if partsChanged {
					contentRaw, _ = sjson.SetRawBytes(
						contentRaw,
						"parts",
						translatorcommon.JoinRawArray(partItems),
					)
					changed = true
				}
				pendingCallNames = nil
			}
			contentItems = append(contentItems, contentRaw)
			return true
		},
	)

	if !changed {
		return data
	}
	out, errSetContents := sjson.SetRawBytes(
		data,
		"contents",
		translatorcommon.JoinRawArray(contentItems),
	)
	if errSetContents != nil {
		return data
	}
	return out
}

func geminiFunctionResponseNamesNeedBackfill(contents gjson.Result) (bool, []int64) {
	var pendingCallNames []string
	var excessResponseIndexes []int64
	needsBackfill := false
	contents.ForEach(
		func(contentIdx, content gjson.Result) bool {
			if translatorcommon.GeminiContentRole(content) == "model" {
				var names []string
				translatorcommon.GeminiField(content, gjson.Result.IsArray, "parts").ForEach(
					func(_, part gjson.Result) bool {
						if call := translatorcommon.GeminiFunctionCall(part); call.IsObject() {
							names = append(names, call.Get("name").Str)
						}
						return true
					},
				)
				pendingCallNames = names
				return true
			}
			if len(pendingCallNames) == 0 {
				return true
			}
			responseIndex := 0
			translatorcommon.GeminiField(content, gjson.Result.IsArray, "parts").ForEach(
				func(_, part gjson.Result) bool {
					if field := geminiFunctionResponseField(part); field != "" {
						if strings.TrimSpace(part.Get(field+".name").String()) == "" {
							if responseIndex < len(pendingCallNames) {
								needsBackfill = true
								return false
							}
							excessResponseIndexes = append(excessResponseIndexes, contentIdx.Int())
						}
						responseIndex++
					}
					return true
				},
			)
			pendingCallNames = nil
			return !needsBackfill
		},
	)
	return needsBackfill, excessResponseIndexes
}

func backfillEmptyFunctionResponseNamesLegacy(data []byte, contents gjson.Result) []byte {
	out := data
	var pendingCallNames []string
	var pendingCallNamesByID map[string]string
	contents.ForEach(
		func(contentIdx, content gjson.Result) bool {
			if translatorcommon.GeminiContentRole(content) == "model" {
				pendingCallNames, pendingCallNamesByID = geminiFunctionCallNames(content.Get("parts"))
				return true
			}
			if len(pendingCallNames) > 0 {
				responseIndex := 0
				translatorcommon.GeminiField(content, gjson.Result.IsArray, "parts").ForEach(
					func(partIdx, part gjson.Result) bool {
						if field := geminiFunctionResponseField(part); field != "" {
							if strings.TrimSpace(part.Get(field+".name").String()) == "" {
								nameToUse := ""
								if id := translatorcommon.GeminiToolCallID(part.Get(field)); id != "" {
									nameToUse = pendingCallNamesByID[id]
								} else if responseIndex < len(pendingCallNames) {
									nameToUse = pendingCallNames[responseIndex]
								}
								if nameToUse != "" {
									path := fmt.Sprintf(
										"contents.%d.parts.%d.%s.name",
										contentIdx.Int(),
										partIdx.Int(),
										field,
									)
									out, _ = sjson.SetBytes(out, path, nameToUse)
								} else {
									log.Debugf(
										"more function responses than calls at contents[%d], skipping name backfill",
										contentIdx.Int(),
									)
								}
							}
							responseIndex++
						}
						return true
					},
				)
				pendingCallNames = nil
			}
			return true
		},
	)
	return out
}

func normalizedGeminiContentRole(content gjson.Result, previousRole string) string {
	switch role := strings.ToLower(strings.TrimSpace(content.Get("role").Str)); role {
	case "assistant":
		return "model"
	case "user", "model":
		return role
	}
	if translatorcommon.ContentHasGeminiFunctionResponse([]byte(content.Raw)) || previousRole != "user" {
		return "user"
	}
	return "model"
}

func geminiFunctionResponseField(part gjson.Result) string {
	for _, name := range []string{"functionResponse", "function_response"} {
		if part.Get(name).IsObject() {
			return name
		}
	}
	return ""
}

func geminiFunctionCallNames(parts gjson.Result) ([]string, map[string]string) {
	if !parts.IsArray() {
		return nil, nil
	}
	var names []string
	byID := make(map[string]string)
	parts.ForEach(
		func(_, part gjson.Result) bool {
			if call := translatorcommon.GeminiFunctionCall(part); call.IsObject() {
				name := call.Get("name").Str
				names = append(names, name)
				if id := translatorcommon.GeminiToolCallID(call); id != "" {
					byID[id] = name
				}
			}
			return true
		},
	)
	return names, byID
}
