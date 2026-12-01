package chat_completions

import (
	"context"
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

func TestClaudeChatFallbackEvidence(t *testing.T) {
	const model = "claude-fable-5-1"
	const first = "claude-opus-5"
	const final = "claude-opus-4-8"
	const from = `{"model":"client-alias","fallbacks":"default"}`
	const wire = `{"model":"` + model + `","fallbacks":"default"}`
	const firstBlock = `{"type":"fallback","from":{"model":"` + model + `"},"to":{"model":"` +
		first + `"},"trigger":{"type":"refusal","category":"first","fallback_credit_token":"fixture-private"}}`
	const secondBlock = `{"type":"fallback","from":{"model":"` + first + `"},"to":{"model":"` + final + `"}}`
	const usage = `{"input_tokens":7,"output_tokens":4,"iterations":[{"type":"message","model":"` +
		model + `","output_tokens":19},{"type":"fallback_message","model":"` +
		first + `"},{"type":"fallback_message","model":"` + final + `","output_tokens":4}]}`
	t.Run(
		"native multi-stage", func(t *testing.T) {
			raw := []byte(
				`{"type":"message","id":"msg_fb","model":"` + model +
					`","content":[{"type":"text","text":"甲 "},` + firstBlock + `,{"type":"text","text":"beta "},` +
					secondBlock + `,{"type":"text","text":"done"}],"stop_reason":"end_turn","usage":` + usage + `}`,
			)
			out := convertClaudeResponseToOpenAINonStream(t.Context(), model, []byte(from), []byte(wire), raw, nil)
			root := gjson.ParseBytes(out)
			msg := root.Get("choices.0.message")
			if root.Get("model").Str != final ||
				msg.Get("fallback.to.model").Str != final || msg.Get("fallbacks.#").Int() != 2 ||
				msg.Get("fallbacks.0.from.model").Str != model || msg.Get("fallbacks.0.to.model").Str != first ||
				msg.Get("fallbacks.0.trigger.category").Str != "first" ||
				msg.Get("fallbacks.0.content_offset").Int() != int64(len("甲 ")) ||
				msg.Get("fallbacks.1.content_offset").Int() != int64(len("甲 beta ")) ||
				msg.Get("content").Str != "甲 beta done" ||
				strings.Contains(string(out), "fixture-private") {
				t.Fatalf("native translation did not retain confirmed stages: %s", out)
			}
			assertClaudeOpenAIUsage(t, out, 7, 4, 11, 0, 0)
		},
	)
	t.Run(
		"stream model and receipts", func(t *testing.T) {
			var state any
			for _, tc := range []struct {
				input, wantModel, wantReceipt string
			}{
				{
					`{"type":"message_start","message":{"id":"msg_fb","model":"` +
						model + `","usage":{"input_tokens":7}}}`,
					"client-alias", "",
				},
				{`{"type":"content_block_start","index":0,"content_block":` + firstBlock + `}`, first, first},
				{`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"beta"}}`, first, ""},
				{`{"type":"content_block_start","index":2,"content_block":` + secondBlock + `}`, final, final},
				{
					`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":` + strings.Replace(
						usage, `"`+final+`"`, `"`+final+`-20261001"`, 1,
					) + `}`, final + "-20261001", final + "-20261001",
				},
				{`{"type":"message_stop"}`, final + "-20261001", ""},
			} {
				chunks := convertClaudeResponseToOpenAI(
					t.Context(), "client-alias", []byte(from), []byte(wire), []byte("data: "+tc.input), &state,
				)
				if len(chunks) != 1 {
					t.Fatalf("unexpected chunks %q for %s", chunks, tc.input)
				}
				root := gjson.ParseBytes(chunks[0])
				if root.Get("model").Str != tc.wantModel ||
					root.Get("choices.0.delta.fallback.to.model").Str != tc.wantReceipt {
					t.Fatalf("model or stage does not match the wire: %s", chunks[0])
				}
				if gjson.Get(tc.input, "type").Str == "message_stop" {
					if root.Get("choices.#").Int() != 0 || root.Get("usage.total_tokens").Int() != 11 {
						t.Fatalf("trailing usage missing: %s", chunks[0])
					}
				}
			}
		},
	)
	t.Run(
		"sticky model then usage confirmation", func(t *testing.T) {
			var state any
			result := convertClaudeResponseToOpenAI(
				t.Context(), "client-alias", []byte(from), []byte(wire),
				[]byte(`data: {"type":"message_start","message":{"model":"`+final+`"}}`), &state,
			)
			if len(result) != 1 || gjson.GetBytes(result[0], "model").Str != final || gjson.GetBytes(
				result[0], "choices.0.delta.fallback",
			).Exists() {
				t.Fatalf("initial wire model did not remain distinct from the fallback receipt: %q", result)
			}
			result = convertClaudeResponseToOpenAI(
				t.Context(),
				"client-alias",
				[]byte(from),
				[]byte(wire),
				[]byte(
					`data: {"type":"message_delta","usage":{"iterations":[{"type":"fallback_message","model":"`+
						final+`"}]}}`,
				),
				&state,
			)
			if len(result) != 1 || gjson.GetBytes(result[0], "choices.0.delta.fallback.to.model").Str != final {
				t.Fatalf("confirmed sticky fallback receipt missing: %q", result)
			}
		},
	)
}

func assertCachedCreationTokens(t *testing.T, payload []byte, want int64) {
	t.Helper()

	got := gjson.GetBytes(payload, "usage.prompt_tokens_details.cached_creation_tokens")
	if !got.Exists() || got.Int() != want {
		t.Fatalf("cached_creation_tokens = %s, want present with value %d; output: %s", got.Raw, want, payload)
	}
}

func TestConvertClaudeResponseToOpenAIIncludesCachedCreationTokens(t *testing.T) {
	var param any
	result := convertClaudeResponseToOpenAI(
		context.Background(),
		"claude-test",
		nil,
		nil,
		[]byte(`data: {"type":"message_delta","usage":{"input_tokens":10,"output_token`+
			`s":3,"cache_read_input_tokens":4,"cache_creation_input_tokens":5}}`),
		&param,
	)
	if len(result) != 1 {
		t.Fatalf("result count = %d, want 1", len(result))
	}
	assertCachedCreationTokens(t, result[0], 5)
}

func TestConvertClaudeResponseToOpenAINonStreamIncludesCachedCreationTokens(t *testing.T) {
	raw := []byte(strings.Join(
		[]string{
			`data: {"type":"message_start","message":{"id":"msg_1"}}`,
			`data: {"type":"message_delta","usage":{"input_tokens":10,"output_token` +
				`s":3,"cache_read_input_tokens":4,"cache_creation_input_tokens":5}}`,
			`data: {"type":"message_stop"}`,
		}, "\n",
	))

	result := convertClaudeResponseToOpenAINonStream(context.Background(), "claude-test", nil, nil, raw, nil)
	assertCachedCreationTokens(t, result, 5)
}

func TestConvertClaudeResponseToOpenAINonStreamFinishReasons(t *testing.T) {
	tests := []struct {
		name       string
		stopReason string
		want       string
	}{
		{name: "missing", want: "stop"},
		{name: "end_turn", stopReason: "end_turn", want: "stop"},
		{name: "stop_sequence", stopReason: "stop_sequence", want: "stop"},
		{name: "max_tokens", stopReason: "max_tokens", want: "length"},
	}
	for _, testCase := range tests {
		t.Run(
			testCase.name, func(t *testing.T) {
				raw := []byte(`data: {"type":"message_delta","delta":{"stop_reason":"` + testCase.stopReason + `"}}`)
				output := convertClaudeResponseToOpenAINonStream(
					context.Background(),
					"",
					nil,
					nil,
					raw,
					nil,
				)
				if got := gjson.GetBytes(output, "choices.0.finish_reason").String(); got != testCase.want {
					t.Fatalf("finish_reason = %q, want %q", got, testCase.want)
				}
			},
		)
	}
}

func TestConvertClaudeResponseToOpenAIMergesUsageAcrossEvents(t *testing.T) {
	var param any
	_ = convertClaudeResponseToOpenAI(
		context.Background(),
		"claude-test",
		nil,
		nil,
		[]byte((`data: {"type":"message_start","message":{"id":"msg_1","usage":{"input_tokens":10,"` +
			`output_tokens":1,"cache_read_input_tokens":4,"cache_creation_input_tokens":5}}}`)),
		&param,
	)
	result := convertClaudeResponseToOpenAI(
		context.Background(),
		"claude-test",
		nil,
		nil,
		[]byte(`data: {"type":"message_delta","usage":{"output_tokens":3}}`),
		&param,
	)
	if len(result) != 1 {
		t.Fatalf("result count = %d, want 1", len(result))
	}
	assertClaudeOpenAIUsage(t, result[0], 19, 3, 22, 4, 5)
}

func TestConvertClaudeResponseToOpenAINonStreamMergesUsageAcrossEvents(t *testing.T) {
	raw := []byte(strings.Join(
		[]string{
			`data: {"type":"message_start","message":{"id":"msg_1","usage":{"input_tokens":10,"output_tokens"` +
				`:1,"cache_read_input_tokens":4,"cache_creation_input_tokens":5}}}`,
			`data: {"type":"message_delta","usage":{"output_tokens":3}}`,
		}, "\n",
	))

	result := convertClaudeResponseToOpenAINonStream(
		context.Background(),
		"claude-test",
		nil,
		nil,
		raw,
		nil,
	)
	assertClaudeOpenAIUsage(t, result, 19, 3, 22, 4, 5)
}

func assertClaudeOpenAIUsage(
	t *testing.T,
	payload []byte,
	promptTokens, completionTokens, totalTokens, cachedTokens, cachedCreationTokens int64,
) {
	t.Helper()

	usage := gjson.GetBytes(payload, "usage")
	checks := []struct {
		path string
		want int64
	}{
		{path: "prompt_tokens", want: promptTokens},
		{path: "completion_tokens", want: completionTokens},
		{path: "total_tokens", want: totalTokens},
		{path: "prompt_tokens_details.cached_tokens", want: cachedTokens},
		{path: "prompt_tokens_details.cached_creation_tokens", want: cachedCreationTokens},
	}
	for _, check := range checks {
		if got := usage.Get(check.path).Int(); got != check.want {
			t.Fatalf("usage.%s = %d, want %d; output: %s", check.path, got, check.want, payload)
		}
	}
}
