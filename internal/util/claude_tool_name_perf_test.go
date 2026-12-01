package util_test

import (
	"bytes"
	"fmt"
	"slices"
	"strings"
	"testing"

	_ "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func TestClaudeToolNameIndexKeepsReplyIdentity(t *testing.T) {
	raw := []byte(`{
		"messages":[{"role":"assistant","content":[
			{"type":"tool_use","id":"synthetic-call","name":"PreviousTool","input":{}}
		]}],
		"tools":[{"name":"Read"},{"name":"read"},{"name":"_Lookup"},{"name":"_Lookup"}]
	}`)
	names := util.ToolNameMapFromClaudeRequest(raw)
	for _, pair := range [][2]string{
		{"Read", "Read"}, {"read", "read"}, {"READ", "READ"}, {"__read", "__read"},
		{"lookup", "_Lookup"}, {"_LOOKUP", "_Lookup"}, {"unknown", "unknown"}, {"previoustool", "previoustool"},
	} {
		if got := util.MapToolName(names, pair[0]); got != pair[1] {
			t.Errorf("MapToolName(%q) = %q, want %q", pair[0], got, pair[1])
		}
	}
}

func TestClaudeToolNameIndexDetachesFromLongRequest(t *testing.T) {
	raw := []byte(`{"messages":[{"role":"user","content":"` + strings.Repeat("Synthetic text. ", 1<<16) +
		`"}],"tools":[{"name":"Retrieve"}]}`)
	first := util.ToolNameMapFromClaudeRequest(raw)
	second := util.ToolNameMapFromClaudeRequest(raw)
	clear(raw)
	if got := util.MapToolName(first, "__retrieve"); got != "Retrieve" {
		t.Fatalf("detached name = %q, want Retrieve", got)
	}
	first["retrieve"] = "Different"
	if got := util.MapToolName(second, "__retrieve"); got != "Retrieve" {
		t.Fatalf("independent request map changed to %q", got)
	}
}

func TestGeminiSDKPreservesExactClaudeToolNameWhenCaseCollides(t *testing.T) {
	ctx := sdktranslator.WithPluginHooks(t.Context(), nil)
	const model = "synthetic-gemini"
	raw := []byte(`{"messages":[{"role":"user","content":"read"}],"tools":[
		{"name":"Read","input_schema":{"type":"object","properties":{}}},
		{"name":"read","input_schema":{"type":"object","properties":{}}}
	]}`)
	request, err := sdktranslator.TranslateRequestChecked(
		ctx, sdktranslator.FormatClaude, sdktranslator.FormatGemini, model, raw, false,
	)
	if err != nil {
		t.Fatal(err)
	}
	declared := gjson.GetBytes(request, "tools.0.functionDeclarations.#.name").Array()
	if len(declared) != 2 || declared[0].String() != "Read" || declared[1].String() != "read" {
		t.Fatalf("provider declarations = %v", declared)
	}
	response := []byte(`{"candidates":[{"content":{"role":"model","parts":[
		{"functionCall":{"name":"read","id":"synthetic-call","args":{}}}
	]},"finishReason":"STOP"}]}`)
	var state any
	result := sdktranslator.TranslateNonStream(
		ctx, sdktranslator.FormatGemini, sdktranslator.FormatClaude, model, raw, request, response, &state,
	)
	if err := sdktranslator.ResponseTranslationError(&state); err != nil {
		t.Fatal(err)
	}
	if got := gjson.GetBytes(result, "content.0.name").String(); got != "read" {
		t.Fatalf("selected read became %q: %s", got, result)
	}
}

func TestClaudeDeferredToolsFollowActualRequest(t *testing.T) {
	const model = "synthetic-tool-history"
	original := []byte(`{
		"stream":true,"tools":[
			{"name":"Open_Item","defer_loading":true,"input_schema":{"type":"object"}},
			{"name":"READ","input_schema":{"type":"object"}},
			{"name":"read","defer_loading":true,"input_schema":{"type":"object"}},
			{"name":"Gone","defer_loading":true,"input_schema":{"type":"object"}},
			{"name":"Flip","description":"old","input_schema":{"type":"object"}},
			{"name":"ReadBoth","input_schema":{"type":"object"}},
			{"name":"readBoth","input_schema":{"type":"object"}},
			{"name":"tool_search","type":"custom","input_schema":{"type":"object"}},
			{"name":"ServerSearch","type":"tool_search_tool_regex_20251119","input_schema":{"type":"object"}}
		],"messages":[
			{"role":"user","content":[{"type":"text","text":"lookup"},
				{"type":"tool_addition","tool":{"type":"tool_definition","definition":{` +
		`"name":"Fake","input_schema":{"type":"object"}}}}]},
			{"role":"system","content":[
				{"type":"tool_addition","tool":{"type":"tool_reference","name":"Open_Item"}},
				{"type":"tool_addition","tool":{"type":"tool_reference","name":"Gone"}},
				{"type":"tool_addition","tool":{"type":"tool_reference","name":"ServerSearch"}},
				{"type":"tool_addition","tool":{"type":"tool_reference","name":"unknown"}},
				{"type":"tool_removal","tool":{"type":"tool_reference","name":"Flip"}},
				{"type":"tool_addition","tool":{"type":"tool_definition","definition":{` +
		`"name":"Flip","description":"current","input_schema":{"type":"object"}}}},
				{"type":"tool_addition","tool":{"type":"tool_definition","definition":{` +
		`"name":"InlineTool","input_schema":{"type":"object"}}}}
			]},
			{"role":"assistant","content":[{"type":"tool_use","name":"Gone","id":"call-history",` +
		`"input":{"q":"prior"}}]},
			{"role":"system","content":[{"type":"tool_removal","tool":{"type":"tool_reference","name":"Gone"}}]},
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"call-history","content":"example result"}]}
		]
	}`)
	ctx := sdktranslator.WithPluginHooks(t.Context(), nil)
	for _, format := range []sdktranslator.Format{sdktranslator.FormatGemini, sdktranslator.FormatOpenAI} {
		t.Run(
			string(format), func(t *testing.T) {
				request, err := sdktranslator.TranslateRequestChecked(
					ctx, sdktranslator.FormatClaude, format, model, original, true,
				)
				if err != nil {
					t.Fatal(err)
				}
				declarations, namePath, descriptionPath := gjson.GetBytes(
					request, "tools.0.functionDeclarations",
				), "name", "description"
				if format == sdktranslator.FormatGemini {
					call := gjson.GetBytes(request, "contents.1.parts.0.functionCall")
					result := gjson.GetBytes(request, "contents.2.parts.0.functionResponse")
					if call.Get("name").String() != "Gone" || result.Get("name").String() != "Gone" ||
						call.Get("id").String() != "call-history" || result.Get("id").String() != "call-history" {
						t.Fatalf("removed tool lost its historical pairing: %s", request)
					}
				} else {
					declarations, namePath, descriptionPath = gjson.GetBytes(
						request, "tools",
					), "function.name", "function.description"
					call := gjson.GetBytes(request, "messages.1.tool_calls.0")
					result := gjson.GetBytes(request, "messages.2")
					if call.Get("function.name").String() != "Gone" || result.Get("name").String() != "Gone" ||
						call.Get(
							"id").String() != "call-history" || result.Get("tool_call_id").String() != "call-history" {
						t.Fatalf("removed tool lost its historical pairing: %s", request)
					}
				}
				var names []string
				for _, decl := range declarations.Array() {
					name := decl.Get(namePath).String()
					names = append(names, name)
					if name == "Flip" && decl.Get(descriptionPath).String() != "current" {
						t.Fatalf("inline replacement not sent: %s", decl.Raw)
					}
				}
				wantNames := []string{"Open_Item", "READ", "Flip", "ReadBoth", "readBoth", "tool_search", "InlineTool"}
				if !slices.Equal(names, wantNames) {
					t.Fatalf("sent declarations = %v, want %v: %s", names, wantNames, request)
				}
				withoutTools, err := sjson.DeleteBytes(request, "tools")
				if err != nil {
					t.Fatal(err)
				}
				for _, tc := range []struct {
					wire, name   string
					withoutTools bool
				}{
					{"open_item", "Open_Item", false}, {"inlinetool", "InlineTool", false},
					{"rEaD", "READ", false}, {"read", "read", false}, {"READBOTH", "READBOTH", false},
					{"gone", "gone", false}, {"serversEarch", "serversEarch", false},
					{"open_item", "open_item", true},
				} {
					sent := request
					if tc.withoutTools {
						sent = withoutTools
					}
					var body, frame string
					if format == sdktranslator.FormatGemini {
						body = fmt.Sprintf(
							(`{"candidates":[{"content":{"parts":[{"functionCall":{"id":"new-call","name":%q,` +
								`"args":{}}}]},"finishReason":"STOP"}]}`),
							tc.wire,
						)
						frame = body
					} else {
						body = fmt.Sprintf(
							(`{"id":"new-message","choices":[{"message":{"tool_calls":[{"id":"new-call",` +
								`"type":"function","function":{"name":%q,"arguments":"{}"}}]},` +
								`"finish_reason":"tool_calls"}]}`),
							tc.wire,
						)
						frame = fmt.Sprintf(
							(`data: {"id":"new-message","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,` +
								`"id":"new-call","type":"function","function":{"name":%q,"arguments":"{}"}}]},` +
								`"finish_reason":"tool_calls"}]}`),
							tc.wire,
						)
					}
					var state any
					result := sdktranslator.TranslateNonStream(
						ctx, format, sdktranslator.FormatClaude, model, original, sent, []byte(body), &state,
					)
					if name := gjson.GetBytes(result, "content.0.name").String(); name != tc.name {
						t.Fatalf("non-stream wire name %q became %q, want %q: %s", tc.wire, name, tc.name, result)
					}
					state = nil
					chunks := sdktranslator.TranslateStream(
						ctx, format, sdktranslator.FormatClaude, model, original, sent, []byte(frame), &state,
					)
					chunks = append(
						chunks, sdktranslator.TranslateStream(
							ctx, format, sdktranslator.FormatClaude, model, original, sent, []byte("data: [DONE]"),
							&state,
						)...,
					)
					output := string(bytes.Join(chunks, nil))
					name := ""
					for _, event := range claudeProjectionEvents(output) {
						if event.Get("content_block.type").String() == "tool_use" {
							name = event.Get("content_block.name").String()
						}
					}
					if name != tc.name {
						t.Fatalf("stream wire name %q became %q, want %q: %s", tc.wire, name, tc.name, output)
					}
				}
			},
		)
	}
}
