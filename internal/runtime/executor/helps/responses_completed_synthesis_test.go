package helps

import (
	"slices"
	"testing"

	"github.com/tidwall/gjson"
)

func TestResponsesTerminalMessagesPreservesDeliveredParts(t *testing.T) {
	const terminal = `{"type":"response.incomplete","sequence_number":12,"response":{"status":"incomplete",` +
		`"incomplete_details":{"reason":"max_output_tokens"},"usage":{"total_tokens":9},"output":[` +
		`{"type":"message","id":"a","content":[{"type":"output_text","text":"partially delivered"},` +
		`{"type":"refusal","text":"terminal refusal"}]},{"type":"function_call","name":"existing"},` +
		`{"type":"message","id":"b","content":[{"type":"output_text","text":"terminal text"}]}]}}`
	var tracker ResponsesTerminalMessages
	for _, frame := range []string{
		(`{"type":"response.output_text.delta","item_id":"a","content_index":0,"delta":"partially",` +
			`"sequence_number":10}`),
		(`{"type":"response.content_part.added","item_id":"a","content_index":1,"part":{"type":"refusal"},` +
			`"sequence_number":11}`),
		`{"type":"response.refusal.delta","item_id":"a","content_index":1,"delta":""}`,
		`{"type":"response.output_item.done","output_index":2,"item":{"type":"message","id":"old"}}`,
	} {
		tracker.Observe(gjson.Parse(frame))
	}
	frames, final, err := tracker.MissingFrames(gjson.Parse(terminal), []byte(terminal))
	if err != nil {
		t.Fatal(err)
	}
	var deltas, kinds []string
	for index, frame := range frames {
		event := gjson.ParseBytes(frame)
		kinds = append(kinds, event.Get("type").Str)
		if got := event.Get("sequence_number").Int(); got != int64(index)+12 {
			t.Fatalf("synthesized sequence=%d at %d: %s", got, index, frame)
		}
		if delta := event.Get("delta").Str; delta != "" {
			deltas = append(deltas, delta)
		}
	}
	wantKinds := []string{
		"response.refusal.delta", "response.refusal.done", "response.content_part.done",
		"response.output_item.added", "response.content_part.added", "response.output_text.delta",
		"response.output_text.done", "response.content_part.done", "response.output_item.done",
	}
	if !slices.Equal(kinds, wantKinds) || !slices.Equal(deltas, []string{"terminal refusal", "terminal text"}) {
		t.Fatalf("types=%v deltas=%q", kinds, deltas)
	}
	refusal := gjson.ParseBytes(frames[0])
	if refusal.Get("item_id").Str != "a" || refusal.Get("output_index").Int() != 0 ||
		refusal.Get("content_index").Int() != 1 {
		t.Fatalf("unstreamed refusal has incorrect address: %s", frames[0])
	}
	if gjson.GetBytes(final, "response").Raw != gjson.Get(terminal, "response").Raw ||
		gjson.GetBytes(final, "type").Str != "response.incomplete" ||
		gjson.GetBytes(final, "sequence_number").Int() != 12+int64(len(frames)) {
		t.Fatalf("terminal response changed: %s", final)
	}
}

func TestResponsesTerminalMessagesUsesExplicitAddresses(t *testing.T) {
	for _, tc := range []struct {
		name       string
		seen       string
		terminalID string
		wantDelta  bool
	}{
		{
			"matching ID without position",
			`{"type":"response.output_text.done","item_id":"a","content_index":0,"text":"received"}`, `,"id":"a"`,
			false,
		},
		{
			"explicit position zero",
			(`{"type":"response.content_part.done","output_index":0,"content_index":0,"part":{` +
				`"type":"output_text","text":"received"}}`),
			`,"id":"a"`, false,
		},
		{
			"conflicting ID at the same position",
			`{"type":"response.output_text.delta","item_id":"b","output_index":0,"content_index":0,"delta":"other"}`,
			`,"id":"a"`, true,
		},
		{
			"no terminal ID",
			`{"type":"response.output_item.done","output_index":0,"item":{"id":"a","type":"message"}}`, "", false,
		},
		{
			"unlocated delivery is ambiguous",
			`{"type":"response.output_text.delta","content_index":0,"delta":"received"}`, `,"id":"a"`, false,
		},
		{
			"unknown content position is ambiguous",
			`{"type":"response.output_text.delta","item_id":"a","delta":"received"}`, `,"id":"a"`, false,
		},
		{
			"empty delta does not deliver text",
			`{"type":"response.output_text.delta","item_id":"a","content_index":0,"delta":""}`, `,"id":"a"`, true,
		},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				terminal := `{"type":"response.completed","response":{"output":[{"type":"message"` + tc.terminalID +
					`,"content":[{"type":"output_text","text":"received"}]}]}}`
				var tracker ResponsesTerminalMessages
				tracker.Observe(gjson.Parse(tc.seen))
				frames, final, err := tracker.MissingFrames(gjson.Parse(terminal), []byte(terminal))
				if err != nil || string(final) != terminal || (len(frames) > 0) != tc.wantDelta {
					t.Fatalf("frames=%q final=%s error=%v", frames, final, err)
				}
			},
		)
	}
}

func TestResponsesTerminalMessagesRejectsUnsupportedEventsAndOutput(t *testing.T) {
	const message = `{"type":"message","content":[{"type":"output_text","text":"not terminal output"}]}`
	for _, event := range []string{
		`{"type":"response.in_progress","response":{"output":[` + message + `]}}`,
		`{"type":"response.failed","response":{"output":[` + message + `]}}`,
		`{"type":"response.completed","response":{"status":"in_progress","output":[` + message + `]}}`,
		`{"type":"response.completed","response":{"output":` + message + `}}`,
		(`{"type":"response.completed","response":{"output":[{"type":"message","content":{"type":"refusal",` +
			`"refusal":"not a part array"}}]}}`),
		`{"type":"response.completed","response":{"output":[{"type":"custom_tool_call","name":"tool"}]}}`,
		`{"type":"response.incomplete","response":{"status":"incomplete","output":[]}}`,
	} {
		var tracker ResponsesTerminalMessages
		frames, final, err := tracker.MissingFrames(gjson.Parse(event), []byte(event))
		if len(frames) != 0 || string(final) != event || err != nil {
			t.Fatalf("synthesized output from an unsupported event: %q %q %v", frames, final, err)
		}
	}
}
