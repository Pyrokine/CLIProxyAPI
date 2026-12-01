// Package chat_completions provides response translation from Claude to OpenAI Chat Completions format.
// This package handles the conversion of Claude API responses into OpenAI Chat Completions-compatible
// JSON format, transforming streaming events and non-streaming responses into the format
// expected by OpenAI API clients. It supports both streaming and non-streaming modes,
// handling text content, tool calls, reasoning content, and usage metadata appropriately.
package chat_completions

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"time"

	translatorcommon "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/common"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

var (
	dataTag = []byte("data:")
)

// convertAnthropicResponseToOpenAIParams holds parameters for response conversion
type convertAnthropicResponseToOpenAIParams struct {
	CreatedAt         int64
	ResponseID        string
	FinishReason      string
	Usage             claudeUsageTokens
	Fallbacks         translatorcommon.ClaudeFallbacks
	TrailingUsageSent bool
	// Tool calls accumulator for streaming
	ToolCallsAccumulator map[int]*toolCallAccumulator
	ToolNamesReverseMap  map[string]string
	NextToolCallIndex    int
}

type claudeUsageTokens struct {
	InputTokens              int64
	OutputTokens             int64
	CacheCreationInputTokens int64
	CacheReadInputTokens     int64
	ThinkingTokens           int64
	HasThinkingTokens        bool
	HasUsage                 bool
}

func (u *claudeUsageTokens) merge(usage gjson.Result) {
	if !usage.Exists() {
		return
	}
	u.HasUsage = true
	if inputTokens := usage.Get("input_tokens"); inputTokens.Exists() {
		u.InputTokens = inputTokens.Int()
	}
	if outputTokens := usage.Get("output_tokens"); outputTokens.Exists() {
		u.OutputTokens = outputTokens.Int()
	}
	if thinking := usage.Get("output_tokens_details.thinking_tokens"); thinking.Type == gjson.Number {
		u.ThinkingTokens, u.HasThinkingTokens = thinking.Int(), true
	}
	if cacheCreationInputTokens := usage.Get("cache_creation_input_tokens"); cacheCreationInputTokens.Exists() {
		u.CacheCreationInputTokens = cacheCreationInputTokens.Int()
	}
	if cacheReadInputTokens := usage.Get("cache_read_input_tokens"); cacheReadInputTokens.Exists() {
		u.CacheReadInputTokens = cacheReadInputTokens.Int()
	}
}

func (u *claudeUsageTokens) applyOpenAIUsage(out []byte) []byte {
	prompt := u.InputTokens + u.CacheCreationInputTokens + u.CacheReadInputTokens
	out, _ = sjson.SetBytes(out, "usage.prompt_tokens", prompt)
	out, _ = sjson.SetBytes(out, "usage.completion_tokens", u.OutputTokens)
	out, _ = sjson.SetBytes(out, "usage.total_tokens", prompt+u.OutputTokens)
	out, _ = sjson.SetBytes(out, "usage.prompt_tokens_details.cached_tokens", u.CacheReadInputTokens)
	out, _ = sjson.SetBytes(out, "usage.prompt_tokens_details.cached_creation_tokens", u.CacheCreationInputTokens)
	out, _ = sjson.SetBytes(out, "usage.prompt_tokens_details.cache_write_tokens", u.CacheCreationInputTokens)
	if u.HasThinkingTokens {
		out, _ = sjson.SetBytes(out, "usage.completion_tokens_details.reasoning_tokens", u.ThinkingTokens)
	}
	return out
}

// toolCallAccumulator holds the state for accumulating tool call data
type toolCallAccumulator struct {
	ID        string
	Name      string
	Index     int
	Arguments strings.Builder
}

// convertClaudeResponseToOpenAI converts Claude Code streaming response format to OpenAI Chat Completions format.
// This function processes various Claude Code event types and transforms them into OpenAI-compatible JSON responses.
// It handles text content, tool calls, reasoning content, and usage metadata, outputting responses that match
// the OpenAI API format. The function supports incremental updates for streaming responses.
//
// Parameters:
//   - ctx: The context for the request, used for cancellation and timeout handling
//   - modelName: The name of the model being used for the response
//   - rawJSON: The raw JSON response from the Claude Code API
//   - param: A pointer to a parameter object for maintaining state between calls
//
// Returns:
//   - [][]byte: A slice of OpenAI-compatible JSON responses
func convertClaudeResponseToOpenAI(
	_ context.Context,
	modelName string,
	originalRequestRawJSON, requestRawJSON, rawJSON []byte,
	param *any,
) [][]byte {
	if *param == nil {
		if !gjson.ValidBytes(originalRequestRawJSON) {
			originalRequestRawJSON = requestRawJSON
		}
		*param = &convertAnthropicResponseToOpenAIParams{
			CreatedAt:           0,
			ResponseID:          "",
			FinishReason:        "",
			ToolNamesReverseMap: util.ReverseToolNameMap(util.ClaudeFunctionNameMap(originalRequestRawJSON)),
		}
	}

	if !bytes.HasPrefix(rawJSON, dataTag) {
		return [][]byte{}
	}
	rawJSON = bytes.TrimSpace(rawJSON[5:])

	root := gjson.ParseBytes(rawJSON)
	eventType := root.Get("type").String()
	state := (*param).(*convertAnthropicResponseToOpenAIParams)

	// Base OpenAI streaming response template
	template := []byte((`{"id":"","object":"chat.completion.chunk","created":0,"model":"","choices":[{"index":` +
		`0,"delta":{},"finish_reason":null}]}`))

	if model := state.Fallbacks.Model(modelName); model != "" {
		template, _ = sjson.SetBytes(template, "model", model)
	}

	// Set response ID and creation time
	if (*param).(*convertAnthropicResponseToOpenAIParams).ResponseID != "" {
		template, _ = sjson.SetBytes(
			template,
			"id",
			(*param).(*convertAnthropicResponseToOpenAIParams).ResponseID,
		)
	}
	if (*param).(*convertAnthropicResponseToOpenAIParams).CreatedAt > 0 {
		template, _ = sjson.SetBytes(
			template,
			"created",
			(*param).(*convertAnthropicResponseToOpenAIParams).CreatedAt,
		)
	}

	switch eventType {
	case "message_start":
		// Initialize response with message metadata when a new message begins
		if message := root.Get("message"); message.Exists() {
			(*param).(*convertAnthropicResponseToOpenAIParams).ResponseID = message.Get("id").String()
			(*param).(*convertAnthropicResponseToOpenAIParams).CreatedAt = time.Now().Unix()

			template, _ = sjson.SetBytes(
				template,
				"id",
				(*param).(*convertAnthropicResponseToOpenAIParams).ResponseID,
			)
			state.Fallbacks.Start(requestRawJSON, message.Get("model"))
			if state.Fallbacks.Usage(message.Get("usage"), "") {
				template = state.Fallbacks.WriteMetadata(template, "choices.0.delta.")
			}
			template, _ = sjson.SetBytes(template, "model", state.Fallbacks.Model(modelName))
			template, _ = sjson.SetBytes(
				template, "created", state.CreatedAt,
			)

			// Set initial role to assistant for the response
			template, _ = sjson.SetBytes(template, "choices.0.delta.role", "assistant")

			// Initialize tool calls accumulator for tracking tool call progress
			if (*param).(*convertAnthropicResponseToOpenAIParams).ToolCallsAccumulator == nil {
				(*param).(*convertAnthropicResponseToOpenAIParams).ToolCallsAccumulator = make(
					map[int]*toolCallAccumulator,
				)
			}
			(*param).(*convertAnthropicResponseToOpenAIParams).NextToolCallIndex = 0
			(*param).(*convertAnthropicResponseToOpenAIParams).Usage.merge(message.Get("usage"))
		}
		return [][]byte{template}

	case "content_block_start":
		// Start of a content block (text, tool use, or reasoning)
		if contentBlock := root.Get("content_block"); contentBlock.Exists() {
			blockType := contentBlock.Get("type").String()
			if blockType == "fallback" && state.Fallbacks.Block(contentBlock, "", 0) {
				template, _ = sjson.SetBytes(template, "model", state.Fallbacks.Model(modelName))
				return [][]byte{state.Fallbacks.WriteMetadata(template, "choices.0.delta.")}
			}

			if blockType == "tool_use" {
				// Start of tool call - initialize accumulator to track arguments
				toolCallID := contentBlock.Get("id").String()
				toolName := util.RestoreSanitizedToolName(
					(*param).(*convertAnthropicResponseToOpenAIParams).ToolNamesReverseMap,
					contentBlock.Get("name").String(),
				)
				index := int(root.Get("index").Int())

				if (*param).(*convertAnthropicResponseToOpenAIParams).ToolCallsAccumulator == nil {
					(*param).(*convertAnthropicResponseToOpenAIParams).ToolCallsAccumulator = make(
						map[int]*toolCallAccumulator,
					)
				}

				toolCallIndex := (*param).(*convertAnthropicResponseToOpenAIParams).NextToolCallIndex
				(*param).(*convertAnthropicResponseToOpenAIParams).NextToolCallIndex++
				(*param).(*convertAnthropicResponseToOpenAIParams).ToolCallsAccumulator[index] = &toolCallAccumulator{
					ID:    toolCallID,
					Name:  toolName,
					Index: toolCallIndex,
				}

				// Don't output anything yet - wait for complete tool call
				return [][]byte{}
			}
		}
		return [][]byte{}

	case "content_block_delta":
		// Handle content delta (text, tool use arguments, or reasoning content)
		hasContent := false
		if delta := root.Get("delta"); delta.Exists() {
			deltaType := delta.Get("type").String()

			switch deltaType {
			case "text_delta":
				// Text content delta - send incremental text updates
				if text := delta.Get("text"); text.Exists() {
					template, _ = sjson.SetBytes(template, "choices.0.delta.content", text.String())
					hasContent = true
				}
			case "thinking_delta":
				// Accumulate reasoning/thinking content
				if thinking := delta.Get("thinking"); thinking.Exists() {
					template, _ = sjson.SetBytes(
						template,
						"choices.0.delta.reasoning_content",
						thinking.String(),
					)
					hasContent = true
				}
			case "input_json_delta":
				// Tool use input delta - accumulate arguments for tool calls
				if partialJSON := delta.Get("partial_json"); partialJSON.Exists() {
					index := int(root.Get("index").Int())
					if (*param).(*convertAnthropicResponseToOpenAIParams).ToolCallsAccumulator != nil {
						if accumulator,
							exists :=
							(*param).(*convertAnthropicResponseToOpenAIParams).ToolCallsAccumulator[index]; exists {
							accumulator.Arguments.WriteString(partialJSON.String())
						}
					}
				}
				// Don't output anything yet - wait for complete tool call
				return [][]byte{}
			}
		}
		if hasContent {
			return [][]byte{template}
		}
		return [][]byte{}

	case "content_block_stop":
		// End of content block - output complete tool call if it's a tool_use block
		index := int(root.Get("index").Int())
		if (*param).(*convertAnthropicResponseToOpenAIParams).ToolCallsAccumulator != nil {
			if accumulator,
				exists := (*param).(*convertAnthropicResponseToOpenAIParams).ToolCallsAccumulator[index]; exists {
				// Build complete tool call with accumulated arguments
				arguments := accumulator.Arguments.String()
				if arguments == "" {
					arguments = "{}"
				}
				template, _ = sjson.SetBytes(template, "choices.0.delta.tool_calls.0.index", accumulator.Index)
				template, _ = sjson.SetBytes(template, "choices.0.delta.tool_calls.0.id", accumulator.ID)
				template, _ = sjson.SetBytes(template, "choices.0.delta.tool_calls.0.type", "function")
				template, _ = sjson.SetBytes(
					template,
					"choices.0.delta.tool_calls.0.function.name",
					accumulator.Name,
				)
				template, _ = sjson.SetBytes(
					template,
					"choices.0.delta.tool_calls.0.function.arguments",
					arguments,
				)

				// Clean up the accumulator for this index
				delete((*param).(*convertAnthropicResponseToOpenAIParams).ToolCallsAccumulator, index)

				return [][]byte{template}
			}
		}
		return [][]byte{}

	case "message_delta":
		// Handle message-level changes including stop reason and usage
		if delta := root.Get("delta"); delta.Exists() {
			if stopReason := delta.Get("stop_reason"); stopReason.Exists() {
				(*param).(*convertAnthropicResponseToOpenAIParams).FinishReason = mapAnthropicStopReasonToOpenAI(
					stopReason.String(),
				)
				template, _ = sjson.SetBytes(
					template, "choices.0.finish_reason",
					(*param).(*convertAnthropicResponseToOpenAIParams).FinishReason,
				)
			}
		}

		// Handle usage information for token counts
		if usage := root.Get("usage"); usage.Exists() {
			if state.Fallbacks.Usage(usage, "") {
				template = state.Fallbacks.WriteMetadata(template, "choices.0.delta.")
			}
			template, _ = sjson.SetBytes(template, "model", state.Fallbacks.Model(modelName))
			state.Usage.merge(usage)
			template = state.Usage.applyOpenAIUsage(template)
		}
		return [][]byte{template}

	case "message_stop":
		if !state.Usage.HasUsage || state.TrailingUsageSent {
			return [][]byte{}
		}
		state.TrailingUsageSent = true
		template, _ = sjson.SetRawBytes(template, "choices", []byte(`[]`))
		template = state.Usage.applyOpenAIUsage(template)
		return [][]byte{template}

	case "ping":
		// Ping events for keeping connection alive - no output needed
		return [][]byte{}

	case "error":
		// Error event - format and return error response
		if errorData := root.Get("error"); errorData.Exists() {
			errorJSON := []byte(`{"error":{"message":"","type":""}}`)
			errorJSON, _ = sjson.SetBytes(errorJSON, "error.message", errorData.Get("message").String())
			errorJSON, _ = sjson.SetBytes(errorJSON, "error.type", errorData.Get("type").String())
			return [][]byte{errorJSON}
		}
		return [][]byte{}

	default:
		// Unknown event type - ignore
		return [][]byte{}
	}
}

// mapAnthropicStopReasonToOpenAI maps Anthropic stop reasons to OpenAI stop reasons
func mapAnthropicStopReasonToOpenAI(anthropicReason string) string {
	switch anthropicReason {
	case "end_turn":
		return "stop"
	case "tool_use":
		return "tool_calls"
	case "max_tokens", "model_context_window_exceeded":
		return "length"
	case "stop_sequence":
		return "stop"
	case "refusal", "sensitive":
		return "content_filter"
	default:
		return "stop"
	}
}

// convertClaudeResponseToOpenAINonStream converts a non-streaming Claude Code response to a non-streaming OpenAI
// response.
// This function processes the complete Claude Code response and transforms it into a single OpenAI-compatible
// JSON response. It handles message content, tool calls, reasoning content, and usage metadata, combining all
// the information into a single response that matches the OpenAI API format.
//
// Parameters:
//   - ctx: The context for the request, used for cancellation and timeout handling
//   - modelName: The name of the model being used for the response (unused in current implementation)
//   - rawJSON: The raw JSON response from the Claude Code API
//   - param: A pointer to a parameter object for the conversion (unused in current implementation)
//
// Returns:
//   - []byte: An OpenAI-compatible JSON response containing all message content and metadata
func convertClaudeResponseToOpenAINonStream(
	_ context.Context,
	_ string,
	originalRequestRawJSON, requestRawJSON, rawJSON []byte,
	_ *any,
) []byte {
	if !gjson.ValidBytes(originalRequestRawJSON) {
		originalRequestRawJSON = requestRawJSON
	}
	toolNamesReverseMap := util.ReverseToolNameMap(util.ClaudeFunctionNameMap(originalRequestRawJSON))
	chunks := make([][]byte, 0)

	lines := bytes.SplitSeq(rawJSON, []byte("\n"))
	for line := range lines {
		if !bytes.HasPrefix(line, dataTag) {
			continue
		}
		chunks = append(chunks, bytes.TrimSpace(line[5:]))
	}

	// Base OpenAI non-streaming response template
	out := []byte((`{"id":"","object":"chat.completion","created":0,"model":"","choices":[` +
		`{"index":0,"message":{"role":"assistant","content":""},"finish_reason"` +
		`:"stop"}],"usage":{"prompt_tokens":0,"completion_tokens":0,"total_toke` +
		`ns":0}}`))

	var messageID string
	var model string
	var createdAt int64
	var stopReason string
	var contentParts []string
	var reasoningParts []string
	var contentBytes int
	var fallbacks translatorcommon.ClaudeFallbacks
	usageTokens := claudeUsageTokens{}
	toolCallsAccumulator := make(map[int]*toolCallAccumulator)

	if native := gjson.ParseBytes(rawJSON); native.Get("type").String() == "message" &&
		native.Get("content").IsArray() {
		messageID = native.Get("id").String()
		model = native.Get("model").String()
		fallbacks.Start(requestRawJSON, native.Get("model"))
		createdAt = time.Now().Unix()
		stopReason = native.Get("stop_reason").String()
		usageTokens.merge(native.Get("usage"))
		for index, block := range native.Get("content").Array() {
			switch block.Get("type").String() {
			case "text":
				text := block.Get("text").String()
				contentParts = append(contentParts, text)
				contentBytes += len(text)
			case "fallback":
				fallbacks.Block(block, "content_offset", contentBytes)
			case "thinking":
				reasoningParts = append(reasoningParts, block.Get("thinking").String())
			case "tool_use":
				call := &toolCallAccumulator{ID: block.Get("id").String(), Name: block.Get("name").String()}
				arguments := block.Get("input").Raw
				if arguments == "" {
					arguments = "{}"
				}
				call.Arguments.WriteString(arguments)
				toolCallsAccumulator[index] = call
			}
		}
		fallbacks.Usage(native.Get("usage"), "content_offset")
	}

	for _, chunk := range chunks {
		root := gjson.ParseBytes(chunk)
		eventType := root.Get("type").String()

		switch eventType {
		case "message_start":
			// Extract initial message metadata including ID, model, and input token count
			if message := root.Get("message"); message.Exists() {
				messageID = message.Get("id").String()
				model = message.Get("model").String()
				fallbacks.Start(requestRawJSON, message.Get("model"))
				fallbacks.Usage(message.Get("usage"), "content_offset")
				createdAt = time.Now().Unix()
				usageTokens.merge(message.Get("usage"))
			}

		case "content_block_start":
			// Handle different content block types at the beginning
			if contentBlock := root.Get("content_block"); contentBlock.Exists() {
				blockType := contentBlock.Get("type").String()
				if blockType == "thinking" {
					// Start of thinking/reasoning content - skip for now as it's handled in delta
					continue
				} else if blockType == "fallback" {
					fallbacks.Block(contentBlock, "content_offset", contentBytes)
				} else if blockType == "tool_use" {
					// Initialize tool call accumulator for this index
					index := int(root.Get("index").Int())
					toolCallsAccumulator[index] = &toolCallAccumulator{
						ID:   contentBlock.Get("id").String(),
						Name: contentBlock.Get("name").String(),
					}
				}
			}

		case "content_block_delta":
			// Process incremental content updates
			if delta := root.Get("delta"); delta.Exists() {
				deltaType := delta.Get("type").String()
				switch deltaType {
				case "text_delta":
					// Accumulate text content
					if text := delta.Get("text"); text.Exists() {
						value := text.String()
						contentParts = append(contentParts, value)
						contentBytes += len(value)
					}
				case "thinking_delta":
					// Accumulate reasoning/thinking content
					if thinking := delta.Get("thinking"); thinking.Exists() {
						reasoningParts = append(reasoningParts, thinking.String())
					}
				case "input_json_delta":
					// Accumulate tool call arguments
					if partialJSON := delta.Get("partial_json"); partialJSON.Exists() {
						index := int(root.Get("index").Int())
						if accumulator, exists := toolCallsAccumulator[index]; exists {
							accumulator.Arguments.WriteString(partialJSON.String())
						}
					}
				}
			}

		case "content_block_stop":
			// Finalize tool call arguments for this index when content block ends
			index := int(root.Get("index").Int())
			if accumulator, exists := toolCallsAccumulator[index]; exists {
				if accumulator.Arguments.Len() == 0 {
					accumulator.Arguments.WriteString("{}")
				}
			}

		case "message_delta":
			// Extract stop reason and output token count when message ends
			if delta := root.Get("delta"); delta.Exists() {
				if sr := delta.Get("stop_reason"); sr.Exists() {
					stopReason = sr.String()
				}
			}
			if usage := root.Get("usage"); usage.Exists() {
				fallbacks.Usage(usage, "content_offset")
				usageTokens.merge(usage)
			}
		}
	}

	if usageTokens.HasUsage {
		out = usageTokens.applyOpenAIUsage(out)
	}

	// Set basic response fields including message ID, creation time, and model
	out, _ = sjson.SetBytes(out, "id", messageID)
	out, _ = sjson.SetBytes(out, "created", createdAt)
	out, _ = sjson.SetBytes(out, "model", fallbacks.Model(model))
	out = fallbacks.WriteMetadata(out, "choices.0.message.")

	// Set message content by combining all text parts
	messageContent := strings.Join(contentParts, "")
	out, _ = sjson.SetBytes(out, "choices.0.message.content", messageContent)

	// Add reasoning content if available (following OpenAI reasoning format)
	if len(reasoningParts) > 0 {
		reasoningContent := strings.Join(reasoningParts, "")
		out, _ = sjson.SetBytes(out, "choices.0.message.reasoning_content", reasoningContent)
	}

	// Set tool calls if any were accumulated during processing
	if len(toolCallsAccumulator) > 0 {
		toolCallsCount := 0
		maxIndex := -1
		for index := range toolCallsAccumulator {
			if index > maxIndex {
				maxIndex = index
			}
		}

		for i := 0; i <= maxIndex; i++ {
			accumulator, exists := toolCallsAccumulator[i]
			if !exists {
				continue
			}

			arguments := accumulator.Arguments.String()

			idPath := fmt.Sprintf("choices.0.message.tool_calls.%d.id", toolCallsCount)
			typePath := fmt.Sprintf("choices.0.message.tool_calls.%d.type", toolCallsCount)
			namePath := fmt.Sprintf("choices.0.message.tool_calls.%d.function.name", toolCallsCount)
			argumentsPath := fmt.Sprintf("choices.0.message.tool_calls.%d.function.arguments", toolCallsCount)

			out, _ = sjson.SetBytes(out, idPath, accumulator.ID)
			out, _ = sjson.SetBytes(out, typePath, "function")
			out, _ = sjson.SetBytes(
				out,
				namePath,
				util.RestoreSanitizedToolName(toolNamesReverseMap, accumulator.Name),
			)
			out, _ = sjson.SetBytes(out, argumentsPath, arguments)
			toolCallsCount++
		}
		if toolCallsCount > 0 && stopReason == "" {
			stopReason = "tool_use"
		}
	}
	out, _ = sjson.SetBytes(out, "choices.0.finish_reason", mapAnthropicStopReasonToOpenAI(stopReason))

	return out
}
