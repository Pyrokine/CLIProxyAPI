package gemini

import (
	"bytes"
	"context"
	"fmt"

	translatorcommon "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/common"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// A typed nil map in the stream state means no names needed translation.
func streamToolNames(param *any, request []byte) map[string]string {
	if param == nil {
		return util.DisambiguatedToolNameMap(request)
	}
	if names, ok := (*param).(map[string]string); ok {
		return names
	}
	names := util.DisambiguatedToolNameMap(request)
	*param = names
	return names
}

// convertAntigravityResponseToGemini unwraps a response or an array of responses.
func convertAntigravityResponseToGemini(
	ctx context.Context,
	_ string,
	originalRequestRawJSON, _, rawJSON []byte,
	param *any,
) [][]byte {
	rawJSON = bytes.TrimSpace(rawJSON)
	if bytes.HasPrefix(rawJSON, []byte("data:")) {
		rawJSON = bytes.TrimSpace(rawJSON[5:])
	}

	alt := util.AltValue(ctx)
	if bytes.Equal(rawJSON, []byte("[DONE]")) {
		return nil
	}
	names := streamToolNames(param, originalRequestRawJSON)
	transform := func(root gjson.Result) []byte {
		response := root.Get("response")
		if root.Get("error").IsObject() {
			response = root
		} else if !response.IsObject() {
			return nil
		}
		return restoreGeminiFunctionNames(restoreUsageMetadata([]byte(response.Raw)), names)
	}
	root := gjson.ParseBytes(rawJSON)
	if alt == "" {
		if chunk := transform(root); len(chunk) > 0 {
			return [][]byte{chunk}
		}
		return nil
	}
	var chunks [][]byte
	for _, item := range root.Array() {
		if chunk := transform(item); len(chunk) > 0 {
			chunks = append(chunks, chunk)
		}
	}
	return [][]byte{translatorcommon.JoinRawArray(chunks)}
}

// convertAntigravityResponseToGeminiNonStream unwraps the response and restores usage and original tool names.
func convertAntigravityResponseToGeminiNonStream(
	_ context.Context,
	_ string,
	originalRequestRawJSON, _, rawJSON []byte,
	_ *any,
) []byte {
	if gjson.GetBytes(rawJSON, "error").IsObject() {
		return rawJSON
	}
	if response := gjson.GetBytes(rawJSON, "response"); response.IsObject() {
		rawJSON = restoreUsageMetadata([]byte(response.Raw))
	}
	return restoreGeminiFunctionNames(rawJSON, util.DisambiguatedToolNameMap(originalRequestRawJSON))
}

func restoreGeminiFunctionNames(chunk []byte, nameMap map[string]string) []byte {
	candidates := gjson.GetBytes(chunk, "candidates")
	for candidateIndex, candidate := range candidates.Array() {
		for partIndex, part := range translatorcommon.GeminiField(
			candidate, gjson.Result.IsArray, "content.parts",
		).Array() {
			for _, field := range []string{"functionCall", "functionResponse", "function_call", "function_response"} {
				name := part.Get(field + ".name").String()
				if name == "" {
					continue
				}
				path := fmt.Sprintf("candidates.%d.content.parts.%d.%s.name", candidateIndex, partIndex, field)
				name = translatorcommon.AntigravityUpstreamToolNameToClient(name)
				chunk, _ = sjson.SetBytes(chunk, path, util.RestoreSanitizedToolName(nameMap, name))
			}
		}
	}
	return chunk
}

func tokenCount(_ context.Context, count int64) []byte {
	return translatorcommon.GeminiTokenCountJSON(count)
}

// restoreUsageMetadata renames cpaUsageMetadata back to usageMetadata.
// The executor renames usageMetadata to cpaUsageMetadata in non-terminal chunks
// to preserve usage data while hiding it from clients that don't expect it.
// When returning standard Gemini API format, we must restore the original name.
func restoreUsageMetadata(chunk []byte) []byte {
	if cpaUsage := translatorcommon.GeminiField(
		gjson.ParseBytes(chunk), gjson.Result.IsObject, "cpaUsageMetadata", "cpa_usage_metadata",
	); cpaUsage.IsObject() {
		chunk, _ = sjson.SetRawBytes(chunk, "usageMetadata", []byte(cpaUsage.Raw))
		chunk, _ = sjson.DeleteBytes(chunk, "cpaUsageMetadata")
		chunk, _ = sjson.DeleteBytes(chunk, "cpa_usage_metadata")
	}
	return chunk
}
