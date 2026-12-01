package responses

import (
	"bytes"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const chatToolSearchRequest = `{
  "tools":[
    {"type":"function","name":"tool_search","description":"Ordinary catalog lookup"},
    {"type":"function","name":"later","defer_loading":true},
    {"type":"tool_search","execution":"client","description":"Find deferred tools",
     "parameters":{"type":"object","properties":{"term":{"type":"string"},"marker":{` +
	`"const":9007199254740993}},"required":["term"]}}
  ],
  "tool_choice":{"type":"tool_search"},
  "input":"Find the catalog tool"
}`

func translateToolSearchRequest(t *testing.T, request []byte) []byte {
	t.Helper()
	body, err := translator.TranslateRequestChecked(
		t.Context(), translator.FormatOpenAIResponse, translator.FormatOpenAI, "chat-test", request, true,
	)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func TestRegisteredChatClientToolSearchRequest(t *testing.T) {
	request := []byte(chatToolSearchRequest)
	wire := gjson.ParseBytes(translateToolSearchRequest(t, request))
	if wire.Get("tools.#").Int() != 2 || wire.Get("tools.0.function.name").String() != "tool_search" ||
		wire.Get("tools.1.function.name").
			String() !=
			"tool_search_1" || wire.Get("tool_choice.function.name").String() != "tool_search_1" ||
		wire.Get("tools.1.function.parameters.required.0").String() != "term" ||
		wire.Get("tools.1.function.parameters.properties.marker.const").Raw != "9007199254740993" {
		t.Fatalf("incorrect search declarations or choice: %s", wire.Raw)
	}

	history := `[
      {"type":"message","role":"user","content":"Locate the catalog"},
      {"type":"tool_search_call","execution":"client","call_id":"lookup_1","arguments":{"term":"tea"}},
      {"type":"tool_search_output","execution":"client","call_id":"lookup_1","tools":[
        {"type":"namespace","name":"catalog","tools":[{"type":"function","name":"find","parameters":{"type":"object"}}]}
      ]},
      {"type":"function_call","call_id":"lookup_2","name":"catalog__find","arguments":"{}"},
      {"type":"function_call_output","call_id":"lookup_2","output":"catalog entry"}
    ]`
	request, _ = sjson.SetRawBytes(request, "input", []byte(history))
	wire = gjson.ParseBytes(translateToolSearchRequest(t, request))
	searchCall, searchResult := wire.Get("messages.1.tool_calls.0"), wire.Get("messages.2")
	if searchCall.Get("id").String() != "lookup_1" || searchCall.Get("function.name").String() != "tool_search_1" ||
		gjson.Get(searchCall.Get("function.arguments").String(), "term").String() != "tea" ||
		searchResult.Get("tool_call_id").String() != "lookup_1" ||
		gjson.Get(searchResult.Get("content").String(), "tools.0").String() != "catalog__find" ||
		wire.Get("tools.2.function.name").String() != "catalog__find" ||
		wire.Get("messages.3.tool_calls.0.function.name").String() != "catalog__find" ||
		wire.Get("messages.4.tool_call_id").String() != "lookup_2" {
		t.Fatalf("search history did not retain paired tools: %s", wire.Raw)
	}
}

func TestRegisteredChatClientToolSearchResponses(t *testing.T) {
	request := []byte(chatToolSearchRequest)
	wire := translateToolSearchRequest(t, request)
	for _, tc := range []struct {
		name, firstArgs, lastArgs, finish, status string
	}{
		{name: "complete", firstArgs: `{"term":`, lastArgs: `"tea"}`, finish: "tool_calls", status: "completed"},
		{name: "invalid JSON", firstArgs: `{"term":`, finish: "tool_calls", status: "incomplete"},
		{name: "length limit", firstArgs: `{"term":"tea"}`, finish: "length", status: "incomplete"},
		{name: "empty arguments", finish: "tool_calls", status: "incomplete"},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				first := []byte(
					(`{"id":"chat_result","object":"chat.completion.chunk","choices":[{"index":0,"delta":{` +
						`"tool_calls":[{"index":0,"id":"lookup_1","function":{"name":"tool_search_1"}},{"index":1,` +
						`"id":"lookup_2","function":{"name":"tool_search","arguments":"{}"}}]}}]}`),
				)
				first, _ = sjson.SetBytes(first, "choices.0.delta.tool_calls.0.function.arguments", tc.firstArgs)
				last := []byte(
					(`{"id":"chat_result","object":"chat.completion.chunk","choices":[{"index":0,"delta":{` +
						`"tool_calls":[{"index":0,"function":{}}]}}]}`),
				)
				last, _ = sjson.SetBytes(last, "choices.0.delta.tool_calls.0.function.arguments", tc.lastArgs)
				last, _ = sjson.SetBytes(last, "choices.0.finish_reason", tc.finish)
				var state any
				var added, done, ordinary, terminal gjson.Result
				for _, input := range [][]byte{first, last, []byte("[DONE]")} {
					for _, frame := range translator.TranslateStream(
						t.Context(), translator.FormatOpenAI, translator.FormatOpenAIResponse, "chat-test", request,
						wire, input, &state,
					) {
						_, data, ok := bytes.Cut(frame, []byte("\ndata: "))
						if !ok {
							t.Fatalf("invalid SSE frame: %s", frame)
						}
						event := gjson.ParseBytes(bytes.TrimSpace(data))
						item := event.Get("item")
						switch event.Get("type").String() {
						case "response.output_item.added":
							if item.Get("call_id").String() == "lookup_1" {
								added = item
							}
						case "response.output_item.done":
							if item.Get("call_id").String() == "lookup_1" {
								done = item
							} else {
								ordinary = item
							}
						case "response.function_call_arguments.delta", "response.function_call_arguments.done":
							if event.Get("item_id").String() != "fc_lookup_2" {
								t.Fatalf("search was serialized as ordinary arguments: %s", data)
							}
						case "response.completed", "response.incomplete":
							terminal = event.Get("response.output.0")
						}
					}
				}
				nonStream := []byte(
					(`{"id":"chat_result","choices":[{"message":{"tool_calls":[{"id":"lookup_1","function":{` +
						`"name":"tool_search_1"}}]}}]}`),
				)
				nonStream, _ = sjson.SetBytes(nonStream, "choices.0.finish_reason", tc.finish)
				nonStream, _ = sjson.SetBytes(
					nonStream, "choices.0.message.tool_calls.0.function.arguments", tc.firstArgs+tc.lastArgs,
				)
				nonStream = translator.TranslateNonStream(
					t.Context(), translator.FormatOpenAI, translator.FormatOpenAIResponse, "chat-test", request, wire,
					nonStream, nil,
				)
				if added.Get("type").String() != "tool_search_call" || added.Get("id").String() != "tsc_lookup_1" ||
					done.Get("status").String() != tc.status || done.Get("execution").String() != "client" ||
					done.Raw != terminal.Raw || done.Raw != gjson.GetBytes(nonStream, "output.0").Raw ||
					ordinary.Get("type").String() != "function_call" || ordinary.Get("name").String() != "tool_search" {
					t.Fatalf(
						"search identity diverged: added=%s done=%s terminal=%s ordinary=%s nonstream=%s", added.Raw,
						done.Raw, terminal.Raw, ordinary.Raw, nonStream,
					)
				}
				if tc.name == "complete" && done.Get("arguments.term").String() != "tea" {
					t.Fatalf("split search arguments were not restored: %s", done.Raw)
				}
			},
		)
	}
}

func TestRegisteredChatClientToolSearchSelectionBoundaries(t *testing.T) {
	provider := []byte(
		(`{"choices":[{"finish_reason":"tool_calls","message":{"tool_calls":[{"id":"lookup_1","function":{` +
			`"name":"tool_search_1","arguments":"{}"}}]}}]}`),
	)
	request := []byte(chatToolSearchRequest)
	wire, _ := sjson.DeleteBytes(translateToolSearchRequest(t, request), "tools.1")
	result := translator.TranslateNonStream(
		t.Context(), translator.FormatOpenAI, translator.FormatOpenAIResponse, "chat-test", request, wire, provider,
		nil,
	)
	if gjson.GetBytes(result, "output.0.type").String() != "function_call" {
		t.Fatalf("response restored search after the final wire declaration was removed: %s", result)
	}

	request, _ = sjson.SetRawBytes(
		request, "tools.-1", []byte(`{"type":"function","name":"tool_search_1","defer_loading":true}`),
	)
	wire = translateToolSearchRequest(t, request)
	if gjson.GetBytes(wire, "tool_choice.function.name").String() != "tool_search_2" {
		t.Fatalf("search consumed a deferred tool's name: %s", wire)
	}
	request, _ = sjson.SetRawBytes(
		request, "input", []byte(`[
	  {"type":"function_call","call_id":"shared","name":"tool_search","arguments":"{}"},
	  {"type":"tool_search_call","call_id":"shared","arguments":{"term":"tea"}},
	  {"type":"tool_search_output","call_id":"shared","tools":[]},
	  {"type":"function_call_output","call_id":"shared","output":"ordinary result"}
	]`),
	)
	wire = translateToolSearchRequest(t, request)
	if gjson.GetBytes(wire, "messages.#").Int() != 2 ||
		gjson.GetBytes(wire, "messages.0.tool_calls.0.function.name").String() != "tool_search" ||
		gjson.GetBytes(wire, "messages.1.content").String() != "ordinary result" {
		t.Fatalf("search stole an ordinary call's result: %s", wire)
	}

	request = []byte(`{"tools":[{"type":"tool_search","execution":"server"},{"type":"web_search"}],"input":[
	  {"type":"message","role":"user","content":"hello"},
	  {"type":"tool_search_call","execution":"server","call_id":"hosted","arguments":{"query":"tea"}},
	  {"type":"tool_search_output","execution":"server","call_id":"hosted","tools":[{"type":"function",` +
		`"name":"hidden"}]}
	]}`)
	wire = translateToolSearchRequest(t, request)
	if gjson.GetBytes(wire, "tools").Exists() || gjson.GetBytes(wire, "messages.#").Int() != 1 {
		t.Fatalf("hosted search entered client bridge: %s", wire)
	}
}
