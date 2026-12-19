package chat_completions

import (
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

func TestGeminiInteractionsChatLateSignatureAndInlineArgs(t *testing.T) {
	var state any
	var args, signature strings.Builder
	for _, event := range []string{
		`{"event_type":"step.delta","delta":{"type":"thought_signature","signature":"EgYKBAECAwQ="}}`,
		`{"event_type":"step.start","step":{"type":"function_call","id":"a","name":"read","arguments":{"v":1}}}`,
		`{"event_type":"step.delta","delta":{"type":"thought_signature","signature":"EgYKBAEFBgc="}}`,
		`{"event_type":"step.stop","step":{"type":"function_call","id":"a","signature":"EgYKBAEFBgc="}}`,
		`{"event_type":"interaction.completed","interaction":{"status":"requires_action"}}`,
	} {
		for _, chunk := range convertInteractionsResponseToOpenAI(
			t.Context(), "gemini-4-test", nil, nil, []byte(event), &state,
		) {
			call := gjson.GetBytes(chunk, "choices.0.delta.tool_calls.0")
			args.WriteString(call.Get("function.arguments").Str)
			signature.WriteString(call.Get("extra_content.google.thought_signature").Str)
		}
	}
	if args.String() != `{"v":1}` || signature.String() != "EgYKBAEFBgc=" {
		t.Fatalf("args %s signature %s", args.String(), signature.String())
	}
	request := []byte(
		`{"messages":[{"role":"assistant","tool_calls":[{"id":"a","type":"function",` +
			`"function":{"name":"read","arguments":"{}"},` +
			`"extra_content":{"google":{"thought_signature":"EgYKBAEFBgc="}}}]}]}`,
	)
	out, err := convertOpenAIRequestToInteractionsChecked("gemini-4-test", request, false)
	if err != nil || gjson.GetBytes(out, "input.0.signature").Str != signature.String() ||
		gjson.GetBytes(out, "input.1.id").Str != "a" {
		t.Fatalf("%s %v", out, err)
	}
}

func TestGeminiInteractionsChatCompletedArguments(t *testing.T) {
	var state any
	var args, signatures [3]string
	for _, event := range []string{
		`{"event_type":"step.start","step":{"type":"function_call","id":"a","name":"first","arguments":{}}}`,
		`{"event_type":"step.stop","step":{"id":"a"}}`,
		`{"event_type":"step.start","step":{"type":"function_call","id":"b","name":"second"}}`,
		`{"event_type":"step.stop","step":{"id":"a","signature":"EgYKBAEFBgc="}}`,
		`{"event_type":"interaction.completed","interaction":{"steps":[` +
			`{"type":"function_call","id":"b","name":"second","arguments":{"n":1}},` +
			`{"type":"function_call","id":"c","name":"third","signature":"EgYKBAECAwQ="}]}}`,
	} {
		for _, chunk := range convertInteractionsResponseToOpenAI(
			t.Context(), "gemini-4-test", nil, nil, []byte(event), &state,
		) {
			call := gjson.GetBytes(chunk, "choices.0.delta.tool_calls.0")
			index := call.Get("index").Int()
			args[index] += call.Get("function.arguments").Str
			signatures[index] += call.Get("extra_content.google.thought_signature").Str
		}
	}
	if args != [3]string{"{}", `{"n":1}`, "{}"} || signatures != [3]string{"", "", "EgYKBAECAwQ="} {
		t.Fatalf("args=%v signatures=%v", args, signatures)
	}
}
