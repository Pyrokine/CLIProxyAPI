package chat_completions

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"time"

	translatorcommon "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/common"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

type interactionsToOpenAIChatStreamState struct {
	ID               string
	Model            string
	EnvironmentID    string
	Created          int64
	Started          bool
	Completed        bool
	SawToolCall      bool
	Steps            translatorcommon.InteractionStepCursor
	PendingSignature string
	PendingIndex     int
	StoppedTools     map[int]bool
	ToolSignatures   map[int]string
	StepTypes        map[int]string
	ToolIDs          map[int]string
	ToolNames        map[int]string
	ToolIndexes      map[int]int
	NextToolIndex    int
	ToolArguments    map[int]*strings.Builder
	TextByStepIndex  map[int]*strings.Builder
}

func convertInteractionsResponseToOpenAI(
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
		*param = &interactionsToOpenAIChatStreamState{Model: modelName}
	}
	st := (*param).(*interactionsToOpenAIChatStreamState)
	st.Model = firstNonEmpty(st.Model, modelName)
	st.ensureMaps()
	return convertInteractionsEventToOpenAIChat(modelName, rawJSON, st)
}

func convertInteractionsResponseToOpenAINonStream(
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
		return interactionsFailedToOpenAIChat(root)[0]
	}
	out := []byte((`{"id":"","object":"chat.completion","created":0,"model":"","choices":[` +
		`{"index":0,"message":{"role":"assistant","content":""},"finish_reason"` +
		`:"stop"}]}`))
	out, _ = sjson.SetBytes(
		out, "id", firstNonEmpty(
			interaction.Get("id").String(), root.Get("id").String(), fmt.Sprintf("chatcmpl_%d", time.Now().UnixNano()),
		),
	)
	out, _ = sjson.SetBytes(out, "created", time.Now().Unix())
	out, _ = sjson.SetBytes(out, "model", firstNonEmpty(interaction.Get("model").String(), modelName))
	steps := interaction.Get("steps")
	if !steps.Exists() {
		steps = root.Get("steps")
	}
	var textBuilder strings.Builder
	var reasoningBuilder strings.Builder
	sawToolCall := false
	model := firstNonEmpty(interaction.Get("model").Str, modelName)
	pendingSignature := ""
	steps.ForEach(
		func(_, step gjson.Result) bool {
			switch step.Get("type").String() {
			case "model_output":
				for _, text := range translatorcommon.InteractionsContentTexts(step.Get("content")) {
					textBuilder.WriteString(text)
				}
			case "thought":
				for _, text := range translatorcommon.InteractionsThoughtTexts(step) {
					reasoningBuilder.WriteString(text)
				}
				if sig := translatorcommon.GoogleInteractionSignature(model, step); sig != "" {
					pendingSignature = sig
				}
			case "function_call":
				sawToolCall = true
				call := openAIChatToolCallFromInteractions(step, gjson.Result{}, isAntigravityModel(model))
				if sig := firstNonEmpty(
					translatorcommon.GoogleInteractionSignature(model, step), pendingSignature,
				); sig != "" {
					call, _ = sjson.SetBytes(call, "extra_content.google.thought_signature", sig)
				}
				pendingSignature = ""
				out, _ = sjson.SetRawBytes(out, "choices.0.message.tool_calls.-1", call)
			}
			return true
		},
	)
	if textBuilder.Len() > 0 {
		out, _ = sjson.SetBytes(out, "choices.0.message.content", textBuilder.String())
	}
	if reasoningBuilder.Len() > 0 {
		out, _ = sjson.SetBytes(out, "choices.0.message.reasoning_content", reasoningBuilder.String())
	}
	if sawToolCall && textBuilder.Len() == 0 {
		out, _ = sjson.SetBytes(out, "choices.0.message.content", nil)
	}
	out, _ = sjson.SetBytes(out, "choices.0.finish_reason", interactionsChatFinishReason(root, sawToolCall))
	if environmentID := interactionEnvironmentID(interaction, root); environmentID != "" {
		out, _ = sjson.SetBytes(out, "environment_id", environmentID)
	}
	out = setOpenAIChatUsageFromInteractions(out, "usage", translatorcommon.InteractionsUsage(root))
	return out
}

func convertInteractionsEventToOpenAIChat(
	modelName string,
	rawJSON []byte,
	st *interactionsToOpenAIChatStreamState,
) [][]byte {
	payload := translatorcommon.SSEFramePayload(rawJSON)
	if len(payload) == 0 || bytes.Equal(bytes.TrimSpace(payload), []byte("[DONE]")) {
		return nil
	}
	root := gjson.ParseBytes(payload)
	if !root.Exists() || st.Completed {
		return nil
	}
	switch root.Get("event_type").String() {
	case "interaction.created":
		interaction := root.Get("interaction")
		st.ID = firstNonEmpty(interaction.Get("id").String(), st.ID)
		st.Model = firstNonEmpty(interaction.Get("model").String(), st.Model, modelName)
		st.EnvironmentID = firstNonEmpty(interactionEnvironmentID(interaction, root), st.EnvironmentID)
		return ensureOpenAIChatStarted(nil, st)
	case "step.start", "step.delta", "step.stop":
		index := st.Steps.Index(root)
		if index < 0 {
			return nil
		}
		step := root.Get("step")
		switch root.Get("event_type").Str {
		case "step.start":
			return interactionsStepStartToOpenAIChat(modelName, root, st, index)
		case "step.delta":
			if root.Get("delta.type").Str != "thought_signature" {
				return interactionsStepDeltaToOpenAIChat(index, root, st)
			}
			step = root.Get("delta")
		}
		if st.StepTypes[index] == "function_call" {
			if id := firstNonEmpty(step.Get("call_id").Str, step.Get("id").Str); id != "" && id != st.ToolIDs[index] {
				return nil
			}
			if root.Get("event_type").Str == "step.stop" {
				if st.StoppedTools == nil {
					st.StoppedTools = make(map[int]bool)
				}
				st.StoppedTools[index] = true
			}
			if sig := translatorcommon.GoogleInteractionSignature(st.Model, step); sig != "" {
				st.ToolSignatures[index] = sig
			}
		} else if sig := translatorcommon.GoogleInteractionSignature(st.Model, step); sig != "" {
			st.PendingIndex, st.PendingSignature = index, sig
		}
		return nil
	case "interaction.completed", "finish":
		st.EnvironmentID = firstNonEmpty(interactionEnvironmentID(root.Get("interaction"), root), st.EnvironmentID)
		out := ensureOpenAIChatStarted(nil, st)
		if translatorcommon.IsGoogleInteraction(st.Model) {
			out = appendGoogleChatSnapshot(out, root, st)
		}
		return appendOpenAIChatCompleted(out, root, st)
	case "response.failed", "interaction.failed":
		st.Completed = true
		return interactionsFailedToOpenAIChat(root)
	case "done":
		return nil
	}
	return nil
}

func appendGoogleChatSnapshot(out [][]byte, root gjson.Result, st *interactionsToOpenAIChatStreamState) [][]byte {
	steps := translatorcommon.GeminiField(root, gjson.Result.IsArray, "interaction.steps", "steps").Array()
	pending := ""
	byID := make(map[string]int, len(st.ToolIDs))
	next := 0
	for index, id := range st.ToolIDs {
		byID[id] = index
		next = max(next, index+1)
	}
	for position, step := range steps {
		source := translatorcommon.InteractionStepIndex(step, position)
		if source < 0 {
			continue
		}
		sig := translatorcommon.GoogleInteractionSignature(st.Model, step)
		switch step.Get("type").Str {
		case "thought":
			pending = sig
			if st.PendingSignature != "" && (st.PendingSignature == sig || source == st.PendingIndex) {
				pending = firstNonEmpty(sig, st.PendingSignature)
				st.PendingSignature = ""
			}
			if st.TextByStepIndex[source] == nil {
				for _, text := range translatorcommon.InteractionsThoughtTexts(step) {
					out = append(out, openAIChatDeltaChunk(st, "reasoning_content", text))
				}
			}
		case "model_output":
			if st.TextByStepIndex[source] == nil {
				for _, text := range translatorcommon.InteractionsContentTexts(step.Get("content")) {
					out = append(out, openAIChatDeltaChunk(st, "content", text))
				}
			}
		case "function_call":
			id := firstNonEmpty(step.Get("call_id").Str, step.Get("id").Str)
			index, known := byID[id]
			if id == "" && st.StepTypes[source] == "function_call" && st.ToolNames[source] == step.Get("name").Str {
				index, known = source, true
			}
			if !known {
				index = max(next, source)
				next = index + 1
				if id != "" {
					byID[id] = index
				}
				if st.PendingSignature != "" &&
					(source > st.PendingIndex || !step.Get("index").Exists() && len(steps) == 1) {
					pending = firstNonEmpty(pending, st.PendingSignature)
					st.PendingSignature = ""
				}
				event, _ := sjson.SetRawBytes([]byte(`{}`), "step", []byte(step.Raw))
				out = append(out, interactionsStepStartToOpenAIChat(st.Model, gjson.ParseBytes(event), st, index)...)
			} else if st.ToolArguments[index].Len() == 0 && step.Get("arguments").Exists() {
				args := jsonStringValue(step.Get("arguments"), "{}")
				st.ToolArguments[index].WriteString(args)
				out = append(out, openAIChatToolCallArgumentsChunk(st, index, args))
			}
			if st.ToolArguments[index].Len() == 0 {
				st.ToolArguments[index].WriteString("{}")
				out = append(out, openAIChatToolCallArgumentsChunk(st, index, "{}"))
			}
			st.ToolSignatures[index] = firstNonEmpty(sig, st.ToolSignatures[index], pending)
			pending = ""
		}
	}
	// Wait for a late per-call signature before emitting one value for each tool.
	calls := make([]int, st.NextToolIndex)
	for step, index := range st.ToolIndexes {
		calls[index] = step
	}
	for index, step := range calls {
		if args := st.ToolArguments[step]; st.StoppedTools[step] && args != nil && args.Len() == 0 {
			out = append(out, openAIChatToolCallArgumentsChunk(st, step, "{}"))
		}
		if sig := st.ToolSignatures[step]; sig != "" {
			chunk := openAIChatBaseChunk(st)
			chunk, _ = sjson.SetBytes(chunk, "choices.0.delta.tool_calls.0.index", index)
			chunk, _ = sjson.SetBytes(chunk, "choices.0.delta.tool_calls.0.extra_content.google.thought_signature", sig)
			out = append(out, chunk)
		}
	}
	return out
}

func interactionsStepStartToOpenAIChat(
	modelName string,
	root gjson.Result,
	st *interactionsToOpenAIChatStreamState,
	index int,
) [][]byte {
	out := ensureOpenAIChatStarted(nil, st)
	step := root.Get("step")
	stepType := step.Get("type").String()
	st.StepTypes[index] = stepType
	switch stepType {
	case "thought":
		st.PendingIndex, st.PendingSignature = index, translatorcommon.GoogleInteractionSignature(st.Model, step)
		for _, text := range translatorcommon.InteractionsThoughtTexts(step) {
			if st.TextByStepIndex[index] == nil {
				st.TextByStepIndex[index] = &strings.Builder{}
			}
			st.TextByStepIndex[index].WriteString(text)
			out = append(out, openAIChatDeltaChunk(st, "reasoning_content", text))
		}
		return out
	case "function_call":
		st.ToolSignatures[index] = translatorcommon.GoogleInteractionSignature(st.Model, step)
		if st.PendingSignature != "" && st.PendingIndex < index && root.Get("event_type").Str == "step.start" {
			st.ToolSignatures[index] = firstNonEmpty(st.ToolSignatures[index], st.PendingSignature)
			st.PendingSignature = ""
		}
		st.SawToolCall = true
		st.ToolIDs[index] = firstNonEmpty(
			step.Get("call_id").String(), step.Get("id").String(), fmt.Sprintf("call_%d", index),
		)
		name := step.Get("name").String()
		if isAntigravityModel(firstNonEmpty(st.Model, modelName)) {
			name = translatorcommon.AntigravityUpstreamToolNameToClient(name)
		}
		st.ToolNames[index] = name
		if st.ToolArguments[index] == nil {
			st.ToolArguments[index] = &strings.Builder{}
		}
		if args := step.Get("arguments"); args.Exists() && strings.TrimSpace(args.Raw) != "{}" {
			st.ToolArguments[index].WriteString(jsonStringValue(args, "{}"))
		}
		return append(out, openAIChatToolCallStartChunk(st, index))
	default:
		return out
	}
}

func interactionsStepDeltaToOpenAIChat(
	index int,
	root gjson.Result,
	st *interactionsToOpenAIChatStreamState,
) [][]byte {
	delta := root.Get("delta")
	out := ensureOpenAIChatStarted(nil, st)
	switch delta.Get("type").String() {
	case "thought_summary":
		text := firstNonEmpty(delta.Get("content.text").String(), delta.Get("text").String())
		if text == "" {
			return out
		}
		if st.TextByStepIndex[index] == nil {
			st.TextByStepIndex[index] = &strings.Builder{}
		}
		st.TextByStepIndex[index].WriteString(text)
		return append(out, openAIChatDeltaChunk(st, "reasoning_content", text))
	case "arguments_delta":
		args := delta.Get("arguments").String()
		if st.ToolArguments[index] == nil {
			st.ToolArguments[index] = &strings.Builder{}
		}
		st.ToolArguments[index].WriteString(args)
		return append(out, openAIChatToolCallArgumentsChunk(st, index, args))
	default:
		text := delta.Get("text").String()
		if text == "" {
			return out
		}
		if st.TextByStepIndex[index] == nil {
			st.TextByStepIndex[index] = &strings.Builder{}
		}
		st.TextByStepIndex[index].WriteString(text)
		return append(out, openAIChatDeltaChunk(st, "content", text))
	}
}

func ensureOpenAIChatStarted(out [][]byte, st *interactionsToOpenAIChatStreamState) [][]byte {
	if st.Started {
		return out
	}
	chunk := openAIChatBaseChunk(st)
	chunk, _ = sjson.SetBytes(chunk, "choices.0.delta.role", "assistant")
	st.Started = true
	return append(out, chunk)
}

func appendOpenAIChatCompleted(out [][]byte, root gjson.Result, st *interactionsToOpenAIChatStreamState) [][]byte {
	if st.Completed {
		return out
	}
	out = ensureOpenAIChatStarted(out, st)
	chunk := openAIChatBaseChunk(st)
	chunk, _ = sjson.SetBytes(chunk, "choices.0.finish_reason", interactionsChatFinishReason(root, st.SawToolCall))
	chunk = setOpenAIChatUsageFromInteractions(chunk, "usage", translatorcommon.InteractionsUsage(root))
	st.Completed = true
	return append(out, chunk)
}

func interactionsChatFinishReason(root gjson.Result, sawToolCall bool) string {
	reason := firstNonEmpty(
		root.Get("interaction.finish_reason").String(), root.Get("finish_reason").String(),
		root.Get("interaction.incomplete_details.reason").String(), root.Get("incomplete_details.reason").String(),
	)
	switch strings.ToLower(strings.TrimSpace(reason)) {
	case "length", "max_tokens", "max_output_tokens":
		return "length"
	case "content_filter":
		return "content_filter"
	}
	if firstNonEmpty(root.Get("interaction.status").String(), root.Get("status").String()) == "incomplete" {
		return "length"
	}
	if sawToolCall {
		return "tool_calls"
	}
	return "stop"
}

func interactionsFailedToOpenAIChat(root gjson.Result) [][]byte {
	errNode, message := translatorcommon.InteractionsErrorDetails(root)
	errType := errNode.Get("type").String()
	if errType == "" {
		errType = "server_error"
	}
	out := []byte(`{"error":{"message":"","type":""}}`)
	out, _ = sjson.SetBytes(out, "error.message", message)
	out, _ = sjson.SetBytes(out, "error.type", errType)
	if code := errNode.Get("code").String(); code != "" {
		out, _ = sjson.SetBytes(out, "error.code", code)
	}
	return [][]byte{out}
}

func openAIChatBaseChunk(st *interactionsToOpenAIChatStreamState) []byte {
	chunk := []byte((`{"id":"","object":"chat.completion.chunk","created":0,"model":"","choices":[{"index":0,"` +
		`delta":{},"finish_reason":null}]}`))
	chunk, _ = sjson.SetBytes(chunk, "id", firstNonEmpty(st.ID, fmt.Sprintf("chatcmpl_%d", time.Now().UnixNano())))
	chunk, _ = sjson.SetBytes(chunk, "created", openAIChatCreated(st))
	chunk, _ = sjson.SetBytes(chunk, "model", st.Model)
	if st.EnvironmentID != "" {
		chunk, _ = sjson.SetBytes(chunk, "environment_id", st.EnvironmentID)
	}
	return chunk
}

func openAIChatDeltaChunk(st *interactionsToOpenAIChatStreamState, field, value string) []byte {
	chunk := openAIChatBaseChunk(st)
	chunk, _ = sjson.SetBytes(chunk, "choices.0.delta."+field, value)
	return chunk
}

func openAIChatToolCallStartChunk(st *interactionsToOpenAIChatStreamState, index int) []byte {
	chunk := openAIChatBaseChunk(st)
	toolCall := []byte(`{"index":0,"id":"","type":"function","function":{"name":"","arguments":""}}`)
	toolCall, _ = sjson.SetBytes(toolCall, "index", st.toolCallIndex(index))
	toolCall, _ = sjson.SetBytes(toolCall, "id", firstNonEmpty(st.ToolIDs[index], fmt.Sprintf("call_%d", index)))
	toolCall, _ = sjson.SetBytes(toolCall, "function.name", st.ToolNames[index])
	if args := st.ToolArguments[index]; args != nil && args.Len() > 0 {
		toolCall, _ = sjson.SetBytes(toolCall, "function.arguments", args.String())
	}
	chunk, _ = sjson.SetRawBytes(chunk, "choices.0.delta.tool_calls.-1", toolCall)
	return chunk
}

func openAIChatToolCallArgumentsChunk(st *interactionsToOpenAIChatStreamState, index int, arguments string) []byte {
	chunk := openAIChatBaseChunk(st)
	toolCall := []byte(`{"index":0,"function":{"arguments":""}}`)
	toolCall, _ = sjson.SetBytes(toolCall, "index", st.toolCallIndex(index))
	toolCall, _ = sjson.SetBytes(toolCall, "function.arguments", arguments)
	chunk, _ = sjson.SetRawBytes(chunk, "choices.0.delta.tool_calls.-1", toolCall)
	return chunk
}

func openAIChatToolCallFromInteractions(step, fallbackArgs gjson.Result, forAntigravity bool) []byte {
	toolCall := []byte(`{"id":"","type":"function","function":{"name":"","arguments":"{}"}}`)
	callID := firstNonEmpty(step.Get("call_id").String(), step.Get("id").String(), "call_0")
	toolCall, _ = sjson.SetBytes(toolCall, "id", callID)
	name := step.Get("name").String()
	if forAntigravity {
		name = translatorcommon.AntigravityUpstreamToolNameToClient(name)
	}
	toolCall, _ = sjson.SetBytes(toolCall, "function.name", name)
	args := step.Get("arguments")
	if !args.Exists() {
		args = fallbackArgs
	}
	toolCall, _ = sjson.SetBytes(toolCall, "function.arguments", jsonStringValue(args, "{}"))
	return toolCall
}

func setOpenAIChatUsageFromInteractions(out []byte, path string, usage gjson.Result) []byte {
	if !usage.Exists() {
		return out
	}
	if value, ok := interactionsUsageInt(usage, "input_tokens", "total_input_tokens"); ok {
		out, _ = sjson.SetBytes(out, path+".prompt_tokens", value)
	}
	if value, ok := interactionsUsageInt(usage, "output_tokens", "total_output_tokens"); ok {
		out, _ = sjson.SetBytes(out, path+".completion_tokens", value)
	}
	if value, ok := interactionsUsageInt(usage, "total_tokens"); ok {
		out, _ = sjson.SetBytes(out, path+".total_tokens", value)
	}
	if value, ok := interactionsUsageInt(usage, "cached_tokens", "total_cached_tokens"); ok {
		out, _ = sjson.SetBytes(out, path+".prompt_tokens_details.cached_tokens", value)
	}
	if value, ok := interactionsUsageInt(usage, "reasoning_tokens", "total_thought_tokens"); ok {
		out, _ = sjson.SetBytes(out, path+".completion_tokens_details.reasoning_tokens", value)
	}
	return out
}

func interactionEnvironmentID(nodes ...gjson.Result) string {
	for _, node := range nodes {
		if environmentID := firstNonEmpty(
			node.Get("environment_id").String(),
			node.Get("environment.id").String(),
			node.Get("interaction.environment_id").String(),
			node.Get("interaction.environment.id").String(),
		); environmentID != "" {
			return environmentID
		}
	}
	return ""
}

func interactionsUsageInt(root gjson.Result, paths ...string) (int64, bool) {
	for _, path := range paths {
		if value := root.Get(path); value.Exists() {
			return value.Int(), true
		}
	}
	return 0, false
}

func openAIChatCreated(st *interactionsToOpenAIChatStreamState) int64 {
	if st.Created == 0 {
		st.Created = time.Now().Unix()
	}
	return st.Created
}

func (st *interactionsToOpenAIChatStreamState) toolCallIndex(stepIndex int) int {
	if index, ok := st.ToolIndexes[stepIndex]; ok {
		return index
	}
	index := st.NextToolIndex
	st.NextToolIndex++
	st.ToolIndexes[stepIndex] = index
	return index
}

func (st *interactionsToOpenAIChatStreamState) ensureMaps() {
	if st.ToolSignatures == nil {
		st.ToolSignatures = make(map[int]string)
	}
	if st.StepTypes == nil {
		st.StepTypes = make(map[int]string)
	}
	if st.ToolIDs == nil {
		st.ToolIDs = make(map[int]string)
	}
	if st.ToolNames == nil {
		st.ToolNames = make(map[int]string)
	}
	if st.ToolIndexes == nil {
		st.ToolIndexes = make(map[int]int)
	}
	if st.ToolArguments == nil {
		st.ToolArguments = make(map[int]*strings.Builder)
	}
	if st.TextByStepIndex == nil {
		st.TextByStepIndex = make(map[int]*strings.Builder)
	}
}
