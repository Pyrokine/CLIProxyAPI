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

	translatorcommon "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/common"
	geminichat "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/gemini/openai/chat-completions"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// convertCliResponseToOpenAIChatParams holds parameters for response conversion.
type convertCliResponseToOpenAIChatParams struct {
	UnixTimestamp        int64
	FunctionIndex        int
	ImageIndex           int
	SawToolCall          bool
	UpstreamFinishReason string
}

// functionCallIDCounter provides a process-wide unique counter for function call identifiers.
var functionCallIDCounter atomic.Uint64

// convertCliResponseToOpenAI translates a single chunk of a streaming response from the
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
func convertCliResponseToOpenAI(_ context.Context, _ string, _, _, rawJSON []byte, param *any) [][]byte {
	rawJSON = translatorcommon.SSEFramePayload(rawJSON)
	param = translatorcommon.StreamState(param)
	if *param == nil {
		*param = &convertCliResponseToOpenAIChatParams{
			UnixTimestamp: 0,
			FunctionIndex: 0,
		}
	}

	if bytes.Equal(rawJSON, []byte("[DONE]")) {
		return [][]byte{}
	}

	// Initialize the OpenAI SSE template.
	template := []byte((`{"id":"","object":"chat.completion.chunk","created":12345,"model":"model","choices":[` +
		`{"index":0,"delta":{"role":null,"content":null,"reasoning_content":null,"tool_calls":null},"` +
		`finish_reason":null,"native_finish_reason":null}]}`))

	params := (*param).(*convertCliResponseToOpenAIChatParams)
	template = translatorcommon.SetWrappedGeminiChatIdentity(template, rawJSON, &params.UnixTimestamp)

	if finishReasonResult := gjson.GetBytes(
		rawJSON, "response.candidates.0.finishReason",
	); finishReasonResult.Exists() {
		params.UpstreamFinishReason = strings.ToUpper(finishReasonResult.String())
	}
	if stopReasonResult := gjson.GetBytes(
		rawJSON, "response.stop_reason",
	); stopReasonResult.Exists() && stopReasonResult.String() != "" {
		params.UpstreamFinishReason = strings.ToUpper(stopReasonResult.String())
	}

	// Extract and set usage metadata (token counts).
	if usageResult := gjson.GetBytes(rawJSON, "response.usageMetadata"); usageResult.Exists() {
		cachedTokenCount := usageResult.Get("cachedContentTokenCount").Int()
		if candidatesTokenCountResult := usageResult.Get("candidatesTokenCount"); candidatesTokenCountResult.Exists() {
			template, _ = sjson.SetBytes(template, "usage.completion_tokens", candidatesTokenCountResult.Int())
		}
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
				log.Warnf("gemini-cli openai response: failed to set cached_tokens: %v", err)
			}
		}
	}

	// Process the main content part of the response.
	partsResult := gjson.GetBytes(rawJSON, "response.candidates.0.content.parts")
	if partsResult.IsArray() {
		partResults := partsResult.Array()
		for i := range partResults {
			partResult := partResults[i]
			partTextResult := partResult.Get("text")
			functionCallResult := partResult.Get("functionCall")
			thoughtSignatureResult := partResult.Get("thoughtSignature")
			if !thoughtSignatureResult.Exists() {
				thoughtSignatureResult = partResult.Get("thought_signature")
			}
			inlineDataResult := partResult.Get("inlineData")
			if !inlineDataResult.Exists() {
				inlineDataResult = partResult.Get("inline_data")
			}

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
					template, _ = sjson.SetBytes(template, "choices.0.delta.reasoning_content", textContent)
				} else {
					template, _ = sjson.SetBytes(template, "choices.0.delta.content", textContent)
				}
				template, _ = sjson.SetBytes(template, "choices.0.delta.role", "assistant")
			} else if functionCallResult.Exists() {
				// Handle function call content.
				params.SawToolCall = true
				toolCallsResult := gjson.GetBytes(template, "choices.0.delta.tool_calls")
				functionCallIndex := (*param).(*convertCliResponseToOpenAIChatParams).FunctionIndex
				(*param).(*convertCliResponseToOpenAIChatParams).FunctionIndex++
				if toolCallsResult.Exists() && toolCallsResult.IsArray() {
					functionCallIndex = len(toolCallsResult.Array())
				} else {
					template, _ = sjson.SetRawBytes(template, "choices.0.delta.tool_calls", []byte(`[]`))
				}

				fcName := functionCallResult.Get("name").String()
				callID := fmt.Sprintf("%s-%d-%d", fcName, time.Now().UnixNano(), functionCallIDCounter.Add(1))
				functionCallTemplate := translatorcommon.GeminiChatStreamToolCall(
					callID, fcName, functionCallIndex, functionCallResult.Get("args"),
				)
				template, _ = sjson.SetBytes(template, "choices.0.delta.role", "assistant")
				template, _ = sjson.SetRawBytes(template, "choices.0.delta.tool_calls.-1", functionCallTemplate)
			} else if inlineDataResult.Exists() {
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

	upstreamFinishReason := params.UpstreamFinishReason
	sawToolCall := params.SawToolCall
	usageExists := gjson.GetBytes(rawJSON, "response.usageMetadata").Exists()
	isFinalChunk := upstreamFinishReason != "" && usageExists

	if isFinalChunk {
		finishReason := "stop"
		if sawToolCall {
			finishReason = "tool_calls"
		} else if upstreamFinishReason == "MAX_TOKENS" {
			finishReason = "length"
		}
		template, _ = sjson.SetBytes(template, "choices.0.finish_reason", finishReason)
		template, _ = sjson.SetBytes(
			template,
			"choices.0.native_finish_reason",
			strings.ToLower(upstreamFinishReason),
		)
	}

	return [][]byte{template}
}

// convertCliResponseToOpenAINonStream converts a non-streaming Gemini CLI response to a non-streaming OpenAI response.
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
func convertCliResponseToOpenAINonStream(
	ctx context.Context,
	modelName string,
	originalRequestRawJSON, requestRawJSON, rawJSON []byte,
	param *any,
) []byte {
	responseResult := gjson.GetBytes(rawJSON, "response")
	if responseResult.Exists() {
		return geminichat.ConvertGeminiResponseToOpenAINonStream(
			ctx, modelName, originalRequestRawJSON, requestRawJSON, []byte(responseResult.Raw), param,
		)
	}
	return []byte{}
}
