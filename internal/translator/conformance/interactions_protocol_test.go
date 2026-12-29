package conformance_test

import (
	"bytes"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/common"
	sdk "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
)

func TestInteractionsGeminiInputPrecedence(t *testing.T) {
	const input = `{"input":[
        {"type":"user_input","text":"ignored"},
        {"parts":[{"text":"native"}],"content":"ignored"},
        {"type":"message","content":"content","text":"ignored"},
        {"type":"message","text":"fallback"}]}`
	for _, target := range []struct {
		format sdk.Format
		path   string
	}{{sdk.FormatGemini, "contents"}, {sdk.FormatAntigravity, "request.contents"}} {
		out := interactionRequest(t, sdk.FormatInteractions, target.format, "fixture", input)
		turns := out.Get(target.path)
		if turns.Get("#").Int() != 2 || turns.Get("0.parts.0.text").Str != "native" ||
			turns.Get("1.parts.0.text").Str != "content" || turns.Get("1.parts.1.text").Str != "fallback" {
			t.Errorf("%s: unexpected input turns: %s", target.format, out.Raw)
		}
	}
}

func TestInteractionsOpenAIImageSources(t *testing.T) {
	const parts = `[{"type":"input_image","image_url":"data:image/png;base64,YQ==","data":"ignored"},
        {"type":"input_image","image_url":"data:,raw","data":"Yg==","mime_type":"image/jpeg"},
        {"type":"input_image","url":"https://example.test/a.png"}]`
	for _, source := range []struct {
		format            sdk.Format
		field, data, mime string
	}{
		{sdk.FormatOpenAI, "messages", "Yg==", "image/jpeg"},
		{sdk.FormatOpenAIResponse, "input", "raw", "application/octet-stream"},
	} {
		input := `{"` + source.field + `":[{"role":"user","content":` + parts + `}]}`
		out := interactionRequest(t, source.format, sdk.FormatInteractions, "fixture", input)
		images := out.Get("input.0.content")
		if images.Get("0.data").Str != "YQ==" || images.Get("0.mime_type").Str != "image/png" ||
			images.Get("1.data").Str != source.data || images.Get("1.mime_type").Str != source.mime ||
			images.Get("2.image_url").Str != "https://example.test/a.png" {
			t.Errorf("%s: unexpected images: %s", source.format, out.Raw)
		}
	}
}

func TestInteractionsFunctionParameters(t *testing.T) {
	const valid = `{"type":"object","properties":{"v":{"$ref":"#/$defs/value"}},` +
		`"$defs":{"value":{"type":"integer","minimum":9007199254740993}}}`
	const broken = `{"type":"object","oneOf":[{"$ref":"#/$defs/missing"}],"$defs":{}}`
	in := `{"tools":[{"type":"function","name":"lookup","parameters":` + valid + `},
		{"type":"function","function_declarations":[
			{"name":"proto","parametersJsonSchema":null,"parameters":{"type":"OBJECT",
				"additionalProperties":false,"properties":{"s":{"type":"STRING","nullable":true}}}},
			{"name":"hybrid","parameters":{"type":"OBJECT","properties":{"x":{"type":"NUMBER","exclusiveMinimum":0}}}},
			{"name":"numeric","parameters":{"type":6,"properties":{"q":{"type":1,"minLength":"3"}},
				"oneOf":[{"$ref":"#missing"}]}}
		],"url_context":{}},
		{"type":"function","name":"broken","parameters_json_schema":` + broken + `}]}`
	out := interactionRequest(t, sdk.FormatInteractions, sdk.FormatGemini, "gemini-test", in)
	for path, want := range map[string]string{
		"tools.0.functionDeclarations.0.parametersJsonSchema": valid,
		"tools.0.functionDeclarations.0.parameters":           "",
		"tools.1.type": "", "tools.1.urlContext": "{}",
		"tools.1.functionDeclarations.0.parameters.type":                             `"OBJECT"`,
		"tools.1.functionDeclarations.0.parametersJsonSchema":                        "",
		"tools.1.functionDeclarations.1.parametersJsonSchema.properties.x.type":      `"number"`,
		"tools.1.functionDeclarations.2.parametersJsonSchema.properties.q.minLength": "3",
		"tools.1.functionDeclarations.2.parametersJsonSchema.oneOf":                  "",
		"tools.2.functionDeclarations.0.parametersJsonSchema":                        `{"type":"object"}`,
	} {
		if got := out.Get(path).Raw; got != want {
			t.Errorf("%s: got %q, want %q: %s", path, got, want, out.Raw)
		}
	}
	for _, tc := range []struct {
		format sdk.Format
		input  string
	}{
		{sdk.FormatClaude, `{"tools":[{"name":"f","input_schema":` + broken + `}]}`},
		{
			sdk.FormatGemini,
			`{"tools":[{"functionDeclarations":[{"name":"f","parameters_json_schema":` + broken + `}]}]}`,
		},
		{sdk.FormatOpenAI, `{"tools":[{"type":"function","function":{"name":"f","parameters":` + broken + `}}]}`},
		{sdk.FormatOpenAIResponse, `{"tools":[{"type":"function","name":"f","parameters":` + broken + `}]}`},
	} {
		got := interactionRequest(t, tc.format, sdk.FormatInteractions, "gemini-test", tc.input)
		if got.Get("tools.0.parameters").Raw != `{"type":"object"}` {
			t.Errorf("%s: %s", tc.format, got.Raw)
		}
	}
}

func TestInteractionsResponsesToolContentAndStops(t *testing.T) {
	for _, tc := range []struct{ fields, want string }{
		{`"stop":"\n","stop_sequences":["end"]`, `["\n"]`},
		{`"stop":["",false,null," ","\t"]`, `[" ","\t"]`},
		{`"stop":[""],"stop_sequences":"end"`, `["end"]`},
		{`"stop":42`, ""},
	} {
		input := `{"input":"text",` + tc.fields + `}`
		out := interactionRequest(t, sdk.FormatOpenAIResponse, sdk.FormatInteractions, "gemini-test", input)
		if out.Get("generation_config.stop_sequences").Raw != tc.want {
			t.Errorf("stops: %s", out.Raw)
		}
		anti := interactionRequest(t, sdk.FormatOpenAIResponse, sdk.FormatInteractions, "antigravity-test", input)
		if anti.Get("generation_config.stop_sequences").Exists() {
			t.Errorf("Antigravity stops: %s", anti.Raw)
		}
	}
	const parts = `[{"type":"input_text","text":"caption"},
		{"type":"input_image","image_url":"data:image/png;base64,YQ=="},
		{"type":"input_image","image_url":"https://example.test/p.png"},
		{"type":"input_file","file_url":"https://example.test/a.pdf"},
		{"type":"input_file","filename":"test.pdf","file_data":"data:application/pdf;base64,YQ=="},
		{"type":"input_audio","audio_url":"data:audio/pcm;base64,AAAA","format":{"sample_rate":24000}},
		{"type":"input_audio","input_audio":{"format":"mp4","data":"AAAA"}},
		{"type":"input_audio","file_id":"id1"},{"type":"input_image","image_url":"data:image/png;base64,"},
		{"type":"image","mime_type":"image/jpeg","data":"YQ=="},"note",{"n":9007199254740993}]`
	for _, kind := range []string{"function_call_output", "custom_tool_call_output"} {
		out := interactionRequest(
			t,
			sdk.FormatOpenAIResponse,
			sdk.FormatInteractions,
			"gemini-test",
			`{"input":[{"type":"`+kind+`","call_id":"fixture","output":`+parts+`}]}`,
		)
		result := out.Get("input.0.result")
		for path, want := range map[string]string{
			"#": "12", "0.text": "caption", "1.data": "YQ==", "1.mime_type": "image/png",
			"2.uri": "https://example.test/p.png",
			"3.uri": "https://example.test/a.pdf", "4.mime_type": "application/pdf",
			"5.mime_type": "audio/l16", "5.sample_rate": "24000", "5.channels": "1",
			"6.mime_type": "audio/m4a", "7.text": "[input_audio: file_id=id1]",
			"8.text": "[unconvertible input_image]", "9.type": "image", "10.text": "note",
			"11.text": `{"n":9007199254740993}`,
		} {
			if result.Get(path).String() != want {
				t.Fatalf("%s %s: %s", kind, path, out.Raw)
			}
		}
	}
	const ordinary = `[{"text":"business data","id":9007199254740993},2]`
	out := interactionRequest(
		t,
		sdk.FormatOpenAIResponse,
		sdk.FormatInteractions,
		"gemini-test",
		`{"input":[{"type":"function_call_output","call_id":"a","output":`+ordinary+`},`+
			`{"type":"message","role":"user","content":[`+
			`{"type":"input_audio","input_audio":{"format":"pcm16","data":"AAAA"}}]}]}`,
	)
	if out.Get("input.0.result").Raw != ordinary || out.Get("input.1.content.0.mime_type").Str != "audio/l16" ||
		out.Get("input.1.content.0.channels").Int() != 1 {
		t.Fatal(out.Raw)
	}
}

func TestInteractionsUsageIncludesThoughtOnce(t *testing.T) {
	for _, tc := range []struct {
		usage string
		want  int64
	}{
		{`{"total_input_tokens":10,"total_output_tokens":3,"total_thought_tokens":2,"total_tokens":15}`, 5},
		{`{"total_input_tokens":10,"total_output_tokens":3,"total_thought_tokens":2}`, 5},
		{
			`{"total_input_tokens":10,"total_output_tokens":5,"total_tool_use_tokens":4,` +
				`"total_thought_tokens":2,"total_tokens":19}`, 5,
		},
		{`{"input_tokens":10,"output_tokens":5,"reasoning_tokens":2}`, 5},
		{`{"total_thought_tokens":2}`, 2},
	} {
		body := []byte(
			`{"event_type":"interaction.completed","interaction":{"status":"completed","id":"i",` +
				`"steps":[{"type":"model_output","content":[{"type":"text","text":"abc"}]}],"usage":` +
				tc.usage + `}}`,
		)
		for _, format := range []sdk.Format{sdk.FormatOpenAI, sdk.FormatOpenAIResponse, sdk.FormatClaude} {
			path := "usage.output_tokens"
			if format == sdk.FormatOpenAI {
				path = "usage.completion_tokens"
			}
			var state any
			raw := sdk.TranslateNonStream(
				t.Context(),
				sdk.FormatInteractions,
				format,
				"gemini-test",
				nil,
				nil,
				body,
				&state,
			)
			if gjson.GetBytes(raw, path).Int() != tc.want {
				t.Errorf("%s nonstream %s: %s", format, tc.usage, raw)
			}
			state = nil
			frames := sdk.TranslateStream(
				t.Context(),
				sdk.FormatInteractions,
				format,
				"gemini-test",
				nil,
				nil,
				body,
				&state,
			)
			if format == sdk.FormatOpenAIResponse {
				path = "response." + path
			}
			found := false
			for _, frame := range frames {
				payload := common.SSEFramePayload(frame)
				if gjson.GetBytes(payload, path).Int() == tc.want {
					found = true
				}
			}
			if !found {
				t.Errorf("%s stream %s: %q", format, tc.usage, frames)
			}
		}
	}
}

func TestInteractionsClaudeTerminalEvents(t *testing.T) {
	for _, tc := range []struct{ body, reason, kind string }{
		{
			`{"event_type":"interaction.completed","interaction":` +
				`{"finish_reason":"SAFETY","status":"incomplete"}}`, "refusal", "",
		},
		{`{"event_type":"finish","finish_reason":"content_filter"}`, "refusal", ""},
		{`{"event_type":"interaction.completed","finish_reason":"max_output_tokens"}`, "max_tokens", ""},
		{`{"event_type":"interaction.completed","status":"completed"}`, "end_turn", ""},
		{`{"event_type":"error","error":{"code":8,"message":"quota"}}`, "", "rate_limit_error"},
		{
			`{"event_type":"interaction.completed","interaction":{"status":"failed",` +
				`"errors":[{"code":"unavailable","message":"busy"}]}}`, "", "overloaded_error",
		},
		{`{"event_type":"finish","status":"cancelled"}`, "", "api_error"},
		{`{"event_type":"interaction.failed","error":{"code":"invalid_request"}}`, "", "invalid_request_error"},
		{`{"event_type":"response.failed","response":{"error":{"code":408}}}`, "", "timeout_error"},
		{`{"event_type":"error","error":{"code":429,"type":"billing_error"}}`, "", "billing_error"},
	} {
		var state any
		translate := func(raw string) [][]byte {
			return sdk.TranslateStream(
				t.Context(),
				sdk.FormatInteractions,
				sdk.FormatClaude,
				"gemini-test",
				nil,
				nil,
				[]byte(raw),
				&state,
			)
		}
		prefix := translate(`{"event_type":"step.delta","delta":{"type":"text","text":"partial"}}`)
		if !bytes.Contains(bytes.Join(prefix, nil), []byte("partial")) {
			t.Fatal("missing partial text")
		}
		frames := translate(tc.body)
		raw := bytes.Join(frames, nil)
		flat := sdk.TranslateNonStream(
			t.Context(),
			sdk.FormatInteractions,
			sdk.FormatClaude,
			"gemini-test",
			nil,
			nil,
			[]byte(tc.body),
			nil,
		)
		if tc.kind != "" {
			if bytes.Count(raw, []byte("event: error")) != 1 || !bytes.Contains(raw, []byte(tc.kind)) ||
				bytes.Contains(raw, []byte("message_stop")) ||
				bytes.Contains(raw, []byte("message_delta")) ||
				gjson.GetBytes(flat, "error.type").Str != tc.kind {
				t.Errorf("error %s: %s / %s", tc.body, raw, flat)
			}
		} else if bytes.Count(raw, []byte("event: message_stop")) != 1 ||
			bytes.Count(raw, []byte("event: message_delta")) != 1 || !bytes.Contains(raw, []byte(tc.reason)) ||
			gjson.GetBytes(flat, "stop_reason").Str != tc.reason {
			t.Errorf("completion %s: %s / %s", tc.body, raw, flat)
		}
		for _, trailing := range []string{tc.body, `{"event_type":"done"}`, `data: [DONE]`} {
			if more := translate(trailing); len(more) > 0 {
				t.Errorf("late terminal %q", more)
			}
		}
	}
}
