package interactions_test

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/signature"
	_ "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/antigravity/interactions"
	_ "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/gemini/interactions"
	_ "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/interactions/claude"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
)

const registeredInteractionsFixtureSignature = "EgYKBAECAwQ=" // Synthetic Gemini protobuf fixture.

func TestRegisteredInteractionsMultipartUser(t *testing.T) {
	const parts = `[{"type":"image","mime_type":"image/png","data":"aGVsbG8="},` +
		(`{"type":"text","text":"describe"},{"type":"document","mime_type":"application/pdf","uri":"gs://fixture/` +
			`a.pdf"}]`)
	for _, tc := range []struct {
		format translator.Format
		path   string
	}{
		{translator.FormatGemini, "contents"},
		{translator.FormatAntigravity, "request.contents"},
	} {
		t.Run(
			string(tc.format), func(t *testing.T) {
				translate := func(input string) gjson.Result {
					t.Helper()
					out, err := translator.TranslateRequestChecked(
						t.Context(), translator.FormatInteractions, tc.format, "gemini-fixture",
						[]byte(`{"input":`+input+`}`), false,
					)
					if err != nil {
						t.Fatal(err)
					}
					return gjson.GetBytes(out, tc.path)
				}
				bare := translate(parts)
				enveloped := translate(`[{"type":"user_input","content":` + parts + `}]`)
				if bare.Raw != enveloped.Raw || bare.Get("#").Int() != 1 || bare.Get("0.role").String() != "user" ||
					bare.Get("0.parts.#").Int() != 3 || bare.Get("0.parts.0.inlineData.data").String() != "aGVsbG8=" ||
					bare.Get("0.parts.0.inlineData.mimeType").String() != "image/png" ||
					bare.Get("0.parts.1.text").String() != "describe" ||
					bare.Get("0.parts.2.fileData.fileUri").String() != "gs://fixture/a.pdf" ||
					bare.Get("0.parts.2.fileData.mimeType").String() != "application/pdf" {
					t.Fatalf(
						"bare/enveloped user content lost or rearranged: bare=%s enveloped=%s", bare.Raw, enveloped.Raw,
					)
				}
			},
		)
	}
}

func TestRegisteredInteractionsToolResultBoundary(t *testing.T) {
	const input = `{"input":[{"type":"user_input","content":[{"type":"text","text":"first"}]},` +
		`{"role":"user","parts":[{"text":"second"}]},` +
		`{"type":"thought","signature":"` + registeredInteractionsFixtureSignature + `"},` +
		`{"type":"function_call","name":"lookup","call_id":"a","id":"step-a","arguments":{},"signature":"` +
		registeredInteractionsFixtureSignature + `"},` +
		`{"type":"function_call","name":"lookup","call_id":"b","arguments":{}},` +
		`{"type":"function_result","name":"lookup","call_id":"a","result":{"value":1}},` +
		`{"type":"function_result","name":"lookup","call_id":"b","result":{"value":2}},` +
		`{"type":"text","text":"after tools"},{"type":"image","mime_type":"image/png","data":"eA=="},` +
		`{"type":"model_output","content":"answer"}]}`
	for _, tc := range []struct {
		format translator.Format
		path   string
	}{
		{translator.FormatGemini, "contents"},
		{translator.FormatAntigravity, "request.contents"},
	} {
		t.Run(
			string(tc.format), func(t *testing.T) {
				out, err := translator.TranslateRequestChecked(
					t.Context(), translator.FormatInteractions, tc.format, "gemini-fixture", []byte(input), false,
				)
				if err != nil {
					t.Fatal(err)
				}
				if err := signature.ValidateGeminiFunctionCallPairing(out); err != nil {
					t.Fatalf("tool pairing failed: %v; body=%s", err, out)
				}
				contents := gjson.GetBytes(out, tc.path)
				for path, want := range map[string]string{
					"#": "6", "0.parts.0.text": "first", "1.parts.0.text": "second", "2.role": "model",
					"2.parts.#": "2", "2.parts.0.functionCall.id": "a", "2.parts.1.functionCall.id": "b",
					"2.parts.0.thoughtSignature": registeredInteractionsFixtureSignature,
					"3.parts.#":                  "2", "3.parts.0.functionResponse.id": "a",
					"3.parts.1.functionResponse.id":             "b",
					"3.parts.0.functionResponse.response.value": "1", "3.parts.1.functionResponse.response.value": "2",
					"4.parts.#": "2", "4.parts.0.text": "after tools", "4.parts.1.inlineData.data": "eA==",
					"5.parts.0.text": "answer",
				} {
					if got := contents.Get(path).String(); got != want {
						t.Errorf("%s = %q, want %q; contents=%s", path, got, want, contents.Raw)
					}
				}
				if contents.Get("2.parts.1.thoughtSignature").Exists() {
					t.Fatalf("explicit tool signature moved to the next call: %s", contents.Raw)
				}

				const native = (`{"input":[{"role":"model","parts":[{"functionCall":{` +
					`"name":"lookup","id":"media","args":{}}}]},`) +
					(`{"role":"user","parts":[{"functionResponse":{"id":"media","name":"lookup","response":{` +
						`"ok":true},`) +
					`"parts":[{"inlineData":{"mimeType":"image/png","data":"bWVkaWE="}}]}}]},` +
					`{"type":"text","text":"describe the tool result"}]}`
				out, err = translator.TranslateRequestChecked(
					t.Context(), translator.FormatInteractions, tc.format, "gemini-fixture", []byte(native), false,
				)
				if err != nil {
					t.Fatal(err)
				}
				if err := signature.ValidateGeminiFunctionCallPairing(out); err != nil {
					t.Fatalf("native tool media pairing failed: %v", err)
				}
				contents = gjson.GetBytes(out, tc.path)
				if contents.Get("#").Int() != 3 || contents.Get("1.parts.#").Int() != 1 ||
					contents.Get("1.parts.0.functionResponse.id").String() != "media" ||
					contents.Get("1.parts.0.functionResponse.parts.0.inlineData.mimeType").String() != "image/png" ||
					contents.Get("1.parts.0.functionResponse.parts.0.inlineData.data").String() != "bWVkaWE=" ||
					contents.Get("2.parts.0.text").String() != "describe the tool result" {
					t.Fatalf("native tool media moved out of its own result: %s", contents.Raw)
				}
			},
		)
	}
}

func TestRegisteredInteractionsBareInputRefusal(t *testing.T) {
	for _, format := range []translator.Format{translator.FormatGemini, translator.FormatAntigravity} {
		const unsupported = `{"type":"document","uri":"gs://fixture/no-mime.pdf"}`
		for _, tc := range [][2]string{
			{unsupported, `{"type":"text","role":"system","text":"instruction"}`},
			{unsupported, `{"type":"text","role":"developer","text":"instruction"}`},
			{unsupported, `{"type":"function_result","call_id":"a","name":"lookup","result":{"ok":true}}`},
			{`{"type":"user_input","content":[` + unsupported + `]}`, `{"type":"text","text":"distinct turn"}`},
		} {
			for _, input := range []string{tc[0] + "," + tc[1], tc[1] + "," + tc[0]} {
				request := []byte(`{"input":[` + input + `]}`)
				body, err := translator.TranslateRequestChecked(
					t.Context(), translator.FormatInteractions, format, "gemini-fixture", request, false,
				)
				if body != nil || err == nil || !strings.Contains(err.Error(), "unsupported content part: document") {
					t.Errorf("%s accepted an emptied user turn: input=%s, body=%s, err=%v", format, input, body, err)
				}
			}
		}
	}
}

func TestRegisteredGeminiInteractionsNativeToolDeclarations(t *testing.T) {
	body := []byte(
		(`{"systemInstruction":{"parts":[{"text":"be brief"}]},"contents":[{"role":"user","parts":[{` +
			`"text":"lookup"}]}],`) +
			(`"generationConfig":{"maxOutputTokens":32,"responseMimeType":"application/json","thinkingConfig":{` +
				`"thinkingLevel":"HIGH","includeThoughts":false}},`) +
			`"tools":[{"urlContext":{},"codeExecution":{"sandbox":true},"googleSearch":{"mode":"search"}},` +
			(`{"functionDeclarations":[{"name":"lookup","parameters":{"type":6,"properties":{"n":{"type":3,` +
				`"minimum":9007199254740993}}}}]}]}`),
	)
	out, err := translator.TranslateRequestChecked(
		t.Context(), translator.FormatGemini, translator.FormatInteractions, "gemini-fixture", body, true,
	)
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{
		"system_instruction": `"be brief"`, "stream": "true", "input.0.type": `"user_input"`,
		"input.0.content.0.text":              `"lookup"`,
		"generation_config.max_output_tokens": "32", "generation_config.response_mime_type": `"application/json"`,
		"generation_config.thinking_level": `"high"`, "generation_config.thinking_summaries": `"none"`,
		"tools.#": "4", "tools.0.type": `"url_context"`, "tools.1.type": `"code_execution"`,
		"tools.1.code_execution.sandbox": "true", "tools.2.type": `"google_search"`,
		"tools.2.google_search.mode": `"search"`,
		"tools.3.type":               `"function"`, "tools.3.name": `"lookup"`, "tools.3.parameters.type": `"object"`,
		"tools.3.parameters.properties.n.type":    `"integer"`,
		"tools.3.parameters.properties.n.minimum": "9007199254740993",
	} {
		if got := gjson.GetBytes(out, path).Raw; got != want {
			t.Errorf("%s = %s, want %s; body=%s", path, got, want, out)
		}
	}
}

func TestRegisteredInteractionsGeminiArgumentStream(t *testing.T) {
	var state any
	send := func(event string) [][]byte {
		return translator.TranslateStream(
			t.Context(), translator.FormatInteractions, translator.FormatGemini, "gemini-fixture",
			nil, nil, []byte("data: "+event), &state,
		)
	}
	start := func(index int, fields string) string {
		return fmt.Sprintf(`{"event_type":"step.start","index":%d,"step":{"type":"function_call",%s}}`, index, fields)
	}
	delta := func(index int, field string, fragment string) string {
		return fmt.Sprintf(
			`{"event_type":"step.delta","index":%d,"delta":{"type":"arguments_delta",%q:%q}}`, index, field, fragment,
		)
	}
	stop := func(index int) string { return fmt.Sprintf(`{"event_type":"step.stop","index":%d}`, index) }
	const sig = registeredInteractionsFixtureSignature
	for _, event := range []string{
		start(7, `"id":"item-a","call_id":"a","name":"one","args":{ "n":9007199254740993 },"signature":"`+sig+`"`),
		start(2, `"call_id":"b","arguments":{ }`),
		delta(2, "arguments", `{"place":"New `),
		start(5, `"call_id":"c","name":"three","signature":"`+sig+`"`),
		delta(2, "args", ` York"}`),
		start(2, `"call_id":"b","name":"two","arguments":{}`),
		start(4, `"call_id":"broken","name":"broken","args":{}`),
		delta(4, "arguments", `{"truncated":`),
		start(6, `"call_id":"extra","name":"extra","args":{}`),
		delta(6, "arguments", `{"n":1}{"n":2}`),
		start(8, `"call_id":"snapshot","name":"snapshot","args":{"inline":true}`),
		delta(8, "arguments", `{"final":true}`),
	} {
		if chunks := send(event); len(chunks) != 0 {
			t.Fatalf("call emitted before stop: %s -> %q", event, chunks)
		}
	}
	for _, tc := range []struct {
		index                int
		id, name, args, sign string
	}{
		{2, "b", "two", `{"place":"New  York"}`, ""},
		{7, "a", "one", `{ "n":9007199254740993 }`, sig},
		{5, "c", "three", `{}`, sig},
		{8, "snapshot", "snapshot", `{"final":true}`, ""},
	} {
		chunks := send(stop(tc.index))
		if len(chunks) != 1 || !gjson.ValidBytes(chunks[0]) {
			t.Fatalf("step %d emitted %q, want one valid function call", tc.index, chunks)
		}
		part := gjson.GetBytes(chunks[0], "candidates.0.content.parts.0")
		if part.Get("functionCall.id").String() != tc.id || part.Get("functionCall.name").String() != tc.name ||
			part.Get("functionCall.args").Raw != tc.args || part.Get("thoughtSignature").String() != tc.sign {
			t.Errorf("step %d function call changed: %s", tc.index, part.Raw)
		}
	}
	for _, event := range []string{
		stop(4), stop(6), stop(2), delta(2, "arguments", `{}`),
		start(2, `"call_id":"b","name":"two","arguments":{}`), stop(2),
	} {
		if chunks := send(event); len(chunks) != 0 {
			t.Errorf("invalid or repeated step emitted a call: %s -> %q", event, chunks)
		}
	}
	const terminal = (`{"event_type":"interaction.completed","interaction":{"status":"requires_action","usage":{` +
		`"total_output_tokens":3}}}`)
	if chunks := send(terminal); len(chunks) != 1 || gjson.GetBytes(
		chunks[0], "candidates.0.finishReason",
	).String() != "STOP" ||
		gjson.GetBytes(chunks[0], "usageMetadata.candidatesTokenCount").Int() != 3 {
		t.Fatalf("terminal = %q", chunks)
	}
	if chunks := send(terminal); len(chunks) != 0 {
		t.Fatalf("repeated terminal = %q", chunks)
	}
}

func TestRegisteredInteractionsGeminiArgumentBudget(t *testing.T) {
	var state any
	send := func(event []byte) [][]byte {
		return translator.TranslateStream(
			t.Context(), translator.FormatInteractions, translator.FormatGemini, "gemini-fixture",
			nil, nil, event, &state,
		)
	}
	for index := range 2 {
		send(
			fmt.Appendf(
				nil,
				`{"event_type":"step.start","index":%d,"step":{"type":"function_call","id":"call-%d","name":"lookup"}}`,
				index, index,
			),
		)
		send(
			fmt.Appendf(
				nil,
				`{"event_type":"step.delta","index":%d,"delta":{"type":"arguments_delta","arguments":"{\"q\":\""}}`,
				index,
			),
		)
	}
	padding := strings.Repeat("x", 1<<20)
	for index, count := range []int{26, 25} {
		event := fmt.Appendf(
			nil, `{"event_type":"step.delta","index":%d,"delta":{"type":"arguments_delta","arguments":%q}}`, index,
			padding,
		)
		for range count {
			if chunks := send(event); len(chunks) != 0 {
				t.Fatalf("incomplete call %d emitted before stop", index)
			}
		}
	}
	send([]byte(`{"event_type":"step.delta","index":1,"delta":{"type":"arguments_delta","arguments":"{}"}}`))
	if chunks := send([]byte(`{"event_type":"step.stop","index":1}`)); len(chunks) != 0 {
		t.Fatal("call beyond the shared budget was emitted or restarted")
	}
	padFirst := fmt.Appendf(
		nil, `{"event_type":"step.delta","index":0,"delta":{"type":"arguments_delta","arguments":%q}}`, padding,
	)
	send(padFirst)
	send(padFirst)
	send([]byte(`{"event_type":"step.delta","index":0,"delta":{"type":"arguments_delta","arguments":"\"}"}}`))
	chunks := send([]byte(`{"event_type":"step.stop","index":0}`))
	if len(chunks) != 1 || len(
		gjson.GetBytes(
			chunks[0], "candidates.0.content.parts.0.functionCall.args.q",
		).String(),
	) != 28<<20 {
		t.Fatal("an over-budget call retained its allocation and blocked a valid sibling step")
	}
}

func TestRegisteredInteractionsClaudeArgumentStream(t *testing.T) {
	var state any
	const sig = registeredInteractionsFixtureSignature
	events := []string{
		(`{"event_type":"step.start","index":7,"step":{"type":"function_call","call_id":"inline","id":"item",` +
			`"name":"one","args":"{ \"n\":9007199254740993 }"}}`),
		(`{"event_type":"step.start","index":9,"step":{"type":"function_call","id":"parts","name":"two",` +
			`"arguments":{ }}}`),
		(`{"event_type":"step.delta","index":7,"delta":{"type":"arguments_delta","arguments":"{` +
			`\"n\":9007199254740993}"}}`),
		`{"event_type":"step.delta","index":9,"delta":{"type":"arguments_delta","arguments":"{\"place\":\"New "}}`,
		`{"event_type":"step.stop","index":7}`,
		`{"event_type":"step.stop","index":7}`,
		`{"event_type":"step.delta","index":9,"delta":{"type":"arguments_delta","args":" York\"}"}}`,
		`{"event_type":"step.stop","index":9}`,
		`{"event_type":"step.delta","index":9,"delta":{"type":"arguments_delta","arguments":"{}"}}`,
		(`{"event_type":"step.start","index":13,"step":{"type":"function_call","id":"signed",` +
			`"name":"three","signature":"`) + sig + `"}}`,
		(`{"event_type":"step.start","index":13,"step":{"type":"function_call","id":"signed",` +
			`"name":"three","signature":"`) + sig + `"}}`,
		`{"event_type":"step.stop","index":13}`,
		(`{"event_type":"interaction.completed","interaction":{"status":"requires_action","usage":{` +
			`"total_output_tokens":3}}}`),
		`{"event_type":"step.start","index":15,"step":{"type":"function_call","id":"post-terminal","name":"ignored"}}`,
		`[DONE]`, `[DONE]`,
	}
	var frames []gjson.Result
	for _, event := range events {
		for _, chunk := range translator.TranslateStream(
			t.Context(), translator.FormatInteractions, translator.FormatClaude,
			"gemini-fixture", nil, nil, []byte("data: "+event), &state,
		) {
			for line := range bytes.SplitSeq(chunk, []byte{'\n'}) {
				if raw, ok := bytes.CutPrefix(line, []byte("data: ")); ok {
					frames = append(frames, gjson.ParseBytes(raw))
				}
			}
		}
	}
	type tool struct {
		id, name, signature, args string
		starts, stops             int
	}
	got := make([]tool, 3)
	var messageStarts, messageDeltas, messageStops int
	for _, frame := range frames {
		switch frame.Get("type").String() {
		case "message_start":
			messageStarts++
		case "message_delta":
			messageDeltas++
			if frame.Get("delta.stop_reason").String() != "tool_use" || frame.Get("usage.output_tokens").Int() != 3 {
				t.Errorf("terminal metadata changed: %s", frame.Raw)
			}
		case "message_stop":
			messageStops++
		case "content_block_start", "content_block_delta", "content_block_stop":
			index := int(frame.Get("index").Int())
			if index < 0 || index >= len(got) {
				t.Fatalf("unexpected Claude tool index: %s", frame.Raw)
			}
			entry := &got[index]
			switch frame.Get("type").String() {
			case "content_block_start":
				entry.starts++
				if frame.Get("content_block.type").String() != "tool_use" ||
					frame.Get("content_block.input").Raw != `{}` {
					t.Errorf("tool start changed: %s", frame.Raw)
				}
				entry.id = frame.Get("content_block.id").String()
				entry.name = frame.Get("content_block.name").String()
				entry.signature = frame.Get("content_block.signature").String()
			case "content_block_delta":
				if entry.starts != 1 || entry.stops != 0 || frame.Get("delta.type").String() != "input_json_delta" {
					t.Errorf("parameter delta outside its tool block: %s", frame.Raw)
				}
				entry.args += frame.Get("delta.partial_json").String()
			case "content_block_stop":
				entry.stops++
			}
		default:
			t.Errorf("unexpected Claude event: %s", frame.Raw)
		}
	}
	for index, want := range []tool{
		{"inline", "one", "", `{ "n":9007199254740993 }`, 1, 1},
		{"parts", "two", "", `{"place":"New  York"}`, 1, 1},
		{"signed", "three", sig, "", 1, 1},
	} {
		if got[index] != want {
			t.Errorf("block %d = %+v, want %+v", index, got[index], want)
		}
	}
	if messageStarts != 1 || messageDeltas != 1 || messageStops != 1 {
		t.Fatalf("message lifecycle = %d starts/%d deltas/%d stops", messageStarts, messageDeltas, messageStops)
	}
}

func TestRegisteredInteractionsArgumentTerminal(t *testing.T) {
	const snapshot = `{"status":"requires_action","steps":[{"type":"function_call","id":"item","call_id":"call",` +
		`"name":"lookup","args":"{ \"n\":9007199254740993 }","signature":"` +
		registeredInteractionsFixtureSignature + `"}]}`
	for _, tc := range []struct {
		format                    translator.Format
		args, id, signature, fail string
	}{
		{
			translator.FormatGemini, "candidates.0.content.parts.0.functionCall.args",
			"candidates.0.content.parts.0.functionCall.id", "candidates.0.content.parts.0.thoughtSignature",
			"\"status\":\"UNAVAILABLE\"",
		},
		{translator.FormatClaude, "content.0.input", "content.0.id", "content.0.signature", "event: error"},
	} {
		t.Run(
			string(tc.format), func(t *testing.T) {
				out := translator.TranslateNonStream(
					t.Context(), translator.FormatInteractions, tc.format, "gemini-fixture", nil, nil, []byte(snapshot),
					nil,
				)
				if gjson.GetBytes(out, tc.args).Raw != `{ "n":9007199254740993 }` || gjson.GetBytes(
					out, tc.id,
				).String() != "call" ||
					gjson.GetBytes(out, tc.signature).String() != registeredInteractionsFixtureSignature {
					t.Fatalf("snapshot handed off incorrect arguments or identity: %s", out)
				}
				var state any
				send := func(event string) [][]byte {
					return translator.TranslateStream(
						t.Context(), translator.FormatInteractions, tc.format, "gemini-fixture", nil, nil,
						[]byte(event), &state,
					)
				}
				send(
					(`{"event_type":"step.start","index":0,"step":{"type":"function_call","call_id":"pending",` +
						`"name":"lookup"}}`),
				)
				frames := bytes.Join(
					send(
						(`{"event_type":"interaction.failed","error":{"code":"unavailable","message":"synthetic ` +
							`failure"}}`),
					),
					nil,
				)
				if !bytes.Contains(frames, []byte(tc.fail)) || !bytes.Contains(frames, []byte("synthetic failure")) {
					t.Fatalf("failure terminal changed: %q", frames)
				}
				if tc.format == translator.FormatClaude && bytes.Count(
					frames, []byte("event: content_block_stop"),
				) != 1 {
					t.Fatalf("failed Claude stream did not close its tool once: %q", frames)
				}
				for _, event := range []string{
					`{"event_type":"step.stop","index":0}`, `{"event_type":"interaction.completed"}`, `[DONE]`,
				} {
					if chunks := send(event); len(chunks) != 0 {
						t.Fatalf("unexpected frames after failure: %q", chunks)
					}
				}
			},
		)
	}
}
