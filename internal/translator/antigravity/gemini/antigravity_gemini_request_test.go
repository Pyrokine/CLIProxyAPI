package gemini

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/signature"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
	"google.golang.org/protobuf/encoding/protowire"
)

func validGeminiThoughtSignature() string {
	container := protowire.AppendTag(nil, 1, protowire.BytesType)
	container = protowire.AppendBytes(container, []byte{0x01, 0x02, 0x03, 0x04})
	payload := protowire.AppendTag(nil, 2, protowire.BytesType)
	payload = protowire.AppendBytes(payload, container)
	return base64.StdEncoding.EncodeToString(payload)
}

func TestConvertGeminiRequestToAntigravityDefaultsFunctionResponseRoleToUser(t *testing.T) {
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
				input := []byte(`{"contents":[{"role":"model","parts":[{"functionCall":{"name":"lookup"` +
					(`,"args":{}}}]},{"role":"user","parts":[{"text":"before"}]},` +
						`{`) +
					testCase.role +
					`"parts":[{"` +
					testCase.partKey +
					`":{"name":"lookup","response":{"result":"ok"}}}]}]}`)

				output, err := sdktranslator.TranslateRequestChecked(
					t.Context(), sdktranslator.FormatGemini,
					sdktranslator.FormatAntigravity, "gemini-3-pro-preview", input, false,
				)
				if err != nil {
					t.Fatal(err)
				}
				turns := gjson.GetBytes(output, "request.contents").Array()
				if len(turns) != 3 || turns[1].Get("role").String() != "user" ||
					turns[1].Get("parts.0."+testCase.partKey+".response.result").String() != "ok" ||
					turns[2].Get("role").String() != "user" || turns[2].Get("parts.0.text").String() != "before" {
					t.Fatalf("expected the response as a user turn before deferred text: %s", output)
				}
			},
		)
	}
}

func TestRegisteredAntigravityGeminiToolResultTurns(t *testing.T) {
	input := []byte(`{"contents":[
		{"role":"user","parts":[{"text":"start"}]},
		{"role":"model","parts":[
			{"functionCall":{"id":"call_a","name":"lookup"}},
			{"functionCall":{"id":"call_b","name":"lookup"}}
		]},
		{"parts":[
			{"text":"first note"},
			{"functionResponse":{"id":"call_b","response":{"result":"B"}}},
			{"inline_data":{"mime_type":"image/png","data":"Qg=="}}
		]},
		{"role":"user","parts":[{"inlineData":{"mimeType":"image/png","data":"VQ=="}},{"text":"second note"}]},
		{"role":"function","parts":[
			{"functionResponse":{"id":"call_b","response":{"result":"duplicate"}}},
			{"functionResponse":{"id":"call_future","name":"lookup","response":{"result":"too early"}}},
			{"functionResponse":{"id":"call_a","response":{"output":{"value":"A"}}}},
			{"text":"third note"}
		]},
		{"role":"model","parts":[
			{"functionCall":{"id":"call_future","name":"lookup"}},
			{"functionCall":{"id":"call_a","name":"calculate"}}
		]},
		{"role":"user","parts":[
			{"functionResponse":{"id":"call_a","response":{"result":"reused A"}}},
			{"functionResponse":{"id":"call_future","response":{"result":"now"}}}
		]}
	]}`)
	out, err := sdktranslator.TranslateRequestChecked(
		t.Context(), sdktranslator.FormatGemini,
		sdktranslator.FormatAntigravity, "gemini-3-pro-preview", input, false,
	)
	if err != nil {
		t.Fatal(err)
	}
	turns := gjson.GetBytes(out, "request.contents").Array()
	if len(turns) != 8 {
		t.Fatalf("expected two model/result pairs and four ordinary user turns: %s", out)
	}
	if err := signature.ValidateGeminiFunctionCallPairing(out); err != nil {
		t.Fatalf("invalid tool result pairing: %v; output=%s", err, out)
	}
	for path, want := range map[string]string{
		"2.parts.#": "2", "2.parts.0.functionResponse.id": `"call_a"`,
		"2.parts.0.functionResponse.response": `{"output":{"value":"A"}}`,
		"2.parts.1.functionResponse.id":       `"call_b"`, "2.parts.1.functionResponse.response.result": `"B"`,
		"2.parts.1.functionResponse.parts.0.inlineData.data": `"Qg=="`,
		"3.role": `"user"`, "3.parts.0.text": `"first note"`,
		"4.parts.0.inlineData.data": `"VQ=="`, "4.parts.1.text": `"second note"`,
		"5.role": `"user"`, "5.parts.0.text": `"third note"`,
		"7.parts.#": "2", "7.parts.0.functionResponse.response.result": `"now"`,
		"7.parts.1.functionResponse.name": `"calculate"`, "7.parts.1.functionResponse.response.result": `"reused A"`,
	} {
		if got := gjson.GetBytes(out, "request.contents."+path).Raw; got != want {
			t.Errorf("contents.%s = %s, want %s; output=%s", path, got, want, out)
		}
	}
}

func TestRegisteredAntigravityGeminiKeepsUserPartsWithoutMatchedBatch(t *testing.T) {
	input := []byte(`{"contents":[
		{"role":"function","parts":[{"functionResponse":{"id":"future","name":"lookup","response":{` +
		`"result":"orphan"}}},{"text":"start"}]},
		{"role":"model","parts":[{"functionCall":{"id":"call_a","name":"lookup"}},{"functionCall":{` +
		`"id":"future","name":"lookup"}}]},
		{"role":"function","parts":[
			{"functionResponse":{"id":"call_a","name":"lookup","response":{"result":"partial"}}},
			{"functionResponse":{"id":"other","name":"lookup","response":{"result":"not future"}}},
			{"text":"keep partial turn text"}
		]}
	]}`)
	out, err := sdktranslator.TranslateRequestChecked(
		t.Context(), sdktranslator.FormatGemini,
		sdktranslator.FormatAntigravity, "gemini-3-pro-preview", input, false,
	)
	if err != nil {
		t.Fatal(err)
	}
	turns := gjson.GetBytes(out, "request.contents").Array()
	if len(turns) != 3 || turns[0].Get("parts.#").Int() != 1 || turns[0].Get("parts.0.text").String() != "start" ||
		turns[2].Get("role").String() != "user" || turns[2].Get("parts.#").Int() != 1 ||
		turns[2].Get("parts.0.text").String() != "keep partial turn text" {
		t.Fatalf("expected ordinary user parts without orphan or partial results: %s", out)
	}
}

func TestRegisteredAntigravityGeminiKeepsRealSystemParts(t *testing.T) {
	for _, key := range []string{"systemInstruction", "system_instruction"} {
		t.Run(
			key, func(t *testing.T) {
				input := []byte(
					`{"` +
						key + (`":{"role":"user","parts":[{}, {"text":"keep"}, {}, {"inlineData":{` +
						`"mimeType":"image/png","data":"YQ=="}}]},
				"contents":[{"role":"user","parts":[{"text":"start"}]}]}`),
				)
				out, err := sdktranslator.TranslateRequestChecked(
					t.Context(), sdktranslator.FormatGemini,
					sdktranslator.FormatAntigravity, "gemini-3-pro-preview", input, false,
				)
				if err != nil {
					t.Fatal(err)
				}
				instruction := gjson.GetBytes(out, "request.systemInstruction")
				if instruction.Get("role").String() != "user" || instruction.Get("parts.#").Int() != 2 ||
					instruction.Get("parts.0.text").
						String() !=
						"keep" || instruction.Get("parts.1.inlineData.data").String() != "YQ==" ||
					gjson.GetBytes(out, "request.system_instruction").Exists() {
					t.Fatalf("system parts were not cleaned and preserved in order: %s", out)
				}
			},
		)
	}
}

func TestRegisteredAntigravityGeminiCanonicalizesOnlyMediaParts(t *testing.T) {
	input := []byte(
		`{"system_instruction":{"parts":[{"file_data":{"mime_type":"application/pdf","file_uri":"gs://fixture/` +
			`system.pdf"}}]},
		"contents":[{"role":"model","parts":[{"functionCall":{"name":"lookup","id":"fixture","args":{` +
			`"inline_data":{"mime_type":"business-value"}}}}]},
		{"role":"user","parts":[{"functionResponse":{"name":"lookup","id":"fixture","response":{` +
			`"result":{"mime_type":"result-value"}},"parts":[{"inline_data":{"mime_type":"image/png","data":"YQ=="}}` +
			`]}}]},
		{"role":"user","parts":[{"inlineData":{"mimeType":"image/webp","mime_type":"image/png","data":"Yg=="}}]}]}`,
	)
	out, err := sdktranslator.TranslateRequestChecked(
		t.Context(), sdktranslator.FormatGemini,
		sdktranslator.FormatAntigravity, "gemini-3-pro-preview", input, false,
	)
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{
		"request.systemInstruction.parts.0.fileData.fileUri":                      "gs://fixture/system.pdf",
		"request.systemInstruction.parts.0.fileData.mimeType":                     "application/pdf",
		"request.contents.0.parts.0.functionCall.args.inline_data.mime_type":      "business-value",
		"request.contents.1.parts.0.functionResponse.response.result.mime_type":   "result-value",
		"request.contents.1.parts.0.functionResponse.parts.0.inlineData.mimeType": "image/png",
		"request.contents.1.parts.0.functionResponse.parts.0.inlineData.data":     "YQ==",
		"request.contents.2.parts.0.inlineData.mimeType":                          "image/webp",
	} {
		if got := gjson.GetBytes(out, path).String(); got != want {
			t.Fatalf("%s = %q, want %q: %s", path, got, want, out)
		}
	}
	if gjson.GetBytes(out, "request.contents.1.parts.0.functionResponse.parts.0.inline_data").Exists() ||
		gjson.GetBytes(out, "request.contents.2.parts.0.inlineData.mime_type").Exists() {
		t.Fatalf("obsolete media aliases remain: %s", out)
	}
}

func TestConvertGeminiRequestToAntigravity_PreserveValidSignature(t *testing.T) {
	validSignature := validGeminiThoughtSignature()
	inputJSON := []byte(fmt.Sprintf(
		`{
		"model": "gemini-3-pro-preview",
		"contents": [
			{
				"role": "model",
				"parts": [
					{"functionCall": {"name": "test_tool", "args": {}}, "thoughtSignature": "%s"}
				]
			}
		]
	}`, validSignature,
	))

	output := ConvertGeminiRequestToAntigravity("gemini-3-pro-preview", inputJSON, false)
	outputStr := string(output)

	// Check that valid thoughtSignature is preserved
	parts := gjson.Get(outputStr, "request.contents.0.parts").Array()
	if len(parts) != 1 {
		t.Fatalf("Expected 1 part, got %d", len(parts))
	}

	sig := parts[0].Get("thoughtSignature").String()
	if sig != validSignature {
		t.Errorf("Expected thoughtSignature '%s', got '%s'", validSignature, sig)
	}
}

func TestConvertGeminiRequestToAntigravity_RemovesGeminiSignatureForClaudeTarget(t *testing.T) {
	validSignature := validGeminiThoughtSignature()
	inputJSON := []byte(fmt.Sprintf(
		`{
			"contents": [{
				"role": "model",
				"parts": [
					{"thought": true, "text": "hidden", "thoughtSignature": "%s"},
					{"functionCall": {"name": "test_tool", "args": {}}, "thoughtSignature": "%s"}
				]
			}]
		}`, validSignature, validSignature,
	))

	output := ConvertGeminiRequestToAntigravity("claude-sonnet-4-5", inputJSON, false)
	parts := gjson.GetBytes(output, "request.contents.0.parts").Array()
	if len(parts) != 1 {
		t.Fatalf("parts len = %d, want 1; output: %s", len(parts), output)
	}
	if !parts[0].Get("functionCall").Exists() {
		t.Fatalf("expected functionCall to remain; output: %s", output)
	}
	if parts[0].Get("thoughtSignature").Exists() {
		t.Fatalf("thoughtSignature should be removed for Claude target; output: %s", output)
	}
	if signature.DetectProvider(validSignature) != signature.ProviderGemini {
		t.Fatalf("test signature should be detected as Gemini")
	}
}

func TestConvertGeminiRequestToAntigravity_DropsSignatureOnlyPartForClaudeTarget(t *testing.T) {
	validSignature := validGeminiThoughtSignature()
	inputJSON := []byte(fmt.Sprintf(
		`{
			"contents": [{
				"role": "model",
				"parts": [
					{"thoughtSignature": "%s"},
					{"extra_content": {"google": {"thought_signature": "%s"}}},
					{"functionCall": {"name": "test_tool", "args": {}}, "thoughtSignature": "%s"}
				]
			}]
		}`, validSignature, validSignature, validSignature,
	))

	output := ConvertGeminiRequestToAntigravity("claude-sonnet-4-5", inputJSON, false)
	parts := gjson.GetBytes(output, "request.contents.0.parts").Array()
	if len(parts) != 1 {
		t.Fatalf("parts len = %d, want 1; output: %s", len(parts), output)
	}
	if !parts[0].Get("functionCall").Exists() {
		t.Fatalf("expected functionCall to remain; output: %s", output)
	}
	if parts[0].Get("thoughtSignature").Exists() {
		t.Fatalf("thoughtSignature should be removed for Claude target; output: %s", output)
	}
}

func TestConvertGeminiRequestToAntigravity_AddSkipSentinelToFunctionCall(t *testing.T) {
	// functionCall without signature should get skip_thought_signature_validator
	inputJSON := []byte(`{
		"model": "gemini-3-pro-preview",
		"contents": [
			{
				"role": "model",
				"parts": [
					{"functionCall": {"name": "test_tool", "args": {}}}
				]
			}
		]
	}`)

	output := ConvertGeminiRequestToAntigravity("gemini-3-pro-preview", inputJSON, false)
	outputStr := string(output)

	// Check that skip_thought_signature_validator is added to functionCall
	sig := gjson.Get(outputStr, "request.contents.0.parts.0.thoughtSignature").String()
	expectedSig := "skip_thought_signature_validator"
	if sig != expectedSig {
		t.Errorf("Expected skip sentinel '%s', got '%s'", expectedSig, sig)
	}
}

func TestConvertGeminiRequestToAntigravity_ParallelFunctionCalls(t *testing.T) {
	// Only the first functionCall receives the synthetic bypass signature
	inputJSON := []byte(`{
		"model": "gemini-3-pro-preview",
		"contents": [
			{
				"role": "model",
				"parts": [
					{"functionCall": {"name": "tool_one", "args": {"a": "1"}}},
					{"functionCall": {"name": "tool_two", "args": {"b": "2"}}}
				]
			}
		]
	}`)

	output := ConvertGeminiRequestToAntigravity("gemini-3-pro-preview", inputJSON, false)
	outputStr := string(output)

	parts := gjson.Get(outputStr, "request.contents.0.parts").Array()
	if len(parts) != 2 {
		t.Fatalf("Expected 2 parts, got %d", len(parts))
	}

	if got := parts[0].Get("thoughtSignature").String(); got != "skip_thought_signature_validator" {
		t.Errorf("first part signature = %q, want skip sentinel", got)
	}
	if got := parts[1].Get("thoughtSignature").String(); got != "" {
		t.Errorf("parallel sibling signature = %q, want unsigned", got)
	}
}

func TestRewriteGeminiFunctionNamesReusesNormalizedPayload(t *testing.T) {
	input := []byte((`{"request":{"contents":[{"role":"model","parts":[{"functionCall":{"name":"lookup","args"` +
		`:{}}}]},{"role":"user","parts":[{"functionResponse":{"name":"lookup","response":{"result":"ok"}}}]}]` +
		`,"toolConfig":{"functionCallingConfig":{"allowedFunctionNames":["lookup"]}}}}`))

	output := rewriteGeminiFunctionNames(input, nil)

	if &output[0] != &input[0] {
		t.Fatal("normalized function names caused a payload copy")
	}
}

func TestRemoveEmptyGeminiFunctionToolsReusesNormalizedPayload(t *testing.T) {
	input := []byte(`{"request":{"tools":[{"functionDeclarations":[{"name":"lookup"}]}]}}`)

	output := removeEmptyGeminiFunctionTools(input)

	if &output[0] != &input[0] {
		t.Fatal("non-empty tools caused a payload copy")
	}
}

func TestRemoveEmptyGeminiFunctionToolsDeletesEmptyArray(t *testing.T) {
	input := []byte(`{"request":{"tools":[]}}`)

	output := removeEmptyGeminiFunctionTools(input)

	if gjson.GetBytes(output, "request.tools").Exists() {
		t.Fatalf("empty tools should be removed: %s", output)
	}
}

func TestRewriteGeminiFunctionNamesNormalizesNonStringNames(t *testing.T) {
	input := []byte(`{"request":{"contents":[{"role":"model","parts":[{"functionCall":{"nam` +
		`e":true,"args":{}}}]}],"toolConfig":{"functionCallingConfig":{"allowed` +
		`FunctionNames":[true]}}}}`)

	output := rewriteGeminiFunctionNames(input, nil)

	if name := gjson.GetBytes(
		output, "request.contents.0.parts.0.functionCall.name",
	); name.Type != gjson.String || name.String() != "true" {
		t.Fatalf("functionCall.name = %s, want string true", name.Raw)
	}
	if name := gjson.GetBytes(
		output, "request.toolConfig.functionCallingConfig.allowedFunctionNames.0",
	); name.Type != gjson.String || name.String() != "true" {
		t.Fatalf("allowedFunctionNames.0 = %s, want string true", name.Raw)
	}
}

func TestConvertGeminiRequestToAntigravityUsesRequestScopedFunctionNames(t *testing.T) {
	input := []byte(`{
		"tools":[{"functionDeclarations":[
			{"name":"foo bar"},
			{"name":"foo-bar"},
			{"name":"foo bar"}
		]}],
		"contents":[{"role":"model","parts":[
			{"functionCall":{"name":"foo bar","args":{}}},
			{"functionCall":{"name":"foo-bar","args":{}}}
		]}],
		"toolConfig":{"functionCallingConfig":{"allowedFunctionNames":["foo bar","foo-bar"]}}
	}`)

	output := ConvertGeminiRequestToAntigravity("gemini-3-pro-preview", input, false)
	declarations := gjson.GetBytes(output, "request.tools.0.functionDeclarations").Array()
	if len(declarations) != 2 {
		t.Fatalf("function declarations len = %d, want 2; output: %s", len(declarations), output)
	}
	firstName := declarations[0].Get("name").String()
	secondName := declarations[1].Get("name").String()
	if firstName == "" || secondName == "" || firstName == secondName {
		t.Fatalf("mapped names = %q, %q, want distinct non-empty names", firstName, secondName)
	}
	if got := gjson.GetBytes(output, "request.contents.0.parts.0.functionCall.name").String(); got != firstName {
		t.Fatalf("first functionCall name = %q, want %q", got, firstName)
	}
	if got := gjson.GetBytes(output, "request.contents.0.parts.1.functionCall.name").String(); got != secondName {
		t.Fatalf("second functionCall name = %q, want %q", got, secondName)
	}
	allowedNames := gjson.GetBytes(output, "request.toolConfig.functionCallingConfig.allowedFunctionNames").
		Array()
	if len(allowedNames) != 2 || allowedNames[0].String() != firstName ||
		allowedNames[1].String() != secondName {
		t.Fatalf("allowed function names do not match declarations: %s", output)
	}
}

func TestFixCLIToolResponseReusesHistoryWithoutFunctionResponses(t *testing.T) {
	input := []byte(
		`{"request":{"contents":[{"role":"user","parts":[{"text":"hello"}]},` +
			`{"role":"model","parts":[{"text":` +
			`"world"}]}]}}`,
	)

	output, errFix := fixCLIToolResponse(input)
	if errFix != nil {
		t.Fatalf("fixCLIToolResponse returned an error: %v", errFix)
	}
	if string(output) != string(input) {
		t.Fatalf("history changed:\n got: %s\nwant: %s", output, input)
	}
	if &output[0] != &input[0] {
		t.Fatal("history without function responses caused a payload copy")
	}
}

func TestFixCLIToolResponsePreservesObjectNormalization(t *testing.T) {
	input := []byte(`{"request":{"contents":{"first":{"role":"user","parts":[{"text":"hello"}]}}}}`)

	output, errFix := fixCLIToolResponse(input)
	if errFix != nil {
		t.Fatalf("fixCLIToolResponse returned an error: %v", errFix)
	}
	if !gjson.GetBytes(output, "request.contents").IsArray() {
		t.Fatalf("contents should be normalized to an array: %s", output)
	}
}

func TestConvertGeminiRequestToAntigravityBoundsLargePayloadCopies(t *testing.T) {
	const inlineDataSize = 4 << 20
	input := []byte(`{"contents":[{"role":"user","parts":[{"inlineData":{"mimeType":"image/png","data":"` +
		strings.Repeat("A", inlineDataSize) + `"}},{"text":"describe"}]}]}`)

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	output := ConvertGeminiRequestToAntigravity("gemini-3-flash", input, false)
	runtime.ReadMemStats(&after)

	if got := gjson.GetBytes(
		output, "request.contents.0.parts.0.inlineData.data",
	).String(); len(got) != inlineDataSize {
		t.Fatalf("inline data length = %d, want %d", len(got), inlineDataSize)
	}
	if got := gjson.GetBytes(output, "model").String(); got != "gemini-3-flash" {
		t.Fatalf("model = %q, want gemini-3-flash", got)
	}
	if got := gjson.GetBytes(output, "request.safetySettings"); !got.IsArray() {
		t.Fatalf("request.safetySettings = %s, want array", got.Raw)
	}

	const allowedCopies = 3
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > allowedCopies*inlineDataSize {
		t.Fatalf(
			"conversion allocated %d bytes for a %d byte payload, want at most %d",
			allocated,
			inlineDataSize,
			allowedCopies*inlineDataSize,
		)
	}
}

func TestFixCLIToolResponse_PreservesFunctionResponseParts(t *testing.T) {
	// When functionResponse contains a "parts" field with inlineData (from Claude
	// translator's image embedding), fixCLIToolResponse should preserve it as-is.
	// parseFunctionResponseRaw returns response.Raw for valid JSON objects,
	// so extra fields like "parts" survive the pipeline.
	//goland:noinspection SpellCheckingInspection
	input := `{
		"model": "claude-opus-4-6-thinking",
		"request": {
			"contents": [
				{
					"role": "model",
					"parts": [
						{
							"functionCall": {"name": "screenshot", "args": {}}
						}
					]
				},
				{
					"role": "function",
					"parts": [
						{
							"functionResponse": {
								"id": "tool-001",
								"name": "screenshot",
								"response": {"result": "Screenshot taken"},
								"parts": [
									{"inlineData": {"mimeType": "image/png", "data": "iVBOR"}}
								]
							}
						}
					]
				}
			]
		}
	}`

	result, err := fixCLIToolResponse([]byte(input))
	if err != nil {
		t.Fatalf("fixCLIToolResponse failed: %v", err)
	}

	// Find the function response content (role=function)
	contents := gjson.GetBytes(result, "request.contents").Array()
	var funcContent gjson.Result
	for _, c := range contents {
		if c.Get("role").String() == "function" {
			funcContent = c
			break
		}
	}
	if !funcContent.Exists() {
		t.Fatal("function role content should exist in output")
	}

	// The functionResponse should be preserved with its parts field
	funcResp := funcContent.Get("parts.0.functionResponse")
	if !funcResp.Exists() {
		t.Fatal("functionResponse should exist in output")
	}

	// Verify the parts field with inlineData is preserved
	inlineParts := funcResp.Get("parts").Array()
	if len(inlineParts) != 1 {
		t.Fatalf("Expected 1 inlineData part in functionResponse.parts, got %d", len(inlineParts))
	}
	if inlineParts[0].Get("inlineData.mimeType").String() != "image/png" {
		t.Errorf("Expected mimeType 'image/png', got '%s'", inlineParts[0].Get("inlineData.mimeType").String())
	}
	//goland:noinspection SpellCheckingInspection
	if inlineParts[0].Get("inlineData.data").String() != "iVBOR" {
		//goland:noinspection SpellCheckingInspection
		t.Errorf("Expected data 'iVBOR', got '%s'", inlineParts[0].Get("inlineData.data").String())
	}

	// Verify response.result is also preserved
	if funcResp.Get("response.result").String() != "Screenshot taken" {
		t.Errorf(
			"Expected response.result 'Screenshot taken', got '%s'",
			funcResp.Get("response.result").String(),
		)
	}
}

func TestFixCLIToolResponse_BackfillsEmptyFunctionResponseName(t *testing.T) {
	// When the Amp client sends functionResponse with an empty name,
	// fixCLIToolResponse should backfill it from the corresponding functionCall.
	input := `{
		"model": "gemini-3-pro-preview",
		"request": {
			"contents": [
				{
					"role": "model",
					"parts": [
						{"functionCall": {"name": "Bash", "args": {"cmd": "ls"}}}
					]
				},
				{
					"role": "function",
					"parts": [
						{"functionResponse": {"name": "", "response": {"output": "file1.txt"}}}
					]
				}
			]
		}
	}`

	result, err := fixCLIToolResponse([]byte(input))
	if err != nil {
		t.Fatalf("fixCLIToolResponse failed: %v", err)
	}

	contents := gjson.GetBytes(result, "request.contents").Array()
	var funcContent gjson.Result
	for _, c := range contents {
		if c.Get("role").String() == "function" {
			funcContent = c
			break
		}
	}
	if !funcContent.Exists() {
		t.Fatal("function role content should exist in output")
	}

	name := funcContent.Get("parts.0.functionResponse.name").String()
	if name != "Bash" {
		t.Errorf("Expected backfilled name 'Bash', got '%s'", name)
	}
}

func TestFixCLIToolResponse_BackfillsMultipleEmptyNames(t *testing.T) {
	// Parallel function calls: both responses have empty names.
	input := `{
		"model": "gemini-3-pro-preview",
		"request": {
			"contents": [
				{
					"role": "model",
					"parts": [
						{"functionCall": {"name": "Read", "args": {"path": "/a"}}},
						{"functionCall": {"name": "Grep", "args": {"pattern": "x"}}}
					]
				},
				{
					"role": "function",
					"parts": [
						{"functionResponse": {"name": "", "response": {"result": "content a"}}},
						{"functionResponse": {"name": "", "response": {"result": "match x"}}}
					]
				}
			]
		}
	}`

	result, err := fixCLIToolResponse([]byte(input))
	if err != nil {
		t.Fatalf("fixCLIToolResponse failed: %v", err)
	}

	contents := gjson.GetBytes(result, "request.contents").Array()
	var funcContent gjson.Result
	for _, c := range contents {
		if c.Get("role").String() == "function" {
			funcContent = c
			break
		}
	}
	if !funcContent.Exists() {
		t.Fatal("function role content should exist in output")
	}

	parts := funcContent.Get("parts").Array()
	if len(parts) != 2 {
		t.Fatalf("Expected 2 function response parts, got %d", len(parts))
	}

	name0 := parts[0].Get("functionResponse.name").String()
	name1 := parts[1].Get("functionResponse.name").String()
	if name0 != "Read" {
		t.Errorf("Expected first response name 'Read', got '%s'", name0)
	}
	if name1 != "Grep" {
		t.Errorf("Expected second response name 'Grep', got '%s'", name1)
	}
}

func TestFixCLIToolResponse_PreservesExistingName(t *testing.T) {
	// When functionResponse already has a valid name, it should be preserved.
	input := `{
		"model": "gemini-3-pro-preview",
		"request": {
			"contents": [
				{
					"role": "model",
					"parts": [
						{"functionCall": {"name": "Bash", "args": {}}}
					]
				},
				{
					"role": "function",
					"parts": [
						{"functionResponse": {"name": "Bash", "response": {"result": "ok"}}}
					]
				}
			]
		}
	}`

	result, err := fixCLIToolResponse([]byte(input))
	if err != nil {
		t.Fatalf("fixCLIToolResponse failed: %v", err)
	}

	contents := gjson.GetBytes(result, "request.contents").Array()
	var funcContent gjson.Result
	for _, c := range contents {
		if c.Get("role").String() == "function" {
			funcContent = c
			break
		}
	}
	if !funcContent.Exists() {
		t.Fatal("function role content should exist in output")
	}

	name := funcContent.Get("parts.0.functionResponse.name").String()
	if name != "Bash" {
		t.Errorf("Expected preserved name 'Bash', got '%s'", name)
	}
}

func TestFixCLIToolResponse_MoreResponsesThanCalls(t *testing.T) {
	// If there are more function responses than calls, unmatched extras are discarded by grouping.
	input := `{
		"model": "gemini-3-pro-preview",
		"request": {
			"contents": [
				{
					"role": "model",
					"parts": [
						{"functionCall": {"name": "Bash", "args": {}}}
					]
				},
				{
					"role": "function",
					"parts": [
						{"functionResponse": {"name": "", "response": {"result": "ok"}}},
						{"functionResponse": {"name": "", "response": {"result": "extra"}}}
					]
				}
			]
		}
	}`

	result, err := fixCLIToolResponse([]byte(input))
	if err != nil {
		t.Fatalf("fixCLIToolResponse failed: %v", err)
	}

	contents := gjson.GetBytes(result, "request.contents").Array()
	var funcContent gjson.Result
	for _, c := range contents {
		if c.Get("role").String() == "function" {
			funcContent = c
			break
		}
	}
	if !funcContent.Exists() {
		t.Fatal("function role content should exist in output")
	}

	if len(contents) != 2 || funcContent.Get("parts.#").Int() != 1 ||
		funcContent.Get("parts.0.functionResponse.name").String() != "Bash" ||
		funcContent.Get("parts.0.functionResponse.response.result").String() != "ok" {
		t.Fatalf("expected only the first result with the call name backfilled: %s", result)
	}
}

func TestFixCLIToolResponse_MultipleGroupsFIFO(t *testing.T) {
	// Two sequential function call groups should be matched FIFO.
	input := `{
		"model": "gemini-3-pro-preview",
		"request": {
			"contents": [
				{
					"role": "model",
					"parts": [
						{"functionCall": {"name": "Read", "args": {}}}
					]
				},
				{
					"role": "function",
					"parts": [
						{"functionResponse": {"name": "", "response": {"result": "file content"}}}
					]
				},
				{
					"role": "model",
					"parts": [
						{"functionCall": {"name": "Grep", "args": {}}}
					]
				},
				{
					"role": "function",
					"parts": [
						{"functionResponse": {"name": "", "response": {"result": "match"}}}
					]
				}
			]
		}
	}`

	result, err := fixCLIToolResponse([]byte(input))
	if err != nil {
		t.Fatalf("fixCLIToolResponse failed: %v", err)
	}

	contents := gjson.GetBytes(result, "request.contents").Array()
	var funcContents []gjson.Result
	for _, c := range contents {
		if c.Get("role").String() == "function" {
			funcContents = append(funcContents, c)
		}
	}
	if len(funcContents) != 2 {
		t.Fatalf("Expected 2 function contents, got %d", len(funcContents))
	}

	name0 := funcContents[0].Get("parts.0.functionResponse.name").String()
	name1 := funcContents[1].Get("parts.0.functionResponse.name").String()
	if name0 != "Read" {
		t.Errorf("Expected first group name 'Read', got '%s'", name0)
	}
	if name1 != "Grep" {
		t.Errorf("Expected second group name 'Grep', got '%s'", name1)
	}
}

func TestConvertGeminiRequestToAntigravity_ClaudeModelNormalizesStrictClaudeThoughtSignature(t *testing.T) {
	nativeSig := testAntigravityGeminiClaudeSignature(t)
	expectedSig, ok := signature.CompatibleAntigravityClaudeThinkingSignature(nativeSig)
	if !ok {
		t.Fatal("test Claude signature should be compatible with Antigravity Claude")
	}

	inputJSON := []byte(`{
		"model": "claude-opus-4-6-thinking",
		"contents": [
			{
				"role": "model",
				"parts": [
					{"text": "internal reasoning", "thought": true, "thoughtSignature": "` + nativeSig + `"},
					{"text": "visible answer"}
				]
			},
			{
				"role": "user",
				"parts": [{"text": "continue"}]
			}
		]
	}`)

	output := ConvertGeminiRequestToAntigravity("claude-opus-4-6-thinking", inputJSON, false)

	part := gjson.GetBytes(output, "request.contents.0.parts.0")
	if !part.Get("thought").Bool() {
		t.Fatalf("first part should remain thought. Output: %s", output)
	}
	if got := part.Get("thoughtSignature").String(); got != expectedSig {
		t.Fatalf("thoughtSignature = %q, want %q. Output: %s", got, expectedSig, output)
	}
}

func TestConvertGeminiRequestToAntigravity_ClaudeModelDropsNonStrictEPrefixThoughtSignature(t *testing.T) {
	looseEPrefix := base64.StdEncoding.EncodeToString([]byte{0x12, 0x01, 0x02})
	if looseEPrefix[0] != 'E' {
		t.Fatalf("test signature should start with E, got %q", looseEPrefix[:1])
	}

	inputJSON := []byte(`{
		"model": "claude-opus-4-6-thinking",
		"contents": [
			{
				"role": "model",
				"parts": [
					{"text": "must not reach Claude", "thought": true, "thoughtSignature": "` + looseEPrefix + `"},
					{"text": "visible answer"}
				]
			},
			{
				"role": "user",
				"parts": [{"text": "continue"}]
			}
		]
	}`)

	output := ConvertGeminiRequestToAntigravity("claude-opus-4-6-thinking", inputJSON, false)

	if gjson.GetBytes(output, `request.contents.#.parts.#(thought=true)#`).Int() != 0 {
		t.Fatalf("non-strict E-prefix thought block should be dropped. Output: %s", output)
	}
	if got := gjson.GetBytes(output, "request.contents.0.parts.0.text").String(); got != "visible answer" {
		t.Fatalf("visible text = %q, want visible answer. Output: %s", got, output)
	}
}

func TestConvertGeminiRequestToAntigravity_ClaudeModelDropsEmptyThoughtText(t *testing.T) {
	nativeSig := testAntigravityGeminiClaudeSignature(t)
	inputJSON := []byte(`{
		"model": "claude-opus-4-6-thinking",
		"contents": [
			{
				"role": "model",
				"parts": [
					{"text": "", "thought": true, "thoughtSignature": "` + nativeSig + `"},
					{"text": "visible answer"}
				]
			},
			{
				"role": "user",
				"parts": [{"text": "continue"}]
			}
		]
	}`)

	output := ConvertGeminiRequestToAntigravity("claude-opus-4-6-thinking", inputJSON, false)

	if gjson.GetBytes(output, `request.contents.#.parts.#(thought=true)#`).Int() != 0 {
		t.Fatalf("empty-text thought block should be dropped for Antigravity Claude. Output: %s", output)
	}
	if got := gjson.GetBytes(output, "request.contents.0.parts.0.text").String(); got != "visible answer" {
		t.Fatalf("visible text = %q, want visible answer. Output: %s", got, output)
	}
}

func TestConvertGeminiRequestToAntigravity_ClaudeModelStripsUnneededFunctionCallSignature(t *testing.T) {
	nativeSig := testAntigravityGeminiClaudeSignature(t)
	inputJSON := []byte(`{
		"model": "claude-opus-4-6-thinking",
		"contents": [
			{
				"role": "model",
				"parts": [
					{"functionCall": {"name": "test_tool", "args": {}}, "thoughtSignature": "` + nativeSig + `"}
				]
			}
		]
	}`)

	output := ConvertGeminiRequestToAntigravity("claude-opus-4-6-thinking", inputJSON, false)

	part := gjson.GetBytes(output, "request.contents.0.parts.0")
	if !part.Get("functionCall").Exists() {
		t.Fatalf("functionCall should be preserved. Output: %s", output)
	}
	if part.Get("thoughtSignature").Exists() {
		t.Fatalf("functionCall thoughtSignature should be stripped for Claude target. Output: %s", output)
	}
}

func testAntigravityGeminiClaudeSignature(t *testing.T) string {
	t.Helper()
	var channelBlock []byte
	channelBlock = protowire.AppendTag(channelBlock, 1, protowire.VarintType)
	channelBlock = protowire.AppendVarint(channelBlock, 12)
	channelBlock = protowire.AppendTag(channelBlock, 2, protowire.VarintType)
	channelBlock = protowire.AppendVarint(channelBlock, 2)
	channelBlock = protowire.AppendTag(channelBlock, 6, protowire.BytesType)
	channelBlock = protowire.AppendString(channelBlock, "claude-sonnet-4-6")

	var container []byte
	container = protowire.AppendTag(container, 1, protowire.BytesType)
	container = protowire.AppendBytes(container, channelBlock)

	var payload []byte
	payload = protowire.AppendTag(payload, 2, protowire.BytesType)
	payload = protowire.AppendBytes(payload, container)
	payload = protowire.AppendTag(payload, 3, protowire.VarintType)
	payload = protowire.AppendVarint(payload, 1)
	return base64.StdEncoding.EncodeToString(payload)
}

func TestSanitizeAntigravityClaudeGeminiRequestSignatures_PreservesNumberPrecision(t *testing.T) {
	inputJSON := []byte(`{
		"project": "",
		"model": "claude-sonnet-4-6",
		"request": {
			"contents": [
				{
					"role": "model",
					"parts": [
						{
							"text": "thinking",
							"thought": true,
							"thoughtSignature": "invalid"
						},
						{
							"functionCall": {
								"name": "calc",
								"args": {
									"n": 12345678901234567890,
									"big": 9007199254740993
								}
							}
						}
					]
				}
			]
		}
	}`)

	output := SanitizeAntigravityClaudeGeminiRequestSignatures("claude-sonnet-4-6", inputJSON)
	outputStr := string(output)

	bigVal := gjson.Get(outputStr, "request.contents.0.parts.0.functionCall.args.big").Raw
	nVal := gjson.Get(outputStr, "request.contents.0.parts.0.functionCall.args.n").Raw

	if bigVal != "9007199254740993" {
		t.Errorf("Precision lost for big: got %s, want 9007199254740993", bigVal)
	}
	if nVal != "12345678901234567890" {
		t.Errorf("Precision lost for n: got %s, want 12345678901234567890", nVal)
	}
}

func TestSanitizeAntigravityClaudeGeminiRequestSignatures_StripsFunctionCallSignatureForClaudeModel(
	t *testing.T,
) {
	inputJSON := []byte(`{
		"project": "",
		"model": "claude-sonnet-4-6",
		"request": {
			"contents": [
				{
					"role": "model",
					"parts": [
						{
							"functionCall": {
								"name": "calc",
								"args": {}
							},
							"thoughtSignature": "skip_thought_signature_validator"
						}
					]
				}
			]
		}
	}`)

	output := SanitizeAntigravityClaudeGeminiRequestSignatures("claude-sonnet-4-6", inputJSON)
	outputStr := string(output)

	sig := gjson.Get(outputStr, "request.contents.0.parts.0.thoughtSignature")
	if sig.Exists() {
		t.Fatalf(
			"expected functionCall thoughtSignature to be stripped for Claude target model, got %s",
			sig.Raw,
		)
	}
}

func TestConvertGeminiRequestToAntigravityNormalizesResponseJSONSchema(t *testing.T) {
	tests := []struct {
		name          string
		input         string
		containerPath string
		wantSchema    string
	}{
		{
			name: "camel case",
			input: `{
				"contents":[{"role":"user","parts":[{"text":"hello"}]}],
				"generationConfig":{"responseJsonSchema":{
					"type":"object",
					"properties":{"message":{"type":"string"}},
					"required":["message"],
					"additionalProperties":false
				}}
			}`,
			containerPath: "request.generationConfig",
			wantSchema: `{"type":"object","properties":{"message":{"type":"string"}},` +
				`"required":["message"],"additionalProperties":` +
				`false}`,
		},
		{
			name: "snake case",
			input: `{
				"contents":[{"role":"user","parts":[{"text":"hello"}]}],
				"generation_config":{"response_json_schema":{"type":"array","items":{"type":"integer"}}}
			}`,
			containerPath: "request.generation_config",
			wantSchema:    `{"type":"array","items":{"type":"integer"}}`,
		},
		{
			name: "snake response schema alias",
			input: `{
				"contents":[{"role":"user","parts":[{"text":"hello"}]}],
				"generation_config":{"response_schema":{"type":"boolean"}}
			}`,
			containerPath: "request.generation_config",
			wantSchema:    `{"type":"boolean"}`,
		},
		{
			name: "malformed scalar remains explicit",
			input: `{
				"contents":[{"role":"user","parts":[{"text":"hello"}]}],
				"generationConfig":{"responseJsonSchema":"invalid schema"}
			}`,
			containerPath: "request.generationConfig",
			wantSchema:    `"invalid schema"`,
		},
	}

	for _, test := range tests {
		t.Run(
			test.name, func(t *testing.T) {
				output := ConvertGeminiRequestToAntigravity("gemini-3-flash", []byte(test.input), false)
				generationConfig := gjson.GetBytes(output, test.containerPath)
				var gotSchema any
				if err := json.Unmarshal([]byte(generationConfig.Get("responseSchema").Raw), &gotSchema); err != nil {
					t.Fatalf("invalid responseSchema: %v; output: %s", err, output)
				}
				var wantSchema any
				if err := json.Unmarshal([]byte(test.wantSchema), &wantSchema); err != nil {
					t.Fatalf("invalid expected schema: %v", err)
				}
				if !reflect.DeepEqual(gotSchema, wantSchema) {
					t.Fatalf("responseSchema = %#v, want %#v; output: %s", gotSchema, wantSchema, output)
				}
				for _, alias := range []string{"responseJsonSchema", "response_json_schema", "response_schema"} {
					if generationConfig.Get(alias).Exists() {
						t.Fatalf("%s should be removed; output: %s", alias, output)
					}
				}
			},
		)
	}
}

func TestConvertGeminiRequestToAntigravityPreservesCanonicalResponseSchema(t *testing.T) {
	input := []byte(("{\n\t\t\"contents\":[{\"role\":\"user\",\"parts\":[{\"text\":\"hello\"}]}],\n\t\t\"" +
		"generationConfig\":{\n\t\t\t\"responseSchema\":{\"type\":\"object\",\"properties\":{\"canonical\":{" +
		"\"type\":\"string\"}},\"additionalProperties\":false},\n\t\t\t\"responseJsonSchema\":{\"type\":\"" +
		"object\",\"properties\":{\"stale\":{\"type\":\"string\"}}},\n\t\t\t\"response_json_schema\":{\"" +
		"type\":\"object\",\"properties\":{\"alsoStale\":{\"type\":\"string\"}}},\n\t\t\t\"response_schema\":" +
		"{\"type\":\"object\",\"properties\":{\"snakeStale\":{\"type\":\"string\"}}}\n\t\t}\n\t}"))

	output := ConvertGeminiRequestToAntigravity("gemini-3-flash", input, false)
	schema := gjson.GetBytes(output, "request.generationConfig.responseSchema")
	if !schema.Get("properties.canonical").Exists() {
		t.Fatalf("canonical responseSchema was replaced; output: %s", output)
	}
	if schema.Get("properties.stale").Exists() || schema.Get("properties.alsoStale").Exists() ||
		schema.Get("properties.snakeStale").Exists() {
		t.Fatalf("deprecated response schema alias replaced the canonical schema; output: %s", output)
	}
	if additionalProperties := schema.Get("additionalProperties"); !additionalProperties.Exists() ||
		additionalProperties.Bool() {
		t.Fatalf("additionalProperties = %s, want explicit false; output: %s", additionalProperties.Raw, output)
	}
	for _, alias := range []string{"responseJsonSchema", "response_json_schema", "response_schema"} {
		if gjson.GetBytes(output, "request.generationConfig."+alias).Exists() {
			t.Fatalf("%s should be removed; output: %s", alias, output)
		}
	}
}

func TestConvertGeminiRequestToAntigravityUsesResponseSchemaCleanerOnlyOnSelectedNode(t *testing.T) {
	input := []byte(`{
		"contents":[{"role":"user","parts":[{"text":"hello"}]}],
		"metadata":{"default":"keep-default","title":"keep-title","format":"keep-format","const":"keep-const"},
		"generationConfig":{"responseSchema":{
			"type":"object",
			"properties":{
				"empty":{"type":"object","properties":{}},
				"values":{"type":"array"},
				"choice":{"anyOf":[{"type":"string"},{"type":"integer"}]},
				"code":{"enum":[1,2]}
			}
		}}
	}`)

	output := ConvertGeminiRequestToAntigravity("gemini-3-flash", input, false)
	schema := gjson.GetBytes(output, "request.generationConfig.responseSchema")
	if schema.Get("properties.empty.properties.reason").Exists() ||
		schema.Get("properties.empty.properties._").Exists() {
		t.Fatalf("response schema received a tool placeholder: %s", schema.Raw)
	}
	if schema.Get("properties.values.items").Exists() {
		t.Fatalf("response schema received tool-only array items: %s", schema.Raw)
	}
	if !schema.Get("properties.choice.anyOf").IsArray() {
		t.Fatalf("response schema union was flattened: %s", schema.Raw)
	}
	if got := schema.Get("properties.code.type"); got.Exists() {
		t.Fatalf("response enum forced a tool-only string type: %s", schema.Raw)
	}
	for key, want := range map[string]string{
		"default": "keep-default",
		"title":   "keep-title",
		"format":  "keep-format",
		"const":   "keep-const",
	} {
		if got := gjson.GetBytes(output, "request.metadata."+key).String(); got != want {
			t.Fatalf("request metadata %s = %q, want %q; output=%s", key, got, want, output)
		}
	}
}

func TestConvertGeminiRequestToAntigravityResponseSchemaContainerPriority(t *testing.T) {
	input := []byte(`{
		"contents":[{"role":"user","parts":[{"text":"hello"}]}],
		"generationConfig":{"responseJsonSchema":{"type":"object","properties":{"camel":{"type":"string"}}}},
		"generation_config":{"responseSchema":{"type":"object","properties":{"snake":{"type":"string"}}}}
	}`)

	output := ConvertGeminiRequestToAntigravity("gemini-3-flash", input, false)
	if !gjson.GetBytes(output, "request.generationConfig.responseSchema.properties.camel").Exists() {
		t.Fatalf("camel generationConfig schema did not win: %s", output)
	}
	if gjson.GetBytes(output, "request.generationConfig.responseSchema.properties.snake").Exists() {
		t.Fatalf("lower-priority snake schema replaced camel schema: %s", output)
	}
	if gjson.GetBytes(output, "request.generation_config.responseSchema").Exists() {
		t.Fatalf("lower-priority schema alias survived: %s", output)
	}
}

func TestFixCLIToolResponseAttachesSiblingImagesToNearestResponse(t *testing.T) {
	input := []byte(("{\n\t\t\"request\":{\"contents\":[\n\t\t\t{\"role\":\"model\",\"parts\":[\n\t\t\t\t{\"" +
		"functionCall\":{\"name\":\"read_a\",\"id\":\"call_a\",\"args\":{}}},\n\t\t\t\t{\"functionCall\":{\"" +
		"name\":\"read_b\",\"id\":\"call_b\",\"args\":{}}}\n\t\t\t]},\n\t\t\t{\"role\":\"user\",\"parts\":[\n" +
		"\t\t\t\t{\"inline_data\":{\"data\":\"LEADING\"}},\n\t\t\t\t{\"functionResponse\":{\"name\":\"" +
		"read_a\",\"id\":\"call_a\",\"response\":{\"result\":\"A\"},\"parts\":[{\"inlineData\":{\"mimeType\":" +
		"\"image/gif\",\"data\":\"EXISTING\"}}]}},\n\t\t\t\t{\"inlineData\":{\"mimeType\":\"image/webp\",\"" +
		"data\":\"AFTER_A\"}},\n\t\t\t\t{\"text\":\"keep text\"},\n\t\t\t\t{\"functionResponse\":{\"name\":\"" +
		"read_b\",\"id\":\"call_b\",\"response\":{\"result\":\"B\"}}},\n\t\t\t\t{\"inline_data\":{\"" +
		"mime_type\":\"image/jpeg\",\"data\":\"AFTER_B\"}},\n\t\t\t\t{\"custom\":{\"value\":\"keep other " +
		"slot\"}}\n\t\t\t]}\n\t\t]}\n\t}"))

	output, err := fixCLIToolResponse(input)
	if err != nil {
		t.Fatalf("fixCLIToolResponse failed: %v", err)
	}
	parts := gjson.GetBytes(output, "request.contents.1.parts").Array()
	if len(parts) != 2 {
		t.Fatalf("function response count = %d, want 2; output=%s", len(parts), output)
	}
	first := parts[0].Get("functionResponse")
	second := parts[1].Get("functionResponse")
	if first.Get("id").String() != "call_a" || second.Get("id").String() != "call_b" {
		t.Fatalf("function response order changed: %s", output)
	}
	firstImages := first.Get("parts").Array()
	if len(firstImages) != 3 {
		t.Fatalf("call_a image count = %d, want 3; output=%s", len(firstImages), output)
	}
	if got := firstImages[0].Get("inlineData.data").String(); got != "EXISTING" {
		t.Fatalf("existing image changed: %q; output=%s", got, output)
	}
	if got := firstImages[1].Get("inlineData.data").String(); got != "LEADING" {
		t.Fatalf("leading image = %q, want LEADING; output=%s", got, output)
	}
	if got := firstImages[1].Get("inlineData.mimeType").String(); got != "image/png" {
		t.Fatalf("default MIME = %q, want image/png; output=%s", got, output)
	}
	if got := firstImages[2].Get("inlineData.data").String(); got != "AFTER_A" {
		t.Fatalf("call_a trailing image = %q, want AFTER_A; output=%s", got, output)
	}
	secondImages := second.Get("parts").Array()
	if len(secondImages) != 1 || secondImages[0].Get("inlineData.data").String() != "AFTER_B" {
		t.Fatalf("call_b image attribution failed: %s", output)
	}
	other := gjson.GetBytes(output, "request.contents.2")
	if other.Get("role").String() != "user" || other.Get("parts.#").Int() != 2 ||
		other.Get("parts.0.text").String() != "keep text" ||
		other.Get("parts.1.custom.value").String() != "keep other slot" {
		t.Fatalf("ordinary parts were not preserved in order: %s", output)
	}
}

func TestConvertGeminiRequestToAntigravityMapsExternalToolNameChains(t *testing.T) {
	input := []byte(`{
		"tools":[{"functionDeclarations":[
			{"name":"read_file"},
			{"name":"external_read_file"},
			{"name":"external_external_read_file"},
			{"name":"external_lookup"}
		]}],
		"toolConfig":{"functionCallingConfig":{"allowedFunctionNames":[
			"read_file","external_read_file","external_external_read_file","external_lookup"
		]}},
		"contents":[
			{"role":"model","parts":[
				{"functionCall":{"name":"read_file","args":{}}},
				{"functionCall":{"name":"external_read_file","args":{}}},
				{"functionCall":{"name":"external_external_read_file","args":{}}},
				{"functionCall":{"name":"external_lookup","args":{}}}
			]},
			{"role":"user","parts":[
				{"functionResponse":{"name":"read_file","response":{"result":"a"}}},
				{"functionResponse":{"name":"external_read_file","response":{"result":"b"}}},
				{"functionResponse":{"name":"external_external_read_file","response":{"result":"c"}}},
				{"functionResponse":{"name":"external_lookup","response":{"result":"d"}}}
			]}
		]
	}`)

	out := ConvertGeminiRequestToAntigravity("gemini-3-flash", input, false)
	want := []string{
		"external_read_file",
		"external_external_read_file",
		"external_external_external_read_file",
		"external_lookup",
	}
	for index, expected := range want {
		paths := []string{
			fmt.Sprintf("request.tools.0.functionDeclarations.%d.name", index),
			fmt.Sprintf("request.toolConfig.functionCallingConfig.allowedFunctionNames.%d", index),
			fmt.Sprintf("request.contents.0.parts.%d.functionCall.name", index),
			fmt.Sprintf("request.contents.1.parts.%d.functionResponse.name", index),
		}
		for _, path := range paths {
			if got := gjson.GetBytes(out, path).String(); got != expected {
				t.Fatalf("%s = %q, want %q; output=%s", path, got, expected, out)
			}
		}
	}
}
