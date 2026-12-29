package gemini

import (
	"encoding/base64"
	"strings"
	"testing"

	"github.com/tidwall/gjson"
	"google.golang.org/protobuf/encoding/protowire"
)

const largeInlineDataSize = 20 << 20

// noinspection GoUnusedGlobalVariable
var largeInlineDataBenchmarkOutput []byte

func TestConvertGeminiRequestToGeminiDefaultsFunctionResponseRoleToUser(t *testing.T) {
	tests := []struct {
		name    string
		role    string
		partKey string
	}{
		{name: "missing camel role", partKey: "functionResponse"},
		{name: "invalid snake role", role: `"role":"function",`, partKey: "function_response"},
	}
	for _, testCase := range tests {
		t.Run(
			testCase.name, func(t *testing.T) {
				input := []byte(
					(`{"contents":[{"role":"user","parts":[{"text":"before"}]},` +
						`{`) +
						testCase.role +
						(`"parts":` +
							`[{"`) +
						testCase.partKey +
						(`":{"name":` +
							`"lookup",` +
							`"response":` +
							`{"result":` +
							`"ok"}}}]}]}`),
				)

				output := convertGeminiRequestToGemini("gemini-test", input, false)

				if got := gjson.GetBytes(output, "contents.1.role").String(); got != "user" {
					t.Fatalf("function response role = %q, want user; output: %s", got, output)
				}
			},
		)
	}
}

func TestConvertGeminiRequestToGeminiReusesLargeNormalizedPayload(t *testing.T) {
	input := largeInlineDataGeminiRequest(true)

	output := convertGeminiRequestToGemini("gemini-test", input, false)
	if &output[0] != &input[0] {
		t.Fatal("normalized request should reuse the input payload")
	}
	largeInlineDataBenchmarkOutput = output

	result := testing.Benchmark(
		func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				largeInlineDataBenchmarkOutput = convertGeminiRequestToGemini("gemini-test", input, false)
			}
		},
	)

	if result.N == 0 {
		t.Fatal("allocation benchmark did not complete an iteration")
	}
	if allocated := result.AllocedBytesPerOp(); allocated >= 1<<20 {
		t.Fatalf("normalized 20 MiB inlineData request allocated %d bytes/op, want less than 1 MiB", allocated)
	}
}

func BenchmarkConvertGeminiRequestToGeminiLargeInlineData(b *testing.B) {
	for _, test := range []struct {
		name                  string
		includeSafetySettings bool
	}{
		{name: "normalized_passthrough", includeSafetySettings: true},
		{name: "attach_default_safety", includeSafetySettings: false},
	} {
		b.Run(
			test.name, func(b *testing.B) {
				input := largeInlineDataGeminiRequest(test.includeSafetySettings)
				b.ReportAllocs()
				b.SetBytes(int64(len(input)))
				b.ResetTimer()
				for b.Loop() {
					largeInlineDataBenchmarkOutput = convertGeminiRequestToGemini("gemini-test", input, false)
				}
			},
		)
	}
}

func largeInlineDataGeminiRequest(includeSafetySettings bool) []byte {
	prefix := `{"contents":[{"role":"user","parts":[{"inlineData":{"mimeType":"video/mp4","data":"`
	suffix := `"}}]}]`
	if includeSafetySettings {
		suffix += `,"safetySettings":[]`
	}
	return []byte(prefix + strings.Repeat("A", largeInlineDataSize) + suffix + `}`)
}

func validGeminiThoughtSignatureForTest() string {
	container := protowire.AppendTag(nil, 1, protowire.BytesType)
	container = protowire.AppendBytes(container, []byte{0x01, 0x02, 0x03, 0x04})
	payload := protowire.AppendTag(nil, 2, protowire.BytesType)
	payload = protowire.AppendBytes(payload, container)
	return base64.StdEncoding.EncodeToString(payload)
}

func TestConvertGeminiRequestToGeminiCleansToolSchema(t *testing.T) {
	input := []byte(`{
		"contents": [{"role": "user", "parts": [{"text": "hi"}]}],
		"tools": [
			{
				"functionDeclarations": [
					{
						"name": "search",
						"eager_input_streaming": true,
						"parameters": {
							"type": "object",
							"title": "SearchInput",
							"properties": {
								"query": {"type": "string", "nullable": true, "title": "Query"}
							}
						}
					}
				]
			}
		]
	}`)

	out := convertGeminiRequestToGemini("", input, false)

	if gjson.GetBytes(out, "tools.0.functionDeclarations.0.eager_input_streaming").Exists() {
		t.Fatalf("eager_input_streaming should be removed: %s", out)
	}
	if gjson.GetBytes(out, "tools.0.functionDeclarations.0.parametersJsonSchema.title").Exists() {
		t.Fatalf("schema title should be removed: %s", out)
	}
	query := gjson.GetBytes(out, "tools.0.functionDeclarations.0.parametersJsonSchema.properties.query")
	if query.Get("nullable").Exists() || query.Get("type").Raw != `["string","null"]` {
		t.Fatalf("native schema lost its nullable string type: %s", out)
	}
}

func TestConvertGeminiRequestToGeminiPreservesNativeSchemaConstraints(t *testing.T) {
	input := []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}],
		"tools":[{"functionDeclarations":[{"name":"lookup","parametersJsonSchema":{
			"type":"object","properties":{
				"priority":{"type":"integer","enum":[0,1,2]},
				"enabled":{"type":"boolean","enum":[true,false]},
				"query":{"type":"string","nullable":true}
			},"required":["query"],"additionalProperties":false
		}}]}]}`)
	out := convertGeminiRequestToGemini("", input, false)
	schema := gjson.GetBytes(out, "tools.0.functionDeclarations.0.parametersJsonSchema")
	for path, want := range map[string]string{
		"properties.priority.type": "integer", "properties.priority.enum": "[0,1,2]",
		"properties.enabled.type": "boolean", "properties.enabled.enum": "[true,false]",
		"properties.query.type": `["string","null"]`, "required": `["query"]`, "additionalProperties": "false",
	} {
		if got := schema.Get(path).String(); got != want {
			t.Errorf("%s = %s, want %s; schema=%s", path, got, want, schema.Raw)
		}
	}
}

func TestConvertGeminiRequestToGeminiPreservesValidThoughtSignature(t *testing.T) {
	signature := validGeminiThoughtSignatureForTest()
	input := []byte(`{
		"contents": [
			{
				"role": "model",
				"parts": [
					{"functionCall": {"name": "Bash", "args": {}}, "thoughtSignature": "` + signature + `"}
				]
			}
		]
	}`)

	out := convertGeminiRequestToGemini("gemini-3-pro", input, false)

	if got := gjson.GetBytes(out, "contents.0.parts.0.thoughtSignature").String(); got != signature {
		t.Fatalf("thoughtSignature = %q, want %q. Output: %s", got, signature, string(out))
	}
}

func TestBackfillEmptyFunctionResponseNames_Single(t *testing.T) {
	input := []byte(`{
		"contents": [
			{
				"role": "model",
				"parts": [
					{"functionCall": {"name": "Bash", "args": {"cmd": "ls"}}}
				]
			},
			{
				"role": "user",
				"parts": [
					{"functionResponse": {"name": "", "response": {"output": "file1.txt"}}}
				]
			}
		]
	}`)

	out := backfillEmptyFunctionResponseNames(input)

	name := gjson.GetBytes(out, "contents.1.parts.0.functionResponse.name").String()
	if name != "Bash" {
		t.Errorf("Expected backfilled name 'Bash', got '%s'", name)
	}
}

func TestBackfillEmptyFunctionResponseNames_Parallel(t *testing.T) {
	input := []byte(`{
		"contents": [
			{
				"role": "model",
				"parts": [
					{"functionCall": {"name": "Read", "args": {"path": "/a"}}},
					{"functionCall": {"name": "Grep", "args": {"pattern": "x"}}}
				]
			},
			{
				"role": "user",
				"parts": [
					{"functionResponse": {"name": "", "response": {"result": "content a"}}},
					{"functionResponse": {"name": "", "response": {"result": "match x"}}}
				]
			}
		]
	}`)

	out := backfillEmptyFunctionResponseNames(input)

	name0 := gjson.GetBytes(out, "contents.1.parts.0.functionResponse.name").String()
	name1 := gjson.GetBytes(out, "contents.1.parts.1.functionResponse.name").String()
	if name0 != "Read" {
		t.Errorf("Expected first name 'Read', got '%s'", name0)
	}
	if name1 != "Grep" {
		t.Errorf("Expected second name 'Grep', got '%s'", name1)
	}
}

func TestBackfillEmptyFunctionResponseNames_PreservesExisting(t *testing.T) {
	input := []byte(`{
		"contents": [
			{
				"role": "model",
				"parts": [
					{"functionCall": {"name": "Bash", "args": {}}}
				]
			},
			{
				"role": "user",
				"parts": [
					{"functionResponse": {"name": "Bash", "response": {"result": "ok"}}}
				]
			}
		]
	}`)

	out := backfillEmptyFunctionResponseNames(input)

	name := gjson.GetBytes(out, "contents.1.parts.0.functionResponse.name").String()
	if name != "Bash" {
		t.Errorf("Expected preserved name 'Bash', got '%s'", name)
	}
}

func TestConvertGeminiRequestToGemini_BackfillsEmptyName(t *testing.T) {
	input := []byte(`{
		"contents": [
			{
				"role": "model",
				"parts": [
					{"functionCall": {"name": "Bash", "args": {"cmd": "ls"}}}
				]
			},
			{
				"role": "user",
				"parts": [
					{"functionResponse": {"name": "", "response": {"output": "file1.txt"}}}
				]
			}
		]
	}`)

	out := convertGeminiRequestToGemini("", input, false)

	name := gjson.GetBytes(out, "contents.1.parts.0.functionResponse.name").String()
	if name != "Bash" {
		t.Errorf("Expected backfilled name 'Bash', got '%s'", name)
	}
}

func TestBackfillEmptyFunctionResponseNames_MoreResponsesThanCalls(t *testing.T) {
	// Extra responses beyond the call count should not panic and should be left unchanged.
	input := []byte(`{
		"contents": [
			{
				"role": "model",
				"parts": [
					{"functionCall": {"name": "Bash", "args": {}}}
				]
			},
			{
				"role": "user",
				"parts": [
					{"functionResponse": {"name": "", "response": {"result": "ok"}}},
					{"functionResponse": {"name": "", "response": {"result": "extra"}}}
				]
			}
		]
	}`)

	out := backfillEmptyFunctionResponseNames(input)

	name0 := gjson.GetBytes(out, "contents.1.parts.0.functionResponse.name").String()
	if name0 != "Bash" {
		t.Errorf("Expected first name 'Bash', got '%s'", name0)
	}
	// Second response has no matching call, should remain empty
	name1 := gjson.GetBytes(out, "contents.1.parts.1.functionResponse.name").String()
	if name1 != "" {
		t.Errorf("Expected second name to remain empty, got '%s'", name1)
	}
}

func TestConvertGeminiRequestToGeminiReusesNormalizedPayload(t *testing.T) {
	input := []byte((`{"contents":[{"role":"user","parts":[{"text":"hello"}]}],"tools":[{"` +
		`function_declarations":[{"name":"lookup","parametersJsonSchema":{"type":"object","properties":{"` +
		`query":{"type":"string"}}}}]}],"safetySettings":[{"category":"HARM_CATEGORY_HARASSMENT","threshold":` +
		`"OFF"}]}`))

	out := convertGeminiRequestToGemini("gemini-3-pro", input, false)

	if &out[0] != &input[0] {
		t.Fatal("normalized Gemini request caused a payload copy")
	}
}

func TestBackfillEmptyFunctionResponseNamesReusesNormalizedPayload(t *testing.T) {
	input := []byte((`{"contents":[{"role":"model","parts":[{"functionCall":{"name":"lookup","args":{}}}]},{"` +
		`role":"user","parts":[{"functionResponse":{"name":"lookup","response":{"result":"ok"}}}]}]}`))

	out := backfillEmptyFunctionResponseNames(input)

	if &out[0] != &input[0] {
		t.Fatal("normalized function response names caused a payload copy")
	}
}

func TestBackfillEmptyFunctionResponseNames_MultipleGroups(t *testing.T) {
	// Two sequential call/response groups should each get correct names.
	input := []byte(`{
		"contents": [
			{
				"role": "model",
				"parts": [
					{"functionCall": {"name": "Read", "args": {}}}
				]
			},
			{
				"role": "user",
				"parts": [
					{"functionResponse": {"name": "", "response": {"result": "content"}}}
				]
			},
			{
				"role": "model",
				"parts": [
					{"functionCall": {"name": "Grep", "args": {}}}
				]
			},
			{
				"role": "user",
				"parts": [
					{"functionResponse": {"name": "", "response": {"result": "match"}}}
				]
			}
		]
	}`)

	out := backfillEmptyFunctionResponseNames(input)

	name0 := gjson.GetBytes(out, "contents.1.parts.0.functionResponse.name").String()
	name1 := gjson.GetBytes(out, "contents.3.parts.0.functionResponse.name").String()
	if name0 != "Read" {
		t.Errorf("Expected first group name 'Read', got '%s'", name0)
	}
	if name1 != "Grep" {
		t.Errorf("Expected second group name 'Grep', got '%s'", name1)
	}
}

func TestGeminiToolResultsGroupAndAlignByIdentity(t *testing.T) {
	input := []byte(`{"contents":[{"role":"user","parts":[{"text":"look up"}]},
		{"role":"assistant","parts":[{"function_call":{"name":"first","id":"shared"}},
			{"functionCall":{"name":"second","id":"shared"}},{"functionCall":{"name":"third","id":"unique"}}]},
		{"role":"user","parts":[{"text":"reminder"}]},
		{"role":"function","parts":[{"functionResponse":{"name":"second","id":"shared","response":{"value":2}}}]},
		{"role":"user","parts":[{"function_response":{"name":"","id":"unique","response":{"value":3}}},
			{"functionResponse":{"name":"first","id":"shared","response":{"value":1}}}]}]}`)
	out := gjson.ParseBytes(convertGeminiRequestToGemini("gemini-2.5-flash", input, false))
	if out.Get("contents.#").Int() != 4 || out.Get("contents.1.role").Str != "model" ||
		out.Get("contents.2.parts.0.functionResponse.response.value").Int() != 1 ||
		out.Get("contents.2.parts.1.functionResponse.response.value").Int() != 2 ||
		out.Get("contents.2.parts.2.function_response.name").Str != "third" ||
		out.Get("contents.3.parts.0.text").Str != "reminder" {
		t.Fatalf("misaligned tool history: %s", out.Raw)
	}
}

func TestGeminiToolSchemaCarriers(t *testing.T) {
	input := []byte(`{"contents":[],"tools":[{
		"functionDeclarations":[{"name":"a","parameters":{"type":"OBJECT","properties":{
			"Count":{"any_of":[{"type":3,"minimum":9007199254740993},{"type":"NULL"}]},
			"literal":{"type":"STRING","enum":["NUMBER"],"default":{"type":"OBJECT"}}
		}},"parameters_json_schema":{"type":"STRING"}},null],
		"function_declarations":[{"name":"b","parameters":{"type":"STRING","minLength":"2","title":"old"}},
			{"name":"c","parameters":null,"parameters_json_schema":null,"parametersJsonSchema":{"type":"ARRAY"}},
			{"name":"d","parameters_json_schema":{"type":"OBJECT","maxProperties":"6"},"parametersJsonSchema":false},
			{"name":"e","parameters":null}]
	}],"generationConfig":{"responseJsonSchema":{"any_of":[{"type":"NUMBER"}],"const":{"type":"NULL"}}}}`)
	out := gjson.ParseBytes(convertGeminiRequestToGemini("fixture", input, false))
	camel := out.Get("tools.0.functionDeclarations")
	snake := out.Get("tools.0.function_declarations")
	if camel.Get("#.name").Raw != `["a"]` || camel.Get("1").Raw != "null" || snake.Get("#").Int() != 4 ||
		camel.Get("0.parameters").Exists() || camel.Get("0.parameters_json_schema").Exists() ||
		snake.Get("0.parametersJsonSchema").Exists() || snake.Get("0.parameters_json_schema.title").Exists() ||
		snake.Get("1.parameters_json_schema").Exists() || snake.Get("2.parametersJsonSchema").Exists() ||
		snake.Get("#.parameters").Raw != `[]` {
		t.Fatalf("unexpected declaration aliases: %s", out.Raw)
	}
	for path, want := range map[string]string{
		"type": `"object"`, "properties.Count.any_of.0.type": `"integer"`,
		"properties.Count.any_of.0.minimum": `9007199254740993`, "properties.Count.any_of.1.type": `"null"`,
		"properties.literal.enum.0": `"NUMBER"`, "properties.literal.default.type": `"OBJECT"`,
	} {
		if got := camel.Get("0.parametersJsonSchema." + path).Raw; got != want {
			t.Errorf("%s = %s, want %s", path, got, want)
		}
	}
	if snake.Get("0.parameters_json_schema.minLength").Raw != "2" ||
		snake.Get("1.parametersJsonSchema.type").Str != "array" ||
		snake.Get("2.parameters_json_schema.maxProperties").Raw != "6" ||
		out.Get("generationConfig.responseJsonSchema.any_of.0.type").Str != "number" ||
		out.Get("generationConfig.responseJsonSchema.const.type").Str != "NULL" {
		t.Fatalf("schema values changed: %s", out.Raw)
	}
}

func TestGeminiSchemaTypedAliases(t *testing.T) {
	for _, config := range []string{
		`"generationConfig":{"responseSchema":null,"response_schema":{"type":"OBJECT",` +
			`"properties":{"n":{"type":"INTEGER","minimum":9007199254740993}}},"responseJsonSchema":null}`,
		`"generationConfig":null,"generation_config":{"response_schema":{"type":"OBJECT",` +
			`"properties":{"n":{"type":"INTEGER","minimum":9007199254740993}}}}`,
	} {
		out := convertGeminiRequestToGemini("fixture", []byte(`{"contents":[],`+config+`}`), false)
		schema := gjson.GetBytes(out, "generationConfig.responseJsonSchema")
		if schema.Get("type").Str != "object" || schema.Get("properties.n.minimum").Raw != "9007199254740993" ||
			gjson.GetBytes(out, "generation_config").Exists() ||
			gjson.GetBytes(out, "generationConfig.response_schema").Exists() {
			t.Fatalf("schema aliases: %s", out)
		}
	}
	out := convertGeminiRequestToGemini(
		"fixture",
		[]byte(`{"contents":[],"generationConfig":{"responseSchema":"bad",`+
			`"responseJsonSchema":{"const":9007199254740993}},`+
			`"generation_config":{"response_schema":{"type":"OBJECT"}}}`),
		false,
	)
	if gjson.GetBytes(out, "generationConfig.responseJsonSchema.const").Raw != "9007199254740993" {
		t.Fatalf("native JSON schema changed: %s", out)
	}
}
