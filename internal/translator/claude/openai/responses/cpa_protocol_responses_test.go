package responses

import (
	"testing"

	"github.com/tidwall/gjson"
)

func TestCPAProtocolClaudeResponsesRestrictsAllowedTools(t *testing.T) {
	tools := `{"input":"hi","tools":[{"type":"function","name":"read","parameters":{"type":` +
		`"object"}},{"type":"function","name":"write","parameters":{"type":"object"}}],"tool_choice":`
	for _, tc := range []struct {
		choice, wantMode string
		count            int64
	}{
		{`{"type":"allowed_tools","mode":"required","tools":[{"type":"function","name":"read"}]}`, "any", 1},
		{`{"type":"allowed_tools","mode":"auto","tools":[{"type":"custom","name":"read"}]}`, "", 0},
		{`"none"`, "none", 2},
	} {
		out, err := convertOpenAIResponsesRequestToClaudeChecked(
			t.Context(),
			"fixture",
			[]byte(tools+tc.choice+"}"),
			false,
			false,
		)
		if err != nil {
			t.Fatal(err)
		}
		root := gjson.ParseBytes(out)
		if root.Get("tools.#").Int() != tc.count || root.Get("tool_choice.type").String() != tc.wantMode ||
			tc.count == 1 && root.Get("tools.0.name").String() != "read" {
			t.Errorf("choice %s produced %s", tc.choice, out)
		}
	}
}

func TestCPAProtocolClaudeResponsesUpstreamErrorRetainsPartialText(t *testing.T) {
	frames := "data: {\"type\":\"message_start\",\"message\":{\"id\":\"fixture\",\"model\":\"fixture\"}}\n\n" +
		"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
		"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":" +
		"\"text_delta\",\"text\":\"partial\"}}\n\n" +
		"data: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"fixture failure\"}}\n\n"
	out := convertClaudeResponseToOpenAIResponsesNonStream(t.Context(), "fixture", nil, nil, []byte(frames), nil)
	root := gjson.ParseBytes(out)
	if root.Get("status").String() != "failed" || root.Get("error.code").String() != "overloaded_error" ||
		root.Get("output.0.status").
			String() !=
			"incomplete" || root.Get("output.0.content.0.text").String() != "partial" {
		t.Fatalf("unexpected failure result: %s", out)
	}
}
