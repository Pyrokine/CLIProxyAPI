package responses

import (
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

func TestResponsesRelayAlignedToolMediaAndGrammar(t *testing.T) {
	request := []byte(`{"tools":[{"type":"custom","name":"choose","description":"Pick one",
		"format":{"type":"grammar","grammar":{"syntax":"lark","definition":"start: /a|b/"}}}],
		"input":[{"type":"function_call","call_id":"a","name":"read","arguments":"{}"},
		{"type":"custom_tool_call","call_id":"b","name":"choose","input":"a"},
		{"type":"function_call_output","call_id":"a","output":[
			{"type":"input_image","image_url":"data:image/png;base64,eA=="}]},
		{"role":"user","content":"summarize"},
		{"type":"custom_tool_call_output","call_id":"b","output":[{"type":"input_file","file_id":"synthetic"}]}]}`)
	body, err := convertOpenAIResponsesRequestToOpenAIChatCompletions("test", request, true)
	if err != nil {
		t.Fatal(err)
	}
	description := gjson.GetBytes(body, "tools.0.function.description").Str
	if !strings.Contains(description, "Pick one") || !strings.Contains(description, "lark") ||
		!strings.Contains(description, "start: /a|b/") || !strings.Contains(description, "input") {
		t.Fatal(description)
	}
	messages := gjson.GetBytes(body, "messages").Array()
	if len(messages) != 4 || messages[1].Get("content").Type != gjson.String ||
		messages[2].Get("content").Type != gjson.String ||
		messages[3].Get("role").Str != "user" || messages[3].Get("content.2.type").Str != "image_url" ||
		messages[3].Get("content.4.file.file_id").Str != "synthetic" ||
		messages[3].Get("content.5.text").Str != "summarize" {
		t.Fatal(string(body))
	}
}
