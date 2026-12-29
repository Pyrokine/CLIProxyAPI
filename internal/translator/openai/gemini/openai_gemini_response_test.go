package gemini

import (
	"context"
	"testing"

	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
)

func TestOpenAIGeminiStreamOptionalState(t *testing.T) {
	chunk := []byte(`data: {"choices":[{"index":0,"delta":{"content":"sample"}}]}`)
	out := sdktranslator.TranslateStream(
		t.Context(), sdktranslator.FormatOpenAI, sdktranslator.FormatGemini, "test-model", nil, nil, chunk, nil,
	)
	if len(out) != 1 || gjson.GetBytes(out[0], "candidates.0.content.parts.0.text").String() != "sample" {
		t.Fatalf("unexpected single chunk without state: %q", out)
	}
}

func TestRegisteredOpenAIGeminiPreservesSameFrameTextToolsAndFinish(t *testing.T) {
	var state any
	chunk := func(input string) [][]byte {
		return sdktranslator.Default().TranslateStream(
			t.Context(), sdktranslator.FormatOpenAI, sdktranslator.FormatGemini,
			"test-model", nil, nil, []byte(input), &state,
		)
	}
	start := `{"choices":[{"index":4,"delta":{"tool_calls":[{"index":0,"id":"call-a","function":{"name":"lookup",` +
		`"arguments":"{\"key\":"}}]}},{"index":2,"delta":{"tool_calls":[{"index":0,"id":"call-b","function":{` +
		`"name":"fetch","arguments":"{}"}}]}}]}`
	if out := chunk(start); len(out) != 0 {
		t.Fatalf("unfinished tool deltas emitted: %q", out)
	}
	finish := `{"choices":[{"index":4,"delta":{"reasoning_content":[{"text":"plan"}],"content":[{"type":"text",` +
		`"text":"one"},{"type":"output_text","text":"two"}],"tool_calls":[{"index":0,"function":{"arguments":"7}"}}]` +
		`},"finish_reason":"tool_calls"},{"index":2,"delta":{},"finish_reason":"tool_calls"}],"usage":{` +
		`"prompt_tokens":1,"completion_tokens":2,"total_tokens":3}}`
	out := chunk(finish)
	if len(out) != 5 {
		t.Fatalf("expected thought, two text parts, and two terminals: %q", out)
	}
	for i, want := range []string{"plan", "one", "two"} {
		candidate := gjson.GetBytes(out[i], "candidates.0")
		if candidate.Get("index").Int() != 4 || candidate.Get("content.parts.0.text").String() != want ||
			candidate.Get("content.parts.0.thought").Bool() != (i == 0) || candidate.Get("finishReason").Exists() {
			t.Fatalf("part %d differs: %s", i, out[i])
		}
	}
	for i, want := range []struct {
		id, args string
		index    int64
	}{{"call-a", `{"key":7}`, 4}, {"call-b", `{}`, 2}} {
		candidate := gjson.GetBytes(out[3+i], "candidates.0")
		call := candidate.Get("content.parts.0.functionCall")
		if candidate.Get("index").Int() != want.index || candidate.Get("finishReason").String() != "STOP" ||
			call.Get("id").String() != want.id || call.Get("args").Raw != want.args ||
			gjson.GetBytes(out[3+i], "usageMetadata.totalTokenCount").Int() != 3 {
			t.Fatalf("candidate terminal differs: %s", out[3+i])
		}
	}
}

func TestConvertOpenAIResponseToGeminiIgnoresNonTerminalFinishReasons(t *testing.T) {
	for _, finishReason := range []string{"null", `""`, "true", "1", `{}`} {
		t.Run(
			finishReason, func(t *testing.T) {
				var state any
				chunk := []byte(`{"choices":[{"index":0,"delta":{},"finish_reason":` + finishReason + `}]}`)
				for _, output := range ConvertOpenAIResponseToGemini(
					context.Background(), "gpt-test", nil, nil, chunk, &state,
				) {
					if got := gjson.GetBytes(output, "candidates.0.finishReason"); got.Exists() {
						t.Fatalf("finishReason = %s, want omitted; output=%s", got.Raw, output)
					}
				}
			},
		)
	}

	var state any
	output := ConvertOpenAIResponseToGemini(
		context.Background(),
		"gpt-test",
		nil,
		nil,
		[]byte(`{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`),
		&state,
	)
	if len(output) != 1 || gjson.GetBytes(output[0], "candidates.0.finishReason").String() != "STOP" {
		t.Fatalf("terminal finish reason not translated: %q", output)
	}
}

func TestConvertOpenAIResponseToGeminiNonStreamKeepsChoicesSeparate(t *testing.T) {
	input := []byte(`{"model":"gpt-test","choices":[` +
		`{"index":4,"message":{"role":"assistant","reasoning_content":["plan",{"text":"review"}],"content":"first",` +
		`"tool_calls":[{"type":"function","id":"call-one","function":{"name":"lookup","arguments":"{\"page\":2}"}}]},` +
		`"finish_reason":"tool_calls"},` +
		`{"message":{"role":"assistant","content":"second"},"finish_reason":"length"}],` +
		`"usage":{"prompt_tokens":10,"completion_tokens":7,"total_tokens":17}}`)
	out := ConvertOpenAIResponseToGeminiNonStream(t.Context(), "gpt-test", nil, nil, input, nil)
	root := gjson.ParseBytes(out)
	choices := root.Get("candidates").Array()
	if len(choices) != 2 || choices[0].Get("index").Int() != 4 || choices[1].Get("index").Int() != 1 {
		t.Fatalf("candidate positions or indices changed: %s", out)
	}
	parts := choices[0].Get("content.parts").Array()
	if len(parts) != 4 || !parts[0].Get("thought").Bool() || parts[0].Get("text").String() != "plan" ||
		!parts[1].Get("thought").Bool() || parts[1].Get("text").String() != "review" ||
		parts[2].Get("text").String() != "first" || parts[3].Get("functionCall.id").String() != "call-one" ||
		parts[3].Get("functionCall.args.page").Int() != 2 || choices[0].Get("finishReason").String() != "STOP" {
		t.Fatalf("first choice lost parts or finish reason: %s", out)
	}
	parts = choices[1].Get("content.parts").Array()
	if len(parts) != 1 || parts[0].Get("text").String() != "second" ||
		choices[1].Get("finishReason").String() != "MAX_TOKENS" {
		t.Fatalf("second choice reused first choice fields: %s", out)
	}
	if root.Get("usageMetadata.totalTokenCount").Int() != 17 {
		t.Fatalf("response usage changed: %s", out)
	}
}

func TestConvertOpenAIResponseToGeminiNonStreamIgnoresNonTerminalFinishReasons(t *testing.T) {
	for _, finishReason := range []string{"null", `""`, "true", "1", `{}`} {
		t.Run(
			finishReason, func(t *testing.T) {
				payload := []byte(
					(`{"choices":[{"index":0,"message":{"role":"assistant","content":` +
						`"hello"},"finish_reason":`) +
						finishReason +
						`}]}`,
				)
				output := ConvertOpenAIResponseToGeminiNonStream(
					context.Background(), "gpt-test", nil, nil, payload, nil,
				)
				if got := gjson.GetBytes(output, "candidates.0.finishReason"); got.Exists() {
					t.Fatalf("finishReason = %s, want omitted; output=%s", got.Raw, output)
				}
			},
		)
	}
}
