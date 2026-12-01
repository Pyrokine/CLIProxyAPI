// Package chat_completions provides response translation functionality for Codex to OpenAI API compatibility.
// This package handles the conversion of Codex API responses into OpenAI Chat Completions-compatible
// JSON format, transforming streaming events and non-streaming responses into the format
// expected by OpenAI API clients. It supports both streaming and non-streaming modes,
// handling text content, tool calls, reasoning content, and usage metadata appropriately.
package chat_completions

import (
	"bytes"
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	translatorcommon "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/common"

	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

var (
	dataTag = []byte("data:")
)

type toolCallStreamState struct {
	Index         int
	Arguments     strings.Builder
	ArgumentsDone bool
	WrapInput     bool
	Done          bool
}

func (state *toolCallStreamState) completeArguments(arguments string) (string, error) {
	emitted := state.Arguments.String()
	if !strings.HasPrefix(arguments, emitted) || (state.ArgumentsDone && arguments != emitted) {
		return "", fmt.Errorf("codex tool call %d conflicts with delivered input", state.Index)
	}
	tail := arguments[len(emitted):]
	state.Arguments.WriteString(tail)
	state.ArgumentsDone = true
	return tail, nil
}

func (state *toolCallStreamState) argumentDelta(delta string, completed, wasDone bool) string {
	if !state.WrapInput {
		return delta
	}
	wrapped := translatorcommon.WrapResponsesCustomToolInput(gjson.Result{Type: gjson.String, Str: delta})
	quoted := gjson.Get(wrapped, "input").Raw
	delta = quoted[1 : len(quoted)-1]
	if completed && !wasDone {
		delta += `"}`
	}
	return delta
}

// convertCliToOpenAIParams holds parameters for response conversion.
type convertCliToOpenAIParams struct {
	ServiceTier          string
	ResponseID           string
	CreatedAt            int64
	Model                string
	FunctionCallIndex    int
	TerminalEmitted      bool
	citationKeys         map[string]struct{}
	textParts            map[codexChatTextKey]*codexChatTextPart
	emittedTextRunes     int64
	toolCallStates       map[string]*toolCallStreamState
	currentToolCallState *toolCallStreamState
	imageResults         map[string]string
	responseError        error
}

//goland:noinspection GoUnnecessarilyExportedIdentifiers
func (params *convertCliToOpenAIParams) ResponseTranslationError() error {
	return params.responseError
}

// ConvertCodexResponseToOpenAI translates a single chunk of a streaming response from the
// Codex API format to the OpenAI Chat Completions streaming format.
// It processes various Codex event types and transforms them into OpenAI-compatible JSON responses.
// The function handles text content, tool calls, reasoning content, and usage metadata, outputting
// responses that match the OpenAI API format. It supports incremental updates for streaming responses.
//
// Parameters:
//   - ctx: The context for the request, used for cancellation and timeout handling
//   - modelName: The name of the model being used for the response
//   - rawJSON: The raw JSON response from the Codex API
//   - param: A pointer to a parameter object for maintaining state between calls
//
// Returns:
//   - [][]byte: A slice of OpenAI-compatible JSON responses
func ConvertCodexResponseToOpenAI(
	_ context.Context,
	modelName string,
	originalRequestRawJSON, _, rawJSON []byte,
	param *any,
) [][]byte {
	if *param == nil {
		*param = &convertCliToOpenAIParams{
			Model:             modelName,
			CreatedAt:         0,
			ResponseID:        "",
			FunctionCallIndex: -1,
			toolCallStates:    make(map[string]*toolCallStreamState),
		}
	}

	if !bytes.HasPrefix(rawJSON, dataTag) {
		return [][]byte{}
	}
	rawJSON = bytes.TrimSpace(rawJSON[5:])

	// Initialize the OpenAI SSE template.
	template := []byte((`{"id":"","object":"chat.completion.chunk","created":12345,"model":"mod` +
		`el","choices":[{"index":0,"delta":{},"finish_reason":null,"native_fini` +
		`sh_reason":null}]}`))

	rootResult := gjson.ParseBytes(rawJSON)
	params := (*param).(*convertCliToOpenAIParams)
	if params.citationKeys == nil {
		params.citationKeys = make(map[string]struct{})
	}
	if tier := codexResponseServiceTier(rootResult.Get("response")); tier != "" {
		params.ServiceTier = tier
	} else if tier := codexResponseServiceTier(rootResult); tier != "" {
		params.ServiceTier = tier
	}
	if params.ServiceTier != "" {
		template, _ = sjson.SetBytes(template, "service_tier", params.ServiceTier)
	}
	emitText := func(event gjson.Result, contentIndex int64, text string) string {
		if text != "" {
			part := params.textPart(event, contentIndex, true)
			part.emittedBytes += len(text)
			params.emittedTextRunes += int64(utf8.RuneCountInString(text))
		}
		return text
	}
	completeText := func(event gjson.Result, contentIndex int64, value string, refusal bool) string {
		if value == "" {
			return ""
		}
		if part := params.textPart(event, contentIndex, false); part != nil {
			if refusal || part.emittedBytes >= len(value) || !utf8.RuneStart(value[part.emittedBytes]) {
				return ""
			}
			value = value[part.emittedBytes:]
		} else if params.hasUnlocatedText(event, contentIndex) {
			return ""
		}
		return emitText(event, contentIndex, value)
	}
	completeMessage := func(event, item gjson.Result) (string, [][]byte) {
		var text strings.Builder
		var citations [][]byte
		content := item.Get("content")
		if !content.IsArray() {
			return "", nil
		}
		for index, part := range content.Array() {
			kind := part.Get("type").String()
			text.WriteString(completeText(event, int64(index), codexChatMessageText(part), kind == "refusal"))
			if kind == "output_text" {
				var offset int64
				if delivered := params.textPart(event, int64(index), false); delivered != nil {
					offset = delivered.offset
				}
				citations = append(
					citations, codexChatURLCitations(part.Get("annotations"), offset, params.citationKeys)...,
				)
			}
		}
		return text.String(), citations
	}
	applyCompletedContent := func(text string, citations [][]byte) {
		if text != "" || len(citations) > 0 {
			template, _ = sjson.SetBytes(template, "choices.0.delta.role", "assistant")
		}
		if text != "" {
			template, _ = sjson.SetBytes(template, "choices.0.delta.content", text)
		}
		if len(citations) > 0 {
			template, _ = sjson.SetRawBytes(
				template, "choices.0.delta.annotations", translatorcommon.JoinRawArray(citations),
			)
		}
	}

	emitImage := func(event, item gjson.Result, field string) bool {
		image := codexChatImage(item, field)
		if len(image) == 0 {
			return false
		}
		url := gjson.GetBytes(image, "image_url.url").String()
		keys := toolCallStateKeys(event, item)
		duplicate := false
		for _, key := range keys {
			if params.imageResults[key] == url {
				duplicate = true
			}
		}
		if params.imageResults == nil {
			params.imageResults = make(map[string]string)
		}
		for _, key := range keys {
			params.imageResults[key] = url
		}
		if duplicate {
			return false
		}
		template, _ = sjson.SetBytes(template, "choices.0.delta.role", "assistant")
		template, _ = sjson.SetRawBytes(template, "choices.0.delta.images.-1", image)
		return true
	}

	emitToolCall := func(event, item gjson.Result, completed bool) bool {
		state := findToolCallState(params, event, item)
		call := []byte(`{"index":0,"function":{"arguments":""}}`)
		emit := state == nil
		if state == nil {
			params.FunctionCallIndex++
			state = &toolCallStreamState{Index: params.FunctionCallIndex}
			call = []byte(`{"index":0,"id":"","type":"function","function":{"name":"","arguments":""}}`)
			call, _ = sjson.SetBytes(call, "id", item.Get("call_id").String())
			name := item.Get("name").String()
			if original, ok := buildReverseMapFromOriginalOpenAI(originalRequestRawJSON)[name]; ok {
				name = original
			}
			call, _ = sjson.SetBytes(call, "function.name", name)
			state.WrapInput = item.Get("type").String() == "custom_tool_call" && name == "apply_patch" &&
				codexChatHasCustomPatch(originalRequestRawJSON)
			if state.WrapInput {
				call, _ = sjson.SetBytes(call, "function.arguments", `{"input":"`)
			}
			template, _ = sjson.SetBytes(template, "choices.0.delta.role", "assistant")
		}
		registerToolCallState(params, event, item, state)
		if completed {
			wasDone := state.ArgumentsDone
			tail, err := state.completeArguments(codexToolCallArguments(item))
			if err != nil {
				params.responseError = err
				return false
			}
			state.Done = true
			tail = state.argumentDelta(tail, true, wasDone)
			if emit && state.WrapInput {
				tail = `{"input":"` + tail
			}
			call, _ = sjson.SetBytes(call, "function.arguments", tail)
			emit = emit || tail != ""
		}
		if emit {
			call, _ = sjson.SetBytes(call, "index", state.Index)
			template, _ = sjson.SetRawBytes(template, "choices.0.delta.tool_calls.-1", call)
		}
		return emit
	}

	typeResult := rootResult.Get("type")
	dataType := typeResult.String()
	if params.TerminalEmitted || params.responseError != nil {
		return [][]byte{}
	}
	if dataType == "response.created" {
		(*param).(*convertCliToOpenAIParams).ResponseID = rootResult.Get("response.id").String()
		(*param).(*convertCliToOpenAIParams).CreatedAt = rootResult.Get("response.created_at").Int()
		(*param).(*convertCliToOpenAIParams).Model = rootResult.Get("response.model").String()
		return [][]byte{}
	}

	// Extract and set the model version.
	cachedModel := (*param).(*convertCliToOpenAIParams).Model
	if modelResult := gjson.GetBytes(rawJSON, "model"); modelResult.Exists() {
		template, _ = sjson.SetBytes(template, "model", modelResult.String())
	} else if cachedModel != "" {
		template, _ = sjson.SetBytes(template, "model", cachedModel)
	} else if modelName != "" {
		template, _ = sjson.SetBytes(template, "model", modelName)
	}

	template, _ = sjson.SetBytes(template, "created", (*param).(*convertCliToOpenAIParams).CreatedAt)

	// Extract and set the response ID.
	template, _ = sjson.SetBytes(template, "id", (*param).(*convertCliToOpenAIParams).ResponseID)

	// Extract and set usage metadata (token counts).
	if usageResult := gjson.GetBytes(rawJSON, "response.usage"); usageResult.Exists() {
		if outputTokensResult := usageResult.Get("output_tokens"); outputTokensResult.Exists() {
			template, _ = sjson.SetBytes(template, "usage.completion_tokens", outputTokensResult.Int())
		}
		if totalTokensResult := usageResult.Get("total_tokens"); totalTokensResult.Exists() {
			template, _ = sjson.SetBytes(template, "usage.total_tokens", totalTokensResult.Int())
		}
		if inputTokensResult := usageResult.Get("input_tokens"); inputTokensResult.Exists() {
			template, _ = sjson.SetBytes(template, "usage.prompt_tokens", inputTokensResult.Int())
		}
		if cachedTokensResult := usageResult.Get("input_tokens_details.cached_tokens"); cachedTokensResult.Exists() {
			template, _ = sjson.SetBytes(
				template, "usage.prompt_tokens_details.cached_tokens", cachedTokensResult.Int(),
			)
		}
		template = setCodexCacheWriteTokens(template, usageResult)
		if reasoningTokensResult :=
			usageResult.Get("output_tokens_details.reasoning_tokens"); reasoningTokensResult.Exists() {
			template, _ = sjson.SetBytes(
				template, "usage.completion_tokens_details.reasoning_tokens", reasoningTokensResult.Int(),
			)
		}
	}

	if dataType == "response.reasoning_summary_text.delta" || dataType == "response.reasoning_text.delta" {
		if deltaResult := rootResult.Get("delta"); deltaResult.Exists() {
			template, _ = sjson.SetBytes(template, "choices.0.delta.role", "assistant")
			template, _ = sjson.SetBytes(template, "choices.0.delta.reasoning_content", deltaResult.String())
		}
	} else if dataType == "response.reasoning_summary_text.done" || dataType == "response.reasoning_text.done" {
		template, _ = sjson.SetBytes(template, "choices.0.delta.role", "assistant")
		template, _ = sjson.SetBytes(template, "choices.0.delta.reasoning_content", "\n\n")
	} else if dataType == "response.output_text.delta" || dataType == "response.refusal.delta" {
		if value := rootResult.Get("delta"); value.Exists() {
			text := emitText(rootResult, codexChatTextIndex(rootResult.Get("content_index")), value.String())
			template, _ = sjson.SetBytes(template, "choices.0.delta.role", "assistant")
			template, _ = sjson.SetBytes(template, "choices.0.delta.content", text)
		}
	} else if dataType == "response.output_text.annotation.added" || dataType == "response.output_text.done" ||
		dataType == "response.refusal.done" || dataType == "response.content_part.done" {
		var text string
		index := codexChatTextIndex(rootResult.Get("content_index"))
		switch dataType {
		case "response.output_text.done":
			text = completeText(rootResult, index, rootResult.Get("text").String(), false)
		case "response.refusal.done":
			text = completeText(rootResult, index, codexChatRefusalText(rootResult), true)
		case "response.content_part.done":
			part := rootResult.Get("part")
			text = completeText(rootResult, index, codexChatMessageText(part), part.Get("type").String() == "refusal")
		}
		citations := codexStreamURLCitations(rootResult, params)
		if text == "" && len(citations) == 0 {
			return nil
		}
		applyCompletedContent(text, citations)
	} else if dataType == "response.completed" || dataType == "response.done" || dataType == "response.incomplete" {
		var text strings.Builder
		var citations [][]byte
		var items []gjson.Result
		if output := rootResult.Get("response.output"); output.IsArray() {
			items = output.Array()
		}
		for index, item := range items {
			itemType := item.Get("type").Str
			eventJSON := `{"output_index":` + strconv.Itoa(index)
			if id := item.Get("id"); itemType == "message" && id.Type == gjson.String {
				eventJSON += `,"item_id":` + id.Raw
			}
			event := gjson.Parse(eventJSON + `}`)
			if isCodexToolCallType(itemType) {
				emitToolCall(event, item, true)
				if params.responseError != nil {
					return nil
				}
				continue
			}
			if itemType == "image_generation_call" {
				emitImage(event, item, "result")
				continue
			}
			if itemType != "message" {
				continue
			}
			tail, itemCitations := completeMessage(event, item)
			text.WriteString(tail)
			citations = append(citations, itemCitations...)
		}
		applyCompletedContent(text.String(), citations)
		params.TerminalEmitted = true
		finishReason, nativeFinishReason := codexOpenAIFinishReason(
			dataType,
			rootResult.Get("response"),
			params.FunctionCallIndex != -1,
		)
		template, _ = sjson.SetBytes(template, "choices.0.finish_reason", finishReason)
		template, _ = sjson.SetBytes(template, "choices.0.native_finish_reason", nativeFinishReason)
	} else if dataType == "response.output_item.added" {
		itemResult := rootResult.Get("item")
		if !itemResult.Exists() || !isCodexToolCallType(itemResult.Get("type").String()) {
			return [][]byte{}
		}

		if !emitToolCall(rootResult, itemResult, false) {
			return nil
		}

	} else if dataType ==
		"response.function_call_arguments.delta" ||
		dataType ==
			("response.custom_tool_call_"+
				"input.delta") {
		p := (*param).(*convertCliToOpenAIParams)
		state := findToolCallState(p, rootResult, gjson.Result{})
		deltaValue := rootResult.Get("delta").String()
		if state == nil || state.Done || state.ArgumentsDone || deltaValue == "" {
			return [][]byte{}
		}
		state.Arguments.WriteString(deltaValue)

		functionCallItemTemplate := []byte(`{"index":0,"function":{"arguments":""}}`)
		functionCallItemTemplate, _ = sjson.SetBytes(functionCallItemTemplate, "index", state.Index)
		functionCallItemTemplate, _ = sjson.SetBytes(
			functionCallItemTemplate, "function.arguments", state.argumentDelta(deltaValue, false, false),
		)

		template, _ = sjson.SetRawBytes(template, "choices.0.delta.tool_calls", []byte(`[]`))
		template, _ = sjson.SetRawBytes(template, "choices.0.delta.tool_calls.-1", functionCallItemTemplate)

	} else if dataType ==
		"response.function_call_arguments.done" ||
		dataType ==
			("response.custom_tool_call_i"+
				"nput.done") {
		p := (*param).(*convertCliToOpenAIParams)
		state := findToolCallState(p, rootResult, gjson.Result{})
		if state == nil {
			return [][]byte{}
		}
		wasDone := state.ArgumentsDone
		tail, err := state.completeArguments(rootResult.Get(codexToolCallArgumentsField(dataType)).String())
		if err != nil {
			params.responseError = err
			return nil
		}
		tail = state.argumentDelta(tail, true, wasDone)
		if tail == "" {
			return nil
		}

		functionCallItemTemplate := []byte(`{"index":0,"function":{"arguments":""}}`)
		functionCallItemTemplate, _ = sjson.SetBytes(functionCallItemTemplate, "index", state.Index)
		functionCallItemTemplate, _ = sjson.SetBytes(functionCallItemTemplate, "function.arguments", tail)

		template, _ = sjson.SetRawBytes(template, "choices.0.delta.tool_calls", []byte(`[]`))
		template, _ = sjson.SetRawBytes(template, "choices.0.delta.tool_calls.-1", functionCallItemTemplate)

	} else if dataType == "response.image_generation_call.partial_image" {
		if !emitImage(rootResult, rootResult, "partial_image_b64") {
			return nil
		}
	} else if dataType == "response.output_item.done" {
		itemResult := rootResult.Get("item")
		if itemResult.Get("type").String() == "image_generation_call" {
			if !emitImage(rootResult, itemResult, "result") {
				return nil
			}
			return [][]byte{template}
		}
		if itemResult.Get("type").String() == "message" {
			text, citations := completeMessage(rootResult, itemResult)
			citations = append(citations, codexStreamURLCitations(rootResult, params)...)
			if text == "" && len(citations) == 0 {
				return nil
			}
			applyCompletedContent(text, citations)
			return [][]byte{template}
		}
		if !itemResult.Exists() || !isCodexToolCallType(itemResult.Get("type").String()) {
			return [][]byte{}
		}

		if !emitToolCall(rootResult, itemResult, true) {
			return nil
		}

	} else {
		return [][]byte{}
	}

	return [][]byte{template}
}

// ConvertCodexResponseToOpenAINonStream converts a non-streaming Codex response to a non-streaming OpenAI response.
// This function processes the complete Codex response and transforms it into a single OpenAI-compatible
// JSON response. It handles message content, tool calls, reasoning content, and usage metadata, combining all
// the information into a single response that matches the OpenAI API format.
//
// Parameters:
//   - ctx: The context for the request, used for cancellation and timeout handling
//   - modelName: The name of the model being used for the response (unused in current implementation)
//   - rawJSON: The raw JSON response from the Codex API
//   - param: A pointer to a parameter object for the conversion (unused in current implementation)
//
// Returns:
//   - []byte: An OpenAI-compatible JSON response containing all message content and metadata
func ConvertCodexResponseToOpenAINonStream(
	_ context.Context,
	_ string,
	originalRequestRawJSON, _, rawJSON []byte,
	_ *any,
) []byte {
	rootResult := gjson.ParseBytes(rawJSON)
	responseType := rootResult.Get("type").String()
	if responseType != "response.completed" && responseType != "response.incomplete" {
		return []byte{}
	}

	unixTimestamp := time.Now().Unix()

	responseResult := rootResult.Get("response")

	template := []byte((`{"id":"","object":"chat.completion","created":123456,"model":"model","choices":[{"` +
		`index":0,"message":{"role":"assistant","content":null,"reasoning_content":null,"tool_calls":null},"` +
		`finish_reason":null,"native_finish_reason":null}]}`))
	if tier := codexResponseServiceTier(responseResult); tier != "" {
		template, _ = sjson.SetBytes(template, "service_tier", tier)
	} else if tier := codexResponseServiceTier(rootResult); tier != "" {
		template, _ = sjson.SetBytes(template, "service_tier", tier)
	}

	// Extract and set the model version.
	if modelResult := responseResult.Get("model"); modelResult.Exists() {
		template, _ = sjson.SetBytes(template, "model", modelResult.String())
	}

	// Extract and set the creation timestamp.
	if createdAtResult := responseResult.Get("created_at"); createdAtResult.Exists() {
		template, _ = sjson.SetBytes(template, "created", createdAtResult.Int())
	} else {
		template, _ = sjson.SetBytes(template, "created", unixTimestamp)
	}

	// Extract and set the response ID.
	if idResult := responseResult.Get("id"); idResult.Exists() {
		template, _ = sjson.SetBytes(template, "id", idResult.String())
	}

	// Extract and set usage metadata (token counts).
	if usageResult := responseResult.Get("usage"); usageResult.Exists() {
		if outputTokensResult := usageResult.Get("output_tokens"); outputTokensResult.Exists() {
			template, _ = sjson.SetBytes(template, "usage.completion_tokens", outputTokensResult.Int())
		}
		if totalTokensResult := usageResult.Get("total_tokens"); totalTokensResult.Exists() {
			template, _ = sjson.SetBytes(template, "usage.total_tokens", totalTokensResult.Int())
		}
		if inputTokensResult := usageResult.Get("input_tokens"); inputTokensResult.Exists() {
			template, _ = sjson.SetBytes(template, "usage.prompt_tokens", inputTokensResult.Int())
		}
		if cachedTokensResult := usageResult.Get("input_tokens_details.cached_tokens"); cachedTokensResult.Exists() {
			template, _ = sjson.SetBytes(
				template, "usage.prompt_tokens_details.cached_tokens", cachedTokensResult.Int(),
			)
		}
		template = setCodexCacheWriteTokens(template, usageResult)
		if reasoningTokensResult :=
			usageResult.Get("output_tokens_details.reasoning_tokens"); reasoningTokensResult.Exists() {
			template, _ = sjson.SetBytes(
				template, "usage.completion_tokens_details.reasoning_tokens", reasoningTokensResult.Int(),
			)
		}
	}

	// Process the output array for content and function calls
	var toolCalls [][]byte
	outputResult := responseResult.Get("output")
	if outputResult.IsArray() {
		outputArray := outputResult.Array()
		var contentText strings.Builder
		var reasoningText strings.Builder
		var contentRuneOffset int64
		var messageAnnotations [][]byte
		annotationKeys := make(map[string]struct{})

		for _, outputItem := range outputArray {
			outputType := outputItem.Get("type").String()

			switch outputType {
			case "reasoning":
				// Preserve summary text first, then full reasoning text from the same item.
				if summaryResult := outputItem.Get("summary"); summaryResult.IsArray() {
					for _, summaryItem := range summaryResult.Array() {
						if summaryItem.Get("type").String() == "summary_text" {
							if text := summaryItem.Get("text").String(); text != "" {
								reasoningText.WriteString(text)
							}
						}
					}
				}
				if contentResult := outputItem.Get("content"); contentResult.IsArray() {
					for _, contentItem := range contentResult.Array() {
						if contentItem.Get("type").String() == "reasoning_text" {
							if text := contentItem.Get("text").String(); text != "" {
								reasoningText.WriteString(text)
							}
						}
					}
				}
			case "message":
				// Extract message content
				if contentResult := outputItem.Get("content"); contentResult.IsArray() {
					contentArray := contentResult.Array()
					for _, contentItem := range contentArray {
						text := codexChatMessageText(contentItem)
						contentText.WriteString(text)
						if contentItem.Get("type").String() == "output_text" {
							messageAnnotations = append(
								messageAnnotations, codexChatURLCitations(
									contentItem.Get("annotations"), contentRuneOffset, annotationKeys,
								)...,
							)
						}
						contentRuneOffset += int64(utf8.RuneCountInString(text))
					}
				}
			case "image_generation_call":
				if image := codexChatImage(outputItem, "result"); len(image) > 0 {
					template, _ = sjson.SetRawBytes(template, "choices.0.message.images.-1", image)
				}
			case "function_call", "custom_tool_call":
				// Handle function and custom tool call content.
				functionCallTemplate := []byte(
					`{"id":"","type":"function","function":{"name":"","arguments":""}}`,
				)

				if callIdResult := outputItem.Get("call_id"); callIdResult.Exists() {
					functionCallTemplate, _ = sjson.SetBytes(functionCallTemplate, "id", callIdResult.String())
				}

				if nameResult := outputItem.Get("name"); nameResult.Exists() {
					n := nameResult.String()
					rev := buildReverseMapFromOriginalOpenAI(originalRequestRawJSON)
					if orig, ok := rev[n]; ok {
						n = orig
					}
					functionCallTemplate, _ = sjson.SetBytes(functionCallTemplate, "function.name", n)
				}

				arguments := codexToolCallArguments(outputItem)
				name := gjson.GetBytes(functionCallTemplate, "function.name").String()
				if outputType == "custom_tool_call" && name == "apply_patch" &&
					codexChatHasCustomPatch(originalRequestRawJSON) {
					arguments = translatorcommon.WrapResponsesCustomToolInput(outputItem.Get("input"))
				}
				functionCallTemplate, _ = sjson.SetBytes(functionCallTemplate, "function.arguments", arguments)

				toolCalls = append(toolCalls, functionCallTemplate)
			}
		}

		// Set content and reasoning content if found
		if contentText.String() != "" {
			template, _ = sjson.SetBytes(template, "choices.0.message.content", contentText.String())
		}

		if reasoningText.String() != "" {
			template, _ = sjson.SetBytes(
				template,
				"choices.0.message.reasoning_content",
				reasoningText.String(),
			)
		}

		if len(messageAnnotations) > 0 {
			template, _ = sjson.SetRawBytes(
				template, "choices.0.message.annotations", translatorcommon.JoinRawArray(messageAnnotations),
			)
		}

		// Add tool calls if any
		if len(toolCalls) > 0 {
			template, _ = sjson.SetRawBytes(template, "choices.0.message.tool_calls", []byte(`[]`))
			for _, toolCall := range toolCalls {
				template, _ = sjson.SetRawBytes(template, "choices.0.message.tool_calls.-1", toolCall)
			}
		}
	}

	finishReason, nativeFinishReason := codexOpenAIFinishReason(
		responseType,
		responseResult,
		len(toolCalls) > 0,
	)
	template, _ = sjson.SetBytes(template, "choices.0.finish_reason", finishReason)
	template, _ = sjson.SetBytes(template, "choices.0.native_finish_reason", nativeFinishReason)

	return template
}

func registerToolCallState(
	params *convertCliToOpenAIParams,
	eventResult gjson.Result,
	itemResult gjson.Result,
	state *toolCallStreamState,
) {
	if params.toolCallStates == nil {
		params.toolCallStates = make(map[string]*toolCallStreamState)
	}
	for _, key := range toolCallStateKeys(eventResult, itemResult) {
		params.toolCallStates[key] = state
	}
	params.currentToolCallState = state
}

func findToolCallState(
	params *convertCliToOpenAIParams,
	eventResult gjson.Result,
	itemResult gjson.Result,
) *toolCallStreamState {
	keys := toolCallStateKeys(eventResult, itemResult)
	for _, key := range keys {
		if state := params.toolCallStates[key]; state != nil {
			return state
		}
	}
	if len(keys) > 0 {
		return nil
	}
	return params.currentToolCallState
}

func toolCallStateKeys(eventResult gjson.Result, itemResult gjson.Result) []string {
	keys := make([]string, 0, 5)
	if itemID := eventResult.Get("item_id").String(); itemID != "" {
		keys = append(keys, "item:"+itemID)
	}
	if callID := eventResult.Get("call_id").String(); callID != "" {
		keys = append(keys, "call:"+callID)
	}
	if itemID := itemResult.Get("id").String(); itemID != "" {
		keys = append(keys, "item:"+itemID)
	}
	if callID := itemResult.Get("call_id").String(); callID != "" {
		keys = append(keys, "call:"+callID)
	}
	if outputIndex := eventResult.Get("output_index"); outputIndex.Exists() {
		keys = append(keys, "output:"+outputIndex.Raw)
	}
	return keys
}

func codexChatMessageText(part gjson.Result) string {
	switch part.Get("type").String() {
	case "output_text":
		return part.Get("text").Str
	case "refusal":
		return codexChatRefusalText(part)
	default:
		return ""
	}
}

func codexChatRefusalText(part gjson.Result) string {
	if value := part.Get("refusal").Str; value != "" {
		return value
	}
	return part.Get("text").Str
}

func isCodexToolCallType(itemType string) bool {
	return itemType == "function_call" || itemType == "custom_tool_call"
}

func codexChatHasCustomPatch(original []byte) bool {
	const patch = "apply_patch"
	declared := false
	for _, tool := range gjson.GetBytes(original, "tools").Array() {
		switch tool.Get("type").String() {
		case "function":
			if tool.Get("function.name").String() == patch {
				return false
			}
		case "custom":
			declared = declared || chatCustomToolDefinition(tool).Get("name").String() == patch
		}
	}
	return declared || translatorcommon.NewResponsesToolIdentity(original).IsCustom(patch)
}

func codexToolCallArguments(itemResult gjson.Result) string {
	if itemResult.Get("type").String() == "custom_tool_call" {
		return itemResult.Get("input").String()
	}
	return itemResult.Get("arguments").String()
}

func codexToolCallArgumentsField(eventType string) string {
	if eventType == "response.custom_tool_call_input.done" {
		return "input"
	}
	return "arguments"
}

func codexOpenAIFinishReason(responseType string, response gjson.Result, hasToolCalls bool) (string, string) {
	if responseType == "response.incomplete" || response.Get("status").String() == "incomplete" {
		native := response.Get("incomplete_details.reason").String()
		switch native {
		case "max_tokens", "max_output_tokens":
			return "length", native
		case "content_filter":
			return "content_filter", native
		default:
			return "stop", native
		}
	}
	if hasToolCalls {
		return "tool_calls", "tool_calls"
	}
	return "stop", "stop"
}

// buildReverseMapFromOriginalOpenAI builds a map of shortened tool name -> original tool name
// from the original OpenAI-style request JSON using the same shortening logic.
func buildReverseMapFromOriginalOpenAI(original []byte) map[string]string {
	reverseMap := map[string]string{}
	for originalName, shortName := range buildShortNameMap(original) {
		reverseMap[shortName] = originalName
	}
	return reverseMap
}

func codexChatImage(item gjson.Result, field string) []byte {
	data := item.Get(field)
	if data.Type != gjson.String || strings.TrimSpace(data.String()) == "" {
		return nil
	}
	format := strings.ToLower(strings.TrimSpace(item.Get("output_format").String()))
	switch format {
	case "":
		format = "png"
	case "jpg":
		format = "jpeg"
	case "png", "jpeg", "webp":
	default:
		log.WithField("output_format", format).Warn("Ignoring unsupported Codex image format")
		return nil
	}
	image := []byte(`{"type":"image_url","image_url":{"url":""}}`)
	image, _ = sjson.SetBytes(
		image,
		"image_url.url",
		"data:image/"+format+";base64,"+strings.TrimSpace(data.String()),
	)
	return image
}

func codexResponseServiceTier(response gjson.Result) string {
	tier := response.Get("service_tier")
	if tier.Type != gjson.String {
		return ""
	}
	return strings.TrimSpace(tier.String())
}

func setCodexCacheWriteTokens(template []byte, usage gjson.Result) []byte {
	value := usage.Get("input_tokens_details.cache_write_tokens")
	if !value.Exists() || value.Type == gjson.Null {
		return template
	}

	valid := value.Type == gjson.Number && value.Raw != ""
	for _, digit := range value.Raw {
		if digit < '0' || digit > '9' {
			valid = false
			break
		}
	}
	if !valid {
		log.WithField(
			"field",
			"usage.input_tokens_details.cache_write_tokens",
		).Warn("Ignoring invalid Codex cache write token count")
		return template
	}

	template, _ = sjson.SetRawBytes(
		template,
		"usage.prompt_tokens_details.cache_write_tokens",
		[]byte(value.Raw),
	)
	template, _ = sjson.SetRawBytes(
		template,
		"usage.prompt_tokens_details.cached_creation_tokens",
		[]byte(value.Raw),
	)
	return template
}
