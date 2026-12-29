package common

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// InteractionsOutputTokens includes reasoning once for clients that report it as part of output.
func InteractionsOutputTokens(usage gjson.Result) (int64, bool) {
	output := GeminiField(usage, numericGeminiField, "output_tokens", "total_output_tokens")
	thought := GeminiField(usage, numericGeminiField, "reasoning_tokens", "total_thought_tokens").Int()
	if thought == 0 {
		return output.Int(), output.Exists()
	}
	if !output.Exists() {
		return thought, true
	}
	visible := output.Int()
	total := GeminiField(usage, numericGeminiField, "total_tokens").Int()
	if total > 0 {
		tool := GeminiField(usage, numericGeminiField, "total_tool_use_tokens", "tool_use_tokens").Int()
		for _, key := range []string{"total_input_tokens", "input_tokens", "prompt_tokens"} {
			if input := usage.Get(key); numericGeminiField(input) {
				remainder := total - visible
				if remainder == input.Int() || remainder >= tool && remainder-tool == input.Int() {
					return visible, true
				}
			}
		}
	} else if numericGeminiField(usage.Get("output_tokens")) {
		// Bridged output_tokens already includes reasoning; native total_output_tokens excludes it.
		return visible, true
	}
	if visible > math.MaxInt64-thought {
		return visible, true
	}
	return visible + thought, true
}

// InteractionsTokenEvent uses a terminal event only if no earlier output was observed.
func InteractionsTokenEvent(root gjson.Result) bool {
	if root.Get("error").Type != gjson.Null || root.Get("interaction.error").Type != gjson.Null {
		return true
	}
	var part gjson.Result
	switch root.Get("event_type").Str {
	case "step.start", "step.stop":
		part = root.Get("step")
	case "step.delta":
		part = root.Get("delta")
	case "interaction.created", "interaction.status_update", "done":
		return false
	case "interaction.completed",
		"interaction.done",
		"interaction.failed",
		"interaction.cancelled",
		"interaction.canceled",
		"response.failed",
		"error",
		"finish":
		return true
	default:
		switch root.Get("interaction.status").Str {
		case "completed", "incomplete", "cancelled", "canceled", "failed":
			return true
		}
		return false
	}
	switch part.Get("type").Str {
	case "thought_signature":
		return false
	case "arguments_delta":
		return part.Get("arguments").String() != ""
	case "function_call":
		return part.Get("name").Str != ""
	}
	return interactionsContentHasOutput(part) || interactionsContentHasOutput(part.Get("content")) ||
		interactionsContentHasOutput(part.Get("summary"))
}

func interactionsContentHasOutput(part gjson.Result) bool {
	if part.IsArray() {
		return slices.ContainsFunc(part.Array(), interactionsContentHasOutput)
	}
	return part.Str != "" || part.Get("text").Str != "" || part.Get("data").Str != "" || part.Get("uri").Str != ""
}

func InteractionsUsage(root gjson.Result) gjson.Result {
	for _, path := range []string{
		"interaction.usage",
		"usage",
		"metadata.total_usage",
		"metadata.usage",
		"interaction.metadata.total_usage",
		"interaction.metadata.usage",
	} {
		if value := root.Get(path); value.Exists() {
			return value
		}
	}
	return gjson.Result{}
}

func geminiInteractionID(root gjson.Result) string {
	return GeminiField(
		root, func(v gjson.Result) bool { return v.Type == gjson.String && strings.TrimSpace(v.Str) != "" },
		"responseId", "response_id",
	).Str
}

// AppendGeminiInteractionsStart uses the same ID for both opening events and subsequent stream state.
func AppendGeminiInteractionsStart(out [][]byte, root gjson.Result, id, model string) ([][]byte, string) {
	if upstream := geminiInteractionID(root); upstream != "" {
		id = strings.Clone(upstream)
	}
	created := []byte(`{"interaction":{"id":"","status":"in_progress","object":"interaction",` +
		`"model":""},"event_type":"interaction.created"}`)
	created, _ = sjson.SetBytes(created, "interaction.id", id)
	created, _ = sjson.SetBytes(created, "interaction.model", model)
	status := []byte(`{"interaction_id":"","status":"in_progress","event_type":"interaction.status_update"}`)
	status, _ = sjson.SetBytes(status, "interaction_id", id)
	out = append(out, SSEEventData("interaction.created", created), SSEEventData("interaction.status_update", status))
	return out, id
}

// GeminiInteractionsResponse creates the completed non-streaming interaction from a Gemini response.
func GeminiInteractionsResponse(root gjson.Result, model string, convertPart func(gjson.Result) []byte) []byte {
	out := []byte(`{"id":"","object":"interaction","status":"completed","model":"","steps":[]}`)
	if response := root.Get("response"); response.IsObject() &&
		(response.Get("candidates").IsArray() || !root.Get("candidates").IsArray()) {
		root = response
	}
	id := geminiInteractionID(root)
	if id == "" {
		id = fmt.Sprintf("interaction_%d", time.Now().UnixNano())
	}
	out, _ = sjson.SetBytes(out, "id", id)
	out, _ = sjson.SetBytes(out, "model", model)
	hasFunctionCall := false
	GeminiField(root, gjson.Result.IsArray, "candidates.0.content.parts").ForEach(
		func(_, part gjson.Result) bool {
			if step := convertPart(part); len(step) > 0 {
				hasFunctionCall = hasFunctionCall || gjson.GetBytes(step, "type").Str == "function_call"
				out, _ = sjson.SetRawBytes(out, "steps.-1", step)
			}
			return true
		},
	)
	out, _ = sjson.SetBytes(out, "status", GeminiInteractionsStatus(GeminiTerminalFinish(root), hasFunctionCall))
	return out
}

// GeminiInteractionsStatus preserves provider failures and incomplete results ahead of tool actions.
func GeminiInteractionsStatus(reason string, hasFunctionCall bool) string {
	switch strings.ToUpper(strings.TrimSpace(reason)) {
	case "MAX_TOKENS":
		return "incomplete"
	case "SAFETY", "RECITATION", "BLOCKLIST", "PROHIBITED_CONTENT", "SPII", "IMAGE_SAFETY", "IMAGE_PROHIBITED_CONTENT",
		"MALFORMED_FUNCTION_CALL", "MALFORMED_RESPONSE", "UNEXPECTED_TOOL_CALL":
		return "failed"
	case "", "STOP":
		if hasFunctionCall {
			return "requires_action"
		}
	}
	return "completed"
}

// NewInteractionsCompletion builds the common interaction.completed body without advancing stream state.
func NewInteractionsCompletion(id, model string) []byte {
	now := time.Now().UTC().Format(time.RFC3339)
	out := []byte(`{"interaction":{"id":"","status":"completed","usage":{},"created":"",` +
		`"updated":"","service_tier":"standard","object":"interaction","model":""},` +
		`"event_type":"interaction.completed"}`)
	out, _ = sjson.SetBytes(out, "interaction.id", id)
	out, _ = sjson.SetBytes(out, "interaction.created", now)
	out, _ = sjson.SetBytes(out, "interaction.updated", now)
	out, _ = sjson.SetBytes(out, "interaction.model", model)
	return out
}

// SetInteractionsStreamUsage writes the token counts required by interaction.completed.
func SetInteractionsStreamUsage(out []byte, path string, input, output, total, cached, thought int64) []byte {
	out, _ = sjson.SetBytes(out, path+".total_tokens", total)
	out, _ = sjson.SetBytes(out, path+".total_input_tokens", input)
	out, _ = sjson.SetRawBytes(
		out,
		path+".input_tokens_by_modality",
		[]byte(fmt.Sprintf(`[{"modality":"text","tokens":%d}]`, input)),
	)
	out, _ = sjson.SetBytes(out, path+".total_cached_tokens", cached)
	out, _ = sjson.SetBytes(out, path+".total_output_tokens", output)
	out, _ = sjson.SetBytes(out, path+".total_tool_use_tokens", 0)
	out, _ = sjson.SetBytes(out, path+".total_thought_tokens", thought)
	return out
}
