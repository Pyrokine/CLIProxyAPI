// Package claude provides response translation functionality for Claude API.
// This package handles the conversion of backend client responses into Claude-compatible
// Server-Sent Events (SSE) format, implementing a sophisticated state machine that manages
// different response types including text content, thinking processes, and function calls.
// The translation ensures proper sequencing of SSE events and maintains state across
// multiple response chunks to provide a seamless streaming experience.
package claude

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/signature"
	translatorcommon "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/common"
	geminiopenai "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/gemini/openai"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// params holds parameters for response conversion.
type params struct {
	IsGlAPIKey       bool
	HasFirstResponse bool
	ResponseType     int
	ResponseIndex    int
	HasContent       bool // Tracks whether any content (text, thinking, or tool use) has been output
	Tools            util.ClaudeGoogleToolProjections
	ToolProjection   util.ClaudeToolProjection
	ToolWireID       string
	ToolInput        []string
	ToolSignatures   []string
	ToolCallCounter  int
	UsedToolIDs      map[string]struct{}
	ReservedToolIDs  map[string]struct{}
	SignedThinking   bool
	SawToolCall      bool
	HasFinalEvents   bool
	Done             bool
	FinishReason     string
	Usage            geminiopenai.GeminiUsage
	NativeUsage      bool

	CandidateIndex  int64
	HasCandidate    bool
	VertexSeen      bool
	VertexArguments translatorcommon.VertexToolArguments
	VertexParts     []vertexClaudePart
	VertexPartBytes int
}

type vertexClaudePart struct {
	call          *translatorcommon.VertexToolCall
	raw           string
	signature     string
	attachments   []string
	bytes         int
	sent          int
	started       bool
	holdArguments bool
}

func compatibleGeminiPartSignature(part gjson.Result, blockKind signature.BlockKind) (string, bool) {
	for _, path := range []string{"thoughtSignature", "thought_signature"} {
		value := part.Get(path)
		if value.Type != gjson.String || strings.TrimSpace(value.String()) == "" {
			continue
		}
		return signature.CompatibleSignatureForProvider(
			signature.ProviderGemini,
			value.String(),
			blockKind,
		)
	}
	return "", false
}

func geminiClaudeToolProjections(original, sent []byte) util.ClaudeGoogleToolProjections {
	tools := gjson.GetBytes(sent, "tools")
	if !tools.IsArray() {
		return util.ClaudeGoogleToolProjections{}
	}
	active, known := util.ClaudeToolDeclarations(original)
	active = slices.DeleteFunc(active, func(tool gjson.Result) bool { return !tool.Get("input_schema").IsObject() })
	return util.NewClaudeGoogleToolProjections(active, known, tools, util.SanitizeFunctionName)
}

func validClaudeToolUseID(id string) bool {
	return id != "" && id == util.SanitizeClaudeToolID(id) && !util.IsGeminiClaudeToolUseID(id)
}

func (state *params) reserveToolUseIDs(parts gjson.Result) {
	for _, part := range parts.Array() {
		if part.Get("thought").Bool() {
			continue
		}
		if id := translatorcommon.GeminiToolCallID(part.Get("functionCall")); validClaudeToolUseID(id) {
			if state.ReservedToolIDs == nil {
				state.ReservedToolIDs = make(map[string]struct{})
			}
			state.ReservedToolIDs[strings.Clone(id)] = struct{}{}
		}
	}
}

func nextClaudeToolUseID(state *params, nativeID string) string {
	if state.UsedToolIDs == nil {
		state.UsedToolIDs = make(map[string]struct{})
	}
	id := strings.TrimSpace(nativeID)
	if _, used := state.UsedToolIDs[id]; used || !validClaudeToolUseID(id) {
		for {
			state.ToolCallCounter++
			id = fmt.Sprintf("toolu_gemini_%016d", state.ToolCallCounter)
			_, used := state.UsedToolIDs[id]
			_, reserved := state.ReservedToolIDs[id]
			if !used && !reserved {
				break
			}
		}
	}
	id = strings.Clone(id)
	state.UsedToolIDs[id] = struct{}{}
	return id
}

func claudeUsageFromGemini(usage gjson.Result) (inputTokens, outputTokens, cacheReadTokens int64) {
	var counters geminiopenai.GeminiUsage
	counters.Update(usage)
	cacheReadTokens = counters.CachedTokens
	inputTokens = max(counters.PromptTokens-cacheReadTokens, 0)
	outputTokens = counters.OutputTokens()
	return inputTokens, outputTokens, cacheReadTokens
}

// convertGeminiResponseToClaude performs sophisticated streaming response format conversion.
// This function implements a complex state machine that translates backend client responses
// into Claude-compatible Server-Sent Events (SSE) format. It manages different response types
// and handles state transitions between content blocks, thinking processes, and function calls.
//
// Response type states: 0=none, 1=content, 2=thinking, 3=function
// The function maintains state across multiple calls to ensure proper SSE event sequencing.
//
// Parameters:
//   - ctx: The context for the request.
//   - modelName: The name of the model.
//   - rawJSON: The raw JSON response from the Gemini API.
//   - param: A pointer to a parameter object for the conversion.
//
// Returns:
//   - [][]byte: A slice of bytes, each containing a Claude-compatible SSE payload.
func convertGeminiResponseToClaude(
	_ context.Context,
	_ string,
	originalRequestRawJSON, requestRawJSON, rawJSON []byte,
	param *any,
) [][]byte {
	param = translatorcommon.StreamState(param)
	if *param == nil {
		*param = &params{
			IsGlAPIKey:       false,
			HasFirstResponse: false,
			ResponseType:     0,
			ResponseIndex:    0,
			Tools:            geminiClaudeToolProjections(originalRequestRawJSON, requestRawJSON),
			SawToolCall:      false,
		}
	}

	output := make([]byte, 0, 1024)
	appendEvent := func(event, payload string) {
		output = translatorcommon.AppendSSEEventString(output, event, payload, 3)
	}
	state := (*param).(*params)
	if state.Done {
		return nil
	}
	appendUsageDelta := func(final bool) {
		template := []byte(`{"type":"message_delta","delta":{},"usage":{"input_tokens":0,"output_tokens":0}}`)
		if final {
			template, _ = sjson.SetBytes(
				template, "delta.stop_reason",
				translatorcommon.GeminiClaudeStopReason(state.FinishReason, state.SawToolCall),
			)
			template, _ = sjson.SetBytes(template, "delta.stop_sequence", nil)
		}
		usage := state.Usage
		outputTokens := usage.OutputTokens()
		if outputTokens == 0 && !usage.HasCandidateTokens && usage.TotalTokens > usage.PromptTokens {
			outputTokens = usage.TotalTokens - usage.PromptTokens
		}
		template = translatorcommon.SetGeminiClaudeUsage(
			template, usage.PromptTokens, outputTokens, usage.CachedTokens, usage.HasCachedTokens,
		)
		appendEvent("message_delta", string(template))
	}
	appendSignatureDelta := func(signature string) {
		if signature == "" {
			return
		}
		data, _ := sjson.SetBytes(
			[]byte(fmt.Sprintf(
				`{"type":"content_block_delta","index":%d,"delta":{"type":"signature_delta","signature":""}}`,
				state.ResponseIndex,
			)),
			"delta.signature", signature,
		)
		appendEvent("content_block_delta", string(data))
		state.HasContent = true
		state.SignedThinking = true
	}
	stopBlock := func() {
		appendEvent("content_block_stop", fmt.Sprintf(`{"type":"content_block_stop","index":%d}`, state.ResponseIndex))
		state.ResponseIndex++
		state.ResponseType = 0
		state.SignedThinking = false
	}
	startThinkingBlock := func() {
		appendEvent(
			"content_block_start", fmt.Sprintf(
				`{"type":"content_block_start","index":%d,"content_block":{"type":"thinking","thinking":""}}`,
				state.ResponseIndex,
			),
		)
		state.ResponseType = 2
	}
	emitToolInput := func(input string) {
		if input != "" {
			data, _ := sjson.SetBytes(
				[]byte(fmt.Sprintf(
					`{"type":"content_block_delta","index":%d,"delta":{"type":"input_json_delta","partial_json":""}}`,
					state.ResponseIndex,
				)),
				"delta.partial_json", input,
			)
			appendEvent("content_block_delta", string(data))
		}
	}
	closeCurrentBlock := func() {
		if state.ResponseType == 0 {
			return
		}
		if state.ResponseType == 3 {
			if args := util.JoinClaudeToolArgumentChunks(state.ToolInput); args != "{}" {
				emitToolInput(args)
			}
			state.ToolInput = nil
			state.ToolProjection = util.ClaudeToolProjection{}
			state.ToolWireID = ""
		}
		stopBlock()
		for _, toolSignature := range state.ToolSignatures {
			startThinkingBlock()
			appendSignatureDelta(toolSignature)
			stopBlock()
		}
		state.ToolSignatures = nil
	}
	appendSignatureCarrier := func(signature string) {
		if signature == "" {
			return
		}
		closeCurrentBlock()
		startThinkingBlock()
		appendSignatureDelta(signature)
		stopBlock()
	}
	finishMessage := func() {
		if !state.HasFirstResponse {
			return
		}
		if !state.HasContent {
			appendEvent(
				"content_block_start", fmt.Sprintf(
					`{"type":"content_block_start","index":%d,"content_block":{"type":"text","text":""}}`,
					state.ResponseIndex,
				),
			)
			state.ResponseType = 1
			state.HasContent = true
		}
		closeCurrentBlock()
		if !state.HasFinalEvents {
			appendUsageDelta(true)
			state.HasFinalEvents = true
		}
	}
	if bytes.HasPrefix(rawJSON, []byte("data:")) {
		rawJSON = bytes.TrimSpace(rawJSON[5:])
	}
	fail := func(payload []byte) [][]byte {
		if state.ResponseType == 3 && len(state.VertexParts) == 0 {
			closeCurrentBlock()
		}
		state.VertexArguments = translatorcommon.VertexToolArguments{}
		state.VertexParts, state.VertexPartBytes = nil, 0
		state.Done = true
		return [][]byte{append(output, translatorcommon.SSEEventData("error", payload)...)}
	}
	failArgs := func(err error) [][]byte {
		payload, _ := sjson.SetBytes(
			[]byte(`{"type":"error","error":{"type":"api_error"}}`), "error.message", err.Error(),
		)
		return fail(payload)
	}
	root := gjson.ParseBytes(rawJSON)
	if response := root.Get("response"); response.Get("candidates").IsArray() ||
		response.Get("usageMetadata").Exists() || response.Get("usage_metadata").IsObject() ||
		response.Get("cpaUsageMetadata").IsObject() || response.Get("cpa_usage_metadata").IsObject() ||
		response.Get("error").IsObject() {
		root = response
	}
	// Claude represents one choice, even when Vertex delivers other candidates in separate frames.
	var candidate gjson.Result
	candidates := root.Get("candidates")
	candidates.ForEach(
		func(position, choice gjson.Result) bool {
			index := position.Int()
			if native := choice.Get("index"); native.Type == gjson.Number {
				index = native.Int()
			}
			if !state.HasCandidate || index == state.CandidateIndex {
				state.HasCandidate, state.CandidateIndex = true, index
				candidate = choice
				return false
			}
			return true
		},
	)
	if root.Get("error").IsObject() || candidate.Raw == candidates.Get("0").Raw {
		if failure := translatorcommon.GeminiClaudeTerminalError(root, state.HasContent); failure != nil {
			return fail(failure)
		}
	}
	if bytes.Equal(rawJSON, []byte("[DONE]")) {
		if err := state.VertexArguments.CheckEnd(); err != nil {
			return failArgs(err)
		}
		if state.VertexSeen && state.FinishReason == "" {
			return failArgs(fmt.Errorf("the Vertex tool stream ended without a finish reason"))
		}
		if !state.HasFirstResponse {
			return [][]byte{}
		}
		finishMessage()
		appendEvent("message_stop", `{"type":"message_stop"}`)
		state.Done = true
		return [][]byte{output}
	}

	// Initialize the streaming session with a message_start event
	// This is only sent for the very first response chunk
	if !(*param).(*params).HasFirstResponse {
		// Create the initial message structure with default values
		// This follows the Claude API specification for streaming message initialization
		messageStartTemplate := []byte(
			(`{"type":"message_start","message":{"id":"","type":"` +
				`message","role":"assistant","content":[],"model":"claude-3-5-sonnet-20241022","stop_reason":` +
				`null,"stop_sequence":null,"usage":{"input_tokens":0,"output_tokens":0}}}`),
		)

		// Override default values with actual response metadata if available
		if modelVersionResult := root.Get("modelVersion"); modelVersionResult.Exists() {
			messageStartTemplate, _ = sjson.SetBytes(
				messageStartTemplate,
				"message.model",
				modelVersionResult.String(),
			)
		}
		messageStartTemplate, _ = sjson.SetBytes(
			messageStartTemplate, "message.id", translatorcommon.ResponseID(root.Get("responseId").String(), "msg_"),
		)
		appendEvent("message_start", string(messageStartTemplate))

		(*param).(*params).HasFirstResponse = true
	}

	startTool := func(wireName, wireID, thoughtSignature string) {
		closeCurrentBlock()
		state.ToolWireID = strings.Clone(wireID)
		state.ToolProjection = state.Tools.Resolve(wireName)
		clientToolName := state.ToolProjection.Name
		if clientToolName == "" {
			clientToolName = wireName
		}
		data := []byte(fmt.Sprintf(
			`{"type":"content_block_start","index":%d,"content_block":{"type":"tool_use","id":"","name":"",`+
				`"input":{}}}`,
			state.ResponseIndex,
		))
		data, _ = sjson.SetBytes(data, "content_block.id", nextClaudeToolUseID(state, wireID))
		data, _ = sjson.SetBytes(data, "content_block.name", clientToolName)
		if thoughtSignature != "" {
			data, _ = sjson.SetBytes(data, "content_block.signature", thoughtSignature)
		}
		appendEvent("content_block_start", string(data))
		state.ResponseType = 3
		state.HasContent = true
	}
	emitPart := func(partResult gjson.Result) {
		// Extract the different types of content from each part
		partTextResult := partResult.Get("text")
		functionCallResult := partResult.Get("functionCall")
		if partResult.Get("thought").Bool() {
			functionCallResult = gjson.Result{}
		}
		blockKind := signature.BlockKindGeminiModelPart
		if functionCallResult.Exists() {
			blockKind = signature.BlockKindGeminiFunctionCall
		}
		thoughtSignature, hasThoughtSignature := compatibleGeminiPartSignature(partResult, blockKind)

		if hasThoughtSignature && !partTextResult.Exists() && !functionCallResult.Exists() {
			if state.ResponseType == 2 && !state.SignedThinking {
				appendSignatureDelta(thoughtSignature)
			} else {
				appendSignatureCarrier(thoughtSignature)
			}
			return
		}

		// Handle text content (both regular content and thinking)
		if partTextResult.Exists() {
			isThinking := partResult.Get("thought").Bool()
			if hasThoughtSignature && partTextResult.String() == "" {
				if state.ResponseType == 2 && !state.SignedThinking {
					appendSignatureDelta(thoughtSignature)
				} else {
					appendSignatureCarrier(thoughtSignature)
				}
				return
			}
			if hasThoughtSignature && !isThinking {
				appendSignatureCarrier(thoughtSignature)
			}
			if state.ResponseType == 3 || isThinking && state.SignedThinking {
				closeCurrentBlock()
			}
			blockState := &translatorcommon.ClaudeBlockState{
				ResponseType:  (*param).(*params).ResponseType,
				ResponseIndex: (*param).(*params).ResponseIndex,
				HasContent:    (*param).(*params).HasContent,
			}
			for _, ev := range translatorcommon.EmitTextOrThinkingBlock(
				blockState, partTextResult.String(), isThinking,
			) {
				appendEvent(ev.Event, ev.Data)
			}
			(*param).(*params).ResponseType = blockState.ResponseType
			(*param).(*params).ResponseIndex = blockState.ResponseIndex
			(*param).(*params).HasContent = blockState.HasContent
			if isThinking {
				appendSignatureDelta(thoughtSignature)
			} else {
				state.SignedThinking = false
			}
		} else if functionCallResult.IsObject() {
			wireName := strings.TrimSpace(functionCallResult.Get("name").Str)
			wireID := translatorcommon.GeminiToolCallID(functionCallResult)
			continuation := state.ResponseType == 3 && wireName == "" && (wireID == "" || wireID == state.ToolWireID)
			if continuation {
				if hasThoughtSignature {
					state.ToolSignatures = append(state.ToolSignatures, strings.Clone(thoughtSignature))
				}
			} else {
				if wireName == "" {
					appendSignatureCarrier(thoughtSignature)
					return
				}
				startTool(wireName, wireID, thoughtSignature)
			}
			state.SawToolCall = true
			if args := functionCallResult.Get("args"); args.Exists() && gjson.Valid(args.Raw) {
				state.ToolInput = append(state.ToolInput, strings.Clone(state.ToolProjection.Clean(args.Raw)))
			}
		}
	}

	drainParts := func() error {
		for len(state.VertexParts) != 0 {
			pending := &state.VertexParts[0]
			call := pending.call
			if call == nil {
				emitPart(gjson.Parse(pending.raw))
			} else {
				if !pending.started {
					startTool(call.Name, call.ID, pending.signature)
					pending.started = true
				}
				args := call.Arguments()
				if state.ToolProjection.Name != "" {
					if call.Complete {
						clean := state.ToolProjection.Clean(args)
						if !strings.HasPrefix(clean, args[:pending.sent]) {
							return fmt.Errorf("the Vertex Claude tool projection changed streamed arguments")
						}
						args = clean
					} else if !pending.holdArguments {
						// The comma and a generated field name are emitted together. Keep that suffix for schema
						// cleanup.
						delta := args[pending.sent:]
						pending.holdArguments = strings.Contains(delta, `"reason"`) || strings.Contains(delta, `"_"`)
					}
				}
				if pending.holdArguments && !call.Complete {
					return nil
				}
				emitToolInput(args[pending.sent:])
				pending.sent = len(args)
				if !call.Complete {
					return nil
				}
				state.ToolSignatures = pending.attachments
				closeCurrentBlock()
				state.SawToolCall = true
			}
			state.VertexPartBytes -= pending.bytes
			state.VertexParts[0] = vertexClaudePart{}
			state.VertexParts = state.VertexParts[1:]
		}
		return nil
	}

	state.VertexArguments.NextFrame()
	parts := candidate.Get("content.parts")
	state.reserveToolUseIDs(parts)
	for _, part := range parts.Array() {
		var call *translatorcommon.VertexToolCall
		var started, native bool
		var delta string
		var err error
		if !part.Get("text").Exists() && !part.Get("thought").Bool() {
			call, started, delta, native, err = state.VertexArguments.Push(int(state.CandidateIndex), part)
		}
		if err != nil {
			return failArgs(err)
		}
		if native && call == nil {
			continue
		}
		if !native && len(state.VertexParts) == 0 {
			emitPart(part)
			continue
		}
		var pending *vertexClaudePart
		for i := range state.VertexParts {
			if native && state.VertexParts[i].call == call {
				pending = &state.VertexParts[i]
				break
			}
		}
		if pending == nil {
			state.VertexParts = append(state.VertexParts, vertexClaudePart{call: call})
			pending = &state.VertexParts[len(state.VertexParts)-1]
		}
		used := 0
		if call != nil {
			state.VertexSeen = true
			sig, _ := compatibleGeminiPartSignature(part, signature.BlockKindGeminiFunctionCall)
			used = len(delta) + len(sig)
			if started {
				used += 128 + len(call.Name) + len(call.ID)
				pending.signature = strings.Clone(sig)
			} else if sig != "" {
				pending.attachments = append(pending.attachments, strings.Clone(sig))
			}
		} else {
			used = 128 + len(part.Raw)
			pending.raw = strings.Clone(part.Raw)
		}
		pending.bytes += used
		state.VertexPartBytes += used
		if state.VertexPartBytes > 8<<20 {
			return failArgs(fmt.Errorf("the Vertex Claude tool stream exceeded the pending content budget"))
		}
		if err := drainParts(); err != nil {
			return failArgs(err)
		}
	}

	finish := translatorcommon.GeminiFinishReason(candidate)
	if finish != "" {
		state.FinishReason = finish
		if err := state.VertexArguments.CheckEnd(); err != nil {
			return failArgs(err)
		}
		if state.VertexSeen {
			switch strings.ToUpper(state.FinishReason) {
			case "MALFORMED_RESPONSE", "UNEXPECTED_TOOL_CALL":
				return failArgs(fmt.Errorf("the Vertex tool stream failed with %s", state.FinishReason))
			}
		}
	}
	usageResult := translatorcommon.GeminiField(root, gjson.Result.IsObject, "usageMetadata", "usage_metadata")
	previousUsage := state.Usage
	if !state.NativeUsage {
		state.Usage.Update(
			translatorcommon.GeminiField(root, gjson.Result.IsObject, "cpaUsageMetadata", "cpa_usage_metadata"),
		)
	}
	if usageResult.Exists() {
		state.NativeUsage = true
		state.Usage.Update(usageResult)
	}
	if strings.EqualFold(state.FinishReason, "MALFORMED_FUNCTION_CALL") {
		closeCurrentBlock()
		if state.Usage.Seen {
			appendUsageDelta(false)
		}
		appendEvent("error", translatorcommon.GeminiClaudeMalformedCallError)
		state.Done = true
		return [][]byte{output}
	}
	if state.HasFinalEvents && state.Usage != previousUsage {
		appendUsageDelta(false)
	}
	if usageResult.Exists() && finish != "" && !state.HasFinalEvents {
		finishMessage()
	}
	if state.VertexSeen && len(output) == 0 {
		return nil
	}
	return [][]byte{output}
}

// convertGeminiResponseToClaudeNonStream converts a non-streaming Gemini response to a non-streaming Claude response.
//
// Parameters:
//   - ctx: The context for the request.
//   - modelName: The name of the model.
//   - rawJSON: The raw JSON response from the Gemini API.
//   - param: A pointer to a parameter object for the conversion.
//
// Returns:
//   - []byte: A Claude-compatible JSON response.
func convertGeminiResponseToClaudeNonStream(
	_ context.Context,
	_ string,
	originalRequestRawJSON, requestRawJSON, rawJSON []byte,
	_ *any,
) []byte {

	root := gjson.ParseBytes(rawJSON)
	if failure := translatorcommon.GeminiClaudeTerminalError(root, false); failure != nil {
		return failure
	}
	tools := geminiClaudeToolProjections(originalRequestRawJSON, requestRawJSON)

	out := []byte((`{"id":"","type":"message","role":"assistant","model":"","content":[],"stop_reason":null,"` +
		`stop_sequence":null,"usage":{"input_tokens":0,"output_tokens":0}}`))
	out, _ = sjson.SetBytes(out, "id", translatorcommon.ResponseID(root.Get("responseId").String(), "msg_"))
	out, _ = sjson.SetBytes(out, "model", root.Get("modelVersion").String())

	usageMetadata := root.Get("usageMetadata")
	inputTokens, outputTokens, cacheReadTokens := claudeUsageFromGemini(usageMetadata)
	out, _ = sjson.SetBytes(out, "usage.input_tokens", inputTokens)
	out, _ = sjson.SetBytes(out, "usage.output_tokens", outputTokens)
	if usageMetadata.Get("cachedContentTokenCount").Exists() {
		out, _ = sjson.SetBytes(out, "usage.cache_read_input_tokens", cacheReadTokens)
	}

	parts := root.Get("candidates.0.content.parts")
	textBuilder := strings.Builder{}
	thinkingBuilder := strings.Builder{}
	thinkingSignature := ""
	toolState := &params{}
	toolState.reserveToolUseIDs(parts)
	hasToolCall := false

	flushText := func() {
		if textBuilder.Len() == 0 {
			return
		}
		block := []byte(`{"type":"text","text":""}`)
		block, _ = sjson.SetBytes(block, "text", textBuilder.String())
		out, _ = sjson.SetRawBytes(out, "content.-1", block)
		textBuilder.Reset()
	}

	flushThinking := func() {
		if thinkingBuilder.Len() == 0 && thinkingSignature == "" {
			return
		}
		block := []byte(`{"type":"thinking","thinking":""}`)
		block, _ = sjson.SetBytes(block, "thinking", thinkingBuilder.String())
		if thinkingSignature != "" {
			block, _ = sjson.SetBytes(block, "signature", thinkingSignature)
		}
		out, _ = sjson.SetRawBytes(out, "content.-1", block)
		thinkingBuilder.Reset()
		thinkingSignature = ""
	}

	if parts.IsArray() {
		for _, part := range parts.Array() {
			if functionCall := part.Get("functionCall"); functionCall.IsObject() && !part.Get("thought").Bool() &&
				strings.TrimSpace(functionCall.Get("name").Str) != "" {
				flushThinking()
				flushText()
				hasToolCall = true

				wireName := functionCall.Get("name").String()
				tool := tools.Resolve(wireName)
				clientToolName := tool.Name
				if clientToolName == "" {
					clientToolName = wireName
				}
				toolBlock := []byte(`{"type":"tool_use","id":"","name":"","input":{}}`)
				toolBlock, _ = sjson.SetBytes(
					toolBlock, "id", nextClaudeToolUseID(toolState, translatorcommon.GeminiToolCallID(functionCall)),
				)
				toolBlock, _ = sjson.SetBytes(toolBlock, "name", clientToolName)
				if thoughtSignature, ok := compatibleGeminiPartSignature(
					part,
					signature.BlockKindGeminiFunctionCall,
				); ok {
					toolBlock, _ = sjson.SetBytes(toolBlock, "signature", thoughtSignature)
				}
				inputRaw := "{}"
				if args := functionCall.Get("args"); args.Exists() && gjson.Valid(args.Raw) {
					inputRaw = tool.Clean(args.Raw)
				}
				toolBlock, _ = sjson.SetRawBytes(toolBlock, "input", []byte(inputRaw))
				out, _ = sjson.SetRawBytes(out, "content.-1", toolBlock)
				continue
			}

			thoughtSignature, hasThoughtSignature := compatibleGeminiPartSignature(
				part,
				signature.BlockKindGeminiModelPart,
			)
			if text := part.Get("text"); text.Exists() {
				isThinking := part.Get("thought").Bool()
				if isThinking || (hasThoughtSignature && text.String() == "") {
					flushText()
					if thinkingSignature != "" && (text.Str != "" || hasThoughtSignature) ||
						!isThinking && thinkingBuilder.Len() == 0 {
						flushThinking()
					}
					thinkingBuilder.WriteString(text.String())
					if hasThoughtSignature {
						thinkingSignature = thoughtSignature
					}
					continue
				}
				if text.String() != "" {
					flushThinking()
					if hasThoughtSignature {
						flushText()
						thinkingSignature = thoughtSignature
						flushThinking()
					}
					textBuilder.WriteString(text.String())
				}
				continue
			}
			if hasThoughtSignature {
				flushText()
				if thinkingBuilder.Len() == 0 || thinkingSignature != "" {
					flushThinking()
				}
				thinkingSignature = thoughtSignature
			}
		}
	}

	flushThinking()
	flushText()

	out, _ = sjson.SetBytes(
		out, "stop_reason",
		translatorcommon.GeminiClaudeStopReason(root.Get("candidates.0.finishReason").String(), hasToolCall),
	)

	if inputTokens == int64(0) && outputTokens == int64(0) && !root.Get("usageMetadata").Exists() {
		out, _ = sjson.DeleteBytes(out, "usage")
	}

	return out
}

func tokenCount(_ context.Context, count int64) []byte {
	return translatorcommon.ClaudeInputTokensJSON(count)
}
