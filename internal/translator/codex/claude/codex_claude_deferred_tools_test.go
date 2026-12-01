package claude

import (
	"fmt"
	"strings"
	"testing"

	sdk "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func registeredClaudeCodexRequest(t *testing.T, source []byte, stream bool) []byte {
	t.Helper()
	body, err := sdk.TranslateRequestChecked(
		t.Context(), sdk.FormatClaude, sdk.FormatCodex, "gpt-fixture", source, stream,
	)
	if err != nil || !gjson.ValidBytes(body) {
		t.Fatalf("Claude to Codex request: %v; body=%s", err, body)
	}
	return body
}

func compareCodexPromptPrefix(t *testing.T, before, after []byte) {
	t.Helper()
	if a, b := gjson.GetBytes(before, "tools").Raw, gjson.GetBytes(after, "tools").Raw; a != b {
		t.Fatalf("top-level tools changed:\n%s\n%s", a, b)
	}
	prefix := gjson.GetBytes(after, "input").Array()
	for i, want := range gjson.GetBytes(before, "input").Array() {
		if i >= len(prefix) || prefix[i].Raw != want.Raw {
			t.Fatalf("input changed at index %d:\n%s\n%s", i, before, after)
		}
	}
}

func assertCodexDeferredFields(t *testing.T, body []byte, want map[string]string) {
	t.Helper()
	for path, expected := range want {
		value := gjson.GetBytes(body, path)
		if value.String() != expected || (expected == "" && value.Exists()) {
			t.Errorf("%s = %s, want %q; body=%s", path, value.Raw, expected, body)
		}
	}
}

func TestRegisteredClaudeCodexToolDiscoveryKeepsPrefix(t *testing.T) {
	eager := "mcp__" + strings.Repeat("e", 65) + "__lookup"
	first := "mcp__" + strings.Repeat("a", 65) + "__lookup"
	second := "mcp__" + strings.Repeat("b", 65) + "__lookup"
	inline := "mcp__" + strings.Repeat("i", 65) + "__lookup"
	catalog := fmt.Sprintf(
		`{
		"system":"fixture instructions",
		"tools":[
			{"name":%q,"defer_loading":true,"input_schema":{"type":"object"}},
			{"name":"ToolSearch","input_schema":{"type":"object"}},
			{"type":"custom","name":"apply_patch","input_schema":{"type":"object"}},
			{"name":%q,"input_schema":{"type":"object"}},
			{"type":"web_search_20260209","name":"provider_web_search"}
		],
		"messages":[{"role":"user","content":"Test catalog"},
			{"role":"assistant","content":[
				{"type":"tool_use","id":"c.1","name":"ToolSearch","input":{"query":"lookup"}},
				{"type":"tool_use","id":"c_1","name":"apply_patch","input":{"patch":"fixture"}}
			]}]
	}`, second, eager,
	)
	before := []byte(catalog)
	after, err := sjson.SetRawBytes(
		before, "tools.-1", []byte(fmt.Sprintf(
			`{
		"name":%q,"defer_loading":true,"input_schema":{"type":"object",
			"$schema":"https://example.invalid/schema","properties":{"number":{"type":"integer"}}}
	}`, first,
		)),
	)
	if err != nil {
		t.Fatal(err)
	}
	for _, message := range []string{
		fmt.Sprintf(
			`{"role":"system","content":[{"type":"text","text":"Keep this notice"},
			{"type":"tool_addition","tool":{"type":"tool_definition",
				"definition":{"name":%q,"description":"inline","input_schema":{"type":"object"}}}}]}`, inline,
		),
		fmt.Sprintf(
			`{"role":"user","content":[
			{"type":"tool_result","tool_use_id":"c_1","content":"patch-result"},
			{"type":"tool_result","tool_use_id":"c.1","content":[
				{"type":"text","text":"search-result"},
				{"type":"tool_reference","tool_name":%q},
				{"type":"tool_reference","tool_name":%q},
				{"type":"tool_reference","tool_name":"Missing"},
				{"type":"document","filename":"fixture.pdf","source":
					{"type":"base64","media_type":"application/pdf","data":"JVBERg=="}}
			]},
			{"type":"text","text":"Continue"}
		]}`, first, first,
		),
	} {
		after, err = sjson.SetRawBytes(after, "messages.-1", []byte(message))
		if err != nil {
			t.Fatal(err)
		}
	}

	initial := sdk.TranslateRequestEnvelope(
		t.Context(), sdk.FormatClaude, sdk.FormatCodex,
		sdk.RequestEnvelope{Body: before, Model: "gpt-fixture", Stream: true},
	)
	if initial.Err != nil || initial.Format != sdk.FormatCodex {
		t.Fatalf("registered request envelope: %v (%s)", initial.Err, initial.Format)
	}
	for _, stream := range []bool{false, true} {
		out := registeredClaudeCodexRequest(t, after, stream)
		compareCodexPromptPrefix(t, initial.Body, out)
		assertCodexDeferredFields(
			t, out, map[string]string{
				"tools.#": "4", "tools.0.name": "ToolSearch", "tools.1.type": "function",
				"tools.1.name": "apply_patch", "tools.2.name": "mcp__lookup", "tools.3.type": "web_search",
				"input.2.call_id": "c.1", "input.3.call_id": "c_1",
				"input.4.type": "function_call_output", "input.4.call_id": "c.1",
				"input.4.output.0.text":     "search-result",
				"input.4.output.4.filename": "fixture.pdf", "input.4.output.4.type": "input_file",
				"input.5.call_id": "c_1", "input.5.output": "patch-result",
				"input.6.content.0.text": "<system-reminder>\nKeep this notice\n</system-reminder>",
				"input.7.type":           "additional_tools", "input.7.role": "developer",
				"input.7.tools.0.name": "mcp__lookup_1",
				"input.8.type":         "additional_tools", "input.8.tools.#": "1",
				"input.8.tools.0.name":                              "mcp__lookup_2",
				"input.8.tools.0.parameters.properties.number.type": "integer", "input.8.tools.0.strict": "false",
				"input.8.tools.0.parameters.$schema": "", "input.8.tools.0.defer_loading": "",
				"input.9.content.0.text": "Continue",
			},
		)
		for i, want := range []string{"mcp__lookup_2", "mcp__lookup_2", "Missing"} {
			text := gjson.GetBytes(out, fmt.Sprintf("input.4.output.%d.text", i+1)).Str
			if got := gjson.Get(text, "tool_name").Str; got != want {
				t.Fatalf("tool result reference %d: %s, want %q", i, text, want)
			}
		}

		replay, err := sjson.SetRawBytes(
			after, "messages.-1", []byte(`{"role":"assistant","content":[
			{"type":"tool_use","id":"call_find_again","name":"ToolSearch","input":{"query":"more"}}
		]}`),
		)
		if err != nil {
			t.Fatal(err)
		}
		replay, err = sjson.SetRawBytes(
			replay, "messages.-1", []byte(fmt.Sprintf(
				`{"role":"user","content":[
			{"type":"tool_result","tool_use_id":"call_find_again","content":[
				{"type":"tool_reference","tool_name":%q},{"type":"tool_reference","tool_name":%q}
			]}
		]}`, second, first,
			)),
		)
		if err != nil {
			t.Fatal(err)
		}
		continued := registeredClaudeCodexRequest(t, replay, stream)
		compareCodexPromptPrefix(t, out, continued)
		assertCodexDeferredFields(
			t, continued, map[string]string{
				"input.11.call_id": "call_find_again", "input.12.tools.#": "1",
				"input.12.tools.0.name": "mcp__lookup_3",
			},
		)
		refs := gjson.Parse(gjson.GetBytes(continued, "input.11.output").Str)
		if !refs.IsArray() || refs.Get("0.tool_name").Str != "mcp__lookup_3" ||
			refs.Get("1.tool_name").Str != "mcp__lookup_2" {
			t.Fatalf("reference-only result must keep its string JSON with aliases: %s", continued)
		}
	}
}

func TestRegisteredClaudeCodexNativeToolSearchHistory(t *testing.T) {
	body := []byte(`{
		"tools":[
			{"type":"tool_search_tool_regex_20251119","name":"tool_search_tool_regex"},
			{"name":"ToolSearch","input_schema":{"type":"object"}},
			{"name":"web_search","input_schema":{"type":"object"}},
			{"type":"web_search_20250305","name":"provider_web_search","allowed_domains":["example.invalid"]},
			{"name":"only_from_native","defer_loading":true,"input_schema":{"type":"object"}},
			{"name":"from_standalone","defer_loading":true,"input_schema":{"type":"object"}},
			{"name":"hidden","defer_loading":true,"input_schema":{"type":"object"}}
		],
		"messages":[{"role":"user","content":"Start"},{"role":"assistant","content":[
			{"type":"text","text":"Before"},
			{"type":"server_tool_use","id":"srvtoolu_a","name":"tool_search_tool_regex","input":{"query":"fixture"}},
			{"type":"tool_search_tool_result","tool_use_id":"srvtoolu_a","content":{
				"type":"tool_search_tool_search_result","tool_references":[
					{"type":"tool_reference","tool_name":"only_from_native"},
					{"type":"tool_reference","tool_name":"tool_search_tool_regex"}
				]}},
			{"type":"text","text":"Between"},
			{"type":"tool_search_tool_result","tool_use_id":"srvtoolu_b","content":{
				"type":"tool_search_tool_result_error","error_code":"invalid_pattern",
				"tool_references":[{"type":"tool_reference","tool_name":"hidden"}]}},
			{"type":"text","text":"After error"}
		]},{"role":"user","content":[
			{"type":"text","text":"Before standalone"},
			{"type":"tool_reference","tool_name":"from_standalone"},
			{"type":"tool_reference","tool_name":"Unknown"},
			{"type":"text","text":"After standalone"}
		]}]
	}`)
	out := registeredClaudeCodexRequest(t, body, false)
	assertCodexDeferredFields(
		t, out, map[string]string{
			"tools.#": "3", "tools.0.name": "ToolSearch", "tools.0.type": "function", "tools.1.name": "web_search",
			"tools.1.type": "function", "tools.2.type": "web_search",
			"tools.2.filters.allowed_domains.0": "example.invalid",
			"include.1":                         "web_search_call.action.sources", "input.#": "7",
			`input.#(type=="function_call").type`: "",
			"input.1.content.0.text":              "Before", "input.2.type": "additional_tools", "input.2.tools.#": "1",
			"input.2.tools.0.name": "only_from_native", "input.3.content.0.text": "Between",
			"input.3.content.1.text": "After error",
			"input.4.content.0.text": "Before standalone", "input.5.tools.0.name": "from_standalone",
			"input.6.content.0.text": "After standalone",
		},
	)

	chosen, err := sjson.SetRawBytes(body, "tool_choice", []byte(`{"type":"tool","name":"tool_search_tool_regex"}`))
	if err != nil {
		t.Fatal(err)
	}
	out, err = sdk.TranslateRequestChecked(t.Context(), sdk.FormatClaude, sdk.FormatCodex, "gpt-fixture", chosen, false)
	if status, ok := err.(interface{ StatusCode() int }); !ok || status.StatusCode() != 400 || len(out) != 0 {
		t.Fatalf("forced unsupported catalog search = %s, %v", out, err)
	}
}

func TestRegisteredClaudeCodexSystemToolChanges(t *testing.T) {
	before := []byte(`{
		"tools":[{"name":"Lookup","input_schema":{"type":"object"},"description":"eager"},
			{"name":"_lookup","defer_loading":true,"input_schema":{"type":"object"}},
			{"name":"unused","defer_loading":true,"input_schema":{"type":"object"}}],
		"messages":[{"role":"user","content":"Start"}]
	}`)
	after, err := sjson.SetRawBytes(
		before, "messages.-1", []byte(`{"role":"system","content":[
		{"type":"tool_removal","tool":{"type":"tool_reference","name":"unused"}},
		{"type":"tool_removal","tool":{"type":"tool_reference","name":"lookup"}},
		{"type":"tool_addit\u0069on","tool":{"type":"tool_reference","name":"_l\u006fokup"}},
		{"type":"tool_addition","tool":{"type":"tool_definition","definition":{"name":"Lookup",`+
			`"description":"superseded"}}},
		{"type":"tool_addition","tool":{"type":"tool_definition","definition":{"name":"Lookup",`+
			`"description":"replacement"}}},
		{"type":"tool_addition","tool":{"type":"tool_reference","name":"Unknown"}}
	]}`),
	)
	if err != nil {
		t.Fatal(err)
	}
	accepted := registeredClaudeCodexRequest(t, after, false)
	compareCodexPromptPrefix(t, registeredClaudeCodexRequest(t, before, false), accepted)
	assertCodexDeferredFields(
		t, accepted, map[string]string{
			"tools.#": "1", "tools.0.description": "eager", "input.1.type": "additional_tools", "input.1.tools.#": "2",
			"input.1.tools.0.name": "_lookup", "input.1.tools.1.name": "Lookup",
			"input.1.tools.1.description": "replacement",
		},
	)
	for _, spec := range []string{`"name":"Lookup"`, `"name":"_lookup","tool_name":"unused"`} {
		removal := `{"role":"system","content":[{"type":"tool_removal","tool":{"type":"tool_reference",` + spec + `}}]}`
		invalid, err := sjson.SetRawBytes(after, "messages.-1", []byte(removal))
		if err != nil {
			t.Fatal(err)
		}
		result, err := sdk.TranslateRequestChecked(
			t.Context(), sdk.FormatClaude, sdk.FormatCodex, "gpt-fixture", invalid, true,
		)
		status, ok := err.(interface{ StatusCode() int })
		if !ok || status.StatusCode() != 400 || !strings.Contains(err.Error(), "tool_removal") || len(result) != 0 {
			t.Fatalf("removal of exposed %s: result=%s, err=%v", spec, result, err)
		}
	}

	replay, err := sjson.SetRawBytes(
		after, "messages.-1", []byte(`{"role":"assistant","content":[
		{"type":"tool_use","name":"unused","id":"call_preserved","input":{}}
	]}`),
	)
	if err != nil {
		t.Fatal(err)
	}
	replay, err = sjson.SetRawBytes(
		replay, "messages.-1", []byte(`{"role":"user","content":[
		{"type":"tool_result","tool_use_id":"call_preserved","is_error":true,"content":[
			{"type":"text","text":"Not available"},{"type":"tool_reference","tool_name":"unused"}
		]}
	]}`),
	)
	if err != nil {
		t.Fatal(err)
	}
	out := registeredClaudeCodexRequest(t, replay, true)
	compareCodexPromptPrefix(t, accepted, out)
	assertCodexDeferredFields(
		t, out, map[string]string{
			"input.#": "4", "input.2.call_id": "call_preserved", "input.3.call_id": "call_preserved",
			"input.3.output.0.text": "Not available",
		},
	)
}

func TestRegisteredClaudeCodexForcedDeferredToolKeepsDeclaration(t *testing.T) {
	forced := "mcp__" + strings.Repeat("f", 65) + "__lookup"
	request := []byte(fmt.Sprintf(
		`{
		"tools":[{"name":%q,"defer_loading":true,"input_schema":{"type":"object"}},
			{"name":"mcp__lookup","input_schema":{"type":"object"}}],
		"tool_choice":{"type":"tool","name":%q},"messages":[{"role":"user","content":"Start"}]
	}`, forced, forced,
	))
	before := registeredClaudeCodexRequest(t, request, true)
	updated, err := sjson.SetRawBytes(
		request, "messages.-1", []byte(fmt.Sprintf(
			`{"role":"system","content":[
		{"type":"tool_addition","tool":{"type":"tool_reference","name":%q}}
	]}`, forced,
		)),
	)
	if err != nil {
		t.Fatal(err)
	}
	after := registeredClaudeCodexRequest(t, updated, false)
	compareCodexPromptPrefix(t, before, after)
	assertCodexDeferredFields(
		t, after, map[string]string{
			"tools.#": "2", "tools.0.name": "mcp__lookup", "tools.1.name": "mcp__lookup_1", "tools.1.defer_loading": "",
			"tool_choice.type": "function", "tool_choice.name": "mcp__lookup_1", "input.#": "1",
		},
	)
}

func TestRegisteredClaudeCodexDeferredToolResponses(t *testing.T) {
	eager := "mcp__" + strings.Repeat("e", 65) + "__lookup"
	inline := "mcp__" + strings.Repeat("i", 65) + "__lookup"
	hidden := "mcp__" + strings.Repeat("h", 65) + "__unknown"
	original := []byte(fmt.Sprintf(
		`{
		"tools":[{"name":%q,"input_schema":{"type":"object"}},
			{"name":%q,"defer_loading":true,"input_schema":{"type":"object"}},
			{"name":"apply_patch","type":"custom","input_schema":{"type":"object"}},
			{"type":"web_search_20250305","name":"web_search"}],
		"messages":[{"role":"user","content":"Start"},{"role":"system","content":[{"type":"tool_addit\u0069on","tool":{
			"type":"tool_definition","definition":{"name":%q,"input_schema":{"type":"object"}}}}]}]
	}`, eager, hidden, inline,
	))
	translated := registeredClaudeCodexRequest(t, original, false)
	assertCodexDeferredFields(
		t, translated, map[string]string{
			"tools.0.name": "mcp__lookup", "input.1.tools.0.name": "mcp__lookup_1",
		},
	)
	web := (`{"type":"web_search_call","id":"ws_fixture","status":"completed","action":{"type":"search",` +
		`"query":"fixture"}}`)
	calls := []struct{ alias, original, id string }{
		{"mcp__lookup", eager, "call-a"}, {"mcp__lookup_1", inline, "call_a"},
		{"apply_patch", "apply_patch", "call_patch"}, {"mcp__unknown", "mcp__unknown", "call_other"},
	}
	items := []string{web}
	events := []string{`{"type":"response.output_item.done","output_index":0,"item":` + web + `}`}
	for i, call := range calls {
		item := fmt.Sprintf(
			`{"type":"function_call","id":"fc_%d","call_id":%q,"name":%q,"arguments":"{\"n\":1}"}`,
			i, call.id, call.alias,
		)
		items = append(items, item)
		if call.original == inline {
			events = append(
				events, fmt.Sprintf(
					`{"type":"response.output_item.added","output_index":%d,"item":{
				"type":"function_call","id":"fc_%d","call_id":%q,"name":%q}}`, i+1, i, call.id, call.alias,
				),
				fmt.Sprintf(`{"type":"response.function_call_arguments.delta","item_id":"fc_%d","delta":"{\"n\":"}`, i),
			)
		}
		events = append(
			events, fmt.Sprintf(`{"type":"response.output_item.done","output_index":%d,"item":%s}`, i+1, item),
		)
	}
	terminal := `{"type":"response.completed","response":{"id":"resp_fixture","output":[` +
		strings.Join(items, ",") + `]}}`
	events = append(events, terminal)
	var state any
	var frames [][]byte
	for _, event := range events {
		frames = append(
			frames, sdk.TranslateStream(
				t.Context(), sdk.FormatCodex, sdk.FormatClaude, "gpt-fixture",
				original, translated, []byte("data: "+event), &state,
			)...,
		)
	}
	if err := sdk.ResponseTranslationError(&state); err != nil {
		t.Fatal(err)
	}
	blocks := assertCodexClaudeContentBlockLifecycle(t, frames)
	nonStream := sdk.TranslateNonStream(
		t.Context(), sdk.FormatCodex, sdk.FormatClaude, "gpt-fixture",
		original, translated, []byte(terminal), nil,
	)
	content := gjson.GetBytes(nonStream, "content").Array()
	if len(blocks) != len(calls)+2 || len(content) != len(blocks) || blocks[0].Type != "server_tool_use" ||
		blocks[1].Type != "web_search_tool_result" || content[1].Get("tool_use_id").Str != blocks[0].ID {
		t.Fatalf("native Web Search lifecycle differs: %s; %s", frames, nonStream)
	}
	for i, call := range calls {
		stream, plain := blocks[i+2], content[i+2]
		if stream.Type != "tool_use" || stream.Name != call.original || stream.ID != call.id ||
			stream.Arguments != `{"n":1}` ||
			plain.Get(
				"type",
			).Str != "tool_use" || plain.Get("name").Str != call.original || plain.Get("id").Str != call.id ||
			plain.Get("input.n").Int() != 1 {
			t.Fatalf("stream/nonstream name, ID or arguments for %q: %#v; %s", call.alias, stream, plain.Raw)
		}
	}

	withoutAddition, err := sjson.DeleteBytes(translated, "input.1")
	if err != nil {
		t.Fatal(err)
	}
	filtered := sdk.TranslateNonStream(
		t.Context(), sdk.FormatCodex, sdk.FormatClaude, "gpt-fixture",
		original, withoutAddition, []byte(terminal), nil,
	)
	assertCodexDeferredFields(
		t, filtered, map[string]string{"content.2.name": eager, "content.3.name": "mcp__lookup_1"},
	)

	// Replay a Claude result against the ID and name delivered by the registered response adapter.
	replay, err := sjson.SetRawBytes(
		original, "messages.-1",
		[]byte(`{"role":"assistant","content":[`+content[3].Raw+`]}`),
	)
	if err != nil {
		t.Fatal(err)
	}
	replay, err = sjson.SetRawBytes(
		replay, "messages.-1", []byte(`{"role":"user","content":[
		{"type":"tool_result","tool_use_id":"call_a","content":"fixture result"}
	]}`),
	)
	if err != nil {
		t.Fatal(err)
	}
	out := registeredClaudeCodexRequest(t, replay, true)
	compareCodexPromptPrefix(t, translated, out)
	assertCodexDeferredFields(
		t, out, map[string]string{
			"input.2.type": "function_call", "input.2.name": "mcp__lookup_1", "input.2.call_id": "call_a",
			"input.3.type": "function_call_output", "input.3.call_id": "call_a", "input.3.output": "fixture result",
		},
	)
}
