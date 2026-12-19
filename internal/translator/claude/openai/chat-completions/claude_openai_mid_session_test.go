package chat_completions

import (
	"testing"

	"github.com/tidwall/gjson"
)

func TestClaudeMidSessionChatPlacement(t *testing.T) {
	const body = `{"messages":[{"role":"system","content":"base"},{"role":"user","content":"q"},
		{"role":"developer","content":"first"},{"role":"system","content":"second"},
		{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"read","arguments":"{}"}}]},
		{"role":"system","content":"third"},{"role":"tool","tool_call_id":"c","content":"ok"},
		{"role":"assistant","content":"answer"},{"role":"system","content":"trailing"}]}`
	out, err := convertOpenAIRequestToClaudeChecked(
		WithMidSessionSystem(t.Context()), "claude-opus-5", []byte(body), false, false, nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	const roles = `["user","system","system","assistant","user","system","assistant"]`
	if gjson.GetBytes(out, "system.#.text").Raw != `["base","trailing"]` ||
		gjson.GetBytes(out, "messages.#.role").Raw != roles ||
		gjson.GetBytes(out, "messages.4.content.0.type").Str != "tool_result" ||
		gjson.GetBytes(out, "messages.5.content.0.text").Str != "third" {
		t.Fatal(string(out))
	}
	fallback := convertOpenAIRequestToClaudeDefault("claude-sonnet-4-6", []byte(body), false)
	if gjson.GetBytes(fallback, "system.#").Int() != 5 {
		t.Fatal(string(fallback))
	}
}
