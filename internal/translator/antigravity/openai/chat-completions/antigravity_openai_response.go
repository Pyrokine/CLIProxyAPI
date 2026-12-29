// Package chat_completions provides response translation functionality for Gemini CLI to OpenAI API compatibility.
// This package handles the conversion of Gemini CLI API responses into OpenAI Chat Completions-compatible
// JSON format, transforming streaming events and non-streaming responses into the format
// expected by OpenAI API clients. It supports both streaming and non-streaming modes,
// handling text content, tool calls, reasoning content, and usage metadata appropriately.
package chat_completions

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	log "github.com/sirupsen/logrus"

	translatorcommon "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/common"
	geminichat "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/gemini/openai/chat-completions"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// convertCliResponseToOpenAIChatParams holds parameters for response conversion.
type convertCliResponseToOpenAIChatParams struct {
	UnixTimestamp        int64
	FunctionIndex        int
	ImageIndex           int
	UpstreamFinishReason string // Caches the upstream finish reason for final chunk
	SanitizedNameMap     map[string]string
	LastChunk            []byte
	Usage                []byte
	TerminalSent         bool
	SawToolCall          bool // Tracks if any tool call was seen in the entire stream
}

// functionCallIDCounter provides a process-wide unique counter for function call identifiers.
var functionCallIDCounter atomic.Uint64

func restoreOpenAIFunctionNameFromAntigravity(toolNameMap map[string]string, name string) string {
	name = translatorcommon.AntigravityUpstreamToolNameToClient(name)
	return util.RestoreSanitizedToolName(toolNameMap, name)
}

// convertAntigravityResponseToOpenAI translates a single chunk of a streaming response from the
// Gemini CLI API format to the OpenAI Chat Completions streaming format.
// It processes various Gemini CLI event types and transforms them into OpenAI-compatible JSON responses.
// The function handles text content, tool calls, reasoning content, and usage metadata, outputting
// responses that match the OpenAI API format. It supports incremental updates for streaming responses.
//
// Parameters:
//   - ctx: The context for the request, used for cancellation and timeout handling
//   - modelName: The name of the model being used for the response (unused in current implementation)
//   - rawJSON: The raw JSON response from the Gemini CLI API
//   - param: A pointer to a parameter object for maintaining state between calls
//
// Returns:
//   - [][]byte: A slice of OpenAI-compatible JSON responses
func convertAntigravityResponseToOpenAI(
	_ context.Context,
	_ string,
	originalRequestRawJSON, _ []byte,
	rawJSON []byte,
	param *any,
) [][]byte {
	rawJSON = bytes.TrimSpace(bytes.TrimPrefix(bytes.TrimSpace(rawJSON), []byte("data:")))
	param = translatorcommon.StreamState(param)
	if *param == nil {
		*param = &convertCliResponseToOpenAIChatParams{
			UnixTimestamp:    0,
			FunctionIndex:    0,
			SanitizedNameMap: util.DisambiguatedToolNameMap(originalRequestRawJSON),
		}
	}
	if (*param).(*convertCliResponseToOpenAIChatParams).SanitizedNameMap == nil {
		(*param).(*convertCliResponseToOpenAIChatParams).SanitizedNameMap =
			util.DisambiguatedToolNameMap(originalRequestRawJSON)
	}

	params := (*param).(*convertCliResponseToOpenAIChatParams)
	if params.TerminalSent {
		return nil
	}
	if bytes.Equal(bytes.TrimSpace(bytes.TrimPrefix(rawJSON, []byte("data:"))), []byte("[DONE]")) {
		if len(params.LastChunk) == 0 || params.UpstreamFinishReason == "" {
			return nil
		}
		terminal := append([]byte(nil), params.LastChunk...)
		return [][]byte{finishAntigravityOpenAIChunk(terminal, params)}
	}

	// Initialize the OpenAI SSE template.
	template := []byte((`{"id":"","object":"chat.completion.chunk","created":12345,"model":"model","choices":[` +
		`{"index":0,"delta":{"role":null,"content":null,"reasoning_content":null},"` +
		`finish_reason":null,"native_finish_reason":null}]}`))

	if len(params.LastChunk) > 0 {
		for _, field := range []string{"id", "model"} {
			template, _ = sjson.SetBytes(template, field, gjson.GetBytes(params.LastChunk, field).String())
		}
	}

	template = translatorcommon.SetWrappedGeminiChatIdentity(template, rawJSON, &params.UnixTimestamp)

	// Cache the finish reason - do NOT set it in output yet (will be set on final chunk)
	if reason := translatorcommon.GeminiTerminalFinish(gjson.ParseBytes(rawJSON)); reason != "" {
		params.UpstreamFinishReason = strings.Clone(reason)
	}

	// Extract and set usage metadata (token counts).
	responseRoot := gjson.GetBytes(rawJSON, "response")
	usageResult := translatorcommon.GeminiField(responseRoot, gjson.Result.IsObject, "usageMetadata", "usage_metadata")
	filteredUsage := !usageResult.IsObject()
	if filteredUsage {
		usageResult = translatorcommon.GeminiField(
			responseRoot, gjson.Result.IsObject, "cpaUsageMetadata", "cpa_usage_metadata",
		)
	}
	usageResult = translatorcommon.NormalizeGeminiUsage(usageResult)
	if usageResult.Exists() {
		cachedTokenCount := usageResult.Get("cachedContentTokenCount").Int()
		template, _ = sjson.SetBytes(
			template, "usage.completion_tokens",
			usageResult.Get("candidatesTokenCount").Int()+usageResult.Get("thoughtsTokenCount").Int(),
		)
		template = translatorcommon.SetGeminiChatUsageDetails(template, usageResult)
		// Include cached token count if present (indicates prompt caching is working)
		if usageResult.Get("cachedContentTokenCount").Exists() {
			var err error
			template, err = sjson.SetBytes(
				template,
				"usage.prompt_tokens_details.cached_tokens",
				cachedTokenCount,
			)
			if err != nil {
				log.Warnf("antigravity openai response: failed to set cached_tokens: %v", err)
			}
		}
	}

	if usageResult.Exists() && len(usageResult.Map()) > 0 {
		params.Usage = []byte(gjson.GetBytes(template, "usage").Raw)
	}
	if filteredUsage {
		template, _ = sjson.DeleteBytes(template, "usage")
	}

	// Process the main content part of the response.
	partsResult := gjson.GetBytes(rawJSON, "response.candidates.0.content.parts")
	if len(partsResult.Array()) > 0 || params.UpstreamFinishReason != "" || len(usageResult.Map()) > 0 {
		params.LastChunk = append([]byte(nil), template...)
	}
	if partsResult.IsArray() {
		partResults := partsResult.Array()
		for i := range partResults {
			partResult := partResults[i]
			partTextResult := partResult.Get("text")
			if !partTextResult.Exists() {
				partTextResult = partResult.Get("audioTranscription.text")
			}
			functionCallResult := translatorcommon.GeminiFunctionCall(partResult)
			thoughtSignatureResult := partResult.Get("thoughtSignature")
			if !thoughtSignatureResult.Exists() {
				thoughtSignatureResult = partResult.Get("thought_signature")
			}
			inlineDataResult := translatorcommon.GeminiField(
				partResult, gjson.Result.IsObject, "inlineData", "inline_data",
			)

			hasThoughtSignature := thoughtSignatureResult.Exists() && thoughtSignatureResult.String() != ""
			hasContentPayload := partTextResult.Exists() || functionCallResult.Exists() ||
				inlineDataResult.Exists()

			// Ignore encrypted thoughtSignature but keep any actual content in the same part.
			if hasThoughtSignature && !hasContentPayload {
				continue
			}

			if partTextResult.Exists() {
				textContent := partTextResult.String()

				// Handle text content, distinguishing between regular content and reasoning/thoughts.
				if partResult.Get("thought").Bool() {
					current := gjson.GetBytes(template, "choices.0.delta.reasoning_content").String()
					template, _ = sjson.SetBytes(
						template, "choices.0.delta.reasoning_content", current+textContent,
					)
				} else {
					current := gjson.GetBytes(template, "choices.0.delta.content").String()
					template, _ = sjson.SetBytes(template, "choices.0.delta.content", current+textContent)
				}
				template, _ = sjson.SetBytes(template, "choices.0.delta.role", "assistant")
			} else if functionCallResult.Exists() {
				params.SawToolCall = true
				functionCallIndex := params.FunctionIndex
				params.FunctionIndex++
				if !gjson.GetBytes(template, "choices.0.delta.tool_calls").IsArray() {
					template, _ = sjson.SetRawBytes(template, "choices.0.delta.tool_calls", []byte(`[]`))
				}

				fcName := restoreOpenAIFunctionNameFromAntigravity(
					params.SanitizedNameMap, functionCallResult.Get("name").String(),
				)
				callID := translatorcommon.GeminiToolCallID(functionCallResult)
				if callID == "" {
					callID = fmt.Sprintf("%s-%d-%d", fcName, time.Now().UnixNano(), functionCallIDCounter.Add(1))
				}
				functionCallTemplate := translatorcommon.GeminiChatStreamToolCall(
					callID, fcName, functionCallIndex, functionCallResult.Get("args"),
				)
				template, _ = sjson.SetBytes(template, "choices.0.delta.role", "assistant")
				template, _ = sjson.SetRawBytes(template, "choices.0.delta.tool_calls.-1", functionCallTemplate)
			} else if inlineDataResult.Exists() && !partResult.Get("thought").Bool() {
				imageURL := translatorcommon.GeminiInlineImageURL(inlineDataResult)
				if imageURL == "" {
					continue
				}
				template = translatorcommon.AppendGeminiChatStreamImage(
					template, partResult, imageURL, params.ImageIndex,
				)
				params.ImageIndex++
			}
		}
	}

	if params.UpstreamFinishReason != "" && !filteredUsage {
		terminal := finishAntigravityOpenAIChunk(params.LastChunk, params)
		if gjson.GetBytes(template, "choices.0.delta.role").String() == "assistant" {
			template, _ = sjson.DeleteBytes(template, "usage")
			return [][]byte{template, terminal}
		}
		return [][]byte{terminal}
	}

	return [][]byte{template}
}

func finishAntigravityOpenAIChunk(template []byte, params *convertCliResponseToOpenAIChatParams) []byte {
	finishReason := geminichat.GeminiChatFinishReason(params.UpstreamFinishReason, params.SawToolCall)
	template, _ = sjson.SetRawBytes(template, "choices.0.delta", []byte(`{}`))
	template, _ = sjson.SetBytes(template, "choices.0.finish_reason", finishReason)
	if params.UpstreamFinishReason != "" {
		template, _ = sjson.SetBytes(
			template, "choices.0.native_finish_reason", strings.ToLower(params.UpstreamFinishReason),
		)
	}
	if len(params.Usage) > 0 {
		template, _ = sjson.SetRawBytes(template, "usage", params.Usage)
	}
	params.TerminalSent = true
	params.LastChunk = nil
	params.Usage = nil
	return template
}

// convertAntigravityResponseToOpenAINonStream converts a non-streaming Gemini CLI response to a non-streaming
// OpenAI response.
// This function processes the complete Gemini CLI response and transforms it into a single OpenAI-compatible
// JSON response. It handles message content, tool calls, reasoning content, and usage metadata, combining all
// the information into a single response that matches the OpenAI API format.
//
// Parameters:
//   - ctx: The context for the request, used for cancellation and timeout handling
//   - modelName: The name of the model being used for the response
//   - rawJSON: The raw JSON response from the Gemini CLI API
//   - param: A pointer to a parameter object for the conversion
//
// Returns:
//   - []byte: An OpenAI-compatible JSON response containing all message content and metadata
func convertAntigravityResponseToOpenAINonStream(
	ctx context.Context,
	modelName string,
	originalRequestRawJSON, requestRawJSON, rawJSON []byte,
	param *any,
) []byte {
	responseResult := gjson.GetBytes(rawJSON, "response")
	if responseResult.Exists() {
		responseJSON := restoreAntigravityOpenAIFunctionNames(
			[]byte(responseResult.Raw),
			originalRequestRawJSON,
		)
		return geminichat.ConvertGeminiResponseToOpenAINonStream(
			ctx,
			modelName,
			nil,
			requestRawJSON,
			responseJSON,
			param,
		)
	}
	return []byte{}
}

func restoreAntigravityOpenAIFunctionNames(rawJSON, originalRequestRawJSON []byte) []byte {
	nameMap := util.DisambiguatedToolNameMap(originalRequestRawJSON)
	for candidateIndex, candidate := range gjson.GetBytes(rawJSON, "candidates").Array() {
		for partIndex, part := range translatorcommon.GeminiField(
			candidate, gjson.Result.IsArray, "content.parts",
		).Array() {
			for _, field := range []string{"functionCall", "function_call", "functionResponse", "function_response"} {
				tool := part.Get(field)
				if !tool.IsObject() {
					continue
				}
				nameResult := tool.Get("name")
				name := nameResult.String()
				if name == "" {
					continue
				}
				restoredName := restoreOpenAIFunctionNameFromAntigravity(nameMap, name)
				if nameResult.Type == gjson.String && restoredName == name {
					continue
				}
				path := fmt.Sprintf(
					"candidates.%d.content.parts.%d.%s.name",
					candidateIndex,
					partIndex,
					field,
				)
				rawJSON, _ = sjson.SetBytes(rawJSON, path, restoredName)
			}
		}
	}
	return rawJSON
}
