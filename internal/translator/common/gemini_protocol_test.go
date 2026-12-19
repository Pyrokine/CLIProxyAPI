package common

import (
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

func TestGeminiSendableObjectsAndToolMedia(t *testing.T) {
	for _, raw := range []string{
		`null`, `[]`, `{}`, `{"thought":true}`, `{"text":0}`, `{"functionCall":false}`, `{"inline_data":null}`,
	} {
		if GeminiPartIsSendable([]byte(raw)) {
			t.Errorf("accepted %s", raw)
		}
	}
	for _, raw := range []string{
		`{"text":"x"}`, `{"executable_code":{}}`, `{"codeExecutionResult":{}}`, `{"function_response":{}}`,
	} {
		if !GeminiPartIsSendable([]byte(raw)) {
			t.Errorf("lost %s", raw)
		}
	}
	input := gjson.Parse(
		`{"call_id":"a","name":"view","result":[{"type":"image","mime_type":"image/png","data":"YQ=="},` +
			`{"type":"file","file":{"filename":"a.pdf","file_data":"Yg=="}},` +
			`{"type":"image","mime_type":"image/webp","data":"Yw==","record":9007199254740993}]}`,
	)
	call := gjson.GetBytes(GeminiContentFromInteractionsResult(input), "parts.0.functionResponse")
	if call.Get("parts.#").Int() != 2 || call.Get("parts.0.inlineData.data").Str != "YQ==" ||
		call.Get(
			"parts.1.inlineData.mimeType",
		).Str != "application/pdf" ||
		call.Get("response.record").Raw != "9007199254740993" ||
		call.Get("id").Str != "a" {
		t.Fatal(call.Raw)
	}
	for _, raw := range []string{
		`{"type":"image_url","image_url":{"url":"https://fixture.invalid/remote"}}`,
		`{"type":"image","mime_type":"image/png","data":"invalid!"}`,
		`{"inlineData":{"mimeType":"image/png","data":true}}`,
	} {
		if media := InlineGeminiToolMedia(gjson.Parse(raw)); len(media) > 0 {
			t.Errorf("invalid media promoted: %s", media)
		}
	}
}

func TestVertexPartialArgumentsArrayAppend(t *testing.T) {
	var state VertexToolArguments
	var output strings.Builder
	for _, raw := range []string{
		`{"functionCall":{"name":"f","id":"a","partialArgs":[{"jsonPath":"$.k[]",` +
			`"stringValue":"x","willContinue":true}],"willContinue":true}}`,
		`{"function_call":{"id":"a","partial_args":[{"json_path":"$.k[]",` +
			`"string_value":"y"},{"jsonPath":"$.k[]","numberValue":42},{"jsonPath":"$.k[]"}]}}`,
	} {
		state.NextFrame()
		_, _, delta, handled, err := state.Push(0, gjson.Parse(raw))
		if err != nil || !handled {
			t.Fatalf("%v: %s", err, raw)
		}
		output.WriteString(delta)
	}
	if err := state.CheckEnd(); err != nil || output.String() != `{"k":["xy",42]}` {
		t.Fatalf("%v: %s", err, output.String())
	}
	for _, path := range []string{"$[]", "$.k[].nested", "$.k[][]"} {
		if _, err := parseVertexFragment(gjson.Parse(`{"jsonPath":"` + path + `","numberValue":1}`)); err == nil {
			t.Errorf("accepted %s", path)
		}
	}
}

func TestGeminiInteractionSignatureShape(t *testing.T) {
	for _, raw := range []string{"CgQBBQYH", "google#EgYKBAECAwQ=", "not-base64", "skip_thought_signature_validator"} {
		if GoogleInteractionSignature("gemini-test", gjson.Parse(`{"signature":"`+raw+`"}`)) != "" {
			t.Fatalf("unexpected carrier %s", raw)
		}
	}
	part := gjson.Parse(`{"extraContent":{"google":{"thoughtSignature":"EgYKBAECAwQ="}}}`)
	if GoogleInteractionSignature("gemini-test", part) != "EgYKBAECAwQ=" ||
		GoogleInteractionSignature("devin-gemini", part) != "" {
		t.Fatal("provider boundary changed")
	}
}

func TestGeminiFunctionResultAttachmentValidation(t *testing.T) {
	for _, raw := range []string{
		`{"type":"image","data":"YQ=="}`,
		`{"type":"document","mime_type":"application/octet-stream","data":"YQ=="}`,
		`{"type":"image_url","image_url":{"url":"data:;base64,YQ=="}}`,
	} {
		input := gjson.Parse(`[{"type":"function_result","result":[` + raw + `]}]`)
		if _, err := PrepareGeminiInteractionsInput(input, nil); err == nil {
			t.Fatal(raw)
		}
	}
	for _, raw := range []string{
		`{"type":"image","uri":"https://fixture.invalid/image"}`,
		`{"type":"document","data":{"title":"test"}}`,
		`{"type":"image","data":"YQ==","id":9007199254740993}`,
		`{"inlineData":{"mimeType":"image/png","data":"YQ==","id":9007199254740993}}`,
	} {
		input := gjson.Parse(`[{"type":"function_result","result":` + raw + `}]`)
		if _, err := PrepareGeminiInteractionsInput(input, nil); err != nil {
			t.Fatal(err)
		}
		part := GeminiContentFromInteractionsResult(input.Get("0"))
		if gjson.GetBytes(part, "parts.0.functionResponse.response").Raw != raw {
			t.Fatal(string(part))
		}
	}
}
