package responses_test

import (
	"bytes"
	"slices"
	"strings"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	_ "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/antigravity/openai/responses"
	translatorcommon "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/common"
	_ "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/gemini-cli/openai/responses"
	_ "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/gemini/openai/responses"
	sdk "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const toolSearchWireModel = "gemini-3.1-flash-image"

func searchWireRequest(t *testing.T, route sdk.Format, body []byte) ([]byte, gjson.Result) {
	t.Helper()
	translated, err := sdk.TranslateRequestChecked(
		t.Context(), sdk.FormatOpenAIResponse, route, toolSearchWireModel, body, true,
	)
	if err != nil {
		t.Fatal(err)
	}
	wire := gjson.ParseBytes(translated)
	if route != sdk.FormatGemini {
		wire = wire.Get("request")
	}
	if !wire.Get("contents").IsArray() {
		t.Fatalf("missing translated contents: %s", translated)
	}
	return translated, wire
}

func searchWireEvents(t *testing.T, route sdk.Format, request, translated, raw []byte) []gjson.Result {
	t.Helper()
	var state any
	var events []gjson.Result
	for _, chunk := range [][]byte{append([]byte("data: "), raw...), []byte("data: [DONE]")} {
		for _, frame := range sdk.TranslateStream(
			t.Context(), route, sdk.FormatOpenAIResponse, toolSearchWireModel, request, translated, chunk, &state,
		) {
			_, data, found := bytes.Cut(frame, []byte("\ndata: "))
			if !found || !gjson.ValidBytes(bytes.TrimSpace(data)) {
				t.Fatalf("expected a JSON SSE frame, got %q", frame)
			}
			events = append(events, gjson.ParseBytes(bytes.TrimSpace(data)))
		}
	}
	return events
}

func TestGeminiCustomToolPreservesGrammar(t *testing.T) {
	body := []byte(`{"input":"Hello","tools":[{"type":"custom","name":"query","description":"SQL",
		"format":{"type":"grammar","syntax":"lark","definition":"start: QUERY"}},
		{"type":"custom","name":"apply_patch","description":"patch",
		"format":{"type":"grammar","definition":"start: PATCH"}}]}`)
	_, wire := searchWireRequest(t, sdk.FormatGemini, body)
	tools := wire.Get("tools.0.functionDeclarations")
	description := tools.Get("0.description").String()
	patch := tools.Get("1.description").String()
	if !strings.Contains(description, "SQL") || !strings.Contains(description, "lark") ||
		!strings.Contains(description, "start: QUERY") || !strings.HasPrefix(patch, "patch") ||
		!strings.Contains(patch, "Original patch grammar:") || strings.Count(patch, "start: PATCH") != 1 {
		t.Fatalf("wrong custom tool descriptions: %s", tools.Raw)
	}
}

func TestRegisteredGeminiResponsesClientToolSearchRoundTrip(t *testing.T) {
	const base = `{
		"tools":[
			{"type":"function","name":"catalog","description":"Eager catalog"},
			{"type":"tool_search","execution":"client","description":"Find catalog tools",` +
		`"parameters":{"type":"object","properties":{"term":{"type":"string"}},"required":["term"]}},
			{"type":"function","name":"tool_search","description":"Ordinary catalog lookup"},
			{"type":"namespace","name":"archive","tools":[{"type":"custom","name":"draft","defer_loading":true}]},
			{"type":"function","name":"deferred","defer_loading":true}
		],
		"tool_choice":{"type":"tool_search"},
		"input":"find a tool"
	}`
	for _, route := range []sdk.Format{sdk.FormatGemini, sdk.FormatAntigravity, sdk.FormatGeminiCLI} {
		t.Run(
			route.String(), func(t *testing.T) {
				request := []byte(base)
				translated, wire := searchWireRequest(t, route, request)
				declarations := wire.Get("tools.0.functionDeclarations")
				searchName := declarations.Get("1.name").String()
				if declarations.Get("#").Int() != 3 || declarations.Get("0.name").String() != "catalog" ||
					searchName == "" ||
					searchName == "tool_search" || declarations.Get("2.name").String() != "tool_search" ||
					declarations.Get("1.description").String() != "Find catalog tools" ||
					declarations.Get("1.parametersJsonSchema.required.0").String() != "term" ||
					declarations.Get("1.parametersJsonSchema.properties.query").Exists() {
					t.Fatalf("search and ordinary declarations: %s", wire.Raw)
				}
				if wire.Get("toolConfig.functionCallingConfig.mode").String() != "ANY" ||
					wire.Get("toolConfig.functionCallingConfig.allowedFunctionNames.0").String() != searchName {
					t.Fatalf("search choice did not select the shim: %s", wire.Raw)
				}

				provider := []byte(`{"responseId":"sample","candidates":[{"content":{"role":"model","parts":[
				{"functionCall":{"name":"","id":"call_find","args":{"term":"tea"}}},
				{"functionCall":{"name":"tool_search","id":"call_catalog","args":{"term":"sugar"}}}
			]},"finishReason":"STOP"}]}`)
				provider, _ = sjson.SetBytes(provider, "candidates.0.content.parts.0.functionCall.name", searchName)
				if route != sdk.FormatGemini {
					provider, _ = sjson.SetRawBytes([]byte(`{}`), "response", provider)
				}
				var added, done, ordinary, terminal gjson.Result
				for _, event := range searchWireEvents(t, route, request, translated, provider) {
					kind := event.Get("type").String()
					item := event.Get("item")
					switch {
					case kind == "response.output_item.added" && item.Get("call_id").String() == "call_find":
						added = item
					case kind == "response.output_item.done" && item.Get("call_id").String() == "call_find":
						done = item
					case kind == "response.output_item.done" && item.Get("call_id").String() == "call_catalog":
						ordinary = item
					case kind == "response.completed":
						terminal = event.Get("response.output.0")
					case strings.HasPrefix(
						kind, "response.function_call_arguments.",
					) && event.Get("item_id").String() != "fc_call_catalog":
						t.Fatalf("search emitted ordinary function arguments: %s", event.Raw)
					}
				}
				if added.Get("status").String() != "in_progress" || added.Get("id").String() != "tsc_call_find" ||
					added.Get("arguments.term").
						String() !=
						"tea" || done.Get("id").String() != added.Get("id").String() ||
					done.Get("type").String() != "tool_search_call" || done.Get("execution").String() != "client" ||
					done.Get("status").String() != "completed" || done.Get("arguments.term").String() != "tea" ||
					done.Get("name").Exists() || done.Raw != terminal.Raw {
					t.Fatalf(
						"inconsistent search events: added=%s done=%s terminal=%s", added.Raw, done.Raw, terminal.Raw,
					)
				}
				if ordinary.Get("name").String() != "tool_search" || ordinary.Get("type").String() != "function_call" ||
					ordinary.Get("id").String() != "fc_call_catalog" || ordinary.Get("arguments").Type != gjson.String {
					t.Fatalf("ordinary call lost its identity: %s", ordinary.Raw)
				}
				nonStream := sdk.TranslateNonStream(
					t.Context(), route, sdk.FormatOpenAIResponse, toolSearchWireModel, request, translated, provider,
					nil,
				)
				if gjson.GetBytes(nonStream, "output.0").Raw != done.Raw || gjson.GetBytes(
					nonStream, "output.1",
				).Raw != ordinary.Raw {
					t.Fatalf("nonstream output differs from completed items: %s", nonStream)
				}

				history := `[
				{"role":"user","content":"find a tool"},` + done.Raw + `,` + ordinary.Raw + (`,
				{"type":"function_call_output","call_id":"call_catalog","output":"ordinary catalog result"},
				{"type":"tool_search_output","execution":"client","call_id":"call_find","status":"completed","tools":[
					{"type":"namespace","name":"fixture","tools":[{"type":"function","name":"ping",` +
					`"defer_loading":true}]},
					{"type":"function","name":"catalog","description":"Lower priority"},
					{"type":"function","name":"apply_patch","description":"Ordinary function"},
					{"type":"namespace","name":"protected","tools":[{"type":"custom","name":"apply_patch"}]}
				]},
				{"type":"custom_tool_call","name":"draft","call_id":"call_old","input":"a saved note"},
				{"type":"custom_tool_call_output","call_id":"call_old","output":"saved"},
				{"type":"function_call","name":"ping","namespace":"fixture","call_id":"call_ping","arguments":"{}"},
				{"type":"function_call_output","call_id":"call_ping","output":"pong"}
			]`)
				replay, _ := sjson.SetRawBytes(request, "input", []byte(history))
				replayTranslated, replayWire := searchWireRequest(t, route, replay)
				declared := replayWire.Get("tools.0.functionDeclarations")
				if got := strings.Join(
					searchWireNames(declared), ",",
				); got != "catalog,"+searchName+",tool_search,fixture__ping,apply_patch" ||
					declared.Get("0.description").String() != "Eager catalog" {
					t.Fatalf("discovered names or priority: %s", declared.Raw)
				}
				calls, results := searchWireHistory(replayWire)
				if calls["call_find"].Get(
					"name",
				).String() != searchName || calls["call_find"].Get("args.term").String() != "tea" ||
					results["call_find"].Get("name").String() != searchName ||
					calls["call_catalog"].Get("name").String() != "tool_search" ||
					results["call_catalog"].Get("response.result").String() != "ordinary catalog result" ||
					calls["call_old"].Get("name").String() != "archive__draft" ||
					calls["call_old"].Get("args.input").String() != "a saved note" ||
					results["call_old"].Get("response.result").String() != "saved" ||
					calls["call_ping"].Get("name").String() != "fixture__ping" ||
					results["call_ping"].Get("response.result").String() != "pong" {
					t.Fatalf("replayed calls and results: %s", replayWire.Get("contents").Raw)
				}
				summary := gjson.Parse(results["call_find"].Get("response.result").String())
				if summary.Get("status").String() != "completed" || summary.Get("tools.#").Int() != 3 ||
					summary.Get("tools.0").
						String() !=
						"fixture__ping" || summary.Get("tools.1").String() != "catalog" ||
					summary.Get("tools.2").String() != "apply_patch" {
					t.Fatalf("search result must list only available wire names: %s", summary.Raw)
				}

				discoveredProvider := []byte(
					(`{"candidates":[{"content":{"parts":[{"functionCall":{"id":"next_ping",` +
						`"name":"fixture__ping","args":{}}}]},"finishReason":"STOP"}]}`),
				)
				if route != sdk.FormatGemini {
					discoveredProvider, _ = sjson.SetRawBytes([]byte(`{}`), "response", discoveredProvider)
				}
				discoveredOutput := sdk.TranslateNonStream(
					t.Context(), route, sdk.FormatOpenAIResponse, toolSearchWireModel, replay, replayTranslated,
					discoveredProvider, nil,
				)
				if item := gjson.GetBytes(discoveredOutput, "output.0"); item.Get("name").String() != "ping" ||
					item.Get("namespace").String() != "fixture" || item.Get("type").String() != "function_call" {
					t.Fatalf("discovered tool namespace was lost: %s", discoveredOutput)
				}
			},
		)
	}
}

func searchWireNames(declarations gjson.Result) []string {
	var names []string
	for _, tool := range declarations.Array() {
		names = append(names, tool.Get("name").String())
	}
	return names
}

func searchWireHistory(wire gjson.Result) (map[string]gjson.Result, map[string]gjson.Result) {
	calls, results := make(map[string]gjson.Result), make(map[string]gjson.Result)
	for _, content := range wire.Get("contents").Array() {
		for _, part := range content.Get("parts").Array() {
			if call := part.Get("functionCall"); call.Exists() {
				calls[call.Get("id").String()] = call
			}
			if result := part.Get("functionResponse"); result.Exists() {
				results[result.Get("id").String()] = result
			}
		}
	}
	return calls, results
}

func TestRegisteredGeminiResponsesClientToolSearchDeclarationBoundaries(t *testing.T) {
	for _, tools := range []string{"", `,{"type":"tool_search"}`, `,{"type":"tool_search","execution":"server"}`} {
		request := []byte(
			(`{"tools":[{"type":"function","name":"tool_search"},{"type":"function",` +
				`"name":"deferred","defer_loading":true}`) + tools + (`],
		"tool_choice":{"type":"tool_search"},"input":[{"role":"user","content":"catalog"},
		{"type":"tool_search_call","execution":"server","call_id":"hosted_only","arguments":{"query":"weather"}},
		{"type":"tool_search_output","execution":"server","call_id":"hosted_only","tools":[{"type":"function",` +
				`"name":"server_only"}]}]}`),
		)
		translated, wire := searchWireRequest(t, sdk.FormatGemini, request)
		if !slices.Equal(
			searchWireNames(wire.Get("tools.0.functionDeclarations")), []string{"tool_search", "deferred"},
		) ||
			wire.Get("toolConfig.functionCallingConfig").Exists() || wire.Get("contents.#").Int() != 1 {
			t.Fatalf("hosted search changed the ordinary request: %s", wire.Raw)
		}
		provider := []byte(
			(`{"candidates":[{"content":{"parts":[{"functionCall":{"name":"tool_search","id":"ordinary","args":{}` +
				`}}]},"finishReason":"STOP"}]}`),
		)
		out := sdk.TranslateNonStream(
			t.Context(), sdk.FormatGemini, sdk.FormatOpenAIResponse, toolSearchWireModel, request, translated, provider,
			nil,
		)
		if item := gjson.GetBytes(
			out, "output.0",
		); item.Get("type").String() != "function_call" || item.Get("id").String() != "fc_ordinary" {
			t.Fatalf("undeclared shim reclassified an ordinary call: %s", out)
		}
	}
}

func TestRegisteredGeminiResponsesClientToolSearchOptIn(t *testing.T) {
	request := []byte(
		`{"tools":[{"type":"tool_search","execution":"client"},{"type":"function","name":"deferred",` +
			`"defer_loading":true}],
	"input":[{"type":"tool_search_output","execution":"client","call_id":"search","tools":[{` +
			`"type":"function","name":"new_tool"}]}]}`,
	)
	legacy := translatorcommon.NewResponsesToolIdentity(request).Declarations()
	if len(legacy) != 1 || legacy[0].Name != "deferred" || legacy[0].Kind != translatorcommon.ResponsesFunctionTool {
		t.Fatalf("search changed callers that did not opt in: %+v", legacy)
	}
	_, wire := searchWireRequest(t, sdk.FormatGemini, request)
	if !slices.Equal(searchWireNames(wire.Get("tools.0.functionDeclarations")), []string{"tool_search", "new_tool"}) {
		t.Fatalf("registered Gemini request did not opt in: %s", wire.Raw)
	}
}

func TestRegisteredGeminiResponsesClientToolSearchKeepsOrdinaryWireNames(t *testing.T) {
	for _, name := range []string{"tool_search", "tool search"} {
		request := []byte(
			`{"tools":[{"type":"function","name":"` + name + `"},{"type":"tool_search","execution":"client"}],
		"tool_choice":{"type":"function","name":"` + name + `"},"input":"catalog"}`,
		)
		_, wire := searchWireRequest(t, sdk.FormatGemini, request)
		declarations := wire.Get("tools.0.functionDeclarations")
		if declarations.Get("0.name").String() != "tool_search" ||
			declarations.Get("1.name").String() == "tool_search" ||
			wire.Get("toolConfig.functionCallingConfig.allowedFunctionNames.0").String() != "tool_search" {
			t.Fatalf("client search changed the ordinary tool name or selection: %s", wire.Raw)
		}
	}
}

func TestRegisteredGeminiResponsesClientToolSearchKeepsHistoryCallKinds(t *testing.T) {
	request := []byte(
		`{"tools":[{"type":"function","name":"tool_search"},{"type":"tool_search","execution":"client"}],"input":[
		{"role":"user","content":"look up and search the catalog"},
		{"type":"function_call","name":"tool_search","call_id":"earlier","arguments":"{}"},
		{"type":"function_call_output","call_id":"earlier","output":"ordinary result"},
		{"type":"tool_search_call","execution":"client","call_id":"earlier","arguments":{"query":"find tools"}},
		{"type":"tool_search_output","execution":"client","call_id":"earlier","tools":[]}
	]}`)
	for _, route := range []sdk.Format{sdk.FormatGemini, sdk.FormatAntigravity, sdk.FormatGeminiCLI} {
		t.Run(
			route.String(), func(t *testing.T) {
				_, wire := searchWireRequest(t, route, request)
				var results []gjson.Result
				for _, content := range wire.Get("contents").Array() {
					for _, part := range content.Get("parts").Array() {
						if result := part.Get("functionResponse"); result.Exists() {
							results = append(results, result)
						}
					}
				}
				shim := wire.Get("tools.0.functionDeclarations.1.name").String()
				if len(results) != 2 || results[0].Get("name").String() != "tool_search" ||
					results[0].Get("response.result").String() != "ordinary result" ||
					results[1].Get("name").String() != shim ||
					!gjson.Parse(results[1].Get("response.result").String()).Get("tools").IsArray() {
					t.Fatalf("ordinary and search results with reused history ID: %s", wire.Raw)
				}
			},
		)
	}
}

func TestRegisteredGeminiResponsesClientToolSearchHistoryOnly(t *testing.T) {
	request := []byte(`{"input":[
		{"type":"tool_search_call","call_id":"earlier","arguments":"{\"query\":\"old\"}"},
		{"type":"tool_search_output","call_id":"earlier","tools":[{"type":"namespace","name":"notes",` +
		`"tools":[{"type":"function","name":"tool_search"}]}]},
		{"type":"tool_search_call","execution":"client","call_id":"none","arguments":{"query":"none"}},
		{"type":"tool_search_output","execution":"client","call_id":"none","status":"failed","error":{` +
		`"message":"No results"},"tools":[]}
	]}`)
	translated, wire := searchWireRequest(t, sdk.FormatGemini, request)
	if !slices.Equal(searchWireNames(wire.Get("tools.0.functionDeclarations")), []string{"notes__tool_search"}) {
		t.Fatalf("history should not redeclare the search shim: %s", wire.Raw)
	}
	calls, outputs := searchWireHistory(wire)
	for _, id := range []string{"earlier", "none"} {
		if calls[id].Get("name").String() != "tool_search" || outputs[id].Get("name").String() != "tool_search" {
			t.Fatalf("search history confused with a namespace alias: %s", wire.Raw)
		}
	}
	failure := gjson.Parse(outputs["none"].Get("response.result").String())
	if calls["earlier"].Get("args.query").String() != "old" || failure.Get("status").String() != "failed" ||
		!failure.Get("tools").
			IsArray() ||
		failure.Get("tools.#").Int() != 0 || failure.Get("error.message").String() != "No results" {
		t.Fatalf("history args or search failure were lost: %s", wire.Raw)
	}
	provider := []byte(
		(`{"candidates":[{"content":{"parts":[{"functionCall":{"name":"tool_search","id":"new_call","args":{}}}]}` +
			`,"finishReason":"STOP"}]}`),
	)
	out := sdk.TranslateNonStream(
		t.Context(), sdk.FormatGemini, sdk.FormatOpenAIResponse, toolSearchWireModel, request, translated, provider,
		nil,
	)
	if item := gjson.GetBytes(
		out, "output.0",
	); item.Get("type").String() != "function_call" || item.Get("id").String() != "fc_new_call" {
		t.Fatalf("history alone must not classify new calls as client search: %s", out)
	}
}

func TestRegisteredGeminiResponsesClientToolSearchAndNativeWebSearch(t *testing.T) {
	request := []byte(`{"tools":[{"type":"web_search"}],"input":[
		{"type":"additional_tools","tools":[{"type":"tool_search","execution":"client"}]},
		{"role":"user","content":"find a tool or search the web"}
	]}`)
	geminiRequest, gemini := searchWireRequest(t, sdk.FormatGemini, request)
	if !gemini.Get("tools.0.googleSearch").Exists() ||
		gemini.Get("tools.1.functionDeclarations.0.name").String() != "tool_search" ||
		gemini.Get("tools.1.functionDeclarations.0.parametersJsonSchema.required.0").String() != "query" ||
		!gemini.Get("toolConfig.includeServerSideToolInvocations").Bool() {
		t.Fatalf("Gemini mixed tools: %s", gemini.Raw)
	}
	_, cli := searchWireRequest(t, sdk.FormatGeminiCLI, request)
	if cli.Get("toolConfig.includeServerSideToolInvocations").Exists() ||
		cli.Get("tools.1.functionDeclarations.0.name").String() != "tool_search" {
		t.Fatalf("CLI tool envelope: %s", cli.Raw)
	}
	enabled := true
	envelope := sdk.TranslateRequestEnvelope(
		t.Context(), sdk.FormatOpenAIResponse, sdk.FormatAntigravity, sdk.RequestEnvelope{
			Body: request, Model: toolSearchWireModel, Stream: true,
			ModelInfo: &registry.ModelInfo{
				ID: toolSearchWireModel, NativeCapabilities: &registry.NativeCapabilities{WebSearch: &enabled},
			},
		},
	)
	if envelope.Err != nil || gjson.GetBytes(envelope.Body, "requestType").String() == "web_search" ||
		gjson.GetBytes(envelope.Body, "request.tools.#").Int() != 1 ||
		gjson.GetBytes(envelope.Body, "request.tools.0.functionDeclarations.0.name").String() != "tool_search" ||
		gjson.GetBytes(envelope.Body, "request.toolConfig.includeServerSideToolInvocations").Exists() {
		t.Fatalf(
			"Antigravity must retain client search on the chat envelope: %s, error %v", envelope.Body, envelope.Err,
		)
	}

	provider := []byte(`{"responseId":"resp_mixed","candidates":[{
		"content":{"parts":[{"functionCall":{"name":"tool_search","id":"call_find","args":{"query":"tea"}}}]},
		"groundingMetadata":{"webSearchQueries":["tea market"],"groundingChunks":[{"web":{` +
		`"uri":"https://example.com/tea","title":"Tea"}}]},
		"finishReason":"STOP"
	}]}`)
	for _, event := range searchWireEvents(t, sdk.FormatGemini, request, geminiRequest, provider) {
		if event.Get("type").String() != "response.completed" {
			continue
		}
		output := event.Get("response.output")
		if output.Get(`#(type=="web_search_call").id`).String() != "ws_mixed" ||
			output.Get(`#(type=="tool_search_call").id`).String() != "tsc_call_find" {
			t.Fatalf("web search and client search identities must remain distinct: %s", output.Raw)
		}
		return
	}
	t.Fatal("Gemini mixed stream did not complete")
}

func TestRegisteredGeminiResponsesClientToolSearchWithDeclaredPatch(t *testing.T) {
	request := []byte(
		`{"tools":[{"type":"tool_search","execution":"client"},{"type":"custom","name":"apply_patch"}],"input":[
		{"role":"user","content":"list sample tools"},
		{"type":"tool_search_call","execution":"client","call_id":"search","arguments":{"query":"notes"}},
		{"type":"tool_search_output","execution":"client","call_id":"search","tools":[{` +
			`"type":"function","name":"sample_note"}]}
	]}`,
	)
	const response = `{"candidates":[{"content":{"parts":[
		{"functionCall":{"name":"tool_search","id":"more","args":{"query":"samples"}}},
		{"functionCall":{"name":"sample_note","id":"note","args":{}}},
		{"functionCall":{"name":"apply_patch","id":"patch","args":{"input":"*** Begin Patch\n*** Add ` +
		`File: sample.txt\n+sample\n*** End Patch"}}}
	]},"finishReason":"STOP"}]}`
	for _, route := range []sdk.Format{sdk.FormatGemini, sdk.FormatAntigravity, sdk.FormatGeminiCLI} {
		t.Run(
			route.String(), func(t *testing.T) {
				translated, _ := searchWireRequest(t, route, request)
				check := func(t *testing.T, provider []byte, wantDiscovery bool) {
					t.Helper()
					if route != sdk.FormatGemini {
						provider, _ = sjson.SetRawBytes([]byte(`{}`), "response", provider)
					}
					var terminal gjson.Result
					for _, event := range searchWireEvents(t, route, request, translated, provider) {
						switch event.Get("type").String() {
						case "response.completed", "response.failed":
							terminal = event
						}
					}
					output := terminal.Get("response.output")
					patch := output.Get(`#(call_id=="patch")`)
					discovered := output.Get(`#(call_id=="note")`)
					if terminal.Get("type").String() != "response.completed" ||
						output.Get("0.type").String() != "tool_search_call" ||
						discovered.Exists() != wantDiscovery ||
						(wantDiscovery && discovered.Get("name").String() != "sample_note") ||
						patch.Get("type").String() != "custom_tool_call" ||
						!strings.Contains(
							patch.Get("input").String(), "+sample",
						) {
						t.Fatalf("search, discovery, and declared patch identities: %s", terminal.Raw)
					}
					nonStream := sdk.TranslateNonStream(
						t.Context(), route, sdk.FormatOpenAIResponse, toolSearchWireModel, request, translated,
						provider, nil,
					)
					if gjson.GetBytes(nonStream, "output").Raw != output.Raw {
						t.Fatalf("nonstream search, discovery, and patch output: %s", nonStream)
					}
				}
				t.Run(
					"declared", func(t *testing.T) {
						provider, _ := sjson.DeleteBytes([]byte(response), "candidates.0.content.parts.1")
						check(t, provider, false)
					},
				)
				t.Run("discovered", func(t *testing.T) { check(t, []byte(response), true) })
			},
		)
	}
}

func TestRegisteredGeminiResponsesClientToolSearchIncompleteArguments(t *testing.T) {
	request := []byte(`{"tools":[{"type":"tool_search","execution":"client"}],"input":"find a tool"}`)
	translated, _ := searchWireRequest(t, sdk.FormatGemini, request)
	provider := []byte(
		(`{"candidates":[{"content":{"parts":[{"functionCall":{"name":"tool_search","id":"partial","args":[]}}]},` +
			`"finishReason":"STOP"}]}`),
	)
	var done, terminal gjson.Result
	for _, event := range searchWireEvents(t, sdk.FormatGemini, request, translated, provider) {
		switch event.Get("type").String() {
		case "response.output_item.done":
			done = event.Get("item")
		case "response.completed":
			terminal = event.Get("response.output.0")
		}
	}
	nonStream := sdk.TranslateNonStream(
		t.Context(), sdk.FormatGemini, sdk.FormatOpenAIResponse, toolSearchWireModel, request, translated, provider,
		nil,
	)
	if done.Get("type").String() != "tool_search_call" || done.Get("status").String() != "incomplete" ||
		!done.Get("arguments").IsObject() || done.Raw != terminal.Raw || done.Raw != gjson.GetBytes(
		nonStream, "output.0",
	).Raw {
		t.Fatalf(
			"incomplete argument item differs by response path: done=%s terminal=%s nonstream=%s", done.Raw,
			terminal.Raw, nonStream,
		)
	}
}
