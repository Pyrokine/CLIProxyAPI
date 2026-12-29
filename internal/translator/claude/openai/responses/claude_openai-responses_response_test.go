package responses

import (
	"bytes"
	"context"
	"strings"
	"testing"

	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
)

func parseClaudeResponsesSSEEvent(t *testing.T, chunk []byte) (string, gjson.Result) {
	t.Helper()

	var event string
	var data string
	for line := range strings.SplitSeq(string(chunk), "\n") {
		if after, ok := strings.CutPrefix(line, "event: "); ok {
			event = after
			continue
		}
		if after, ok := strings.CutPrefix(line, "data: "); ok {
			data = after
		}
	}
	if data == "" {
		t.Fatalf("SSE chunk has no data line: %s", string(chunk))
	}

	return event, gjson.Parse(data)
}

func TestClaudeResponsesRefusalRetainsCompletedCustomTool(t *testing.T) {
	request := []byte(`{"tools":[{"type":"custom","name":"apply_patch"}]}`)
	body := []byte(`{"type":"message","id":"r","content":[{"type":"tool_use","id":"call","name":"apply_patch",` +
		`"input":{"input":"already generated"}}],"stop_reason":"refusal","stop_details":{"category":"policy"}}`)
	var state any
	out := sdktranslator.TranslateNonStream(
		t.Context(), sdktranslator.FormatClaude, sdktranslator.FormatOpenAIResponse,
		"test", request, nil, body, &state,
	)
	result := gjson.ParseBytes(out)
	if err := sdktranslator.ResponseTranslationError(&state); err != nil || result.Get("status").Str != "incomplete" ||
		result.Get("error.code").Str != "policy" || result.Get("output.0.type").Str != "custom_tool_call" ||
		result.Get("output.0.input").Str != "already generated" {
		t.Fatalf("refusal lost the preceding custom call: %s (%v)", out, err)
	}
}

func TestClaudeResponsesRefusalDetails(t *testing.T) {
	for _, tc := range []struct{ details, code, explanation string }{
		{`{"category":" policy ","explanation":" Request declined ","notes":"private"}`, "policy", "Request declined"},
		{`{"category":"blocked"}`, "blocked", "Claude refused the request."},
		{`{"explanation":"Declined"}`, "refusal", "Declined"},
		{`{"category":123,"explanation":false}`, "", ""},
		{`null`, "", ""},
	} {
		stop := `"stop_reason":"refusal","stop_details":` + tc.details
		usage := `"usage":{"input_tokens":4,"output_tokens":2}`
		native := `{"type":"message","id":"r","content":[{"type":"text","text":"partial"}],` + stop + `,` + usage + `}`
		check := func(body gjson.Result) {
			t.Helper()
			if body.Get("status").Str != "incomplete" ||
				body.Get("incomplete_details.reason").Str != "content_filter" ||
				body.Get("output.0.content.0.text").Str != "partial" || body.Get("usage.total_tokens").Int() != 6 ||
				body.Get("error.code").Str != tc.code ||
				body.Get("error.message").Str != tc.explanation ||
				(tc.code == "" && body.Get("error").Raw != "null") ||
				strings.Contains(body.Raw, "private") {
				t.Fatalf("incorrect refusal for %s: %s", tc.details, body.Raw)
			}
		}
		check(
			gjson.ParseBytes(
				convertClaudeResponseToOpenAIResponsesNonStream(t.Context(), "fixture", nil, nil, []byte(native), nil),
			),
		)
		var state any
		var terminals int
		for _, chunk := range []string{
			`{"type":"message_start","message":{"id":"r"}}`,
			`{"type":"content_block_start","index":0,"content_block":{"type":"text"}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"partial"}}`,
			`{"type":"content_block_stop","index":0}`,
			`{"type":"message_delta","delta":{` + stop + `},` + usage + `}`,
			`{"type":"message_stop"}`, `{"type":"message_stop"}`,
		} {
			for _, frame := range convertClaudeResponseToOpenAIResponses(
				t.Context(), "fixture",
				nil, nil, []byte("data: "+chunk), &state,
			) {
				kind, data := parseClaudeResponsesSSEEvent(t, frame)
				switch kind {
				case "response.incomplete":
					terminals++
					check(data.Get("response"))
				case "response.completed", "response.failed":
					t.Fatalf("unexpected terminal: %s", frame)
				}
			}
		}
		if terminals != 1 {
			t.Fatalf("received %d refusal terminals for %s", terminals, tc.details)
		}
	}
}

func TestClaudeResponsesFallbackEvidence(t *testing.T) {
	const primary = "claude-opus-5-5"
	const served = "claude-opus-4-8"
	const orig = `{"model":"client-alias","instructions":"retain this"}`
	const wire = `{"model":"` + primary + `","fallbacks":"default"}`
	const block = `{"type":"fallback","from":{"model":"` +
		primary + `"},"to":{"model":"` + served + `"},"trigger":{"type":"refusal","category":"fixture"}}`
	const finalUsage = `{"input_tokens":8,"output_tokens":4,"iterations":[{"type":"message","model":"` +
		primary + `","output_tokens":73},{"type":"fallback_message","model":"` + served + `","output_tokens":4}]}`
	const delta = `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":` + finalUsage + `}`
	const stop = `{"type":"message_stop"}`
	events := []string{
		`{"type":"message_start","message":{"id":"msg_fb","model":"` + primary + `","usage":{"input_tokens":8}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"text"}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"before"}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"content_block_start","index":1,"content_block":` + block + `}`,
		`{"type":"content_block_stop","index":1}`,
		`{"type":"content_block_start","index":2,"content_block":{"type":"text"}}`,
		`{"type":"content_block_delta","index":2,"delta":{"type":"text_delta","text":"after"}}`,
		`{"type":"content_block_stop","index":2}`,
		delta,
	}
	check := func(t *testing.T, payload gjson.Result) {
		t.Helper()
		if payload.Get("model").Str != served ||
			payload.Get("fallback.from.model").Str != primary || payload.Get("fallback.to.model").Str != served ||
			payload.Get("fallbacks.#").Int() != 1 || payload.Get(
			"fallback.trigger.category",
		).Str != "fixture" || payload.Get("fallback.output_index").Int() != 1 ||
			payload.Get("instructions").Str != "retain this" ||
			payload.Get("usage.total_tokens").Int() != 12 ||
			payload.Get("output.0.content.0.text").Str != "before" ||
			payload.Get("output.1.content.0.text").Str != "after" {
			t.Fatalf("final Responses output lost the model, stages, or original fields: %s", payload.Raw)
		}
	}
	t.Run(
		"stream and actual terminal", func(t *testing.T) {
			var state any
			var receipt, terminal int
			for _, event := range append(events, stop, stop) {
				for _, frame := range convertClaudeResponseToOpenAIResponses(
					t.Context(), primary, []byte(orig), []byte(wire), []byte("data: "+event), &state,
				) {
					kind, data := parseClaudeResponsesSSEEvent(t, frame)
					response := data.Get("response")
					if kind == "response.created" &&
						(response.Get("model").Str != "client-alias" || response.Get("fallback").Exists()) {
						t.Fatalf("response.created inferred a fallback from the request: %s", data.Raw)
					}
					if kind == "response.in_progress" && response.Get("fallback").Exists() {
						receipt++
						if response.Get("model").Str != served || response.Get("fallback.to.model").Str != served ||
							response.Get("fallback.output_index").Int() != 1 {
							t.Fatalf("response.in_progress lacks the confirmed serving model or boundary: %s", data.Raw)
						}
					}
					if kind == "response.completed" {
						terminal++
						if event != stop {
							t.Fatalf("terminal preceded message_stop: %s", data.Raw)
						}
						check(t, response)
					}
				}
			}
			if receipt != 1 || terminal != 1 {
				t.Fatalf("fallback receipts=%d, terminal frames=%d, want one each", receipt, terminal)
			}
		},
	)
	t.Run(
		"native and iteration-only replies", func(t *testing.T) {
			native := []byte(
				`{"type":"message","id":"msg_fb","model":"` +
					primary + `","content":[{"type":"text","text":"before"},` +
					block + `,{"type":"text","text":"after"}],"stop_reason":"end_turn","usage":` + finalUsage + `}`,
			)
			check(
				t, gjson.ParseBytes(
					convertClaudeResponseToOpenAIResponsesNonStream(
						t.Context(), primary, []byte(orig), []byte(wire), native, nil,
					),
				),
			)
			sticky := []byte(
				`{"type":"message","id":"msg_fb","model":"` +
					served + `","content":[],"stop_reason":"refusal","usage":` + finalUsage + `}`,
			)
			out := gjson.ParseBytes(
				convertClaudeResponseToOpenAIResponsesNonStream(
					t.Context(), primary, []byte(orig), []byte(wire), sticky, nil,
				),
			)
			if out.Get("model").Str != served || out.Get("fallback.to.model").Str != served ||
				out.Get("fallback.output_index").Exists() ||
				out.Get("status").Str != "incomplete" ||
				out.Get("incomplete_details.reason").Str != "content_filter" {
				t.Fatalf("iteration-only evidence changed the refusal or invented a boundary: %s", out.Raw)
			}
		},
	)
	t.Run(
		"ordinary snapshot alias", func(t *testing.T) {
			var state any
			start := []byte(
				`data: {"type":"message_start","message":{"id":"msg_fb","model":"` + primary + `-20261001"}}`,
			)
			frames := convertClaudeResponseToOpenAIResponses(
				t.Context(), primary, []byte(orig), []byte(wire), start, &state,
			)
			frames = append(
				frames, convertClaudeResponseToOpenAIResponses(
					t.Context(), primary, []byte(orig), []byte(wire), []byte("data: "+stop), &state,
				)...,
			)
			if len(frames) != 3 {
				t.Fatalf("unexpected frames: %q", frames)
			}
			for _, frame := range frames {
				_, data := parseClaudeResponsesSSEEvent(t, frame)
				if data.Get("response.model").Str != "client-alias" || data.Get("response.fallback").Exists() {
					t.Fatalf("snapshot changed alias or reported an unconfirmed fallback: %s", data.Raw)
				}
			}
		},
	)
}

func TestClaudeResponsesStopReasonStatus(t *testing.T) {
	for _, tc := range []struct {
		reason, status, details string
	}{
		{reason: "pause_turn", status: "incomplete", details: "null"},
		{reason: " PAUSE_TURN ", status: "incomplete", details: "null"},
		{reason: "max_tokens", status: "incomplete", details: `{"reason":"max_output_tokens"}`},
		{reason: "end_turn", status: "completed", details: "null"},
	} {
		t.Run(
			tc.reason, func(t *testing.T) {
				chunks := [][]byte{
					[]byte(
						`data: {"type":"message_start","message":{"id":"msg_1","usage":{"input_tokens":3}}}`,
					),
					[]byte(
						`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
					),
					[]byte(
						`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"answer"}}`,
					),
					[]byte(`data: {"type":"content_block_stop","index":0}`),
					[]byte(
						`data: {"type":"message_delta","delta":{"stop_reason":"` +
							tc.reason +
							`"},"usage":{"output_tokens":2}}`,
					),
					[]byte(`data: {"type":"message_stop"}`),
				}
				check := func(t *testing.T, response gjson.Result) {
					t.Helper()
					if got := response.Get("status").String(); got != tc.status {
						t.Fatalf("status = %q, want %q", got, tc.status)
					}
					if got := response.Get("incomplete_details").Raw; got != tc.details &&
						!(tc.status == "completed" && got == "") {
						t.Fatalf("incomplete_details = %s, want %s", got, tc.details)
					}
					if got := response.Get("output.0.status").String(); got != tc.status {
						t.Fatalf("output status = %q, want %q", got, tc.status)
					}
					if got := response.Get("usage.total_tokens").Int(); got != 5 {
						t.Fatalf("usage total = %d, want 5", got)
					}
				}
				t.Run(
					"stream", func(t *testing.T) {
						var state any
						var terminals int
						for _, chunk := range chunks {
							for _, output := range convertClaudeResponseToOpenAIResponses(
								context.Background(), "claude-test", nil, nil, chunk, &state,
							) {
								event, data := parseClaudeResponsesSSEEvent(t, output)
								if event != "response.completed" && event != "response.incomplete" {
									continue
								}
								terminals++
								if event != "response."+tc.status {
									t.Fatalf("terminal event = %q, want response.%s", event, tc.status)
								}
								check(t, data.Get("response"))
							}
						}
						if terminals != 1 {
							t.Fatalf("terminal count = %d, want 1", terminals)
						}
					},
				)
				t.Run(
					"buffered", func(t *testing.T) {
						out := convertClaudeResponseToOpenAIResponsesNonStream(
							context.Background(),
							"claude-test",
							nil,
							nil,
							bytes.Join(chunks, []byte("\n")),
							nil,
						)
						check(t, gjson.ParseBytes(out))
					},
				)
			},
		)
	}
}

func TestClaudeToolArgumentsKeepHTMLCharactersInResponses(t *testing.T) {
	chunks := [][]byte{
		[]byte(`data: {"type":"message_start","message":{"id":"msg_1","model":"claude-` +
			`test","usage":{"input_tokens":1,"output_tokens":0}}}`),
		[]byte(`data: {"type":"content_block_start","index":0,"content_block":{"type":` +
			`"tool_use","id":"toolu_1","name":"lookup","input":{}}}`),
		[]byte(`data: {"type":"content_block_delta","index":0,"delta":{"type":"input_j` +
			`son_delta","partial_json":"{\"command\":\"2>&1 <work>\"}"}}`),
		[]byte(`data: {"type":"content_block_stop","index":0}`),
		[]byte(`data: {"type":"message_stop"}`),
	}
	var state any
	var rawNonStream []byte
	for _, chunk := range chunks {
		rawNonStream = append(rawNonStream, chunk...)
		rawNonStream = append(rawNonStream, '\n', '\n')
		for _, output := range convertClaudeResponseToOpenAIResponses(
			context.Background(), "claude-test", nil, nil, chunk, &state,
		) {
			event, _ := parseClaudeResponsesSSEEvent(t, output)
			switch event {
			case "response.function_call_arguments.delta",
				"response.function_call_arguments.done",
				"response.output_item.done",
				"response.completed":
				if !strings.Contains(string(output), `2>&1 <work>`) {
					t.Fatalf("%s escaped tool argument HTML: %s", event, output)
				}
			}
		}
	}
	out := convertClaudeResponseToOpenAIResponsesNonStream(
		context.Background(), "claude-test", nil, nil, rawNonStream, nil,
	)
	if !strings.Contains(string(out), `2>&1 <work>`) {
		t.Fatalf("non-stream tool arguments escaped: %s", out)
	}
}

func TestConvertClaudeResponseToOpenAIResponsesCreatedIncludesOriginalRequestModel(t *testing.T) {
	originalRequest := []byte(`{"request":{"model":"original-claude-model"}}`)
	translatedRequest := []byte(`{"model":"translated-claude-model"}`)
	chunk := []byte(`data: {"type":"message_start","message":{"id":"msg_123"}}`)

	var state any
	outputs := convertClaudeResponseToOpenAIResponses(
		context.Background(),
		"fallback-model",
		originalRequest,
		translatedRequest,
		chunk,
		&state,
	)

	models := make(map[string]string)
	for _, output := range outputs {
		event, data := parseClaudeResponsesSSEEvent(t, output)
		models[event] = data.Get("response.model").String()
	}
	for _, event := range []string{"response.created", "response.in_progress"} {
		if got := models[event]; got != "original-claude-model" {
			t.Fatalf("%s model = %q, want original-claude-model", event, got)
		}
	}
}

func TestConvertClaudeResponseToOpenAIResponsesThinkingIncludesSignature(t *testing.T) {
	signature := "claude_sig_123"
	chunks := [][]byte{
		[]byte(
			`data: {"type":"message_start","message":{"id":"msg_123","usage":{"input_tokens":1,"output_tokens":0}}}`,
		),
		[]byte(
			`data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`,
		),
		[]byte(
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"internal "}}`,
		),
		[]byte(
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"reasoning"}}`,
		),
		[]byte(
			`data: {"type":"content_block_delta","index":0,"delta":{"type":` +
				`"signature_delta","signature":` +
				`"` +
				signature +
				`"}}`,
		),
		[]byte(`data: {"type":"content_block_stop","index":0}`),
		[]byte(`data: {"type":"message_stop"}`),
	}

	var param any
	var outputs [][]byte
	for _, chunk := range chunks {
		outputs = append(
			outputs,
			convertClaudeResponseToOpenAIResponses(
				context.Background(),
				"claude-test",
				nil,
				nil,
				chunk,
				&param,
			)...,
		)
	}

	var reasoningDone gjson.Result
	var completed gjson.Result
	for _, output := range outputs {
		event, data := parseClaudeResponsesSSEEvent(t, output)
		switch event {
		case "response.output_item.done":
			if data.Get("item.type").String() == "reasoning" {
				reasoningDone = data
			}
		case "response.completed":
			completed = data
		}
	}

	if !reasoningDone.Exists() {
		t.Fatal("expected reasoning output_item.done event")
	}
	if got := reasoningDone.Get("item.encrypted_content").String(); got != signature {
		t.Fatalf("reasoning encrypted_content = %q, want %q", got, signature)
	}
	if got := reasoningDone.Get("item.summary.0.text").String(); got != "internal reasoning" {
		t.Fatalf("reasoning summary text = %q", got)
	}
	if got := completed.Get("response.output.0.encrypted_content").String(); got != signature {
		t.Fatalf("completed reasoning encrypted_content = %q, want %q", got, signature)
	}
	if got := completed.Get("response.output.0.summary.0.text").String(); got != "internal reasoning" {
		t.Fatalf("completed reasoning summary text = %q", got)
	}
}

func TestConvertClaudeResponseToOpenAIResponsesSuppressesSignatureDeltaPassthrough(t *testing.T) {
	var param any
	outputs := convertClaudeResponseToOpenAIResponses(
		context.Background(),
		"claude-test",
		nil,
		nil,
		[]byte(
			`data: {"type":"content_block_delta","index":0,"delta":{"type":`+
				`"signature_delta","signature":`+
				`"claude_sig_123"}}`,
		),
		&param,
	)
	if len(outputs) != 0 {
		t.Fatalf("expected signature_delta to be suppressed, got %d chunks", len(outputs))
	}
}

func TestClaudeResponsesAdjacentTextBlocksShareMessage(t *testing.T) {
	chunks := [][]byte{
		[]byte(`data: {"type":"message_start","message":{"id":"msg_adjacent"}}`),
		[]byte(`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`),
		[]byte(`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"first"}}`),
		[]byte((`data: {"type":"content_block_delta","index":0,"delta":{"type":"citations_delta","citation":{"` +
			`url":"https://example.com/a"}}}`)),
		[]byte(`data: {"type":"content_block_stop","index":0}`),
		[]byte(`data: {"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`),
		[]byte(`data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":" second"}}`),
		[]byte((`data: {"type":"content_block_delta","index":1,"delta":{"type":"citations_delta","citation":{"` +
			`url":"https://example.com/b"}}}`)),
		[]byte(`data: {"type":"content_block_stop","index":1}`),
		[]byte(`data: {"type":"message_stop"}`),
	}
	check := func(t *testing.T, output gjson.Result) {
		t.Helper()
		messages := output.Get("output").Array()
		if len(messages) != 1 || messages[0].Get("type").String() != "message" {
			t.Fatalf("adjacent text output = %s, want one message", output.Get("output").Raw)
		}
		if got := messages[0].Get("content.0.text").String(); got != "first second" {
			t.Fatalf("adjacent message text = %q, want first second", got)
		}
		if got := messages[0].Get("content.0.annotations.#").Int(); got != 2 {
			t.Fatalf("adjacent message citations = %d, want 2", got)
		}
	}
	t.Run(
		"stream", func(t *testing.T) {
			var state any
			var completed gjson.Result
			added := 0
			for _, chunk := range chunks {
				for _, eventChunk := range convertClaudeResponseToOpenAIResponses(
					context.Background(), "claude-test", nil, nil, chunk, &state,
				) {
					event, response := parseClaudeResponsesSSEEvent(t, eventChunk)
					if event == "response.output_item.added" {
						added++
					}
					if event == "response.completed" {
						completed = response.Get("response")
					}
				}
			}
			if added != 1 || !completed.Exists() {
				t.Fatalf("adjacent text added items = %d, completed = %t", added, completed.Exists())
			}
			check(t, completed)
		},
	)
	t.Run(
		"buffered", func(t *testing.T) {
			out := convertClaudeResponseToOpenAIResponsesNonStream(
				context.Background(), "claude-test", nil, nil, bytes.Join(chunks, []byte("\n")), nil,
			)
			check(t, gjson.ParseBytes(out))
		},
	)
}

func TestConvertClaudeResponseToOpenAIResponsesAggregatesTextBlocksUntilMessageStop(t *testing.T) {
	chunks := [][]byte{
		[]byte(
			`data: {"type":"message_start","message":{"id":"msg_123","usage":{"input_tokens":1,"output_tokens":0}}}`,
		),
		[]byte(`data: {"type":"content_block_start","index":4,"content_block":{"type":"text","text":""}}`),
		[]byte(
			`data: {"type":"content_block_delta","index":4,"delta":{"type":"text_delta","text":"**对比竞品**\n- "}}`,
		),
		[]byte(`data: {"type":"content_block_stop","index":4}`),
		[]byte(`data: {"type":"content_block_start","index":5,"content_block":{"type":` +
			`"server_tool_use","id":"srv_123","name":"web_search","input":{}}}`),
		[]byte(`data: {"type":"content_block_delta","index":5,"delta":{"type":"input_j` +
			`son_delta","partial_json":"{\"query\":\"Qwen3\"}"}}`),
		[]byte(`data: {"type":"content_block_stop","index":5}`),
		[]byte(`data: {"type":"content_block_start","index":6,"content_block":{"type":` +
			`"web_search_tool_result","tool_use_id":"srv_123","content":[{"type":"w` +
			`eb_search_result","title":"Example","url":"https://example.com"}]}}`),
		[]byte(`data: {"type":"content_block_stop","index":6}`),
		[]byte((`data: {"type":"content_block_delta","index":5,"delta":{"type":"citations_delta","citation":{"` +
			`type":"web_search_result_location","cited_text":"Qwen 3.7 Max","url":"https://example.com","` +
			`title":"Example"}}}`)),
		[]byte(`data: {"type":"content_block_start","index":7,"content_block":{"type":"text","text":""}}`),
		[]byte(
			`data: {"type":"content_block_delta","index":7,"delta":{"type":"text_delta","text":"Qwen 3.7 Max leads."}}`,
		),
		[]byte(`data: {"type":"content_block_stop","index":7}`),
		[]byte(`data: {"type":"message_delta","usage":{"output_tokens":12}}`),
		[]byte(`data: {"type":"message_stop"}`),
	}

	var param any
	var outputs [][]byte
	for _, chunk := range chunks {
		outputs = append(
			outputs,
			convertClaudeResponseToOpenAIResponses(
				context.Background(),
				"claude-test",
				nil,
				nil,
				chunk,
				&param,
			)...,
		)
	}

	counts := map[string]int{}
	var outputTextDone gjson.Result
	var contentPartDone gjson.Result
	var completed gjson.Result
	for _, output := range outputs {
		event, data := parseClaudeResponsesSSEEvent(t, output)
		counts[event]++
		switch event {
		case "response.output_text.done":
			outputTextDone = data
		case "response.content_part.done":
			contentPartDone = data
		case "response.completed":
			completed = data
		}
		if strings.HasPrefix(event, "content_block_") || event == "message_delta" {
			t.Fatalf("unexpected anthropic-native event leaked: %s", event)
		}
	}

	if counts["response.output_item.added"] != 3 {
		t.Fatalf("response.output_item.added count = %d, want 3", counts["response.output_item.added"])
	}
	if counts["response.content_part.added"] != 2 {
		t.Fatalf("response.content_part.added count = %d, want 2", counts["response.content_part.added"])
	}
	if counts["response.output_text.done"] != 2 {
		t.Fatalf("response.output_text.done count = %d, want 2", counts["response.output_text.done"])
	}
	if counts["response.content_part.done"] != 2 {
		t.Fatalf("response.content_part.done count = %d, want 2", counts["response.content_part.done"])
	}
	if counts["response.output_item.done"] != 3 {
		t.Fatalf("response.output_item.done count = %d, want 3", counts["response.output_item.done"])
	}
	if counts["response.function_call_arguments.delta"] != 0 {
		t.Fatalf(
			"response.function_call_arguments.delta count = %d, want 0",
			counts["response.function_call_arguments.delta"],
		)
	}

	wantText := "Qwen 3.7 Max leads."
	if got := outputTextDone.Get("text").String(); got != wantText {
		t.Fatalf("last output_text.done text = %q, want %q", got, wantText)
	}
	if got := contentPartDone.Get("part.annotations.0.type").String(); got != "web_search_result_location" {
		t.Fatalf("content_part.done annotation type = %q", got)
	}
	if got := completed.Get("response.output.0.content.0.text").String(); got != "**对比竞品**\n- " {
		t.Fatalf("first completed message text = %q", got)
	}
	if got := completed.Get("response.output.1.type").String(); got != "web_search_call" {
		t.Fatalf("completed output[1].type = %q, want web_search_call", got)
	}
	if got := completed.Get("response.output.2.content.0.text").String(); got != wantText {
		t.Fatalf("last completed message text = %q, want %q", got, wantText)
	}
	if got := completed.Get("response.output.2.content.0.annotations.0.type").String(); got !=
		"web_search_result_location" {
		t.Fatalf("completed annotation type = %q", got)
	}
}

func TestConvertClaudeResponseToOpenAIResponsesNonStreamAggregatesCitationsAndSuppressesServerTool(
	t *testing.T,
) {
	raw := []byte(strings.Join(
		[]string{
			`data: {"type":"message_start","message":{"id":"msg_nonstream_annotatio` +
				`ns","usage":{"input_tokens":1,"output_tokens":0}}}`,
			`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Answer"}}`,
			`data: {"type":"content_block_stop","index":0}`,
			`data: {"type":"content_block_start","index":1,"content_block":{"type":` +
				`"server_tool_use","id":"srv_123","name":"web_search","input":{}}}`,
			`data: {"type":"content_block_delta","index":1,"delta":{"type":"input_j` +
				`son_delta","partial_json":"{\"query\":\"Qwen3\"}"}}`,
			`data: {"type":"content_block_delta","index":1,"delta":{"type":"citations_delta","citation":{"` +
				`type":"web_search_result_location","url":"https://example.com","title":"Example"}}}`,
			`data: {"type":"content_block_stop","index":1}`,
			`data: {"type":"message_stop"}`,
		}, "\n",
	))

	out := convertClaudeResponseToOpenAIResponsesNonStream(
		context.Background(),
		"claude-test",
		nil,
		nil,
		raw,
		nil,
	)
	root := gjson.ParseBytes(out)

	if got := root.Get("output.#").Int(); got != 2 {
		t.Fatalf("output count = %d, want 2", got)
	}
	if got := root.Get("output.0.type").String(); got != "message" {
		t.Fatalf("output[0].type = %q, want message", got)
	}
	if got := root.Get("output.1.type").String(); got != "web_search_call" {
		t.Fatalf("output[1].type = %q, want web_search_call", got)
	}
	if got := root.Get("output.1.action.query").String(); got != "Qwen3" {
		t.Fatalf("web search query = %q, want Qwen3", got)
	}
}

func TestConvertClaudeResponseToOpenAIResponsesNonStreamThinkingIncludesSignature(t *testing.T) {
	signature := "claude_sig_nonstream"
	raw := []byte(strings.Join(
		[]string{
			`data: {"type":"message_start","message":{"id":"msg_nonstream","usage":` +
				`{"input_tokens":1,"output_tokens":` +
				`0}}}`,
			`data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`,
			`data: {"type":"content_block_delta","index":0,"delta":{"type":` +
				`"thinking_delta","thinking":"nonstream ` +
				`reasoning"}}`,
			`data: {"type":"content_block_delta","index":0,"delta":{"type":` +
				`"signature_delta","signature":` +
				`"` +
				signature +
				`"}}`,
			`data: {"type":"content_block_stop","index":0}`,
			`data: {"type":"message_stop"}`,
		}, "\n",
	))

	out := convertClaudeResponseToOpenAIResponsesNonStream(
		context.Background(),
		"claude-test",
		nil,
		nil,
		raw,
		nil,
	)
	root := gjson.ParseBytes(out)

	if got := root.Get("output.0.encrypted_content").String(); got != signature {
		t.Fatalf("non-stream reasoning encrypted_content = %q, want %q", got, signature)
	}
	if got := root.Get("output.0.summary.0.text").String(); got != "nonstream reasoning" {
		t.Fatalf("non-stream reasoning summary text = %q", got)
	}
}

func TestConvertClaudeResponseToOpenAIResponsesKeepsOutputIndexOrder(t *testing.T) {
	signature := "claude_sig_second"
	chunks := [][]byte{
		[]byte(
			`data: {"type":"message_start","message":{"id":"msg_order","usage":{"input_tokens":1,"output_tokens":0}}}`,
		),
		[]byte(`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`),
		[]byte(`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"visible"}}`),
		[]byte(`data: {"type":"content_block_stop","index":0}`),
		[]byte(
			`data: {"type":"content_block_start","index":1,"content_block":{"type":"thinking","thinking":""}}`,
		),
		[]byte(
			`data: {"type":"content_block_delta","index":1,"delta":{"type":` +
				`"thinking_delta","thinking":"later ` +
				`reasoning"}}`,
		),
		[]byte(
			`data: {"type":"content_block_delta","index":1,"delta":{"type":` +
				`"signature_delta","signature":` +
				`"` +
				signature +
				`"}}`,
		),
		[]byte(`data: {"type":"content_block_stop","index":1}`),
		[]byte(`data: {"type":"message_stop"}`),
	}

	var param any
	var completed gjson.Result
	for _, chunk := range chunks {
		for _, output := range convertClaudeResponseToOpenAIResponses(
			context.Background(), "claude-test", nil, nil, chunk, &param,
		) {
			event, data := parseClaudeResponsesSSEEvent(t, output)
			if event == "response.completed" {
				completed = data
			}
		}
	}

	if got := completed.Get("response.output.0.type").String(); got != "message" {
		t.Fatalf("output[0].type = %q, want message", got)
	}
	if got := completed.Get("response.output.0.content.0.text").String(); got != "visible" {
		t.Fatalf("output[0] text = %q, want visible", got)
	}
	if got := completed.Get("response.output.1.type").String(); got != "reasoning" {
		t.Fatalf("output[1].type = %q, want reasoning", got)
	}
	if got := completed.Get("response.output.1.encrypted_content").String(); got != signature {
		t.Fatalf("output[1].encrypted_content = %q, want %q", got, signature)
	}
}

func TestConvertClaudeResponseToOpenAIResponsesNonStreamKeepsOutputIndexOrder(t *testing.T) {
	signature := "claude_sig_nonstream_second"
	raw := []byte(strings.Join(
		[]string{
			`data: {"type":"message_start","message":{"id":"msg_nonstream_order",` +
				`"usage":{"input_tokens":1,"output_tokens":` +
				`0}}}`,
			`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"visible"}}`,
			`data: {"type":"content_block_stop","index":0}`,
			`data: {"type":"content_block_start","index":1,"content_block":{"type":"thinking","thinking":""}}`,
			`data: {"type":"content_block_delta","index":1,"delta":{"type":` +
				`"thinking_delta","thinking":"later ` +
				`reasoning"}}`,
			`data: {"type":"content_block_delta","index":1,"delta":{"type":` +
				`"signature_delta","signature":` +
				`"` +
				signature +
				`"}}`,
			`data: {"type":"content_block_stop","index":1}`,
			`data: {"type":"message_stop"}`,
		}, "\n",
	))

	out := convertClaudeResponseToOpenAIResponsesNonStream(
		context.Background(),
		"claude-test",
		nil,
		nil,
		raw,
		nil,
	)
	root := gjson.ParseBytes(out)

	if got := root.Get("output.0.type").String(); got != "message" {
		t.Fatalf("output[0].type = %q, want message", got)
	}
	if got := root.Get("output.0.content.0.text").String(); got != "visible" {
		t.Fatalf("output[0] text = %q, want visible", got)
	}
	if got := root.Get("output.1.type").String(); got != "reasoning" {
		t.Fatalf("output[1].type = %q, want reasoning", got)
	}
	if got := root.Get("output.1.encrypted_content").String(); got != signature {
		t.Fatalf("output[1].encrypted_content = %q, want %q", got, signature)
	}
}

func TestConvertClaudeResponseToOpenAIResponsesIncludesZeroReasoningTokens(t *testing.T) {
	chunks := [][]byte{
		[]byte(
			`data: {"type":"message_start","message":{"id":"msg_usage","usage":{"input_tokens":1,"output_tokens":0}}}`,
		),
		[]byte(`data: {"type":"message_delta","usage":{"output_tokens":2}}`),
		[]byte(`data: {"type":"message_stop"}`),
	}

	var param any
	var completed gjson.Result
	for _, chunk := range chunks {
		for _, output := range convertClaudeResponseToOpenAIResponses(
			context.Background(), "claude-test", nil, nil, chunk, &param,
		) {
			event, data := parseClaudeResponsesSSEEvent(t, output)
			if event == "response.completed" {
				completed = data
			}
		}
	}

	reasoningTokens := completed.Get("response.usage.output_tokens_details.reasoning_tokens")
	if !reasoningTokens.Exists() || reasoningTokens.Int() != 0 {
		t.Fatalf("reasoning_tokens = %s, want present with value 0", reasoningTokens.Raw)
	}
}

func TestConvertClaudeResponseToOpenAIResponsesNonStreamIncludesZeroReasoningTokens(t *testing.T) {
	raw := []byte(strings.Join(
		[]string{
			`data: {"type":"message_start","message":{"id":"msg_usage","usage":{"input_tokens":1,"output_tokens":0}}}`,
			`data: {"type":"message_delta","usage":{"output_tokens":2}}`,
			`data: {"type":"message_stop"}`,
		}, "\n",
	))

	out := convertClaudeResponseToOpenAIResponsesNonStream(
		context.Background(),
		"claude-test",
		nil,
		nil,
		raw,
		nil,
	)
	reasoningTokens := gjson.GetBytes(out, "usage.output_tokens_details.reasoning_tokens")
	if !reasoningTokens.Exists() || reasoningTokens.Int() != 0 {
		t.Fatalf("reasoning_tokens = %s, want present with value 0; output: %s", reasoningTokens.Raw, out)
	}
}
