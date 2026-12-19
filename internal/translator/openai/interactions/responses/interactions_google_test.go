package responses

import (
	"bytes"
	"testing"

	"github.com/tidwall/gjson"
)

func TestInteractionsGoogleInstructionsAndHistory(t *testing.T) {
	const input = `{"instructions":"base","input":[{"role":"system","content":"first"},` +
		`{"type":"message","role":"developer","content":[{"type":"input_text",` +
		`"text":"second"},{"type":"input_image","image_url":"data:image/png;base64,YQ=="}]},` +
		`"question",{"role":"assistant","content":"answer"},{"role":"developer","content":"then"},` +
		`{"type":"reasoning","encrypted_content":"EgYKBAECAwQ=","summary":[{"type":"summary_text","text":"plan"}]},` +
		`{"type":"reasoning","encrypted_content":"foreign"}],"tools":[{"type":"custom",` +
		`"name":"grammar","format":{"type":"grammar","syntax":"lark","definition":"start: ITEM"}}]}`
	body, err := convertOpenAIResponsesRequestToInteractionsChecked("gemini-4-test", []byte(input), false, nil)
	if err != nil {
		t.Fatal(err)
	}
	root := gjson.ParseBytes(body)
	if root.Get("system_instruction").Str != "base\n\nfirst\n\nsecond" || root.Get("input.#").Int() != 5 ||
		root.Get("input.0.content.0.data").Str != "YQ==" || root.Get("input.1.content.0.text").Str != "question" ||
		root.Get("input.2.type").Str != "model_output" || root.Get("input.3.content.0.text").Str != "then" ||
		root.Get("input.4.summary.0.text").Str != "plan" || root.Get("input.4.signature").Str != "EgYKBAECAwQ=" ||
		!bytes.Contains(body, []byte("start: ITEM")) {
		t.Fatal(string(body))
	}
}

func TestInteractionsGoogleLateToolSignature(t *testing.T) {
	var state any
	var completed gjson.Result
	for _, ev := range []string{
		`{"event_type":"step.start","step":{"type":"function_call","id":"a","name":"view","arguments":{"item":1}}}`,
		`{"event_type":"step.stop","step":{"signature":"EgYKBAECAwQ="}}`,
		`{"event_type":"interaction.completed",` +
			`"interaction":{"status":"requires_action","steps":[{"type":"function_call",` +
			`"id":"a","name":"view","signature":"EgYKBAECAwQ="}]}}`,
	} {
		for _, frame := range convertInteractionsResponseToOpenAIResponses(
			t.Context(), "gemini-4-test", nil, nil, []byte(ev), &state,
		) {
			event := responseEventPayload(frame)
			if event.Get("type").Str == "response.completed" {
				completed = event.Get("response")
			}
		}
	}
	if completed.Get("output.#").Int() != 2 ||
		!bytes.Contains([]byte(completed.Raw), []byte(`"encrypted_content":"EgYKBAECAwQ="`)) ||
		!bytes.Contains([]byte(completed.Raw), []byte(`"call_id":"a"`)) {
		t.Fatal(completed.Raw)
	}
}

func TestInteractionsGoogleSnapshotOnly(t *testing.T) {
	var state any
	raw := []byte(`{"event_type":"interaction.completed","interaction":{"steps":[` +
		`{"type":"thought","summary":[{"text":"plan"}]},` +
		`{"type":"model_output","content":[{"text":"done"}]},` +
		`{"type":"function_call","id":"lookup","name":"fetch","arguments":{"v":1},"signature":"EgYKBAECAwQ="}]}}`)
	var output gjson.Result
	for _, event := range convertInteractionsResponseToOpenAIResponses(
		t.Context(), "gemini-4-test", nil, nil, raw, &state,
	) {
		if value := responseEventPayload(event).Get("response.output"); value.IsArray() {
			output = value
		}
	}
	if output.Get("0.summary.0.text").Str != "plan" || output.Get("1.content.0.text").Str != "done" ||
		output.Get("2.encrypted_content").Str != "EgYKBAECAwQ=" || output.Get("3.call_id").Str != "lookup" {
		t.Fatal(output.Raw)
	}
}
