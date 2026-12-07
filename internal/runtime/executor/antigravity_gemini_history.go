package executor

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor/helps"
	internalsignature "github.com/Pyrokine/CLIProxyAPI/v6/internal/signature"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/common"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func sanitizeAntigravityGeminiRequestSignatures(modelName string, payload []byte) []byte {
	if !antigravityUsesReasoningReplayCache(modelName) {
		return payload
	}
	payload = internalsignature.SanitizeGeminiRequestThoughtSignatures(payload, "request.contents")
	return normalizeAntigravityGeminiFunctionResponseRoles(payload)
}

func ensureAntigravityGeminiLeadingUserContent(modelName string, payload []byte) []byte {
	if util.IsClaudeModel(modelName) {
		return payload
	}
	return helps.EnsureGeminiLeadingUserContent(payload, "request.contents")
}

func ensureAntigravityGeminiTrailingUserContent(modelName string, payload []byte) []byte {
	if util.IsClaudeModel(modelName) {
		return payload
	}
	payload = helps.DropGeminiTrailingThoughtOnlyContent(payload, "request.contents")
	return helps.EnsureGeminiTrailingUserContent(payload, "request.contents")
}

func ensureAntigravityGeminiBoundaryUserContent(modelName string, payload []byte) []byte {
	payload = ensureAntigravityGeminiLeadingUserContent(modelName, payload)
	return ensureAntigravityGeminiTrailingUserContent(modelName, payload)
}

type antigravityContentEdit struct {
	index       int64
	path        string
	start       int
	end         int
	replacement []byte
}

// normalizeAntigravityGeminiFunctionResponseRoles edits each response turn in
// isolation, then splices all changed turns into the request with one body copy.
func normalizeAntigravityGeminiFunctionResponseRoles(rawJSON []byte) []byte {
	rawJSON = repairAntigravityGeminiFunctionResponseNames(rawJSON)
	contents := util.GetGJSONBytesNoCopy(rawJSON, "request.contents")
	if !contents.IsArray() {
		return rawJSON
	}
	type functionRef struct {
		id   string
		name string
	}

	edits := make([]antigravityContentEdit, 0)
	var pending []functionRef
	validOffsets := true
	contents.ForEach(
		func(contentIndex, content gjson.Result) bool {
			parts := content.Get("parts")
			if !parts.IsArray() {
				pending = nil
				return true
			}

			var calls, responses []functionRef
			var responseParts, otherParts []json.RawMessage
			partCount := 0
			hasOtherPart := false
			parts.ForEach(
				func(_, part gjson.Result) bool {
					partCount++
					switch {
					case common.GeminiFunctionCall(part).Exists():
						calls = append(
							calls, functionRef{
								id:   common.GeminiFunctionCall(part).Get("id").String(),
								name: common.GeminiFunctionCall(part).Get("name").String(),
							},
						)
					case common.GeminiFunctionResponse(part).Exists():
						responses = append(
							responses, functionRef{
								id:   common.GeminiFunctionResponse(part).Get("id").String(),
								name: common.GeminiFunctionResponse(part).Get("name").String(),
							},
						)
						responseParts = append(responseParts, json.RawMessage(part.Raw))
					default:
						hasOtherPart = true
						otherParts = append(otherParts, json.RawMessage(part.Raw))
					}
					return true
				},
			)
			if partCount == 0 {
				pending = nil
				return true
			}
			if len(calls) > 0 && len(responses) == 0 {
				pending = calls
				return true
			}
			if len(responses) == 0 {
				if hasOtherPart {
					pending = nil
				}
				return true
			}
			if len(calls) > 0 {
				pending = nil
				return true
			}

			var contentJSON []byte
			contentChanged := false
			if len(pending) > 0 {
				ordered := make([]json.RawMessage, 0, partCount)
				used := make([]bool, len(responses))
				for _, call := range pending {
					for responseIndex, response := range responses {
						if used[responseIndex] {
							continue
						}
						if (call.id != "" && response.id == call.id) ||
							(call.id == "" && call.name != "" && response.name == call.name) {
							used[responseIndex] = true
							ordered = append(ordered, responseParts[responseIndex])
							break
						}
					}
				}
				for responseIndex := range responses {
					if !used[responseIndex] {
						ordered = append(ordered, responseParts[responseIndex])
					}
				}
				ordered = append(ordered, otherParts...)
				encoded, errMarshal := json.Marshal(ordered)
				if errMarshal == nil && !bytes.Equal(encoded, []byte(parts.Raw)) {
					contentJSON = []byte(content.Raw)
					if updated, errSet := sjson.SetRawBytes(contentJSON, "parts", encoded); errSet == nil {
						contentJSON = updated
						contentChanged = true
					}
				}
			}
			pending = nil
			if !hasOtherPart && content.Get("role").String() != "model" {
				if contentJSON == nil {
					contentJSON = []byte(content.Raw)
				}
				if updated, errSet := sjson.SetBytes(contentJSON, "role", "model"); errSet == nil {
					contentJSON = updated
					contentChanged = true
				}
			}
			if !contentChanged {
				return true
			}

			start := content.Index
			end := start + len(content.Raw)
			if start < 0 || end < start || end > len(rawJSON) || !bytes.Equal(rawJSON[start:end], []byte(content.Raw)) {
				validOffsets = false
			}
			edits = append(
				edits, antigravityContentEdit{
					index:       contentIndex.Int(),
					start:       start,
					end:         end,
					replacement: contentJSON,
				},
			)
			return true
		},
	)
	return applyAntigravityIndexedEdits(rawJSON, edits, validOffsets)
}

// applyAntigravityIndexedEdits splices collected JSON fragments into the original
// request with one body copy.
func applyAntigravityIndexedEdits(rawJSON []byte, edits []antigravityContentEdit, validOffsets bool) []byte {
	if len(edits) == 0 {
		return rawJSON
	}
	if !validOffsets {
		return applyAntigravityContentEditsWithSJSON(rawJSON, edits)
	}

	finalSize := len(rawJSON)
	cursor := 0
	for _, edit := range edits {
		if edit.start < cursor {
			return applyAntigravityContentEditsWithSJSON(rawJSON, edits)
		}
		finalSize += len(edit.replacement) - (edit.end - edit.start)
		if finalSize < 0 {
			return applyAntigravityContentEditsWithSJSON(rawJSON, edits)
		}
		cursor = edit.end
	}
	out := make([]byte, 0, finalSize)
	cursor = 0
	for _, edit := range edits {
		out = append(out, rawJSON[cursor:edit.start]...)
		out = append(out, edit.replacement...)
		cursor = edit.end
	}
	return append(out, rawJSON[cursor:]...)
}

// applyAntigravityContentEditsWithSJSON preserves path semantics if a GJSON
// result cannot be proven to point into the original request bytes.
func applyAntigravityContentEditsWithSJSON(rawJSON []byte, edits []antigravityContentEdit) []byte {
	out := rawJSON
	for _, edit := range edits {
		path := edit.path
		if path == "" {
			path = fmt.Sprintf("request.contents.%d", edit.index)
		}
		if updated, errSet := sjson.SetRawBytes(out, path, edit.replacement); errSet == nil {
			out = updated
		}
	}
	return out
}

// repairAntigravityGeminiFunctionResponseNames copies missing or placeholder
// functionResponse names from the matching functionCall.
func repairAntigravityGeminiFunctionResponseNames(rawJSON []byte) []byte {
	contents := util.GetGJSONBytesNoCopy(rawJSON, "request.contents")
	if !contents.IsArray() {
		return rawJSON
	}
	callIDToName := make(map[string]string)
	edits := make([]antigravityContentEdit, 0)
	validOffsets := true
	contents.ForEach(
		func(contentIndex, content gjson.Result) bool {
			parts := content.Get("parts")
			if !parts.IsArray() {
				return true
			}
			parts.ForEach(
				func(partIndex, part gjson.Result) bool {
					if call := common.GeminiFunctionCall(part); call.Exists() {
						id := strings.TrimSpace(call.Get("id").String())
						name := strings.TrimSpace(call.Get("name").String())
						if id != "" {
							delete(callIDToName, id)
							if name != "" && name != "unknown" {
								callIDToName[id] = name
							}
						}
					}
					response := common.GeminiFunctionResponse(part)
					if !response.Exists() {
						return true
					}
					id := strings.TrimSpace(response.Get("id").String())
					name := strings.TrimSpace(response.Get("name").String())
					if id == "" || (name != "" && name != "unknown") {
						return true
					}
					realName, ok := callIDToName[id]
					if !ok {
						return true
					}
					field := "functionResponse"
					if !part.Get(field).IsObject() {
						field = "function_response"
					}
					updatedPart, errSet := sjson.SetBytes([]byte(part.Raw), field+".name", realName)
					if errSet != nil {
						return true
					}
					start := part.Index
					end := start + len(part.Raw)
					if start < 0 || end < start || end > len(rawJSON) || !bytes.Equal(
						rawJSON[start:end], []byte(part.Raw),
					) {
						validOffsets = false
					}
					edits = append(
						edits, antigravityContentEdit{
							index: contentIndex.Int(),
							path: fmt.Sprintf(
								"request.contents.%d.parts.%d", contentIndex.Int(), partIndex.Int(),
							),
							start:       start,
							end:         end,
							replacement: updatedPart,
						},
					)
					return true
				},
			)
			return true
		},
	)
	return applyAntigravityIndexedEdits(rawJSON, edits, validOffsets)
}
