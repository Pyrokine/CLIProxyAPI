package chat_completions

import (
	"testing"

	"github.com/tidwall/gjson"
)

func TestAntigravityChatOnlyDeclaresAllowedTools(t *testing.T) {
	body := []byte(`{
		"messages":[{"role":"user","content":"hello"}],
		"tools":[{"type":"function","function":{"name":"lookup"}},{"type":"function",` +
		`"function":{"name":"calculate"}},{"url_context":{}},{"google_search":{}}],
		"tool_choice":{"type":"allowed_tools","allowed_tools":{"mode":"required","tools":` +
		`[{"type":"function","function":{"name":"calculate"}},{"type":"url_context"}]}},
		"stop":["END",null,3]
	}`)
	out, err := convertOpenAIRequestToAntigravityChecked("gemini-test", body, false)
	if err != nil {
		t.Fatal(err)
	}
	if got := gjson.GetBytes(out, "request.tools.#").Int(); got != 2 ||
		gjson.GetBytes(out, "request.tools.0.functionDeclarations.#").Int() != 1 ||
		gjson.GetBytes(out, "request.tools.0.functionDeclarations.0.name").Str != "calculate" ||
		!gjson.GetBytes(out, "request.tools.1.urlContext").IsObject() {
		t.Fatalf("allowlist mismatch: %s", out)
	}
	if gjson.GetBytes(out, "request.toolConfig.functionCallingConfig.mode").Str != "ANY" ||
		gjson.GetBytes(out, "request.toolConfig.functionCallingConfig.allowedFunctionNames.0").Str != "calculate" ||
		gjson.GetBytes(out, "request.generationConfig.stopSequences.0").Str != "END" {
		t.Fatalf("tool choice or stop sequence mismatch: %s", out)
	}
}

func TestAntigravityChatKeepsMalformedHistoryArgsInObject(t *testing.T) {
	body := []byte(
		`{"messages":[{"role":"assistant","tool_calls":[{"type":"function","id":"test",` +
			`"function":{"name":"lookup","arguments":"[1,2]"}}]},{"role":"tool","tool_call_id":` +
			`"test","content":"result"},{"role":"user","content":"hello"}]}`,
	)
	out := ConvertOpenAIRequestToAntigravity("gemini-test", body, false)
	if gjson.GetBytes(out, "request.contents.0.parts.0.functionCall.args.params").Str != "[1,2]" {
		t.Fatalf("tool args were not normalized to an object preserving raw text: %s", out)
	}
}
