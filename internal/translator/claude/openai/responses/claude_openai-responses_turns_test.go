package responses

import (
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

func TestClaudeResponsesPreserveToolAndSystemTurns(t *testing.T) {
	const prefix = `{"instructions":"base","tools":[{"type":"function","name":"first"}],
		"input":[{"role":"developer","content":"rule"},{"role":"user","content":"question"},
		{"type":"function_call","name":"first","arguments":"{}","call_id":"c"}`
	const tail = `,{"role":"system","content":"mid"},{"type":"additional_tools","tools":[
		{"type":"namespace","name":"ns","tools":[
		{"type":"function","name":"later","cache_control":{"type":"ephemeral"}}]}]},
		{"type":"function_call_output","call_id":"c","output":"ok"}],
		"tool_choice":{"type":"function","name":"later"},"parallel_tool_calls":false}`
	convert := func(body string, inline bool) gjson.Result {
		out, err := convertOpenAIResponsesRequestToClaudeChecked(
			WithMidConversation(t.Context(), inline),
			"claude-opus-5", []byte(body), false, false,
		)
		if err != nil {
			t.Fatal(err)
		}
		return gjson.ParseBytes(out)
	}
	got := convert(prefix+tail, true)
	if got.Get("tools.#.name").Raw != `["first"]` || got.Get("system.#.text").Raw != `["base","rule"]` ||
		got.Get("messages.#.role").Raw != `["user","assistant","user","system","system"]` ||
		got.Get("messages.3.content.0.text").Str != "mid" ||
		got.Get("messages.4.content.0.tool.definition.name").Str != "ns__later" ||
		got.Get("messages.4.content.0.tool.definition.cache_control").Exists() ||
		got.Get("tool_choice.name").Str != "ns__later" || !got.Get("tool_choice.disable_parallel_tool_use").Bool() {
		t.Fatal(got.Raw)
	}
	if fallback := convert(prefix+tail, false); fallback.Get("tools.#").Int() != 2 {
		t.Fatal(fallback.Raw)
	}
}

func TestClaudeNamespaceGrammarAndCollision(t *testing.T) {
	const payload = `{"tools":[{"type":"function","name":"ns_x"}],"input":[{"role":"user","content":"q"},
		{"type":"additional_tools","tools":[{"type":"custom","name":"ns/x","description":"Use letters",
		"format":{"type":"grammar","syntax":"regex","definition":"^[a-z]+$"}}]}]}`
	out, err := convertOpenAIResponsesRequestToClaudeChecked(
		WithMidConversation(t.Context(), true), "claude-opus-5", []byte(payload), false, false,
	)
	if err != nil {
		t.Fatal(err)
	}
	tool := gjson.GetBytes(out, "messages.1.content.0.tool.definition")
	if gjson.GetBytes(out, "tools.0.name").Str != "ns_x" || tool.Get("name").Str == "ns_x" ||
		!strings.Contains(tool.Get("description").Str, "^[a-z]+$") ||
		tool.Get("input_schema.properties.input.type").Str != "string" {
		t.Fatal(string(out))
	}
}

func TestClaudeToolDefinitionHistory(t *testing.T) {
	const first = `{"type":"additional_tools","tools":[{"type":"function","name":"edit","description":"old"}]}`
	const second = `{"type":"additional_tools","tools":[{"type":"custom","name":"edit","description":"new"}]}`
	const user = `{"role":"user","content":"start"}`
	const assistant = `{"role":"assistant","content":"ok"}`
	const call = `{"type":"function_call","name":"edit","call_id":"one","arguments":"{}"}`
	const reply = `{"type":"function_call_output","call_id":"one","output":"ok"}`
	convert := func(items ...string) gjson.Result {
		ctx := WithMidConversation(t.Context(), true)
		body := []byte(`{"input":[` + strings.Join(items, ",") + `]}`)
		wire, err := convertOpenAIResponsesRequestToClaudeChecked(ctx, "claude-opus-5", body, false, false)
		if err != nil {
			t.Fatal(err)
		}
		answer := []byte(`{"id":"m","type":"message","role":"assistant","stop_reason":"tool_use",
			"content":[{"type":"tool_use","id":"toolu_1","name":"edit","input":{"input":"updated"}}]}`)
		out := convertClaudeResponseToOpenAIResponsesNonStream(ctx, "claude-opus-5", body, wire, answer, nil)
		if gjson.GetBytes(out, "output.0.type").Str != "custom_tool_call" ||
			gjson.GetBytes(out, "output.0.input").Str != "updated" {
			t.Fatal(string(out))
		}
		return gjson.ParseBytes(wire)
	}
	turns := convert(user, first, assistant, user, second)
	if turns.Get("messages.1.content.0.tool.definition.description").Str != "old" ||
		turns.Get("messages.4.content.0.tool.definition.description").Str != "new" {
		t.Fatal(turns.Raw)
	}
	trailing := convert(user, first, assistant, second)
	if trailing.Get("tools.0.description").Str != "new" || strings.Contains(trailing.Raw, "tool_addition") {
		t.Fatal(trailing.Raw)
	}
	promoted := convert(user, assistant, first, call, reply, second)
	if promoted.Get("tools.0.description").Str != "old" ||
		promoted.Get("messages.3.content.0.tool.definition.description").Str != "new" {
		t.Fatal(promoted.Raw)
	}
}

func TestClaudeResponsesInlineOnlyFiltersAndPrefix(t *testing.T) {
	const prefix = `{"input":[{"role":"user","content":"go"}`
	const more = `,{"type":"additional_tools","tools":[{"type":"function","name":"a"},{"type":"custom","name":"b"}]}],
		"tool_choice":{"type":"allowed_tools","mode":"required","tools":[{"type":"custom","name":"b"}]}}`
	out, err := convertOpenAIResponsesRequestToClaudeChecked(
		WithMidConversation(t.Context(), true),
		"claude-opus-5", []byte(prefix+more), false, false,
	)
	if err != nil {
		t.Fatal(err)
	}
	if gjson.GetBytes(out, "tools").Exists() || gjson.GetBytes(out, "messages.1.content.#").Int() != 1 ||
		gjson.GetBytes(out, "messages.1.content.0.tool.definition.name").Str != "b" ||
		gjson.GetBytes(out, "tool_choice.type").Str != "any" {
		t.Fatal(string(out))
	}
}
