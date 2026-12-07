// Package gemini provides request translation functionality for Gemini to Antigravity API compatibility.
// It handles parsing and transforming Gemini API requests into Antigravity API format,
// extracting model information, system instructions, message contents, and tool declarations.
// The package performs JSON data transformation to ensure compatibility
// between Gemini API format and Antigravity API's expected format.
//
//goland:noinspection GrazieInspection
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

// convertAntigravityResponseToGemini parses and transforms an Antigravity API request into Gemini API format.
// It extracts the model name, system instruction, message contents, and tool declarations
// from the raw JSON request and returns them in the format expected by the Gemini API.
// The function performs the following transformations:
// 1. Extracts the response data from the request
// 2. Handles alternative response formats
// 3. Processes array responses by extracting individual response objects
//
// Parameters:
//   - ctx: The context for the request, used for cancellation and timeout handling
//   - modelName: The name of the model to use for the request (unused in current implementation)
//   - rawJSON: The raw JSON request data from the Antigravity API
//   - param: A pointer to a parameter object for the conversion (unused in current implementation)
//
// Returns:
//   - [][]byte: The transformed response data in Gemini API format.
func convertAntigravityResponseToGemini(
	ctx context.Context,
	_ string,
	originalRequestRawJSON, _, rawJSON []byte,
	_ *any,
) [][]byte {
	rawJSON = bytes.TrimSpace(rawJSON)
	if bytes.HasPrefix(rawJSON, []byte("data:")) {
		rawJSON = bytes.TrimSpace(rawJSON[5:])
	}

	alt := util.AltValue(ctx)
	if bytes.Equal(rawJSON, []byte("[DONE]")) {
		return nil
	}
	transform := func(root gjson.Result) []byte {
		response := root.Get("response")
		if root.Get("error").IsObject() {
			response = root
		} else if !response.IsObject() {
			return nil
		}
		chunk := restoreGeminiFunctionNames(restoreUsageMetadata([]byte(response.Raw)), originalRequestRawJSON)
		return chunk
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

// convertAntigravityResponseToGeminiNonStream converts a non-streaming Antigravity request to a non-streaming
// Gemini response.
// This function processes the complete Antigravity request and transforms it into a single Gemini-compatible
// JSON response. It extracts the response data from the request and returns it in the expected format.
//
// Parameters:
//   - ctx: The context for the request, used for cancellation and timeout handling
//   - modelName: The name of the model being used for the response (unused in current implementation)
//   - rawJSON: The raw JSON request data from the Antigravity API
//   - param: A pointer to a parameter object for the conversion (unused in current implementation)
//
// Returns:
//   - []byte: A Gemini-compatible JSON response containing the response data.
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
	out := restoreGeminiFunctionNames(rawJSON, originalRequestRawJSON)

	return out
}

func restoreGeminiFunctionNames(chunk, originalRequestRawJSON []byte) []byte {
	nameMap := util.DisambiguatedToolNameMap(originalRequestRawJSON)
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
