package interactions

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	translatorcommon "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/common"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// Match the native Interactions stream frame limit across all open calls.
const maxInteractionsGeminiBufferedArguments = 50 << 20

type interactionsToGeminiStreamState struct {
	ID                    string
	Model                 string
	ServiceTier           string
	Completed             bool
	FunctionSteps         map[int]*interactionsGeminiFunctionStep // nil marks a stopped or rejected index.
	BufferedArgumentBytes int
}

type interactionsGeminiFunctionStep struct {
	Name           string
	ID             string
	Signature      string
	Arguments      strings.Builder
	InlineSnapshot bool
}

func convertGeminiResponseToInteractions(
	ctx context.Context,
	modelName string,
	originalRequestRawJSON, requestRawJSON, rawJSON []byte,
	param *any,
) [][]byte {
	return convertGeminiResponseToInteractionsStream(
		ctx, modelName, originalRequestRawJSON, requestRawJSON, rawJSON, param,
	)
}

func convertGeminiResponseToInteractionsNonStream(
	_ context.Context,
	modelName string,
	originalRequestRawJSON, requestRawJSON, rawJSON []byte,
	_ *any,
) []byte {
	return convertGeminiResponseToInteractionsNonStreamDirect(
		modelName, originalRequestRawJSON, requestRawJSON, rawJSON,
	)
}

func convertInteractionsResponseToGemini(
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
		*param = &interactionsToGeminiStreamState{Model: modelName}
	}
	st := (*param).(*interactionsToGeminiStreamState)
	return convertInteractionsEventToGemini(modelName, rawJSON, st)
}

func convertInteractionsResponseToGeminiNonStream(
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
	st := &interactionsToGeminiStreamState{
		ID: firstNonEmptyInteractionString(
			interaction.Get("id").String(), root.Get("id").String(), fmt.Sprintf("response_%d", time.Now().UnixNano()),
		),
		Model: firstNonEmptyInteractionString(
			interaction.Get("model").String(), root.Get("model").String(), modelName,
		),
		ServiceTier: firstNonEmptyInteractionString(
			interaction.Get("service_tier").String(), root.Get("service_tier").String(),
		),
	}
	if interaction.Get("status").String() == "failed" {
		failure, _ := sjson.SetBytes(rawJSON, "event_type", "interaction.failed")
		return convertInteractionsEventToGemini(modelName, failure, st)[0]
	}
	var parts [][]byte
	steps := interaction.Get("steps")
	if !steps.Exists() {
		steps = root.Get("steps")
	}
	steps.ForEach(
		func(_, step gjson.Result) bool {
			parts = append(parts, interactionsStepToGeminiParts(step, st.Model)...)
			return true
		},
	)
	out := buildInteractionsGeminiChunk(
		st,
		modelName,
		parts,
		interactionsGeminiFinishReason(root, interaction),
		translatorcommon.InteractionsUsage(root),
		true,
	)
	return out
}

func convertInteractionsRequestToInteractions(_ string, inputRawJSON []byte, _ bool) []byte {
	return inputRawJSON
}

func convertInteractionsResponsePassthrough(_ context.Context, _ string, _, _, rawJSON []byte, _ *any) [][]byte {
	if len(rawJSON) == 0 {
		return nil
	}
	return [][]byte{rawJSON}
}

func convertInteractionsResponsePassthroughNonStream(_ context.Context, _ string, _, _, rawJSON []byte, _ *any) []byte {
	return rawJSON
}

func convertInteractionsEventToGemini(modelName string, rawJSON []byte, st *interactionsToGeminiStreamState) [][]byte {
	payload := interactionsGeminiSSEPayload(rawJSON)
	if len(payload) == 0 {
		return nil
	}
	root := gjson.ParseBytes(payload)
	if !root.Exists() || st.Completed {
		return nil
	}
	eventType := root.Get("event_type").String()
	switch eventType {
	case "interaction.created":
		interaction := root.Get("interaction")
		st.ID = firstNonEmptyInteractionString(st.ID, interaction.Get("id").String())
		st.Model = firstNonEmptyInteractionString(st.Model, interaction.Get("model").String(), modelName)
	case "step.start", "step.delta", "step.stop":
		index, err := strconv.Atoi(root.Get("index").Raw)
		if err != nil || index < 0 {
			return nil
		}
		var chunk []byte
		switch eventType {
		case "step.start":
			rememberInteractionsGeminiStep(index, root.Get("step"), st)
		case "step.delta":
			chunk = interactionsStepDeltaToGeminiChunk(modelName, index, root.Get("delta"), st)
		default: // step.stop
			chunk = interactionsStepStopToGeminiChunk(modelName, index, st)
		}
		if len(chunk) > 0 {
			return [][]byte{chunk}
		}
	case "interaction.completed", "finish":
		interaction := root.Get("interaction")
		st.ID = firstNonEmptyInteractionString(st.ID, interaction.Get("id").String())
		st.Model = firstNonEmptyInteractionString(st.Model, interaction.Get("model").String(), modelName)
		st.ServiceTier = firstNonEmptyInteractionString(st.ServiceTier, interaction.Get("service_tier").String())
		chunk := buildInteractionsGeminiChunk(
			st,
			modelName,
			nil,
			interactionsGeminiFinishReason(root, interaction),
			translatorcommon.InteractionsUsage(root),
			true,
		)
		st.finish()
		return [][]byte{chunk}
	case "response.failed", "interaction.failed":
		st.finish()
		errNode := root.Get("error")
		if !errNode.Exists() {
			errNode = root.Get("interaction.error")
		}
		if !errNode.Exists() {
			errNode = root.Get("response.error")
		}
		message := errNode.Get("message").String()
		if message == "" {
			message = "upstream execution failed"
		}
		code := firstNonEmptyInteractionString(
			errNode.Get("code").String(), root.Get("code").String(), errNode.Get("status").String(),
		)
		statusCode, statusName := interactionsGeminiErrorStatus(code)
		out := []byte(`{"error":{"code":500,"message":"","status":"INTERNAL"}}`)
		out, _ = sjson.SetBytes(out, "error.code", statusCode)
		out, _ = sjson.SetBytes(out, "error.message", message)
		out, _ = sjson.SetBytes(out, "error.status", statusName)
		return [][]byte{out}
	}
	return nil
}

func interactionsGeminiFinishReason(root, interaction gjson.Result) string {
	reason := firstNonEmptyInteractionString(interaction.Get("finish_reason").Str, root.Get("finish_reason").Str)
	switch strings.ToLower(strings.TrimSpace(reason)) {
	case "safety", "content_filter":
		return "SAFETY"
	case "recitation":
		return "RECITATION"
	case "max_tokens", "max_output_tokens", "length":
		return "MAX_TOKENS"
	}
	if status := firstNonEmptyInteractionString(
		interaction.Get("status").Str, root.Get(
			"status",
		).Str,
	); strings.EqualFold(
		strings.TrimSpace(status),
		"incomplete",
	) {
		return "MAX_TOKENS"
	}
	return "STOP"
}

func interactionsGeminiErrorStatus(code string) (int, string) {
	switch strings.ToLower(strings.TrimSpace(code)) {
	case "400", "invalid_argument":
		return 400, "INVALID_ARGUMENT"
	case "401", "unauthenticated":
		return 401, "UNAUTHENTICATED"
	case "403", "permission_denied":
		return 403, "PERMISSION_DENIED"
	case "404", "not_found":
		return 404, "NOT_FOUND"
	case "429", "resource_exhausted", "rate_limit_exceeded":
		return 429, "RESOURCE_EXHAUSTED"
	case "499", "canceled", "cancelled":
		return 499, "CANCELLED"
	case "503", "unavailable":
		return 503, "UNAVAILABLE"
	case "504", "deadline_exceeded":
		return 504, "DEADLINE_EXCEEDED"
	case "500", "internal":
		return 500, "INTERNAL"
	default:
		if number, err := strconv.Atoi(strings.TrimSpace(code)); err == nil && number >= 400 && number < 600 {
			if number >= 500 {
				return number, "INTERNAL"
			}
			return number, "INVALID_ARGUMENT"
		}
		return 500, "INTERNAL"
	}
}

func rememberInteractionsGeminiStep(index int, step gjson.Result, st *interactionsToGeminiStreamState) {
	if step.Get("type").String() != "function_call" {
		return
	}
	call, tracked := st.FunctionSteps[index]
	if tracked && call == nil {
		return
	}
	id := firstNonEmptyInteractionString(step.Get("call_id").String(), step.Get("id").String())
	if !tracked {
		if st.FunctionSteps == nil {
			st.FunctionSteps = make(map[int]*interactionsGeminiFunctionStep)
		}
		call = &interactionsGeminiFunctionStep{}
		st.FunctionSteps[index] = call
	} else if id != "" && call.ID != "" && id != call.ID {
		return
	}
	if call.ID == "" {
		call.ID = strings.Clone(id)
	}
	if call.Name == "" {
		call.Name = strings.Clone(step.Get("name").String())
	}
	if call.Signature == "" {
		call.Signature = strings.Clone(
			translatorcommon.CompatibleInteractionsSignature(
				st.Model,
				firstNonEmptyInteractionString(
					step.Get("signature").String(), step.Get("thoughtSignature").String(),
					step.Get("thought_signature").String(),
				),
				true,
			),
		)
	}
	if call.Arguments.Len() == 0 {
		args := firstExistingInteractionResult(step, "arguments", "args")
		if snapshot := interactionsGeminiObjectArguments(args); snapshot != "" {
			call.InlineSnapshot = st.appendArguments(index, call, snapshot)
		} else if args.Type == gjson.String && strings.TrimSpace(args.Str) != "" && !gjson.Valid(args.Str) {
			st.appendArguments(index, call, args.Str)
		}
	}
}

func interactionsStepDeltaToGeminiChunk(
	modelName string,
	index int,
	delta gjson.Result,
	st *interactionsToGeminiStreamState,
) []byte {
	switch delta.Get("type").String() {
	case "arguments_delta":
		call := st.FunctionSteps[index]
		fragment := firstExistingInteractionResult(delta, "arguments", "args").String()
		if call == nil || fragment == "" {
			return nil
		}
		if call.InlineSnapshot {
			if strings.TrimSpace(fragment) == "" {
				return nil
			}
			// A delta sequence supplies a new document, not a suffix to an inline snapshot.
			st.BufferedArgumentBytes -= call.Arguments.Len()
			call.Arguments.Reset()
			call.InlineSnapshot = false
		}
		st.appendArguments(index, call, fragment)
		return nil
	case "text":
		text := firstNonEmptyInteractionString(delta.Get("text").String(), delta.Get("content.text").String())
		if text == "" {
			return nil
		}
		return buildInteractionsGeminiChunk(
			st, modelName, [][]byte{geminiTextPartJSON(text, false)}, "", gjson.Result{}, false,
		)
	case "thought_summary":
		text := firstNonEmptyInteractionString(delta.Get("content.text").String(), delta.Get("text").String())
		if text == "" {
			return nil
		}
		return buildInteractionsGeminiChunk(
			st, modelName, [][]byte{geminiTextPartJSON(text, true)}, "", gjson.Result{}, false,
		)
	case "thought_signature":
		signature := translatorcommon.CompatibleInteractionsSignature(
			st.Model,
			firstNonEmptyInteractionString(
				delta.Get("signature").String(), delta.Get("thought_signature").String(),
				delta.Get("thoughtSignature").String(),
			),
			false,
		)
		if signature == "" {
			return nil
		}
		if call := st.FunctionSteps[index]; call != nil && call.Signature == "" {
			call.Signature = strings.Clone(signature)
		}
		part := geminiTextPartJSON("", true)
		part, _ = sjson.SetBytes(part, "thoughtSignature", signature)
		return buildInteractionsGeminiChunk(st, modelName, [][]byte{part}, "", gjson.Result{}, false)
	}
	return nil
}

func interactionsStepStopToGeminiChunk(modelName string, index int, st *interactionsToGeminiStreamState) []byte {
	call := st.FunctionSteps[index]
	if call == nil {
		return nil
	}
	st.closeFunctionStep(index, call)
	if strings.TrimSpace(call.Name) == "" {
		return nil
	}
	arguments := strings.TrimSpace(call.Arguments.String())
	if arguments != "" && (!gjson.Valid(arguments) || !gjson.Parse(arguments).IsObject()) {
		return nil
	}
	part := []byte(`{"functionCall":{"name":"","args":{}}}`)
	part, _ = sjson.SetBytes(part, "functionCall.name", call.Name)
	if call.ID != "" {
		part, _ = sjson.SetBytes(part, "functionCall.id", call.ID)
	}
	if call.Signature != "" {
		part, _ = sjson.SetBytes(part, "thoughtSignature", call.Signature)
	}
	if arguments != "" {
		part, _ = sjson.SetRawBytes(part, "functionCall.args", []byte(arguments))
	}
	return buildInteractionsGeminiChunk(st, modelName, [][]byte{part}, "", gjson.Result{}, false)
}

func interactionsStepToGeminiParts(step gjson.Result, modelName string) [][]byte {
	switch step.Get("type").String() {
	case "function_call":
		return [][]byte{interactionsFunctionCallStepToGeminiPart(step, modelName)}
	case "function_result":
		return [][]byte{interactionsFunctionResponseStepToGeminiPart(step)}
	case "thought":
		parts := interactionsGeminiThoughtParts(step)
		signature := translatorcommon.CompatibleInteractionsSignature(
			modelName,
			firstNonEmptyInteractionString(
				step.Get("signature").String(), step.Get("thoughtSignature").String(),
				step.Get("thought_signature").String(),
			),
			false,
		)
		if signature == "" {
			return parts
		}
		if len(parts) == 0 {
			parts = append(parts, geminiTextPartJSON("", true))
		}
		parts[len(parts)-1], _ = sjson.SetBytes(parts[len(parts)-1], "thoughtSignature", signature)
		return parts
	default:
		return interactionsContentToGeminiParts(step.Get("content"), false)
	}
}

func interactionsGeminiThoughtParts(step gjson.Result) [][]byte {
	for _, field := range []string{"content", "summary", "text"} {
		if parts := interactionsContentToGeminiParts(step.Get(field), true); len(parts) > 0 {
			for i, part := range parts {
				if !gjson.GetBytes(part, "thought").Bool() {
					parts[i], _ = sjson.SetBytes(part, "thought", true)
				}
			}
			return parts
		}
	}
	return nil
}

func interactionsContentToGeminiParts(content gjson.Result, thought bool) [][]byte {
	var parts [][]byte
	if !content.Exists() {
		return parts
	}
	if content.Type == gjson.String {
		return [][]byte{geminiTextPartJSON(content.String(), thought)}
	}
	if content.IsObject() {
		if part := interactionsContentPartToGeminiPart(content, thought); len(part) > 0 {
			parts = append(parts, part)
		}
		return parts
	}
	if content.IsArray() {
		content.ForEach(
			func(_, item gjson.Result) bool {
				if part := interactionsContentPartToGeminiPart(item, thought); len(part) > 0 {
					parts = append(parts, part)
				}
				return true
			},
		)
	}
	return parts
}

func interactionsFunctionCallStepToGeminiPart(step gjson.Result, modelName string) []byte {
	part := []byte(`{"functionCall":{"name":"","args":{}}}`)
	part, _ = sjson.SetBytes(part, "functionCall.name", step.Get("name").String())
	if id := firstNonEmptyInteractionString(step.Get("call_id").String(), step.Get("id").String()); id != "" {
		part, _ = sjson.SetBytes(part, "functionCall.id", id)
	}
	if signature := translatorcommon.CompatibleInteractionsSignature(
		modelName,
		firstNonEmptyInteractionString(
			step.Get("signature").String(), step.Get("thoughtSignature").String(),
			step.Get("thought_signature").String(),
		),
		true,
	); signature != "" {
		part, _ = sjson.SetBytes(part, "thoughtSignature", signature)
	}
	if args := interactionsGeminiObjectArguments(
		firstExistingInteractionResult(
			step,
			"arguments", "args",
		),
	); args != "" {
		part, _ = sjson.SetRawBytes(part, "functionCall.args", []byte(args))
	}
	return part
}

func interactionsFunctionResponseStepToGeminiPart(step gjson.Result) []byte {
	part := []byte(`{"functionResponse":{"name":"","response":{}}}`)
	part, _ = sjson.SetBytes(part, "functionResponse.name", step.Get("name").String())
	if id := firstNonEmptyInteractionString(step.Get("call_id").String(), step.Get("id").String()); id != "" {
		part, _ = sjson.SetBytes(part, "functionResponse.id", id)
	}
	part = setInteractionsGeminiFunctionResponse(
		part, "functionResponse.response", firstExistingInteractionResult(step, "result", "response"),
	)
	return part
}

func buildInteractionsGeminiChunk(
	st *interactionsToGeminiStreamState,
	modelName string,
	parts [][]byte,
	finishReason string,
	usage gjson.Result,
	includeEmptyPart bool,
) []byte {
	out := []byte(`{"candidates":[{"content":{"parts":[],"role":"model"},"index":0}]}`)
	if len(parts) == 0 && includeEmptyPart {
		parts = append(parts, geminiTextPartJSON("", false))
	}
	for _, part := range parts {
		if len(part) > 0 {
			out, _ = sjson.SetRawBytes(out, "candidates.0.content.parts.-1", part)
		}
	}
	if finishReason != "" {
		out, _ = sjson.SetBytes(out, "candidates.0.finishReason", finishReason)
	}
	if model := firstNonEmptyInteractionString(st.Model, modelName); model != "" {
		out, _ = sjson.SetBytes(out, "modelVersion", model)
	}
	if id := st.ID; id != "" {
		out, _ = sjson.SetBytes(out, "responseId", id)
	}
	if st.ServiceTier != "" {
		out, _ = sjson.SetBytes(out, "usageMetadata.serviceTier", st.ServiceTier)
	}
	return setGeminiUsageMetadataFromInteractionsUsage(out, usage)
}

func setGeminiUsageMetadataFromInteractionsUsage(out []byte, usage gjson.Result) []byte {
	if !usage.Exists() {
		return out
	}
	inputTokens, hasInputTokens := interactionsUsageInt(usage, "input_tokens", "total_input_tokens")
	outputTokens, hasOutputTokens := interactionsUsageInt(usage, "output_tokens", "total_output_tokens")
	totalTokens, hasTotalTokens := interactionsUsageInt(usage, "total_tokens")
	thoughtTokens, hasThoughtTokens := interactionsUsageInt(usage, "reasoning_tokens", "total_thought_tokens")
	if hasInputTokens {
		out, _ = sjson.SetBytes(out, "usageMetadata.promptTokenCount", inputTokens)
		out, _ = sjson.SetRawBytes(
			out, "usageMetadata.promptTokensDetails",
			[]byte(fmt.Sprintf(`[{"modality":"TEXT","tokenCount":%d}]`, inputTokens)),
		)
	}
	if hasOutputTokens {
		out, _ = sjson.SetBytes(out, "usageMetadata.candidatesTokenCount", outputTokens)
	}
	if hasTotalTokens {
		out, _ = sjson.SetBytes(out, "usageMetadata.totalTokenCount", totalTokens)
	} else if (hasInputTokens || hasOutputTokens || hasThoughtTokens) &&
		inputTokens <= math.MaxInt64-outputTokens && inputTokens+outputTokens <= math.MaxInt64-thoughtTokens {
		out, _ = sjson.SetBytes(out, "usageMetadata.totalTokenCount", inputTokens+outputTokens+thoughtTokens)
	}
	if hasThoughtTokens {
		out, _ = sjson.SetBytes(out, "usageMetadata.thoughtsTokenCount", thoughtTokens)
	}
	if cachedTokens, ok := interactionsUsageInt(usage, "cached_tokens", "total_cached_tokens"); ok {
		out, _ = sjson.SetBytes(out, "usageMetadata.cachedContentTokenCount", cachedTokens)
	}
	return out
}

func interactionsGeminiSSEPayload(rawJSON []byte) []byte {
	trimmed := bytes.TrimSpace(rawJSON)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("[DONE]")) {
		return nil
	}
	if bytes.HasPrefix(trimmed, []byte("{")) {
		return trimmed
	}
	var payload []byte
	for line := range bytes.SplitSeq(trimmed, []byte{'\n'}) {
		line = bytes.TrimSpace(bytes.TrimRight(line, "\r"))
		if !bytes.HasPrefix(line, []byte("data:")) {
			continue
		}
		data := bytes.TrimSpace(line[len("data:"):])
		if len(data) == 0 || bytes.Equal(data, []byte("[DONE]")) {
			continue
		}
		if len(payload) > 0 {
			payload = append(payload, '\n')
		}
		payload = append(payload, data...)
	}
	return payload
}

func interactionsUsageInt(usage gjson.Result, paths ...string) (int64, bool) {
	for _, path := range paths {
		if value := usage.Get(path); value.Type == gjson.Number && value.Int() >= 0 {
			return value.Int(), true
		}
	}
	return 0, false
}

func firstExistingInteractionResult(root gjson.Result, paths ...string) gjson.Result {
	for _, path := range paths {
		if value := root.Get(path); value.Exists() {
			return value
		}
	}
	return gjson.Result{}
}

func interactionsGeminiObjectArguments(value gjson.Result) string {
	raw := strings.TrimSpace(value.String())
	if gjson.Valid(raw) && gjson.Parse(raw).IsObject() {
		return raw
	}
	return ""
}

func setInteractionsGeminiFunctionResponse(out []byte, path string, value gjson.Result) []byte {
	if !value.Exists() {
		out, _ = sjson.SetRawBytes(out, path, []byte(`{}`))
		return out
	}
	if value.Type == gjson.String {
		raw := strings.TrimSpace(value.String())
		if raw != "" && gjson.Valid(raw) {
			return translatorcommon.SetGeminiFunctionResponseRaw(out, path, raw)
		}
	}
	return translatorcommon.SetGeminiFunctionResponseResult(out, path, value)
}

func firstNonEmptyInteractionString(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func (st *interactionsToGeminiStreamState) appendArguments(
	index int,
	call *interactionsGeminiFunctionStep,
	fragment string,
) bool {
	if len(fragment) > maxInteractionsGeminiBufferedArguments-st.BufferedArgumentBytes {
		st.closeFunctionStep(index, call)
		return false
	}
	st.BufferedArgumentBytes += len(fragment)
	call.Arguments.WriteString(fragment)
	return true
}

func (st *interactionsToGeminiStreamState) closeFunctionStep(index int, call *interactionsGeminiFunctionStep) {
	st.BufferedArgumentBytes -= call.Arguments.Len()
	st.FunctionSteps[index] = nil
}

func (st *interactionsToGeminiStreamState) finish() {
	st.Completed = true
	st.FunctionSteps = nil
	st.BufferedArgumentBytes = 0
}
