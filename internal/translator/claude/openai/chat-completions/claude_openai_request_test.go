package chat_completions

import (
	"strings"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	translatorcommon "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/common"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
)

func TestRegisteredChatClaudeStructuredOutput(t *testing.T) {
	const schema = `{ "type":"object", "properties":{"code":{"const":9007199254740993}}, "additionalProperties":false }`
	for _, test := range []struct {
		name, format, wantPrompt string
		capable, wantNative      bool
	}{
		{
			"selected native",
			`{"type":"json_schema","json_schema":{"name":"answer","description":"Use the label.","schema":` +
				schema + `}}`,
			"Schema Name: answer\nSchema Description: Use the label.", true, true,
		},
		{"unbound model name", `{"type":"json_schema","json_schema":{"schema":` + schema + `}}`, schema, false, false},
		{
			"strict false", `{"type":"json_schema","json_schema":{"strict":false,"schema":` + schema + `}}`, schema,
			true, false,
		},
		{
			"invalid schema", `{"type":"json_schema","json_schema":{"schema":null},"schema":` + schema + `}`,
			"JSON Schema:\nnull", true, false,
		},
		{"json object", `{"type":"json_object"}`, "valid JSON object", true, false},
	} {
		t.Run(
			test.name, func(t *testing.T) {
				ctx := t.Context()
				if test.capable {
					ctx = translatorcommon.WithClaudeStructuredOutput(
						ctx, &translatorcommon.ClaudeStructuredOutput{Native: true},
					)
				}
				payload := []byte(
					(`{"messages":[{"role":"system","content":"Caller instruction"},{` +
						`"role":"user","content":"Test"}],"response_format":`) + test.format + `}`,
				)
				body, err := sdktranslator.TranslateRequestChecked(
					ctx, sdktranslator.FormatOpenAI, sdktranslator.FormatClaude, "claude-sonnet-5-5", payload, true,
				)
				if err != nil {
					t.Fatal(err)
				}
				if got := gjson.GetBytes(
					body, translatorcommon.ClaudeOutputFormatPath,
				); got.Exists() != test.wantNative ||
					(test.wantNative && (got.Get("type").String() != "json_schema" ||
						got.Get("schema").Raw != schema || got.Get("strict").Exists())) {
					t.Fatalf("unexpected wire format: %s", body)
				}
				prompt := gjson.GetBytes(body, "system.1.text").String()
				if !strings.Contains(prompt, test.wantPrompt) || (test.wantNative && strings.Contains(
					prompt, "JSON Schema:",
				)) ||
					gjson.GetBytes(body, "system.0.text").String() != "Caller instruction" || !gjson.GetBytes(
					body, "stream",
				).Bool() {
					t.Fatalf("prompt or source fields changed: %s", body)
				}
			},
		)
	}
}

// noinspection GoTypeAssertionOnErrors
func TestConvertOpenAIRequestToClaudeToolChoiceConstraints(t *testing.T) {
	tools := `"tools":[{"type":"function","function":{"name":"one","strict":true}},{` +
		`"type":"function","function":{"name":"two","strict":false}}]`
	for _, test := range []struct {
		name, choice, parallel, wantType, wantName string
		toolCount                                  int
		serial, wantError                          bool
	}{
		{name: "none", choice: `"none"`, wantType: "none", toolCount: 2},
		{name: "object none", choice: `{"type":"none"}`, parallel: "false", wantType: "none", toolCount: 2},
		{name: "auto serial", choice: `"auto"`, parallel: "false", wantType: "auto", toolCount: 2, serial: true},
		{name: "required serial", choice: `"required"`, parallel: "false", wantType: "any", toolCount: 2, serial: true},
		{
			name: "specific serial", choice: `{"type":"function","function":{"name":"two"}}`, parallel: "false",
			wantType: "tool", wantName: "two", toolCount: 2, serial: true,
		},
		{name: "omitted serial", parallel: "false", wantType: "auto", toolCount: 2, serial: true},
		{name: "omitted parallel", parallel: "true", toolCount: 2},
		{name: "null parallel", choice: "null", parallel: "null", toolCount: 2},
		{
			name: "allowed auto",
			choice: `{"type":"allowed_tools","allowed_tools":{"mode":"auto","tools":` +
				`[{"type":"function","function":{"name":` +
				`"two"}}]}}`,
			wantType: "auto", wantName: "two", toolCount: 1,
		},
		{
			name: "allowed required",
			choice: `{"type":"allowed_tools","allowed_tools":{"mode":"required","tools":` +
				`[{"type":"function","name":` +
				`"two"}]}}`,
			parallel: "false", wantType: "any", wantName: "two", toolCount: 1, serial: true,
		},
		{
			name: "allowed empty", choice: `{"type":"allowed_tools","allowed_tools":{"mode":"auto","tools":[]}}`,
			wantType: "none",
		},
		{
			name:   "allowed unavailable",
			choice: `{"type":"allowed_tools","tools":[{"type":"function","name":"missing"}]}`, wantType: "none",
		},
		{
			name:   "required empty rejected",
			choice: `{"type":"allowed_tools","allowed_tools":{"mode":"required","tools":[]}}`, wantError: true,
		},
		{name: "unknown choice rejected", choice: `{"type":"custom"}`, wantError: true},
		{name: "missing function rejected", choice: `{"type":"function"}`, wantError: true},
		{name: "invalid mode rejected", choice: `{"type":"allowed_tools","mode":"custom","tools":[]}`, wantError: true},
		{name: "invalid tools rejected", choice: `{"type":"allowed_tools","tools":null}`, wantError: true},
		{
			name:   "nonfunction allowed rejected",
			choice: `{"type":"allowed_tools","tools":[{"type":"web_search","name":"one"}]}`, wantError: true,
		},
		{name: "array choice rejected", choice: `[]`, wantError: true},
	} {
		t.Run(
			test.name, func(t *testing.T) {
				body := `{"messages":[{"role":"user","content":"fixture"}],` + tools
				if test.choice != "" {
					body += `,"tool_choice":` + test.choice
				}
				if test.parallel != "" {
					body += `,"parallel_tool_calls":` + test.parallel
				}
				out, err := convertOpenAIRequestToClaudeChecked(
					t.Context(),
					"claude-sonnet-4-5",
					[]byte(body+`}`),
					false,
					false,
					nil,
				)
				if test.wantError {
					requestError, ok := err.(claudeRequestError)
					if !ok || requestError.StatusCode() != 400 || !requestError.IsRequestScoped() ||
						len(out) != 0 {
						t.Fatalf("invalid choice result=%s error=%v", out, err)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if got := gjson.GetBytes(out, "tool_choice.type").String(); got != test.wantType {
					t.Fatalf("choice=%s, want %s; body=%s", got, test.wantType, out)
				}
				if got := gjson.GetBytes(out, "tools.#").Int(); got != int64(test.toolCount) {
					t.Fatalf("tools=%d, want %d; body=%s", got, test.toolCount, out)
				}
				if gjson.GetBytes(out, "tool_choice.disable_parallel_tool_use").Exists() != test.serial ||
					gjson.GetBytes(out, "tool_choice.disable_parallel_tool_use").Bool() != test.serial {
					t.Fatalf("parallel constraint changed: %s", out)
				}
				if test.wantName != "" {
					path := "tools.0.name"
					if test.wantType == "tool" {
						path = "tool_choice.name"
					}
					if gjson.GetBytes(out, path).String() != test.wantName {
						t.Fatalf("tool identity changed: %s", out)
					}
				}
				if test.toolCount == 2 && (!gjson.GetBytes(out, "tools.0.strict").Bool() || gjson.GetBytes(
					out, "tools.1.strict",
				).Type != gjson.False) {
					t.Fatalf("strict flags changed: %s", out)
				}
			},
		)
	}
}

func TestConvertOpenAIRequestToClaudeToolResultCacheControl(t *testing.T) {
	for _, test := range []struct{ name, content, messageCache, ttl string }{
		{"string", `"fixture"`, `{"type":"ephemeral","ttl":"5m"}`, "5m"},
		{
			"part wins",
			`[{"type":"text","text":"fixture","cache_control":{"type":"ephemeral","ttl":"1h","future":true}}]`,
			`{"type":"ephemeral","ttl":"5m"}`, "1h",
		},
		{
			"first valid part",
			`[{"type":"text","text":"first","cache_control":{"type":" ephemeral "}}` +
				`,{"type":"text","text":"second","cache_control":{"type":"ephemeral","t` +
				`tl":"5m"}}]`,
			`{"type":"ephemeral","ttl":"1h"}`, "5m",
		},
		{
			"invalid part does not hide message", `[{"type":"text","text":"fixture","cache_control":{"type":null}}]`,
			`{"type":"ephemeral","ttl":"5m"}`, "5m",
		},
		{"object", `{"type":"text","text":"fixture","cache_control":{"type":"ephemeral","ttl":"1h"}}`, `null`, "1h"},
		{"raw object", `{"number":9007199254740993}`, `{"type":"ephemeral","ttl":"5m"}`, "5m"},
	} {
		t.Run(
			test.name, func(t *testing.T) {
				body := (`{"messages":[{"role":"user","content":[{"type":"text","text":"cached user","` +
					`cache_control":{"type":"ephemeral","ttl":"1h"}}]},{"role":"assistant","tool_calls":[{"` +
					`id":"call_1","type":"function","function":{"name":"one","arguments":"{}"}}]},{"role":"` +
					`tool","tool_call_id":"call_1","content":"stale"},{"role":"tool","tool_call_id":"call_1",` +
					`"content":`) +
					test.content +
					`,"cache_control":` +
					test.messageCache +
					`}]}`
				out, err := convertOpenAIRequestToClaudeChecked(
					t.Context(), "claude-sonnet-4-5", []byte(body), false, false, nil,
				)
				if err != nil {
					t.Fatal(err)
				}
				if gjson.GetBytes(out, "messages.0.content.0.cache_control.ttl").String() != "1h" {
					t.Fatalf("ordinary user marker lost: %s", out)
				}
				results := 0
				for _, message := range gjson.GetBytes(out, "messages").Array() {
					for _, block := range message.Get("content").Array() {
						if block.Get("type").String() != "tool_result" {
							continue
						}
						results++
						if block.Get("cache_control.ttl").String() != test.ttl ||
							block.Get("tool_use_id").String() != "call_1" {
							t.Fatalf("tool_result marker or ID lost: %s", out)
						}
						for _, part := range block.Get("content").Array() {
							if part.Get("cache_control").Exists() {
								t.Fatalf("tool_result nested marker survived: %s", out)
							}
						}
						if test.name == "part wins" && !block.Get("cache_control.future").Bool() {
							t.Fatalf("caller marker fields changed: %s", out)
						}
					}
				}
				if results != 1 {
					t.Fatalf("duplicate raw tool result emitted: %s", out)
				}
			},
		)
	}
}

func TestConvertOpenAIRequestToClaudeDropsTemperature(t *testing.T) {
	inputJSON := `{
		"model": "gpt-4.1",
		"temperature": 0.2,
		"top_p": 0.8,
		"messages": [
			{"role": "user", "content": "hi"}
		]
	}`

	result := convertOpenAIRequestToClaudeDefault("claude-sonnet-5", []byte(inputJSON), false)
	resultJSON := gjson.ParseBytes(result)

	if resultJSON.Get("temperature").Exists() {
		t.Fatalf("temperature should be removed")
	}
	if got := resultJSON.Get("top_p").Float(); got != 0.8 {
		t.Fatalf("top_p = %v, want 0.8", got)
	}
}

func TestConvertOpenAIRequestToClaude_ToolResultTextAndBase64Image(t *testing.T) {
	inputJSON := `{
		"model": "gpt-4.1",
		"messages": [
			{
				"role": "assistant",
				"content": "",
				"tool_calls": [
					{
						"id": "call_1",
						"type": "function",
						"function": {
							"name": "do_work",
							"arguments": "{\"a\":1}"
						}
					}
				]
			},
			{
				"role": "tool",
				"tool_call_id": "call_1",
				"content": [
					{"type": "text", "text": "tool ok"},
					{
						"type": "image_url",
						"image_url": {
							"url": "data:image/png;base64,iVBORw0KGgoAAAANSUhEUg=="
						}
					}
				]
			}
		]
	}`

	result := convertOpenAIRequestToClaudeDefault("claude-sonnet-4-5", []byte(inputJSON), false)
	resultJSON := gjson.ParseBytes(result)
	messages := resultJSON.Get("messages").Array()

	if len(messages) != 2 {
		t.Fatalf("Expected 2 messages, got %d. Messages: %s", len(messages), resultJSON.Get("messages").Raw)
	}

	toolResult := messages[1].Get("content.0")
	if got := toolResult.Get("type").String(); got != "tool_result" {
		t.Fatalf("Expected content[0].type %q, got %q", "tool_result", got)
	}
	if got := toolResult.Get("tool_use_id").String(); got != "call_1" {
		t.Fatalf("Expected tool_use_id %q, got %q", "call_1", got)
	}

	toolContent := toolResult.Get("content")
	if !toolContent.IsArray() {
		t.Fatalf("Expected tool_result content array, got %s", toolContent.Raw)
	}
	if got := toolContent.Get("0.type").String(); got != "text" {
		t.Fatalf("Expected first tool_result part type %q, got %q", "text", got)
	}
	if got := toolContent.Get("0.text").String(); got != "tool ok" {
		t.Fatalf("Expected first tool_result part text %q, got %q", "tool ok", got)
	}
	if got := toolContent.Get("1.type").String(); got != "image" {
		t.Fatalf("Expected second tool_result part type %q, got %q", "image", got)
	}
	if got := toolContent.Get("1.source.type").String(); got != "base64" {
		t.Fatalf("Expected image source type %q, got %q", "base64", got)
	}
	if got := toolContent.Get("1.source.media_type").String(); got != "image/png" {
		t.Fatalf("Expected image media type %q, got %q", "image/png", got)
	}
	if got := toolContent.Get("1.source.data").String(); got != "iVBORw0KGgoAAAANSUhEUg==" {
		t.Fatalf("Unexpected base64 image data: %q", got)
	}
}

func TestConvertOpenAIRequestToClaudeMapsSystemToTopLevel(t *testing.T) {
	inputJSON := `{
		"model": "gpt-4.1",
		"messages": [
			{"role": "system", "content": "be concise"},
			{"role": "system", "content": [{"type":"text","text":"use json"}]},
			{"role": "user", "content": "hello"}
		]
	}`

	result := convertOpenAIRequestToClaudeDefault("claude-sonnet-4-5", []byte(inputJSON), false)
	resultJSON := gjson.ParseBytes(result)

	if got := resultJSON.Get("system.0.text").String(); got != "be concise" {
		t.Fatalf("system.0.text = %q, want be concise. Output: %s", got, string(result))
	}
	if got := resultJSON.Get("system.1.text").String(); got != "use json" {
		t.Fatalf("system.1.text = %q, want use json. Output: %s", got, string(result))
	}
	messages := resultJSON.Get("messages").Array()
	if len(messages) != 1 {
		t.Fatalf("messages length = %d, want 1. Output: %s", len(messages), string(result))
	}
	if got := messages[0].Get("role").String(); got != "user" {
		t.Fatalf("message role = %q, want user. Output: %s", got, string(result))
	}
}

func TestConvertOpenAIRequestToClaudeSanitizesToolIDs(t *testing.T) {
	inputJSON := `{
		"model": "gpt-4.1",
		"messages": [
			{
				"role": "assistant",
				"content": "",
				"tool_calls": [
					{
						"id": "call.bad/id",
						"type": "function",
						"function": {
							"name": "do_work",
							"arguments": "{\"a\":1}"
						}
					}
				]
			},
			{
				"role": "tool",
				"tool_call_id": "call.bad/id",
				"content": "tool ok"
			}
		]
	}`

	result := convertOpenAIRequestToClaudeDefault("claude-sonnet-4-5", []byte(inputJSON), false)
	resultJSON := gjson.ParseBytes(result)

	if got := resultJSON.Get("messages.0.content.0.id").String(); got != "call_bad_id" {
		t.Fatalf("tool_use id = %q, want call_bad_id. Output: %s", got, string(result))
	}
	if got := resultJSON.Get("messages.1.content.0.tool_use_id").String(); got != "call_bad_id" {
		t.Fatalf("tool_result tool_use_id = %q, want call_bad_id. Output: %s", got, string(result))
	}
}

func TestConvertOpenAIRequestToClaude_ToolResultURLImageOnly(t *testing.T) {
	inputJSON := `{
		"model": "gpt-4.1",
		"messages": [
			{
				"role": "assistant",
				"content": "",
				"tool_calls": [
					{
						"id": "call_1",
						"type": "function",
						"function": {
							"name": "do_work",
							"arguments": "{\"a\":1}"
						}
					}
				]
			},
			{
				"role": "tool",
				"tool_call_id": "call_1",
				"content": [
					{
						"type": "image_url",
						"image_url": {
							"url": "https://example.com/tool.png"
						}
					}
				]
			}
		]
	}`

	result := convertOpenAIRequestToClaudeDefault("claude-sonnet-4-5", []byte(inputJSON), false)
	resultJSON := gjson.ParseBytes(result)
	messages := resultJSON.Get("messages").Array()

	if len(messages) != 2 {
		t.Fatalf("Expected 2 messages, got %d. Messages: %s", len(messages), resultJSON.Get("messages").Raw)
	}

	toolContent := messages[1].Get("content.0.content")
	if !toolContent.IsArray() {
		t.Fatalf("Expected tool_result content array, got %s", toolContent.Raw)
	}
	if got := toolContent.Get("0.type").String(); got != "image" {
		t.Fatalf("Expected tool_result part type %q, got %q", "image", got)
	}
	if got := toolContent.Get("0.source.type").String(); got != "url" {
		t.Fatalf("Expected image source type %q, got %q", "url", got)
	}
	if got := toolContent.Get("0.source.url").String(); got != "https://example.com/tool.png" {
		t.Fatalf("Unexpected image URL: %q", got)
	}
}

func TestConvertOpenAIRequestToClaudeGroupsConsecutiveAssistantMessages(t *testing.T) {
	inputJSON := `{
		"messages": [
			{
				"role": "assistant",
				"tool_calls": [{
					"id": "call_1",
					"type": "function",
					"function": {"name": "first", "arguments": "{}"}
				}]
			},
			{"role": "assistant", "content": "answer"},
			{
				"role": "assistant",
				"tool_calls": [{
					"id": "call_2",
					"type": "function",
					"function": {"name": "second", "arguments": "{}"}
				}]
			}
		]
	}`

	result := convertOpenAIRequestToClaudeDefault("claude-sonnet-5", []byte(inputJSON), false)
	messages := gjson.GetBytes(result, "messages").Array()
	if len(messages) != 1 {
		t.Fatalf("message count = %d, want 1. Output: %s", len(messages), string(result))
	}
	content := messages[0].Get("content").Array()
	wantTypes := []string{"text", "tool_use", "tool_use"}
	if len(content) != len(wantTypes) {
		t.Fatalf("content count = %d, want %d. Output: %s", len(content), len(wantTypes), string(result))
	}
	for index, wantType := range wantTypes {
		if got := content[index].Get("type").String(); got != wantType {
			t.Fatalf("content[%d].type = %q, want %q", index, got, wantType)
		}
	}
	if got := content[1].Get("id").String(); got != "call_1" {
		t.Fatalf("first tool_use id = %q, want call_1", got)
	}
	if got := content[2].Get("id").String(); got != "call_2" {
		t.Fatalf("second tool_use id = %q, want call_2", got)
	}
}

func TestConvertOpenAIRequestToClaudeNormalizesRootToolSchemaUnion(t *testing.T) {
	inputJSON := `{
		"messages": [{"role": "user", "content": "hello"}],
		"tools": [{
			"type": "function",
			"function": {
				"name": "search",
				"parameters": {
					"anyOf": [
						{"type": "object", "properties": {"query": {"type": "string"}}},
						{"type": "object", "properties": {"limit": {"type": "integer"}}}
					]
				}
			}
		}]
	}`

	result := convertOpenAIRequestToClaudeDefault("claude-sonnet-5", []byte(inputJSON), false)
	schema := gjson.GetBytes(result, "tools.0.input_schema")
	if got := schema.Get("type").String(); got != "object" {
		t.Fatalf("input_schema.type = %q, want object. Output: %s", got, string(result))
	}
	if schema.Get("anyOf").Exists() {
		t.Fatalf("root anyOf should be removed. Output: %s", string(result))
	}
	if !schema.Get("properties.query").Exists() {
		t.Fatalf("query property missing. Output: %s", string(result))
	}
	if !schema.Get("properties.limit").Exists() {
		t.Fatalf("limit property missing. Output: %s", string(result))
	}
}

func TestConvertOpenAIRequestToClaudeWithCompatGroupsThinkingTextAndTools(t *testing.T) {
	inputJSON := []byte(`{
		"messages":[
			{"role":"assistant","reasoning_content":"reason","content":"answer"},
			{"role":"assistant","tool_calls":[
				{"id":"call_1","type":"function","function":{"name":"first","arguments":"{}"}},
				{"id":"call_2","type":"function","function":{"name":"second","arguments":"{}"}}
			]}
		]
	}`)

	out := convertOpenAIRequestToClaudeWithCompat("claude-test", inputJSON, false)
	messages := gjson.GetBytes(out, "messages").Array()
	if len(messages) != 1 {
		t.Fatalf("message count = %d, want 1. Output: %s", len(messages), string(out))
	}
	content := messages[0].Get("content").Array()
	wantTypes := []string{"thinking", "text", "tool_use", "tool_use"}
	if len(content) != len(wantTypes) {
		t.Fatalf("content count = %d, want %d. Output: %s", len(content), len(wantTypes), string(out))
	}
	for index, wantType := range wantTypes {
		if got := content[index].Get("type").String(); got != wantType {
			t.Fatalf("content[%d].type = %q, want %q", index, got, wantType)
		}
	}
}

func TestConvertOpenAIRequestToClaudeMergesToolResultWithAdjacentUserContent(t *testing.T) {
	inputJSON := []byte(("{\n\t\t\"messages\":[\n\t\t\t{\"role\":\"assistant\",\"tool_calls\":[{\"id\":\"" +
		"call_1\",\"type\":\"function\",\"function\":{\"name\":\"work\",\"arguments\":\"{}\"}}]},\n\t\t\t{\"" +
		"role\":\"tool\",\"tool_call_id\":\"call_1\",\"content\":\"ok\"},\n\t\t\t{\"role\":\"user\",\"" +
		"content\":\"continue\"}\n\t\t]\n\t}"))

	out := convertOpenAIRequestToClaudeDefault("claude-test", inputJSON, false)
	messages := gjson.GetBytes(out, "messages").Array()
	if len(messages) != 2 {
		t.Fatalf("message count = %d, want 2. Output: %s", len(messages), string(out))
	}
	userContent := messages[1].Get("content").Array()
	if len(userContent) != 2 {
		t.Fatalf("user content count = %d, want 2. Output: %s", len(userContent), string(out))
	}
	if got := userContent[0].Get("type").String(); got != "tool_result" {
		t.Fatalf("user content[0].type = %q, want tool_result", got)
	}
	if got := userContent[1].Get("text").String(); got != "continue" {
		t.Fatalf("user content[1].text = %q, want continue", got)
	}
}

func TestConvertOpenAIRequestToClaudeMapsDeveloperToTopLevelSystem(t *testing.T) {
	inputJSON := []byte(`{
		"messages":[
			{"role":"system","content":"S1"},
			{"role":"developer","content":[{"type":"text","text":"D1"},{"type":"text","text":"D2"}]},
			{"role":"user","content":"Hello"}
		]
	}`)

	out := convertOpenAIRequestToClaudeDefault("claude-test", inputJSON, false)
	root := gjson.ParseBytes(out)
	system := root.Get("system").Array()
	if len(system) != 3 {
		t.Fatalf("system block count = %d, want 3. Output: %s", len(system), string(out))
	}
	for index, want := range []string{"S1", "D1", "D2"} {
		if got := system[index].Get("text").String(); got != want {
			t.Fatalf("system[%d].text = %q, want %q", index, got, want)
		}
	}
	messages := root.Get("messages").Array()
	if len(messages) != 1 || messages[0].Get("role").String() != "user" {
		t.Fatalf("messages = %s, want one user message", root.Get("messages").Raw)
	}
}

func TestConvertOpenAIRequestToClaudeSystemMessageCacheControlAppliesToLastBlock(t *testing.T) {
	inputJSON := []byte(`{
		"messages":[
			{"role":"developer","cache_control":{"type":"ephemeral","ttl":"1h"},"content":[
				{"type":"text","text":"D1"},
				{"type":"text","text":"D2","cache_control":{"type":"ephemeral"}}
			]},
			{"role":"user","content":"Hello"}
		]
	}`)

	system := gjson.GetBytes(
		convertOpenAIRequestToClaudeDefault("claude-test", inputJSON, false),
		"system",
	).Array()
	if len(system) != 2 {
		t.Fatalf("system block count = %d, want 2", len(system))
	}
	if system[0].Get("cache_control").Exists() {
		t.Fatalf("system[0] must not carry cache_control: %s", system[0].Raw)
	}
	if got := system[1].Get("cache_control.type").String(); got != "ephemeral" {
		t.Fatalf("system[1].cache_control.type = %q, want ephemeral", got)
	}
	if system[1].Get("cache_control.ttl").Exists() {
		t.Fatalf("part-level cache_control must win: %s", system[1].Raw)
	}
}

func TestConvertOpenAIRequestToClaudeSystemOnlyInputKeepsFallbackUserMessage(t *testing.T) {
	out := convertOpenAIRequestToClaudeDefault(
		"claude-test",
		[]byte(`{"messages":[{"role":"system","content":"S1"}]}`),
		false,
	)
	messages := gjson.GetBytes(out, "messages").Array()
	if len(messages) != 1 || messages[0].Get("role").String() != "user" {
		t.Fatalf("messages = %s, want one fallback user message", gjson.GetBytes(out, "messages").Raw)
	}
}

func TestRegisteredChatClaudeModelTokenLimit(t *testing.T) {
	selected := &registry.ModelInfo{
		ID: "selected-claude", MaxCompletionTokens: 24576,
		Thinking: &registry.ThinkingSupport{Levels: []string{"high", "xhigh", "max"}},
	}
	for _, tt := range []struct {
		model string
		info  *registry.ModelInfo
		extra string
		want  int64
	}{
		{"claude-3-7-sonnet-20250219", nil, "", 8192},
		{"claude-sonnet-5", nil, "", 128000},
		{"claude-fable-5-2", nil, "", 64000},
		{"model-alias", &registry.ModelInfo{ID: "claude-fable-5-2", MaxCompletionTokens: 128000}, "", 64000},
		{selected.ID, selected, `,"reasoning_effort":"xhigh"`, 24576},
		{selected.ID, selected, `,"max_tokens":1024,"max_completion_tokens":2048`, 1024},
	} {
		t.Run(
			tt.model+tt.extra, func(t *testing.T) {
				body := []byte(`{"model":"unbound-model","messages":[{"role":"user","content":"hi"}]` + tt.extra + `}`)
				out := sdktranslator.TranslateRequestEnvelope(
					t.Context(), sdktranslator.FormatOpenAI, sdktranslator.FormatClaude,
					sdktranslator.RequestEnvelope{Model: tt.model, ModelInfo: tt.info, Body: body},
				)
				if got := gjson.GetBytes(out.Body, "max_tokens").Int(); out.Err != nil || got != tt.want {
					t.Fatalf("max_tokens = %d, want %d, err=%v; output=%s", got, tt.want, out.Err, out.Body)
				}
				if strings.Contains(tt.extra, "reasoning_effort") && gjson.GetBytes(
					out.Body, "output_config.effort",
				).String() != "xhigh" {
					t.Fatalf("declared effort changed: %s", out.Body)
				}
			},
		)
	}
}

func TestConvertOpenAIRequestToClaudeMaxCompletionTokensFallback(t *testing.T) {
	tests := []struct {
		name string
		body string
		want int64
	}{
		{
			"completion only",
			`{"messages":[{"role":"user","content":"hi"}],"max_completion_tokens":128000}`,
			128000,
		},
		{"max tokens only", `{"messages":[{"role":"user","content":"hi"}],"max_tokens":4096}`, 4096},
		{
			"max tokens wins",
			`{"messages":[{"role":"user","content":"hi"}],"max_tokens":4096,"max_completion_tokens":128000}`, 4096,
		},
		{"default", `{"messages":[{"role":"user","content":"hi"}]}`, 32000},
	}
	for _, test := range tests {
		t.Run(
			test.name, func(t *testing.T) {
				out := convertOpenAIRequestToClaudeDefault("claude-test", []byte(test.body), false)
				if got := gjson.GetBytes(out, "max_tokens").Int(); got != test.want {
					t.Fatalf("max_tokens = %d, want %d; output=%s", got, test.want, out)
				}
			},
		)
	}
}
