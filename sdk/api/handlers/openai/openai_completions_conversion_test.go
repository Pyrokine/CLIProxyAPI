package openai

import (
	"testing"

	"github.com/tidwall/gjson"
)

func TestLegacyCompletionsConvertsSupportedPromptAndOptions(t *testing.T) {
	body := convertCompletionsRequestToChatCompletions(
		[]byte(`{
		"model":"fixture","prompt":[null,"","first","second"],"temperature":null,
		"top_p":0,"stream":false,"max_tokens":null,"stop":null,"logprobs":3
	}`),
	)
	result := gjson.ParseBytes(body)
	if result.Get("messages.0.content").String() != "first\nsecond" || result.Get("model").String() != "fixture" ||
		result.Get("stream").Type != gjson.False || result.Get("top_p").Raw != "0" ||
		!result.Get("logprobs").Bool() || result.Get("top_logprobs").Int() != 3 {
		t.Fatalf("converted request = %s", body)
	}
	for _, key := range []string{"temperature", "max_tokens", "stop"} {
		if result.Get(key).Exists() {
			t.Fatalf("unexpected %s in converted request: %s", key, body)
		}
	}
}

func TestLegacyCompletionsLogprobsOptions(t *testing.T) {
	for _, tc := range []struct {
		name, options, enabled, top string
	}{
		{"zero", `"logprobs":0`, "false", ""},
		{"negative", `"logprobs":-2`, "false", ""},
		{"boolean off", `"logprobs":false`, "false", ""},
		{"boolean on", `"logprobs":true,"top_logprobs":4`, "true", "4"},
		{"explicit count", `"logprobs":2,"top_logprobs":5`, "true", "5"},
		{"null", `"logprobs":null`, "", ""},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				body := convertCompletionsRequestToChatCompletions([]byte(`{"prompt":"hello",` + tc.options + `}`))
				result := gjson.ParseBytes(body)
				if result.Get("logprobs").Raw != tc.enabled || result.Get("top_logprobs").Raw != tc.top {
					t.Fatalf("converted request = %s, want logprobs=%q top_logprobs=%q", body, tc.enabled, tc.top)
				}
			},
		)
	}
}

func TestLegacyCompletionsStreamSkipsNullUsageWithoutText(t *testing.T) {
	chunk := []byte(`{"choices":[{"delta":{"role":"assistant"},"finish_reason":null}],"usage":null}`)
	if out := convertChatCompletionsStreamChunkToCompletions(chunk); out != nil {
		t.Fatalf("non-content chunk converted to %s", out)
	}
}
