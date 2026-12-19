package chat_completions

import (
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

func TestCodexChatMessagePhaseContinuity(t *testing.T) {
	const citation = `{"type":"url_citation","url":"https://example.invalid/","start_index":0,"end_index":1}`
	const terminal = `{"type":"response.completed","response":{"output":[` +
		`{"type":"message","phase":"commentary","id":"p","content":[{"type":"output_text","text":"Working"}]},` +
		`{"type":"message","id":"a","content":[{"type":"output_text","text":"文A"}]},` +
		`{"type":"message","id":"b","content":[{"type":"output_text","text":"B","annotations":[` + citation + `]}]}]}}`
	for name, frames := range map[string][]string{
		"unkeyed item snapshots": {
			`{"type":"response.output_item.done","item":{"type":"message","phase":"commentary",` +
				`"content":[{"type":"output_text","text":"Working"}]}}`,
			`{"type":"response.output_item.done","item":{"type":"message",` +
				`"content":[{"type":"output_text","text":"文A"}]}}`,
		},
		"late phase": {
			`{"type":"response.output_text.delta","item_id":"p","delta":"Work"}`,
			`{"type":"response.output_text.annotation.added","item_id":"p","annotation":` + citation + `}`,
		},
		"overlap": {
			`{"type":"response.output_item.added","item":{"type":"message","phase":"commentary","id":"p"}}`,
			`{"type":"response.output_text.delta","item_id":"p","delta":"Working"}`,
			`{"type":"response.output_item.done","item":{"type":"message","id":"p"}}`,
			`{"type":"response.output_item.added","output_index":1,"item":{"type":"message","id":"a"}}`,
			`{"type":"response.output_item.added","output_index":2,"item":{"type":"message","id":"b"}}`,
			`{"type":"response.output_text.delta","output_index":1,"delta":"文"}`,
			`{"type":"response.output_text.annotation.added","item_id":"b","annotation":` + citation + `}`,
			`{"type":"response.output_text.delta","item_id":"b","delta":"B"}`,
			`{"type":"response.output_text.delta","item_id":"a","delta":"A"}`,
		},
		"terminal": nil,
	} {
		t.Run(
			name, func(t *testing.T) {
				var state any
				var visible, reasoning strings.Builder
				var citations []gjson.Result
				for _, frame := range append(frames, terminal, terminal) {
					chunks := ConvertCodexResponseToOpenAI(
						t.Context(), "model", nil, nil, []byte("data: "+frame), &state,
					)
					for _, chunk := range chunks {
						delta := gjson.GetBytes(chunk, "choices.0.delta")
						visible.WriteString(delta.Get("content").Str)
						reasoning.WriteString(delta.Get("reasoning_content").Str)
						citations = append(citations, delta.Get("annotations").Array()...)
					}
				}
				if visible.String() != "文A\n\nB" || reasoning.String() != "Working" || len(citations) != 1 ||
					citations[0].Get("start_index").Int() != 4 {
					t.Fatalf("content=%q reasoning=%q citations=%v", visible.String(), reasoning.String(), citations)
				}
			},
		)
	}
	out := ConvertCodexResponseToOpenAINonStream(t.Context(), "model", nil, nil, []byte(terminal), nil)
	message := gjson.GetBytes(out, "choices.0.message")
	if message.Get("content").Str != "文A\n\nB" || message.Get("reasoning_content").Str != "Working" ||
		message.Get("annotations.0.start_index").Int() != 4 {
		t.Fatal(message.Raw)
	}
}

func TestCodexChatExplicitResultSurvivesUnrelatedTurn(t *testing.T) {
	longID := strings.Repeat("x", 80)
	request := []byte(`{"messages":[
		{"role":"assistant","tool_calls":[{"type":"custom","id":"` + longID + `","custom":{"name":"edit"}},
		{"type":"function","id":"duplicate","function":{"name":"search"}},
		{"type":"function","function":{"name":"unknown"}}]},
		{"role":"assistant","tool_calls":[{"type":"function","id":"duplicate","function":{"name":"fetch"}}]},
		{"role":"user","content":"wait"},
		{"role":"tool","content":"orphan"},
		{"role":"tool","tool_call_id":"duplicate","content":"ambiguous"},
		{"role":"tool","tool_call_id":"` + longID + `","content":"done"},
		{"role":"tool","tool_call_id":"` + longID + `","content":"again"}]}`)
	out := ConvertOpenAIRequestToCodex("model", request, true)
	items := gjson.GetBytes(out, "input").Array()
	if len(items) != 6 || items[5].Get("type").Str != "custom_tool_call_output" ||
		items[5].Get("output").Str != "done" ||
		items[5].Get("call_id").Str != items[0].Get("call_id").Str || len(items[0].Get("call_id").Str) > 64 {
		t.Fatal(string(out))
	}
	video := []byte(`{"messages":[{"role":"user","content":[{"type":"text","text":"read"},{"type":"video_url"}]}]}`)
	if _, err := convertOpenAIRequestToCodexChecked("model", video, false); err == nil {
		t.Fatal("partially dropping a video request must fail")
	}
}
