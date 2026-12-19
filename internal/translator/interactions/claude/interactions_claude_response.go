package claude

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	translatorcommon "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/common"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

type interactionsToClaudeStreamState struct {
	ID               string
	Model            string
	Steps            translatorcommon.InteractionStepCursor
	Signatures       map[string]bool
	TextSent         map[int]bool
	ActiveBlockType  string
	ActiveBlockIndex int
	ActiveStepIndex  int
	NextBlockIndex   int
	ToolBlocks       map[int]interactionsClaudeToolBlock
	Started          bool
	SawToolCall      bool
	Completed        bool
	Stopped          bool
	Done             bool
}

type interactionsClaudeToolBlock struct {
	ID     string
	Index  int
	Inline bool
	Closed bool
}

func convertInteractionsResponseToClaude(
	_ context.Context,
	modelName string,
	_, _, rawJSON []byte,
	param *any,
) [][]byte {
	if param == nil {
		var local any
		param = &local
	}
	if *param == nil {
		*param = &interactionsToClaudeStreamState{Model: modelName, TextSent: make(map[int]bool)}
	}
	st := (*param).(*interactionsToClaudeStreamState)
	st.Model = firstNonEmpty(st.Model, modelName)
	return convertInteractionsEventToClaude(modelName, rawJSON, st)
}

func convertInteractionsResponseToClaudeNonStream(
	_ context.Context,
	modelName string,
	_, _, rawJSON []byte,
	_ *any,
) []byte {
	root := gjson.ParseBytes(rawJSON)
	interaction := root
	if nested := root.Get("interaction"); nested.Exists() {
		interaction = nested
	}
	if interaction.Get("status").String() == "failed" {
		frames := appendClaudeError(nil, root, &interactionsToClaudeStreamState{})
		for line := range bytes.SplitSeq(frames[len(frames)-1], []byte("\n")) {
			if bytes.HasPrefix(line, []byte("data:")) {
				return bytes.TrimSpace(line[5:])
			}
		}
	}
	out := []byte((`{"id":"","type":"message","role":"assistant","model":"","content":[],"` +
		`stop_reason":"end_turn","stop_sequence":null,"usage":{"input_tokens":0` +
		`,"output_tokens":0}}`))
	out, _ = sjson.SetBytes(
		out, "id", firstNonEmpty(
			interaction.Get("id").String(), root.Get("id").String(), fmt.Sprintf("msg_%d", time.Now().UnixNano()),
		),
	)
	out, _ = sjson.SetBytes(out, "model", firstNonEmpty(interaction.Get("model").String(), modelName))
	steps := interaction.Get("steps")
	if !steps.Exists() {
		steps = root.Get("steps")
	}
	signatureModel := firstNonEmpty(interaction.Get("model").String(), root.Get("model").String(), modelName)
	sawToolCall := false
	steps.ForEach(
		func(_, step gjson.Result) bool {
			switch step.Get("type").String() {
			case "thought":
				signature := translatorcommon.CompatibleInteractionsSignature(
					signatureModel, interactionsSignature(step), false,
				)
				texts := translatorcommon.InteractionsThoughtTexts(step)
				if len(texts) == 0 && signature != "" {
					texts = []string{""}
				}
				for n, text := range texts {
					block := []byte(`{"type":"thinking","thinking":""}`)
					block, _ = sjson.SetBytes(block, "thinking", text)
					if signature != "" && n == len(texts)-1 {
						block, _ = sjson.SetBytes(block, "signature", signature)
					}
					out, _ = sjson.SetRawBytes(out, "content.-1", block)
				}
			case "function_call":
				sawToolCall = true
				block := []byte(`{"type":"tool_use","id":"","name":"","input":{}}`)
				block, _ = sjson.SetBytes(block, "id", interactionsToolID(step))
				block, _ = sjson.SetBytes(block, "name", step.Get("name").String())
				if signature := translatorcommon.CompatibleInteractionsSignature(
					signatureModel, interactionsSignature(step), true,
				); signature != "" {
					block, _ = sjson.SetBytes(block, "signature", signature)
				}
				if arguments := interactionsClaudeInlineArguments(step); arguments != "" {
					block, _ = sjson.SetRawBytes(block, "input", []byte(arguments))
				}
				out, _ = sjson.SetRawBytes(out, "content.-1", block)
			default:
				for _, text := range translatorcommon.InteractionsContentTexts(step.Get("content")) {
					block := []byte(`{"type":"text","text":""}`)
					block, _ = sjson.SetBytes(block, "text", text)
					out, _ = sjson.SetRawBytes(out, "content.-1", block)
				}
			}
			return true
		},
	)
	out, _ = sjson.SetBytes(out, "stop_reason", interactionsClaudeStopReason(root, sawToolCall))
	out = setClaudeUsageFromInteractions(out, "usage", translatorcommon.InteractionsUsage(root))
	return out
}

func convertInteractionsEventToClaude(modelName string, rawJSON []byte, st *interactionsToClaudeStreamState) [][]byte {
	payload := translatorcommon.SSEFramePayload(rawJSON)
	if len(payload) == 0 {
		return nil
	}
	if bytes.Equal(bytes.TrimSpace(payload), []byte("[DONE]")) {
		return appendClaudeMessageStop(nil, st)
	}
	root := gjson.ParseBytes(payload)
	if !root.Exists() || st.Done {
		return nil
	}
	eventType := root.Get("event_type").String()
	if st.Completed && eventType != "done" {
		return nil
	}
	switch eventType {
	case "interaction.created":
		interaction := root.Get("interaction")
		st.ID = firstNonEmpty(interaction.Get("id").String(), st.ID)
		st.Model = firstNonEmpty(interaction.Get("model").String(), st.Model, modelName)
		return appendClaudeMessageStart(nil, st)
	case "step.start", "step.delta", "step.stop":
		index := st.Steps.Index(root)
		if index < 0 {
			return nil
		}
		switch eventType {
		case "step.start":
			return interactionsStepStartToClaude(index, root.Get("step"), st)
		case "step.delta":
			return interactionsStepDeltaToClaude(index, root, st)
		default: // step.stop
			step := root.Get("step")
			if block, known := st.ToolBlocks[index]; known {
				if block.Closed {
					return nil
				}
				block.Closed = true
				st.ToolBlocks[index] = block
				out := appendClaudeIndexedBlockStop(nil, block.Index)
				if id := firstNonEmpty(step.Get("call_id").Str, step.Get("id").Str); id != "" && id != block.ID {
					return out
				}
				return appendGoogleClaudeSignature(out, st, index, step)
			}
			out := appendGoogleClaudeSignature(nil, st, index, step)
			if st.ActiveStepIndex == index {
				return appendClaudeContentBlockStop(out, st)
			}
			return out
		}
	case "interaction.completed", "finish":
		var out [][]byte
		if translatorcommon.IsGoogleInteraction(st.Model) {
			out = appendGoogleClaudeSnapshot(root, st)
		}
		return appendClaudeMessageDelta(out, root, st)
	case "response.failed", "interaction.failed":
		return appendClaudeError(nil, root, st)
	case "done":
		return appendClaudeMessageStop(nil, st)
	}
	return nil
}

func appendGoogleClaudeSnapshot(root gjson.Result, st *interactionsToClaudeStreamState) [][]byte {
	steps := translatorcommon.GeminiField(root, gjson.Result.IsArray, "interaction.steps", "steps")
	var out [][]byte
	byID := make(map[string]int, len(st.ToolBlocks))
	for index, block := range st.ToolBlocks {
		byID[block.ID] = index
	}
	for position, step := range steps.Array() {
		index := translatorcommon.InteractionStepIndex(step, position)
		if index < 0 {
			continue
		}
		switch step.Get("type").Str {
		case "function_call":
			id := interactionsToolID(step)
			if existing, ok := byID[id]; ok {
				out = appendGoogleClaudeSignature(out, st, existing, step)
				continue
			}
			if _, known := st.ToolBlocks[index]; known || step.Get("name").Str == "" {
				continue
			}
			out = append(out, interactionsStepStartToClaude(index, step, st)...)
			byID[id] = index
		case "thought", "model_output":
			thought := step.Get("type").Str == "thought"
			if !st.TextSent[index] {
				texts := translatorcommon.InteractionsThoughtTexts(step)
				for _, text := range texts {
					out = appendClaudeMessageStart(out, st)
					if thought {
						out = appendClaudeContentBlockStart(out, "thinking", index, st)
						out = appendClaudeContentDelta(out, "thinking_delta", "thinking", text, st.ActiveBlockIndex)
					} else {
						out = appendClaudeContentBlockStart(out, "text", index, st)
						out = appendClaudeContentDelta(out, "text_delta", "text", text, st.ActiveBlockIndex)
					}
				}
			}
			if thought {
				out = appendGoogleClaudeSignature(out, st, index, step)
			}
		}
	}
	return out
}

func appendGoogleClaudeSignature(
	out [][]byte,
	st *interactionsToClaudeStreamState,
	index int,
	part gjson.Result,
) [][]byte {
	sig := translatorcommon.GoogleInteractionSignature(st.Model, part)
	if sig == "" || st.Signatures[sig] {
		return out
	}
	if st.Signatures == nil {
		st.Signatures = make(map[string]bool)
	}
	st.Signatures[sig] = true
	out = appendClaudeMessageStart(out, st)
	out = appendClaudeContentBlockStart(out, "thinking", index, st)
	out = appendClaudeContentDelta(out, "signature_delta", "signature", sig, st.ActiveBlockIndex)
	return appendClaudeContentBlockStop(out, st)
}

func interactionsStepStartToClaude(index int, step gjson.Result, st *interactionsToClaudeStreamState) [][]byte {
	if _, known := st.ToolBlocks[index]; known {
		return nil
	}
	stepType := step.Get("type").Str
	switch stepType {
	case "function_call", "thought", "model_output", "text":
	default:
		return nil
	}
	out := appendClaudeMessageStart(nil, st)
	switch stepType {
	case "function_call":
		return appendClaudeToolBlockStart(out, index, interactionsToolID(step), step, st)
	case "thought":
		out = appendClaudeContentBlockStart(out, "thinking", index, st)
		for _, text := range translatorcommon.InteractionsThoughtTexts(step) {
			st.TextSent[index] = true
			out = appendClaudeContentDelta(out, "thinking_delta", "thinking", text, st.ActiveBlockIndex)
		}
		if translatorcommon.IsGoogleInteraction(st.Model) {
			return appendGoogleClaudeSignature(out, st, index, step)
		}
		if signature := translatorcommon.CompatibleInteractionsSignature(
			st.Model, interactionsSignature(step), false,
		); signature != "" {
			out = appendClaudeContentDelta(out, "signature_delta", "signature", signature, st.ActiveBlockIndex)
		}
		return out
	default:
		return appendClaudeContentBlockStart(out, "text", index, st)
	}
}

func interactionsStepDeltaToClaude(index int, root gjson.Result, st *interactionsToClaudeStreamState) [][]byte {
	delta := root.Get("delta")
	tool, knownTool := st.ToolBlocks[index]
	deltaType := delta.Get("type").String()
	if deltaType == "thought_signature" && translatorcommon.IsGoogleInteraction(st.Model) {
		return appendGoogleClaudeSignature(nil, st, index, delta)
	}
	if knownTool && (tool.Closed || deltaType != "arguments_delta") {
		return nil
	}
	switch deltaType {
	case "thought_summary":
		out := appendClaudeMessageStart(nil, st)
		out = appendClaudeContentBlockStart(out, "thinking", index, st)
		text := firstNonEmpty(delta.Get("content.text").String(), delta.Get("text").String())
		st.TextSent[index] = text != "" || st.TextSent[index]
		return appendClaudeContentDelta(out, "thinking_delta", "thinking", text, st.ActiveBlockIndex)
	case "thought_signature":
		signature := translatorcommon.CompatibleInteractionsSignature(st.Model, interactionsSignature(delta), false)
		if signature == "" {
			return nil
		}
		out := appendClaudeMessageStart(nil, st)
		out = appendClaudeContentBlockStart(out, "thinking", index, st)
		return appendClaudeContentDelta(out, "signature_delta", "signature", signature, st.ActiveBlockIndex)
	case "arguments_delta":
		var out [][]byte
		if !knownTool {
			step := root.Get("step")
			if strings.TrimSpace(step.Get("name").String()) == "" {
				return nil
			}
			id := firstNonEmpty(
				step.Get("call_id").String(), step.Get("id").String(), step.Get("tool_use_id").String(),
				fmt.Sprintf("toolu_%d", index),
			)
			out = appendClaudeToolBlockStart(appendClaudeMessageStart(nil, st), index, id, step, st)
			tool = st.ToolBlocks[index]
		}
		if tool.Inline {
			return out
		}
		fragment := firstExisting(delta, "arguments", "args").String()
		return appendClaudeContentDelta(out, "input_json_delta", "partial_json", fragment, tool.Index)
	default:
		text := firstNonEmpty(delta.Get("text").Str, delta.Get("content.text").Str)
		if text == "" {
			return nil
		}
		st.TextSent[index] = true
		out := appendClaudeMessageStart(nil, st)
		out = appendClaudeContentBlockStart(out, "text", index, st)
		return appendClaudeContentDelta(out, "text_delta", "text", text, st.ActiveBlockIndex)
	}
}

func appendClaudeMessageStart(out [][]byte, st *interactionsToClaudeStreamState) [][]byte {
	if st.Started {
		return out
	}
	msg := []byte((`{"type":"message_start","message":{"id":"","type":"message","role":"assistant","content":[` +
		`],"model":"","stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":0,"output_tokens":0}}}`))
	msg, _ = sjson.SetBytes(msg, "message.id", firstNonEmpty(st.ID, fmt.Sprintf("msg_%d", time.Now().UnixNano())))
	msg, _ = sjson.SetBytes(msg, "message.model", st.Model)
	st.Started = true
	return append(out, translatorcommon.AppendSSEEventBytes(nil, "message_start", msg, 3))
}

func appendClaudeContentBlockStart(
	out [][]byte,
	blockType string,
	stepIndex int,
	st *interactionsToClaudeStreamState,
) [][]byte {
	if st.ActiveBlockType == blockType && st.ActiveStepIndex == stepIndex {
		return out
	}
	out = appendClaudeContentBlockStop(out, st)
	var block []byte
	if blockType == "thinking" {
		block = []byte(`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`)
	} else {
		block = []byte(`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`)
	}
	st.ActiveBlockIndex = st.NextBlockIndex
	st.NextBlockIndex++
	st.ActiveStepIndex = stepIndex
	st.ActiveBlockType = blockType
	block, _ = sjson.SetBytes(block, "index", st.ActiveBlockIndex)
	return append(out, translatorcommon.AppendSSEEventBytes(nil, "content_block_start", block, 3))
}

func appendClaudeToolBlockStart(
	out [][]byte,
	stepIndex int,
	id string,
	step gjson.Result,
	st *interactionsToClaudeStreamState,
) [][]byte {
	out = appendClaudeContentBlockStop(out, st)
	block := []byte(
		`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"","name":"","input":{}}}`,
	)
	block, _ = sjson.SetBytes(block, "index", st.NextBlockIndex)
	block, _ = sjson.SetBytes(block, "content_block.id", id)
	block, _ = sjson.SetBytes(block, "content_block.name", step.Get("name").String())
	if signature := translatorcommon.CompatibleInteractionsSignature(
		st.Model, interactionsSignature(step), true,
	); signature != "" {
		if st.Signatures == nil {
			st.Signatures = make(map[string]bool)
		}
		st.Signatures[signature] = true
		block, _ = sjson.SetBytes(block, "content_block.signature", signature)
	}
	out = append(out, translatorcommon.AppendSSEEventBytes(nil, "content_block_start", block, 3))
	arguments := interactionsClaudeInlineArguments(step)
	tool := interactionsClaudeToolBlock{Index: st.NextBlockIndex, ID: id}
	// An empty object is often a placeholder for the argument deltas that follow.
	if arguments != "" && strings.TrimSpace(arguments[1:len(arguments)-1]) != "" {
		tool.Inline = true
		out = appendClaudeContentDelta(out, "input_json_delta", "partial_json", arguments, tool.Index)
	}
	if st.ToolBlocks == nil {
		st.ToolBlocks = make(map[int]interactionsClaudeToolBlock)
	}
	st.ToolBlocks[stepIndex] = tool
	st.SawToolCall = true
	st.NextBlockIndex++
	return out
}

func interactionsClaudeInlineArguments(step gjson.Result) string {
	arguments := strings.TrimSpace(firstExisting(step, "arguments", "args").String())
	if gjson.Valid(arguments) && gjson.Parse(arguments).IsObject() {
		return arguments
	}
	return ""
}

func appendClaudeContentDelta(out [][]byte, deltaType, field, value string, index int) [][]byte {
	if value == "" && deltaType != "input_json_delta" {
		return out
	}
	delta := []byte(`{"type":"content_block_delta","index":0,"delta":{"type":""}}`)
	delta, _ = sjson.SetBytes(delta, "index", index)
	delta, _ = sjson.SetBytes(delta, "delta.type", deltaType)
	delta, _ = sjson.SetBytes(delta, "delta."+field, value)
	return append(out, translatorcommon.AppendSSEEventBytes(nil, "content_block_delta", delta, 3))
}

func appendClaudeContentBlockStop(out [][]byte, st *interactionsToClaudeStreamState) [][]byte {
	if st.ActiveBlockType == "" {
		return out
	}
	st.ActiveBlockType = ""
	return appendClaudeIndexedBlockStop(out, st.ActiveBlockIndex)
}

func appendClaudeIndexedBlockStop(out [][]byte, index int) [][]byte {
	stop, _ := sjson.SetBytes([]byte(`{"type":"content_block_stop","index":0}`), "index", index)
	return append(out, translatorcommon.AppendSSEEventBytes(nil, "content_block_stop", stop, 3))
}

func appendClaudePendingBlockStops(out [][]byte, st *interactionsToClaudeStreamState) [][]byte {
	var tools []int
	for _, tool := range st.ToolBlocks {
		if !tool.Closed {
			tools = append(tools, tool.Index)
		}
	}
	slices.Sort(tools)
	for _, index := range tools {
		out = appendClaudeIndexedBlockStop(out, index)
	}
	st.ToolBlocks = nil
	return appendClaudeContentBlockStop(out, st)
}

func appendClaudeMessageDelta(out [][]byte, root gjson.Result, st *interactionsToClaudeStreamState) [][]byte {
	if st.Completed {
		return out
	}
	out = appendClaudeMessageStart(out, st)
	out = appendClaudePendingBlockStops(out, st)
	payload := []byte((`{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"` +
		`usage":{"input_tokens":0,"output_tokens":0}}`))
	payload, _ = sjson.SetBytes(payload, "delta.stop_reason", interactionsClaudeStopReason(root, st.SawToolCall))
	payload = setClaudeUsageFromInteractions(payload, "usage", translatorcommon.InteractionsUsage(root))
	out = append(out, translatorcommon.AppendSSEEventBytes(nil, "message_delta", payload, 3))
	st.Completed = true
	return out
}

func appendClaudeMessageStop(out [][]byte, st *interactionsToClaudeStreamState) [][]byte {
	if st.Done {
		return out
	}
	if !st.Completed {
		out = appendClaudeMessageDelta(out, gjson.Result{}, st)
	}
	if !st.Stopped {
		out = append(out, translatorcommon.AppendSSEEventString(nil, "message_stop", `{"type":"message_stop"}`, 3))
		st.Stopped = true
	}
	st.Done = true
	return out
}

func appendClaudeError(out [][]byte, root gjson.Result, st *interactionsToClaudeStreamState) [][]byte {
	out = appendClaudePendingBlockStops(out, st)
	st.Completed = true
	st.Done = true
	errNode, message := translatorcommon.InteractionsErrorDetails(root)
	errType := errNode.Get("type").String()
	if errType == "" {
		errType = "api_error"
	}
	payload := []byte(`{"type":"error","error":{"type":"","message":""}}`)
	payload, _ = sjson.SetBytes(payload, "error.type", errType)
	payload, _ = sjson.SetBytes(payload, "error.message", message)
	return append(out, translatorcommon.AppendSSEEventBytes(nil, "error", payload, 3))
}

func interactionsClaudeStopReason(root gjson.Result, sawToolCall bool) string {
	status := firstNonEmpty(root.Get("interaction.status").String(), root.Get("status").String())
	finish := firstNonEmpty(root.Get("interaction.finish_reason").String(), root.Get("finish_reason").String())
	if status == "incomplete" || finish == "length" || finish == "max_tokens" {
		return "max_tokens"
	}
	if sawToolCall {
		return "tool_use"
	}
	return "end_turn"
}

func setClaudeUsageFromInteractions(out []byte, path string, usage gjson.Result) []byte {
	if !usage.Exists() {
		return out
	}
	cached, hasCached := firstUsageInt(
		usage, "cache_read_input_tokens", "cache_read_tokens", "cached_tokens", "total_cached_tokens",
	)
	cacheWrite, hasCacheWrite := firstUsageInt(
		usage, "cache_creation_input_tokens", "cache_creation_tokens", "cache_write_tokens",
	)
	input, hasInput := firstUsageInt(usage, "input_tokens")
	if !hasInput {
		if total, ok := firstUsageInt(usage, "total_input_tokens", "prompt_tokens"); ok {
			input, hasInput = max(int64(0), total-max(int64(0), cached)-max(int64(0), cacheWrite)), true
		}
	}
	if hasInput {
		out, _ = sjson.SetBytes(out, path+".input_tokens", input)
	}
	output, hasOutput := firstUsageInt(usage, "output_tokens", "total_output_tokens")
	if thought, ok := firstUsageInt(usage, "reasoning_tokens", "total_thought_tokens"); ok && thought > 0 {
		separate := !hasOutput || usage.Get("output_tokens").Type != gjson.Number
		if total, hasTotal := firstUsageInt(usage, "total_tokens"); hasOutput && hasTotal && total >= output {
			if rawInput, ok := firstUsageInt(usage, "total_input_tokens", "input_tokens", "prompt_tokens"); ok {
				separate = total-output != rawInput
			}
		}
		if separate && output <= math.MaxInt64-thought {
			output += thought
			hasOutput = true
		}
	}
	if hasOutput {
		out, _ = sjson.SetBytes(out, path+".output_tokens", output)
	}
	if hasCached {
		out, _ = sjson.SetBytes(out, path+".cache_read_input_tokens", max(int64(0), cached))
	}
	if hasCacheWrite {
		out, _ = sjson.SetBytes(out, path+".cache_creation_input_tokens", max(int64(0), cacheWrite))
	}
	return out
}

func interactionsToolID(root gjson.Result) string {
	return firstNonEmpty(
		root.Get("call_id").String(), root.Get("id").String(), root.Get("tool_use_id").String(), "toolu_interactions",
	)
}

func interactionsSignature(root gjson.Result) string {
	return firstNonEmpty(
		root.Get("signature").String(),
		root.Get("thought_signature").String(),
		root.Get("thoughtSignature").String(),
		root.Get("extra_content.google.thought_signature").String(),
		root.Get("extra_content.google.thoughtSignature").Str,
		root.Get("extraContent.google.thought_signature").Str,
		root.Get("extraContent.google.thoughtSignature").Str,
	)
}

func firstExisting(root gjson.Result, paths ...string) gjson.Result {
	for _, path := range paths {
		if value := root.Get(path); value.Exists() {
			return value
		}
	}
	return gjson.Result{}
}

func firstUsageInt(root gjson.Result, paths ...string) (int64, bool) {
	for _, path := range paths {
		if value := root.Get(path); value.Type == gjson.Number && value.Int() >= 0 {
			return value.Int(), true
		}
	}
	return 0, false
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}
