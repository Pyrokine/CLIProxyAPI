// Package claude provides response translation functionality for Claude Code API compatibility.
// This package handles the conversion of backend client responses into Claude Code-compatible
// Server-Sent Events (SSE) format, implementing a sophisticated state machine that manages
// different response types including text content, thinking processes, and function calls.
// The translation ensures proper sequencing of SSE events and maintains state across
// multiple response chunks to provide a seamless streaming experience.
package claude

import (
	"bytes"
	"context"
	"fmt"
	"strings"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/cache"
	sigcompat "github.com/Pyrokine/CLIProxyAPI/v6/internal/signature"
	translatorcommon "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/common"
	geminiopenai "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/gemini/openai"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	log "github.com/sirupsen/logrus"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func formatGeminiClaudeCarrierValue(modelName, rawSignature, direction, targetKind string) string {
	if sigcompat.ProviderFromModelName(modelName) == sigcompat.ProviderGemini {
		return encodeGeminiClaudeCarrierSignature(rawSignature, direction, targetKind)
	}
	return formatClaudeSignatureValue(modelName, rawSignature)
}

func formatClaudeSignatureValue(modelName, rawSignature string) string {
	if cache.GetModelGroup(modelName) == "gemini" {
		return rawSignature
	}
	return fmt.Sprintf("%s#%s", cache.GetModelGroup(modelName), rawSignature)
}

func cacheAntigravityThinkingSignature(ctx context.Context, modelName, text, rawSignature string) {
	if text == "" || validateSignatureLength(rawSignature) != nil {
		return
	}
	var compatible bool
	switch cache.GetModelGroup(modelName) {
	case "claude":
		_, compatible = sigcompat.CompatibleAntigravityClaudeThinkingSignature(rawSignature)
	case "gemini":
		_, compatible = sigcompat.CompatibleSignatureForProvider(
			sigcompat.ProviderGemini, rawSignature, sigcompat.BlockKindGeminiModelPart,
		)
	}
	if compatible {
		cache.CacheSignatureBestEffort(cache.RequireSignatureCacheScope(ctx), modelName, text, rawSignature)
	}
}

// params holds parameters for response conversion and maintains state across streaming chunks.
// This structure tracks the current state of the response translation process to ensure
// proper sequencing of SSE events and transitions between different content types.
type params struct {
	HasFirstResponse    bool   // Indicates if the initial message_start event has been sent
	ResponseType        int    // Current response type: 0=none, 1=content, 2=thinking, 3=function
	ResponseIndex       int    // Index counter for content blocks in the streaming response
	HasFinishReason     bool   // Tracks whether a finish reason has been observed
	FinishReason        string // The finish reason string returned by the provider
	Usage               geminiopenai.GeminiUsage
	HasSentFinalEvents  bool              // Indicates if final content/message events have been sent
	HasSentMessageStop  bool              // Indicates if the terminal message_stop event has been sent
	HasToolUse          bool              // Indicates if tool use was observed in the stream
	HasContent          bool              // Tracks whether any content (text, thinking, or tool use) has been output
	ToolNameMap         map[string]string // Maps provider-facing names back to client-facing names.
	Tools               util.ClaudeGoogleToolProjections
	ToolProjection      util.ClaudeToolProjection
	ToolWireID          string
	NativeToolIDs       map[string]struct{}
	ToolStart           []byte
	ToolInput           []string
	ToolSignatures      []string
	HasSemanticContent  bool
	LastSemanticKind    string
	HasWebSearchTool    bool
	WebSearchRequests   int64
	WebSearchTextBuffer strings.Builder

	// Signature caching support
	CurrentThinkingText   strings.Builder // Accumulates thinking text for signature caching
	CurrentThinkingSigned bool            // Tracks whether the active thinking block already has its terminal signature
}

func antigravityClaudeToolUseID(modelName string, functionCall gjson.Result, nativeIDs *map[string]struct{}) string {
	if sigcompat.ProviderFromModelName(modelName) == sigcompat.ProviderGemini {
		stableID := util.GeminiClaudeToolUseID(
			functionCall.Get("id").String(),
			functionCall.Get("name").String(),
			functionCall.Get("args").Raw,
		)
		if stableID != "" {
			return stableID
		}
	} else if id := functionCall.Get("id").Str; id != "" && util.SanitizeClaudeToolID(
		id,
	) == id && !util.IsGeminiClaudeToolUseID(id) {
		if _, exists := (*nativeIDs)[id]; !exists {
			if *nativeIDs == nil {
				*nativeIDs = make(map[string]struct{})
			}
			(*nativeIDs)[id] = struct{}{}
			return id
		}
	}
	return translatorcommon.ResponseID("", "toolu_")
}

func restoreClaudeFunctionNameFromAntigravity(toolNameMap map[string]string, name string) string {
	name = translatorcommon.AntigravityUpstreamToolNameToClient(name)
	return util.RestoreSanitizedToolName(toolNameMap, name)
}

func antigravityClaudeToolProjections(original, sent []byte) (util.ClaudeGoogleToolProjections, map[string]string) {
	forward := util.SanitizedFunctionNameMap(original)
	var originalTools []gjson.Result
	if tools := gjson.GetBytes(original, "tools"); tools.IsArray() {
		originalTools = tools.Array()
	}
	projections := util.NewClaudeGoogleToolProjections(
		originalTools, nil, gjson.GetBytes(sent, "request.tools"), func(name string) string {
			return mapClaudeFunctionNameToAntigravity(forward, name)
		},
	)
	return projections, util.ReverseToolNameMap(forward)
}

// convertAntigravityResponseToClaude performs sophisticated streaming response format conversion.
// This function implements a complex state machine that translates backend client responses
// into Claude Code-compatible Server-Sent Events (SSE) format. It manages different response types
// and handles state transitions between content blocks, thinking processes, and function calls.
//
// Response type states: 0=none, 1=content, 2=thinking, 3=function
// The function maintains state across multiple calls to ensure proper SSE event sequencing.
//
// Parameters:
//   - ctx: The context for the request, used for cancellation and timeout handling
//   - modelName: 请求正文缺少 model 时使用的选定模型
//   - rawJSON: The raw JSON response from the Gemini CLI API
//   - param: A pointer to a parameter object for maintaining state between calls
//
// Returns:
//   - [][]byte: A slice of bytes, each containing a Claude Code-compatible SSE payload.
func convertAntigravityResponseToClaude(
	ctx context.Context,
	modelName string,
	originalRequestRawJSON, requestRawJSON, rawJSON []byte,
	param *any,
) [][]byte {
	rawJSON = bytes.TrimSpace(bytes.TrimPrefix(bytes.TrimSpace(rawJSON), []byte("data:")))
	param = translatorcommon.StreamState(param)
	if *param == nil {
		tools, nameMap := antigravityClaudeToolProjections(originalRequestRawJSON, requestRawJSON)
		*param = &params{Tools: tools, ToolNameMap: nameMap}
	}
	if requestModel := gjson.GetBytes(requestRawJSON, "model").String(); requestModel != "" {
		modelName = requestModel
	}

	params := (*param).(*params)
	if params.HasSentMessageStop {
		return [][]byte{}
	}
	failure := translatorcommon.GeminiClaudeTerminalError(gjson.ParseBytes(rawJSON), params.HasContent)
	previousUsage := params.Usage
	params.Usage.Update(
		translatorcommon.GeminiField(
			gjson.GetBytes(rawJSON, "response"), gjson.Result.IsObject, "cpaUsageMetadata", "cpa_usage_metadata",
		),
	)
	params.Usage.Update(
		translatorcommon.GeminiField(
			gjson.GetBytes(rawJSON, "response"), gjson.Result.IsObject, "usageMetadata", "usage_metadata",
		),
	)
	if failure == nil && params.HasSentFinalEvents && !bytes.Equal(rawJSON, []byte("[DONE]")) {
		if params.Usage != previousUsage {
			var output []byte
			appendFinalEvents(params, &output, false)
			return [][]byte{output}
		}
		return [][]byte{}
	}

	output := make([]byte, 0, 1024)
	appendEvent := func(event, payload string) {
		output = translatorcommon.AppendSSEEventString(output, event, payload, 3)
	}
	webSearchStreamMode := shouldTranslateWebSearchGrounding(originalRequestRawJSON, requestRawJSON)
	appendThinkingSignature := func(rawSignature, direction, targetKind string) {
		if rawSignature == "" || params.ResponseType != 2 {
			return
		}
		if targetKind == geminiClaudeCarrierText && (direction == geminiClaudeCarrierStandalone ||
			direction == geminiClaudeCarrierPrevious && cache.GetModelGroup(modelName) == "claude") {
			cacheAntigravityThinkingSignature(ctx, modelName, params.CurrentThinkingText.String(), rawSignature)
		}
		params.CurrentThinkingText.Reset()
		signatureValue := formatGeminiClaudeCarrierValue(
			modelName,
			rawSignature,
			direction,
			targetKind,
		)
		data, _ := sjson.SetBytes(
			[]byte(fmt.Sprintf(
				`{"type":"content_block_delta","index":%d,"delta":{"type":"signature_delta","signature":""}}`,
				params.ResponseIndex,
			)),
			"delta.signature",
			signatureValue,
		)
		appendEvent("content_block_delta", string(data))
		params.CurrentThinkingSigned = true
		params.HasContent = true
	}
	stopBlock := func() {
		appendEvent("content_block_stop", fmt.Sprintf(`{"type":"content_block_stop","index":%d}`, params.ResponseIndex))
		params.ResponseIndex++
		params.ResponseType = 0
		params.CurrentThinkingSigned = false
		params.CurrentThinkingText.Reset()
	}
	startEmptyThinkingBlock := func() {
		appendEvent(
			"content_block_start",
			fmt.Sprintf(
				`{"type":"content_block_start","index":%d,"content_block":{"type":"thinking","thinking":""}}`,
				params.ResponseIndex,
			),
		)
		params.ResponseType = 2
		params.CurrentThinkingSigned = false
		params.HasContent = true
	}
	appendCarrierSignature := func(rawSignature, direction, targetKind string) {
		if rawSignature == "" || params.ResponseType != 2 {
			return
		}
		signatureValue := formatGeminiClaudeCarrierValue(
			modelName,
			rawSignature,
			direction,
			targetKind,
		)
		data, _ := sjson.SetBytes(
			[]byte(fmt.Sprintf(
				`{"type":"content_block_delta","index":%d,"delta":{"type":"signature_delta","signature":""}}`,
				params.ResponseIndex,
			)),
			"delta.signature",
			signatureValue,
		)
		appendEvent("content_block_delta", string(data))
		params.CurrentThinkingSigned = true
		params.HasContent = true
	}
	closeCurrentBlock := func() {
		if params.ResponseType == 0 {
			return
		}
		if params.ResponseType == 3 {
			if params.ToolStart != nil {
				appendEvent("content_block_start", string(params.ToolStart))
			}
			if input := util.JoinClaudeToolArgumentChunks(params.ToolInput); input != "" {
				data, _ := sjson.SetBytes(
					[]byte(fmt.Sprintf(
						`{"type":"content_block_delta","index":%d,"delta":{"type":"input_json_delta",`+
							`"partial_json":""}}`,
						params.ResponseIndex,
					)),
					"delta.partial_json", input,
				)
				appendEvent("content_block_delta", string(data))
			}
			params.ToolStart = nil
			params.ToolInput = nil
			params.ToolProjection = util.ClaudeToolProjection{}
			params.ToolWireID = ""
		}
		stopBlock()
		for _, signature := range params.ToolSignatures {
			startEmptyThinkingBlock()
			appendCarrierSignature(signature, geminiClaudeCarrierPrevious, geminiClaudeCarrierFunction)
			stopBlock()
		}
		params.ToolSignatures = nil
	}
	if failure != nil {
		if params.ResponseType == 3 {
			closeCurrentBlock()
		}
		params.HasSentMessageStop = true
		return [][]byte{append(output, translatorcommon.SSEEventData("error", failure)...)}
	}
	if bytes.Equal(rawJSON, []byte("[DONE]")) {
		if !params.HasFinishReason {
			return nil
		}
		if params.HasFirstResponse && !params.HasContent {
			appendEvent(
				"content_block_start", fmt.Sprintf(
					`{"type":"content_block_start","index":%d,"content_block":{"type":"text","text":""}}`,
					params.ResponseIndex,
				),
			)
			params.ResponseType = 1
			params.HasContent = true
		}
		if params.HasContent {
			closeCurrentBlock()
			appendFinalEvents(params, &output, true)
			appendEvent("message_stop", `{"type":"message_stop"}`)
			params.HasSentMessageStop = true
			return [][]byte{output}
		}
		return [][]byte{}
	}
	appendPartSignature := func(rawSignature, direction, targetKind string) bool {
		if rawSignature == "" {
			return false
		}
		if params.ResponseType == 2 && !params.CurrentThinkingSigned {
			appendThinkingSignature(rawSignature, direction, targetKind)
			return false
		}
		closeCurrentBlock()
		startEmptyThinkingBlock()
		appendCarrierSignature(rawSignature, direction, targetKind)
		return true
	}

	// Initialize the streaming session with a message_start event
	// This is only sent for the very first response chunk to establish the streaming session
	if !params.HasFirstResponse {
		// Create the initial message structure with default values according to Claude Code API specification
		// This follows the Claude Code API specification for streaming message initialization
		messageStartTemplate := []byte(
			(`{"type": "message_start", "message": {"id": "", "type": "` +
				`message", "role": "assistant", "content": [], "model": "claude-3-5-sonnet-20241022", "` +
				`stop_reason": null, "stop_sequence": null, "usage": {"input_tokens": 0, "output_tokens": 0}}` +
				`}`),
		)

		// message_start 使用已收到的用量，缓存命中单独计数
		if params.Usage.Seen {
			messageStartTemplate, _ = sjson.SetBytes(
				messageStartTemplate, "message.usage.input_tokens",
				max(params.Usage.PromptTokens-params.Usage.CachedTokens, 0),
			)
			if params.Usage.HasCachedTokens {
				messageStartTemplate, _ = sjson.SetBytes(
					messageStartTemplate, "message.usage.cache_read_input_tokens", params.Usage.CachedTokens,
				)
			}
			if !webSearchStreamMode {
				messageStartTemplate, _ = sjson.SetBytes(
					messageStartTemplate, "message.usage.output_tokens", params.Usage.OutputTokens(),
				)
			}
		}

		// Override default values with actual response metadata if available from the Gemini CLI response
		if modelVersionResult := gjson.GetBytes(rawJSON, "response.modelVersion"); modelVersionResult.Exists() {
			messageStartTemplate, _ = sjson.SetBytes(
				messageStartTemplate,
				"message.model",
				modelVersionResult.String(),
			)
		}
		messageStartTemplate, _ = sjson.SetBytes(
			messageStartTemplate, "message.id",
			translatorcommon.ResponseID(gjson.GetBytes(rawJSON, "response.responseId").String(), "msg_"),
		)
		appendEvent("message_start", string(messageStartTemplate))

		params.HasFirstResponse = true
	}

	handledWebSearchGrounding := false
	if webSearchStreamMode && !params.HasWebSearchTool {
		root := gjson.ParseBytes(rawJSON)
		if groundingMetadata := antigravityGroundingMetadata(root); groundingMetadata.Exists() {
			toolUseID := newClaudeWebSearchToolUseID()
			textContent := params.WebSearchTextBuffer.String() + antigravityTextContent(root)
			params.WebSearchTextBuffer.Reset()
			params.ResponseIndex = appendClaudeWebSearchStreamBlocks(
				appendEvent, params.ResponseIndex, toolUseID, textContent, groundingMetadata,
			)
			params.HasWebSearchTool = true
			params.WebSearchRequests = 1
			params.HasContent = true
			params.ResponseType = 0
			handledWebSearchGrounding = true
		}
	}

	// Process the response parts array from the backend client
	// Each part can contain text content, thinking content, or function calls
	partsResult := gjson.GetBytes(rawJSON, "response.candidates.0.content.parts")
	if partsResult.IsArray() && webSearchStreamMode && !params.HasWebSearchTool && !handledWebSearchGrounding {
		appendWebSearchBufferedText(partsResult, &params.WebSearchTextBuffer)
	} else if partsResult.IsArray() && !handledWebSearchGrounding {
		partResults := partsResult.Array()
		for i := range partResults {
			partResult := partResults[i]

			// Extract the different types of content from each part
			partTextResult := partResult.Get("text")
			functionCallResult := translatorcommon.GeminiFunctionCall(partResult)
			thoughtSignatureResult := partResult.Get("thoughtSignature")
			if !thoughtSignatureResult.Exists() {
				thoughtSignatureResult = partResult.Get("thought_signature")
			}
			hasThoughtSignature := thoughtSignatureResult.Exists() &&
				thoughtSignatureResult.String() !=
					"" &&
				!functionCallResult.Exists()

			if hasThoughtSignature && (!partTextResult.Exists() || partTextResult.String() == "") {
				direction := geminiClaudeCarrierNext
				targetKind := geminiClaudeCarrierAny
				if params.HasSemanticContent {
					direction = geminiClaudeCarrierPrevious
					targetKind = params.LastSemanticKind
				}
				appendPartSignature(thoughtSignatureResult.String(), direction, targetKind)
				continue
			}

			// Handle text content (both regular content and thinking)
			if partTextResult.Exists() {
				partText := partTextResult.String()
				if partResult.Get("thought").Bool() {
					if partText != "" {
						params.HasSemanticContent = true
						params.LastSemanticKind = geminiClaudeCarrierText
						if params.ResponseType == 2 && params.CurrentThinkingSigned {
							closeCurrentBlock()
						}
						if params.ResponseType == 2 {
							params.CurrentThinkingText.WriteString(partText)
							data, _ := sjson.SetBytes(
								[]byte(fmt.Sprintf(
									`{"type":"content_block_delta","index":%d,"delta":{"type":`+
										`"thinking_delta","thinking":`+
										`""}}`,
									params.ResponseIndex,
								)),
								"delta.thinking",
								partText,
							)
							appendEvent("content_block_delta", string(data))
							params.HasContent = true
						} else {
							closeCurrentBlock()
							appendEvent(
								"content_block_start",
								fmt.Sprintf(
									`{"type":"content_block_start","index":%d,"content_block":{"type":`+
										`"thinking","thinking":`+
										`""}}`,
									params.ResponseIndex,
								),
							)
							params.CurrentThinkingSigned = false
							data, _ := sjson.SetBytes(
								[]byte(fmt.Sprintf(
									`{"type":"content_block_delta","index":%d,"delta":{"type":`+
										`"thinking_delta","thinking":`+
										`""}}`,
									params.ResponseIndex,
								)),
								"delta.thinking",
								partText,
							)
							appendEvent("content_block_delta", string(data))
							params.ResponseType = 2
							params.HasContent = true
							params.CurrentThinkingText.WriteString(partText)
						}
					}
					if hasThoughtSignature {
						appendThinkingSignature(
							thoughtSignatureResult.String(),
							geminiClaudeCarrierStandalone,
							geminiClaudeCarrierText,
						)
					}
				} else {
					signatureTargetsVisibleText := false
					if hasThoughtSignature {
						signatureTargetsVisibleText = appendPartSignature(
							thoughtSignatureResult.String(),
							geminiClaudeCarrierNext,
							geminiClaudeCarrierText,
						)
					}
					if params.ResponseType == 1 {
						data, _ := sjson.SetBytes(
							[]byte(fmt.Sprintf(
								`{"type":"content_block_delta","index":%d,"delta":{"type":"text_delta","text":""}}`,
								params.ResponseIndex,
							)),
							"delta.text",
							partText,
						)
						appendEvent("content_block_delta", string(data))
						params.HasContent = true
					} else if partText != "" {
						closeCurrentBlock()
						appendEvent(
							"content_block_start",
							fmt.Sprintf(
								`{"type":"content_block_start","index":%d,"content_block":{"type":"text","text":""}}`,
								params.ResponseIndex,
							),
						)
						data, _ := sjson.SetBytes(
							[]byte(fmt.Sprintf(
								`{"type":"content_block_delta","index":%d,"delta":{"type":"text_delta","text":""}}`,
								params.ResponseIndex,
							)),
							"delta.text",
							partText,
						)
						appendEvent("content_block_delta", string(data))
						params.ResponseType = 1
						params.HasContent = true
					}
					if partText != "" {
						params.HasSemanticContent = true
						params.LastSemanticKind = geminiClaudeCarrierText
						if signatureTargetsVisibleText {
							closeCurrentBlock()
						}
					}
				}
			} else if functionCallResult.Exists() {
				toolSignature := thoughtSignatureResult.String()
				name := functionCallResult.Get("name")
				wireName := name.Str
				wireID := translatorcommon.GeminiToolCallID(functionCallResult)
				continuation := functionCallResult.IsObject() && (!name.Exists() || name.Type == gjson.String) &&
					params.ResponseType == 3 && wireName == "" && (wireID == "" || wireID == params.ToolWireID)
				if !continuation && strings.TrimSpace(wireName) == "" {
					if toolSignature != "" && functionCallResult.IsObject() && len(functionCallResult.Map()) == 0 {
						appendPartSignature(toolSignature, geminiClaudeCarrierNext, geminiClaudeCarrierAny)
					}
					continue
				}
				isClaudeTarget := cache.GetModelGroup(modelName) == "claude"
				if !continuation {
					if !isClaudeTarget {
						appendPartSignature(toolSignature, geminiClaudeCarrierNext, geminiClaudeCarrierFunction)
					}
					closeCurrentBlock()
					params.ToolWireID = strings.Clone(wireID)
					params.ToolProjection = params.Tools.Exact(wireName)
					fcName := restoreClaudeFunctionNameFromAntigravity(params.ToolNameMap, wireName)
					data := []byte(fmt.Sprintf(
						`{"type":"content_block_start","index":%d,"content_block":{"type":"tool_use","id":"",`+
							`"name":"","input":{}}}`,
						params.ResponseIndex,
					))
					data, _ = sjson.SetBytes(
						data, "content_block.id", antigravityClaudeToolUseID(
							modelName,
							functionCallResult, &params.NativeToolIDs,
						),
					)
					data, _ = sjson.SetBytes(data, "content_block.name", fcName)
					if isClaudeTarget {
						// A native Claude signature belongs on the tool start, even if it arrives in a later chunk.
						params.ToolStart = data
					} else {
						appendEvent("content_block_start", string(data))
					}
					params.ResponseType = 3
					params.HasToolUse = true
					params.HasContent = true
					params.HasSemanticContent = true
					params.LastSemanticKind = geminiClaudeCarrierFunction
				}
				if toolSignature != "" {
					if isClaudeTarget {
						if !gjson.GetBytes(params.ToolStart, "content_block.signature").Exists() {
							params.ToolStart, _ = sjson.SetBytes(
								params.ToolStart, "content_block.signature",
								formatClaudeSignatureValue(modelName, toolSignature),
							)
						}
					} else if continuation {
						params.ToolSignatures = append(params.ToolSignatures, strings.Clone(toolSignature))
					}
				}
				if args := functionCallResult.Get("args"); args.Exists() {
					params.ToolInput = append(params.ToolInput, strings.Clone(params.ToolProjection.Clean(args.Raw)))
				}
			}
		}
	}

	if reason := translatorcommon.GeminiTerminalFinish(gjson.ParseBytes(rawJSON)); reason != "" {
		params.HasFinishReason = true
		params.FinishReason = strings.Clone(reason)
	}

	if webSearchStreamMode && !params.HasWebSearchTool && params.HasFinishReason &&
		params.WebSearchTextBuffer.Len() > 0 {
		appendBufferedWebSearchTextBlock(params, appendEvent)
	}

	if strings.EqualFold(params.FinishReason, "MALFORMED_FUNCTION_CALL") {
		closeCurrentBlock()
		if params.Usage.Seen {
			appendUsageDelta(params, &output, false)
		}
		appendEvent("error", translatorcommon.GeminiClaudeMalformedCallError)
		params.HasSentMessageStop = true
		return [][]byte{output}
	}
	if params.Usage.Seen && params.HasFinishReason {
		closeCurrentBlock()
		appendFinalEvents(params, &output, false)
	}

	return [][]byte{output}
}

func appendWebSearchBufferedText(partsResult gjson.Result, buffer *strings.Builder) {
	for _, partResult := range partsResult.Array() {
		if partResult.Get("thought").Bool() || translatorcommon.GeminiFunctionCall(partResult).IsObject() {
			continue
		}
		buffer.WriteString(partResult.Get("text").Str)
	}
}

func appendBufferedWebSearchTextBlock(params *params, appendEvent func(string, string)) {
	text := params.WebSearchTextBuffer.String()
	params.WebSearchTextBuffer.Reset()
	if text == "" {
		return
	}
	appendEvent(
		"content_block_start",
		fmt.Sprintf(
			`{"type":"content_block_start","index":%d,"content_block":{"type":"text","text":""}}`,
			params.ResponseIndex,
		),
	)
	data, _ := sjson.SetBytes(
		[]byte(fmt.Sprintf(
			`{"type":"content_block_delta","index":%d,"delta":{"type":"text_delta","text":""}}`,
			params.ResponseIndex,
		)),
		"delta.text",
		text,
	)
	appendEvent("content_block_delta", string(data))
	params.ResponseType = 1
	params.HasContent = true
}

func appendFinalEvents(params *params, output *[]byte, force bool) {
	if params.HasSentFinalEvents && force {
		return
	}

	if !params.Usage.Seen && !force {
		return
	}

	// Only send final events if we have actually output content
	if !params.HasContent {
		return
	}

	appendUsageDelta(params, output, !params.HasSentFinalEvents)
	params.HasSentFinalEvents = true
}

func appendUsageDelta(params *params, output *[]byte, final bool) {
	usageOutputTokens := claudeOutputTokens(&params.Usage)

	delta := []byte(fmt.Sprintf(
		`{"type":"message_delta","delta":{},"usage":{"input_tokens":%d,"output_tokens":%d}}`,
		max(params.Usage.PromptTokens-params.Usage.CachedTokens, 0), usageOutputTokens,
	))
	if final {
		delta, _ = sjson.SetBytes(delta, "delta.stop_reason", resolveStopReason(params))
		delta, _ = sjson.SetBytes(delta, "delta.stop_sequence", nil)
	}
	if params.WebSearchRequests > 0 {
		delta, _ = sjson.SetBytes(delta, "usage.server_tool_use.web_search_requests", params.WebSearchRequests)
	}
	// Add cache_read_input_tokens if cached tokens are present (indicates prompt caching is working)
	if params.Usage.HasCachedTokens {
		var err error
		delta, err = sjson.SetBytes(delta, "usage.cache_read_input_tokens", params.Usage.CachedTokens)
		if err != nil {
			log.Warnf("antigravity claude response: failed to set cache_read_input_tokens: %v", err)
		}
	}
	*output = translatorcommon.AppendSSEEventString(*output, "message_delta", string(delta), 3)
}

func claudeOutputTokens(usage *geminiopenai.GeminiUsage) int64 {
	output := usage.OutputTokens()
	if !usage.HasCandidateTokens {
		return max(output, usage.TotalTokens-usage.PromptTokens)
	}
	return output
}

func resolveStopReason(params *params) string {
	return translatorcommon.GeminiClaudeStopReason(params.FinishReason, params.HasToolUse)
}

// convertAntigravityResponseToClaudeNonStream converts a non-streaming Gemini CLI response to a non-streaming
// Claude response.
//
// Parameters:
//   - ctx: The context for the request.
//   - modelName: The name of the model.
//   - rawJSON: The raw JSON response from the Gemini CLI API.
//   - param: A pointer to a parameter object for the conversion.
//
// Returns:
//   - []byte: A Claude-compatible JSON response.
func convertAntigravityResponseToClaudeNonStream(
	ctx context.Context,
	modelName string,
	originalRequestRawJSON, requestRawJSON, rawJSON []byte,
	_ *any,
) []byte {
	tools, toolNameMap := antigravityClaudeToolProjections(originalRequestRawJSON, requestRawJSON)
	if requestModel := gjson.GetBytes(requestRawJSON, "model").String(); requestModel != "" {
		modelName = requestModel
	}

	root := gjson.ParseBytes(rawJSON)
	if failure := translatorcommon.GeminiClaudeTerminalError(root, false); failure != nil {
		return failure
	}
	var tokenUsage geminiopenai.GeminiUsage
	tokenUsage.Update(
		translatorcommon.GeminiField(
			root.Get("response"), gjson.Result.IsObject, "cpaUsageMetadata", "cpa_usage_metadata",
		),
	)
	tokenUsage.Update(
		translatorcommon.GeminiField(
			root.Get("response"), gjson.Result.IsObject, "usageMetadata", "usage_metadata",
		),
	)
	outputTokens := claudeOutputTokens(&tokenUsage)

	responseJSON := []byte((`{"id":"","type":"message","role":"assistant","model":"","content":[],"` +
		`stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":0,"output_tokens":0}}`))
	responseJSON, _ = sjson.SetBytes(
		responseJSON, "id", translatorcommon.ResponseID(root.Get("response.responseId").String(), "msg_"),
	)
	responseJSON, _ = sjson.SetBytes(responseJSON, "model", root.Get("response.modelVersion").String())
	responseJSON, _ = sjson.SetBytes(
		responseJSON, "usage.input_tokens", max(tokenUsage.PromptTokens-tokenUsage.CachedTokens, 0),
	)
	responseJSON, _ = sjson.SetBytes(responseJSON, "usage.output_tokens", outputTokens)
	// Add cache_read_input_tokens if cached tokens are present (indicates prompt caching is working)
	if tokenUsage.HasCachedTokens {
		var err error
		responseJSON, err = sjson.SetBytes(
			responseJSON,
			"usage.cache_read_input_tokens",
			tokenUsage.CachedTokens,
		)
		if err != nil {
			log.Warnf("antigravity claude response: failed to set cache_read_input_tokens: %v", err)
		}
	}

	if shouldTranslateWebSearchGrounding(originalRequestRawJSON, requestRawJSON) {
		if groundingMetadata := antigravityGroundingMetadata(root); groundingMetadata.Exists() {
			toolUseID := newClaudeWebSearchToolUseID()
			responseJSON, _ = sjson.SetRawBytes(
				responseJSON,
				"content",
				buildClaudeWebSearchContent(toolUseID, antigravityTextContent(root), groundingMetadata),
			)
			responseJSON, _ = sjson.SetBytes(responseJSON, "stop_reason", "end_turn")
			responseJSON, _ = sjson.SetBytes(responseJSON, "usage.server_tool_use.web_search_requests", 1)
			return responseJSON
		}
	}

	contentArrayInitialized := false
	ensureContentArray := func() {
		if contentArrayInitialized {
			return
		}
		responseJSON, _ = sjson.SetRawBytes(responseJSON, "content", []byte("[]"))
		contentArrayInitialized = true
	}

	parts := root.Get("response.candidates.0.content.parts")
	textBuilder := strings.Builder{}
	thinkingBuilder := strings.Builder{}
	thinkingSignature := ""
	thinkingSignatureDirection := geminiClaudeCarrierStandalone
	thinkingSignatureTargetKind := geminiClaudeCarrierText
	var nativeToolIDs map[string]struct{}
	hasToolCall := false
	hasSemanticContent := false
	lastSemanticKind := geminiClaudeCarrierAny

	flushText := func() {
		if textBuilder.Len() == 0 {
			return
		}
		ensureContentArray()
		block := []byte(`{"type":"text","text":""}`)
		block, _ = sjson.SetBytes(block, "text", textBuilder.String())
		responseJSON, _ = sjson.SetRawBytes(responseJSON, "content.-1", block)
		textBuilder.Reset()
	}

	flushThinking := func() {
		if thinkingBuilder.Len() == 0 && thinkingSignature == "" {
			return
		}
		ensureContentArray()
		block := []byte(`{"type":"thinking","thinking":""}`)
		block, _ = sjson.SetBytes(block, "thinking", thinkingBuilder.String())
		if thinkingSignature != "" {
			block, _ = sjson.SetBytes(
				block,
				"signature",
				formatGeminiClaudeCarrierValue(
					modelName,
					thinkingSignature,
					thinkingSignatureDirection,
					thinkingSignatureTargetKind,
				),
			)
		}
		responseJSON, _ = sjson.SetRawBytes(responseJSON, "content.-1", block)
		thinkingBuilder.Reset()
		thinkingSignature = ""
		thinkingSignatureDirection = geminiClaudeCarrierStandalone
		thinkingSignatureTargetKind = geminiClaudeCarrierText
	}

	appendSignatureCarrier := func(rawSignature, direction, targetKind string) {
		if rawSignature == "" {
			return
		}
		ensureContentArray()
		carrier := []byte(`{"type":"thinking","thinking":"","signature":""}`)
		carrier, _ = sjson.SetBytes(
			carrier,
			"signature",
			formatGeminiClaudeCarrierValue(modelName, rawSignature, direction, targetKind),
		)
		responseJSON, _ = sjson.SetRawBytes(responseJSON, "content.-1", carrier)
	}

	if parts.IsArray() {
		for _, part := range parts.Array() {
			sig := part.Get("thoughtSignature")
			if !sig.Exists() {
				sig = part.Get("thought_signature")
			}
			rawSignature := ""
			if sig.Exists() {
				rawSignature = sig.String()
			}

			if functionCall := translatorcommon.GeminiFunctionCall(part); functionCall.IsObject() {
				wireName := functionCall.Get("name").Str
				if strings.TrimSpace(wireName) == "" {
					if rawSignature != "" && functionCall.IsObject() && len(functionCall.Map()) == 0 {
						flushThinking()
						flushText()
						appendSignatureCarrier(rawSignature, geminiClaudeCarrierNext, geminiClaudeCarrierAny)
					}
					continue
				}
				signatureAttachedToThought := false
				isClaudeTarget := cache.GetModelGroup(modelName) == "claude"
				if !isClaudeTarget && rawSignature != "" &&
					thinkingBuilder.Len() > 0 && thinkingSignature == "" {
					thinkingSignature = rawSignature
					thinkingSignatureDirection = geminiClaudeCarrierNext
					thinkingSignatureTargetKind = geminiClaudeCarrierFunction
					signatureAttachedToThought = true
				}
				flushThinking()
				flushText()
				hasToolCall = true

				name := restoreClaudeFunctionNameFromAntigravity(toolNameMap, wireName)
				if !isClaudeTarget && rawSignature != "" && !signatureAttachedToThought {
					appendSignatureCarrier(
						rawSignature,
						geminiClaudeCarrierNext,
						geminiClaudeCarrierFunction,
					)
				}
				toolBlock := []byte(`{"type":"tool_use","id":"","name":"","input":{}}`)
				toolBlock, _ = sjson.SetBytes(
					toolBlock,
					"id",
					antigravityClaudeToolUseID(modelName, functionCall, &nativeToolIDs),
				)
				toolBlock, _ = sjson.SetBytes(toolBlock, "name", name)
				if isClaudeTarget && rawSignature != "" {
					toolBlock, _ = sjson.SetBytes(
						toolBlock,
						"signature",
						formatClaudeSignatureValue(modelName, rawSignature),
					)
				}

				if args := functionCall.Get("args"); args.Exists() && gjson.Valid(args.Raw) {
					tool := tools.Exact(functionCall.Get("name").String())
					toolBlock, _ = sjson.SetRawBytes(toolBlock, "input", []byte(tool.Clean(args.Raw)))
				}

				ensureContentArray()
				responseJSON, _ = sjson.SetRawBytes(responseJSON, "content.-1", toolBlock)
				hasSemanticContent = true
				lastSemanticKind = geminiClaudeCarrierFunction
				continue
			}

			text := part.Get("text")
			if part.Get("thought").Bool() {
				flushText()
				if thinkingSignature != "" {
					flushThinking()
				}
				if text.Exists() && text.String() != "" {
					thinkingBuilder.WriteString(text.String())
					hasSemanticContent = true
					lastSemanticKind = geminiClaudeCarrierText
				}
				if rawSignature != "" {
					if thinkingBuilder.Len() > 0 {
						thinkingSignature = rawSignature
						thinkingSignatureDirection = geminiClaudeCarrierStandalone
						thinkingSignatureTargetKind = geminiClaudeCarrierText
						cacheAntigravityThinkingSignature(ctx, modelName, thinkingBuilder.String(), rawSignature)
						flushThinking()
					} else if hasSemanticContent {
						appendSignatureCarrier(
							rawSignature,
							geminiClaudeCarrierPrevious,
							lastSemanticKind,
						)
					} else {
						appendSignatureCarrier(
							rawSignature,
							geminiClaudeCarrierNext,
							geminiClaudeCarrierAny,
						)
					}
				}
				continue
			}

			visibleSignatureCarrier := false
			if rawSignature != "" {
				if thinkingBuilder.Len() > 0 && thinkingSignature == "" {
					thinkingSignature = rawSignature
					thinkingSignatureDirection = geminiClaudeCarrierNext
					thinkingSignatureTargetKind = geminiClaudeCarrierText
					if text.String() == "" && cache.GetModelGroup(modelName) == "claude" {
						cacheAntigravityThinkingSignature(ctx, modelName, thinkingBuilder.String(), rawSignature)
					}
					flushThinking()
				} else {
					flushThinking()
					flushText()
					if text.Exists() && text.String() != "" {
						appendSignatureCarrier(
							rawSignature,
							geminiClaudeCarrierNext,
							geminiClaudeCarrierText,
						)
						visibleSignatureCarrier = true
					} else if hasSemanticContent {
						appendSignatureCarrier(
							rawSignature,
							geminiClaudeCarrierPrevious,
							lastSemanticKind,
						)
					} else {
						appendSignatureCarrier(
							rawSignature,
							geminiClaudeCarrierNext,
							geminiClaudeCarrierAny,
						)
					}
				}
			}
			if text.Exists() && text.String() != "" {
				flushThinking()
				textBuilder.WriteString(text.String())
				hasSemanticContent = true
				lastSemanticKind = geminiClaudeCarrierText
				if visibleSignatureCarrier {
					flushText()
				}
			}
		}
	}

	flushThinking()
	flushText()

	stopReason := translatorcommon.GeminiClaudeStopReason(
		translatorcommon.GeminiTerminalFinish(root), hasToolCall,
	)
	responseJSON, _ = sjson.SetBytes(responseJSON, "stop_reason", stopReason)

	if tokenUsage.PromptTokens == 0 && outputTokens == 0 {
		if !root.Get("response.usageMetadata").Exists() && !root.Get("response.cpaUsageMetadata").Exists() {
			responseJSON, _ = sjson.DeleteBytes(responseJSON, "usage")
		}
	}

	return responseJSON
}

func tokenCount(_ context.Context, count int64) []byte {
	return translatorcommon.ClaudeInputTokensJSON(count)
}
