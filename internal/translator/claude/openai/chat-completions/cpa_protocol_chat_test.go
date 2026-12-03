package chat_completions

import (
	"testing"

	"github.com/tidwall/gjson"
)

func TestCPAProtocolClaudeChatToolArgumentsAreIncremental(t *testing.T) {
	var state any
	input := []byte(`{"tools":[{"type":"function","function":{"name":"lookup"}}]}`)
	frames := func(raw string) [][]byte {
		return convertClaudeResponseToOpenAI(t.Context(), "fixture", input, nil, []byte("data: "+raw), &state)
	}
	start := frames(
		`{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":` +
			`"call_1","name":"lookup","input":{}}}`,
	)
	if len(start) != 1 {
		t.Fatalf("missing tool declaration: %q", start)
	}
	tool := gjson.GetBytes(start[0], "choices.0.delta.tool_calls.0")
	if tool.Get("id").String() != "call_1" || tool.Get("function.name").String() != "lookup" ||
		tool.Get("index").Raw != "0" {
		t.Fatalf("unexpected declaration: %s", tool.Raw)
	}
	for _, tc := range []struct{ frame, fragment string }{
		{
			`{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta",` +
				`"partial_json":"{\"n\":"}}`, `{"n":`,
		},
		{
			`{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta",` +
				`"partial_json":"9007199254740993}"}}`, `9007199254740993}`,
		},
	} {
		out := frames(tc.frame)
		if len(out) != 1 {
			t.Fatalf("expected immediate tool delta, got %q", out)
		}
		tool := gjson.GetBytes(out[0], "choices.0.delta.tool_calls.0")
		if tool.Get("function.arguments").String() != tc.fragment || tool.Get("index").Raw != "0" ||
			tool.Get("id").Exists() ||
			tool.Get("function.name").Exists() {
			t.Fatalf("unexpected fragment: %s", tool.Raw)
		}
	}
	if got := frames(`{"type":"content_block_stop","index":2}`); len(got) != 0 {
		t.Fatalf("arguments were repeated after tool stop: %q", got)
	}
}

func TestCPAProtocolClaudeChatNonStreamErrorIsNotCompletion(t *testing.T) {
	for _, prefix := range []string{"", "data: "} {
		raw := []byte(prefix + `{"type":"error","error":{"type":"overloaded_error","message":"fixture error"}}`)
		out := gjson.ParseBytes(convertClaudeResponseToOpenAINonStream(t.Context(), "fixture", nil, nil, raw, nil))
		if out.Get("error.message").String() != "fixture error" || out.Get("choices").Exists() {
			t.Fatalf("translated error = %s", out.Raw)
		}
	}
}
