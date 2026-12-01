package common

import (
	"fmt"
	"time"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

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

// GeminiInteractionsResponse creates the completed non-streaming interaction from a Gemini response.
func GeminiInteractionsResponse(root gjson.Result, model string, convertPart func(gjson.Result) []byte) []byte {
	out := []byte(`{"id":"","object":"interaction","status":"completed","model":"","steps":[]}`)
	id := root.Get("responseId").String()
	if id == "" {
		id = fmt.Sprintf("interaction_%d", time.Now().UnixNano())
	}
	out, _ = sjson.SetBytes(out, "id", id)
	out, _ = sjson.SetBytes(out, "model", model)
	root.Get("candidates.0.content.parts").ForEach(
		func(_, part gjson.Result) bool {
			if step := convertPart(part); len(step) > 0 {
				out, _ = sjson.SetRawBytes(out, "steps.-1", step)
			}
			return true
		},
	)
	return out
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
