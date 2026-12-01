package responses

import (
	"context"
	"strconv"
	"strings"
	"testing"

	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
)

const nativeSearchTestTools = `,"tools":[
  {"type":"function","name":"tool_search","parameters":{"type":"object"},"cache_control":{"type":"ephemeral"}},
  {"type":"function","name":"tool_search_deferred_anchor","parameters":{"type":"object"}},
  {"type":"tool_search","execution":"client","parameters":{"type":"object","properties":{"limit":{"type":"integer"}}}},
  {"type":"namespace","name":"orders__","tools":[{"type":"function","name":"lookup","defer_loading":true,` +
	`"parameters":{"type":"object"}}]}
]}`

func translateNativeSearchRequest(t *testing.T, ctx context.Context, raw string) gjson.Result {
	t.Helper()
	translated := sdktranslator.TranslateRequestEnvelope(
		ctx, sdktranslator.FormatOpenAIResponse, sdktranslator.FormatClaude,
		sdktranslator.RequestEnvelope{Model: "claude-sonnet-5-5", Body: []byte(raw), Stream: true},
	)
	if translated.Err != nil || !gjson.ValidBytes(translated.Body) {
		t.Fatalf("registered request adapter returned %s, err=%v", translated.Body, translated.Err)
	}
	return gjson.ParseBytes(translated.Body)
}

func TestRegisteredClaudeSearchDisabledMatchesOrdinaryBytes(t *testing.T) {
	const start = `{"metadata":{"user_id":"fixture-user"},"input":[{"role":"user","content":"find orders"},`
	const call = `{"type":"function_call","name":"tool_search","call_id":"call-ordinary","arguments":"{}"},`
	const result = `{"type":"function_call_output","call_id":"call-ordinary","output":"ordinary result"}`
	const tools = `],"tools":[{"type":"function","name":"tool_search","parameters":{"type":"object"}}`
	const nativeCall = (`{"type":"tool_search_call","execution":"client",` +
		`"call_id":"call-native","arguments":{"query":"orders"}},`)
	const nativeOutput = ((`{"type":"tool_search_output","execution":"client",` +
		`"call_id":"call-native","tools":[{"type":"function",`) +
		`"name":"lookup"}]}`)
	const nativeTool = `,{"type":"tool_search","execution":"client","parameters":{"type":"object"}}`
	ordinary := translateNativeSearchRequest(t, t.Context(), start+call+result+tools+`]}`)
	withNativeFields := translateNativeSearchRequest(
		t, t.Context(), start+nativeCall+call+result+`,`+nativeOutput+tools+nativeTool+`]}`,
	)
	if ordinary.Raw != withNativeFields.Raw {
		t.Fatalf(
			"disabled search changed wire bytes\nordinary: %s\nwith native fields: %s", ordinary.Raw,
			withNativeFields.Raw,
		)
	}
}

func TestClaudeNativeToolSearchRegisteredReplayAndCache(t *testing.T) {
	const start = `{"input":[{"role":"user","content":"find orders"}`
	const first = start + `]` + nativeSearchTestTools
	const next = start + (`,
      {"type":"tool_search_call","execution":"client","call_id":"call:search","arguments":{` +
		`"query":"orders"},"status":"completed"},
      {"type":"function_call","name":"tool_search","call_id":"call_search","arguments":"{}"},
      {"type":"tool_search_output","execution":"client","call_id":"call:search","tools":[
        {"type":"namespace","name":"orders__","tools":[{"type":"function","name":"lookup","parameters":{` +
		`"type":"object"},"cache_control":{"type":"ephemeral"}}]}
      ]},
      {"type":"function_call_output","call_id":"call_search","output":"ordinary result"},
      {"type":"tool_search_output","execution":"client","call_id":"missing","tools":[{"type":"function",` +
		`"name":"unpaired"}]},
      {"type":"tool_search_output","execution":"server","call_id":"call:search","tools":[{` +
		`"type":"function","name":"server_only"}]}
    ]`) + nativeSearchTestTools

	legacy := translateNativeSearchRequest(t, t.Context(), next)
	if got := len(legacy.Get("tools").Array()); got != 3 || strings.Contains(legacy.Raw, `"tool_reference"`) {
		t.Fatalf("default translation changed: %s", legacy.Raw)
	}
	ctx := WithNativeToolSearch(t.Context())
	prefix := translateNativeSearchRequest(t, ctx, first)
	continued := translateNativeSearchRequest(t, ctx, next)
	a, b := prefix.Get("tools").Array(), continued.Get("tools").Array()
	if len(a) != 4 || len(b) != 5 {
		t.Fatalf("first or replay tool list = %s / %s", prefix.Get("tools").Raw, continued.Get("tools").Raw)
	}
	for i := range a {
		if a[i].Raw != b[i].Raw {
			t.Fatalf("tool prefix changed on first discovery at %d", i)
		}
	}
	if a[0].Get("name").String() != "tool_search" || a[0].Get("cache_control.type").String() != "ephemeral" ||
		a[2].Get("name").
			String() !=
			"tool_search_2" || a[2].Get("input_schema.properties.query.type").String() != "string" ||
		a[3].Get("name").String() != "tool_search_deferred_anchor_2" || !a[3].Get("defer_loading").Bool() ||
		b[4].Get("name").
			String() !=
			"orders__lookup" || !b[4].Get("defer_loading").Bool() || b[4].Get("cache_control").Exists() {
		t.Fatalf("unexpected declarations: %s", continued.Get("tools").Raw)
	}
	search, ordinary := continued.Get("messages.1.content.0"), continued.Get("messages.1.content.1")
	result := continued.Get("messages.2.content.0")
	if search.Get("name").String() != "tool_search_2" || ordinary.Get("name").String() != "tool_search" ||
		search.Get("id").String() == ordinary.Get("id").String() ||
		result.Get("tool_use_id").String() != search.Get("id").String() ||
		result.Get("content.0.type").
			String() !=
			"tool_reference" || result.Get("content.0.tool_name").String() != "orders__lookup" ||
		continued.Get("messages.2.content.1.tool_use_id").String() != ordinary.Get("id").String() {
		t.Fatalf("history pairing = %s", continued.Get("messages").Raw)
	}
}

func TestClaudeNativeToolSearchRegisteredResponse(t *testing.T) {
	const request = `{"input":"Find an order"` + nativeSearchTestTools
	const msg = `{"type":"message","id":"msg_search","stop_reason":"tool_use","content":[
      {"type":"tool_use","id":"toolu_search","name":"tool_search_2","input":{"query":"orders","limit":2}},
      {"type":"tool_use","id":"toolu_ordinary","name":"tool_search","input":{}}
    ]}`
	ctx := WithNativeToolSearch(t.Context())
	queued := translateNativeSearchRequest(t, ctx, request)
	// The client identity must come from the translated request, even when the original differs.
	original := []byte(`{"model":"public-alias","input":"Find an order"}`)
	var state any
	out := gjson.ParseBytes(
		sdktranslator.TranslateNonStream(
			ctx, sdktranslator.FormatClaude, sdktranslator.FormatOpenAIResponse,
			"claude-sonnet-5-5", original, []byte(queued.Raw), []byte(msg), &state,
		),
	)
	if err := sdktranslator.ResponseTranslationError(&state); err != nil {
		t.Fatal(err)
	}
	assertNativeSearchItem(t, out.Get("output.0"), "completed")
	if ordinary := out.Get("output.1"); ordinary.Get("type").String() != "function_call" ||
		ordinary.Get("name").String() != "tool_search" {
		t.Fatalf("same-name ordinary function changed: %s", ordinary.Raw)
	}
	state = nil
	legacy := gjson.ParseBytes(
		sdktranslator.TranslateNonStream(
			t.Context(), sdktranslator.FormatClaude, sdktranslator.FormatOpenAIResponse,
			"claude-sonnet-5-5", original, []byte(queued.Raw), []byte(msg), &state,
		),
	)
	if legacy.Get("output.0.type").String() != "function_call" {
		t.Fatalf("search identity leaked between attempts: %s", legacy.Raw)
	}
}

func TestClaudeNativeToolSearchRegisteredStreamWaitsForTerminal(t *testing.T) {
	for _, tc := range []struct{ name, arguments, stop, want string }{
		{"tool use", `{"query":"orders","limit":2}`, "tool_use", "completed"},
		{"limit", `{"query":"orders","limit":2}`, "max_tokens", "incomplete"},
		{"truncated", `{"query":`, "tool_use", "incomplete"},
		{"refused", `{"query":"orders","limit":2}`, "refusal", "incomplete"},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				ctx := WithNativeToolSearch(t.Context())
				request := `{"input":"Find an order"` + nativeSearchTestTools
				queued := translateNativeSearchRequest(t, ctx, request)
				var state any
				var done, terminal gjson.Result
				for i, frame := range []string{
					`{"type":"message_start","message":{"id":"msg_search"}}`,
					(`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use",` +
						`"id":"toolu_search","name":"tool_search_2","input":{}}}`),
					`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":` +
						strconv.Quote(tc.arguments) + `}}`,
					`{"type":"content_block_stop","index":0}`,
					`{"type":"message_delta","delta":{"stop_reason":"` + tc.stop + `"}}`,
					`{"type":"message_stop"}`,
				} {
					chunks := sdktranslator.TranslateStream(
						ctx, sdktranslator.FormatClaude, sdktranslator.FormatOpenAIResponse,
						"claude-sonnet-5-5", []byte(request), []byte(queued.Raw), []byte("data: "+frame), &state,
					)
					for _, chunk := range chunks {
						for line := range strings.SplitSeq(string(chunk), "\n") {
							data, ok := strings.CutPrefix(line, "data: ")
							if !ok {
								continue
							}
							event := gjson.Parse(data)
							switch event.Get("type").String() {
							case "response.function_call_arguments.delta", "response.function_call_arguments.done":
								t.Fatalf("ordinary function event for search: %s", data)
							case "response.output_item.done":
								if i != 5 || done.Exists() {
									t.Fatalf("search finished before its terminal or twice: %s", data)
								}
								done = event.Get("item")
							case "response.completed", "response.incomplete":
								terminal = event.Get("response.output.0")
							}
						}
					}
				}
				assertNativeSearchItem(t, done, tc.want)
				if terminal.Raw != done.Raw {
					t.Fatalf("terminal item = %s, want %s", terminal.Raw, done.Raw)
				}
			},
		)
	}
}

func assertNativeSearchItem(t *testing.T, item gjson.Result, status string) {
	t.Helper()
	if item.Get("type").String() != "tool_search_call" || item.Get("id").String() != "tsc_toolu_search" ||
		item.Get("call_id").String() != "toolu_search" || item.Get("status").String() != status ||
		item.Get("execution").String() != "client" || !item.Get("arguments").IsObject() ||
		(status == "completed" &&
			(item.Get("arguments.query").String() != "orders" || item.Get("arguments.limit").Int() != 2)) {
		t.Fatalf("search item = %s, want %s", item.Raw, status)
	}
}
