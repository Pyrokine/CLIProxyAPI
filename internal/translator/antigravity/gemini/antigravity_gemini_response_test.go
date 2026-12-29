package gemini

import (
	"context"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
)

func TestRestoreUsageMetadata(t *testing.T) {
	tests := []struct {
		name     string
		input    []byte
		expected string
	}{
		{
			name: "cpaUsageMetadata renamed to usageMetadata",
			input: []byte(
				`{"modelVersion":"gemini-3-pro","cpaUsageMetadata":{"promptTokenCount":` +
					`100,"candidatesTokenCount":` +
					`200}}`,
			),
			expected: `{"modelVersion":"gemini-3-pro","usageMetadata":{"promptTokenCount":` +
				`100,"candidatesTokenCount":` +
				`200}}`,
		},
		{
			name:     "no cpaUsageMetadata unchanged",
			input:    []byte(`{"modelVersion":"gemini-3-pro","usageMetadata":{"promptTokenCount":100}}`),
			expected: `{"modelVersion":"gemini-3-pro","usageMetadata":{"promptTokenCount":100}}`,
		},
		{
			name:     "empty input",
			input:    []byte(`{}`),
			expected: `{}`,
		},
	}

	for _, tt := range tests {
		t.Run(
			tt.name, func(t *testing.T) {
				result := restoreUsageMetadata(tt.input)
				if string(result) != tt.expected {
					t.Errorf("restoreUsageMetadata() = %s, want %s", string(result), tt.expected)
				}
			},
		)
	}
}

func TestConvertAntigravityResponseToGeminiNonStream(t *testing.T) {
	tests := []struct {
		name     string
		input    []byte
		expected string
	}{
		{
			name: "cpaUsageMetadata restored in response",
			input: []byte(
				`{"response":{"modelVersion":"gemini-3-pro","cpaUsageMetadata":{"promptTokenCount":100}}}`,
			),
			expected: `{"modelVersion":"gemini-3-pro","usageMetadata":{"promptTokenCount":100}}`,
		},
		{
			name: "usageMetadata preserved",
			input: []byte(
				`{"response":{"modelVersion":"gemini-3-pro","usageMetadata":{"promptTokenCount":100}}}`,
			),
			expected: `{"modelVersion":"gemini-3-pro","usageMetadata":{"promptTokenCount":100}}`,
		},
	}

	for _, tt := range tests {
		t.Run(
			tt.name, func(t *testing.T) {
				result := convertAntigravityResponseToGeminiNonStream(
					context.Background(),
					"",
					nil,
					nil,
					tt.input,
					nil,
				)
				if string(result) != tt.expected {
					t.Errorf(
						"ConvertAntigravityResponseToGeminiNonStream() = %s, want %s",
						string(result),
						tt.expected,
					)
				}
			},
		)
	}
}

func TestConvertAntigravityResponseToGeminiStream(t *testing.T) {
	ctx := util.WithAlt(context.Background(), "")

	tests := []struct {
		name     string
		input    []byte
		expected string
	}{
		{
			name: "cpaUsageMetadata restored in streaming response",
			input: []byte(
				`data: {"response":{"modelVersion":"gemini-3-pro","cpaUsageMetadata":{"promptTokenCount":100}}}`,
			),
			expected: `{"modelVersion":"gemini-3-pro","usageMetadata":{"promptTokenCount":100}}`,
		},
	}

	for _, tt := range tests {
		t.Run(
			tt.name, func(t *testing.T) {
				results := convertAntigravityResponseToGemini(ctx, "", nil, nil, tt.input, nil)
				if len(results) != 1 {
					t.Fatalf("expected 1 result, got %d", len(results))
				}
				if string(results[0]) != tt.expected {
					t.Errorf(
						"ConvertAntigravityResponseToGemini() = %s, want %s",
						string(results[0]),
						tt.expected,
					)
				}
			},
		)
	}
}

func TestConvertAntigravityResponseToGeminiStreamRestoresDisambiguatedNames(t *testing.T) {
	first := "mcp__plugin_cloudflare_cloudflare-builds__workers_builds_get_build"
	second := "mcp__plugin_cloudflare_cloudflare-builds__workers_builds_get_build_logs"
	original := []byte(`{"tools":[{"functionDeclarations":[
		{"name":"` + first + `"},
		{"name":"` + second + `"}
	]}]}`)
	mapped := util.SanitizedFunctionNameMap(original)[second]
	responseJSON := []byte(`data: {"response":{"candidates":[{"content":{"parts":[
		{"functionCall":{"name":"` + mapped + `","args":{}}},
		{"functionResponse":{"name":"` + mapped + `","response":{"result":"ok"}}}
	]}}]}}`)

	results := convertAntigravityResponseToGemini(
		util.WithAlt(context.Background(), ""),
		"gemini-3-flash",
		original,
		nil,
		responseJSON,
		nil,
	)
	if len(results) != 1 {
		t.Fatalf("output count = %d, want 1", len(results))
	}
	if got := gjson.GetBytes(results[0], "candidates.0.content.parts.0.functionCall.name").String(); got != second {
		t.Fatalf("stream functionCall.name = %q, want %q. Output: %s", got, second, results[0])
	}
	if got := gjson.GetBytes(results[0], "candidates.0.content.parts.1.functionResponse.name").String(); got != second {
		t.Fatalf("stream functionResponse.name = %q, want %q. Output: %s", got, second, results[0])
	}
}

func TestAntigravityGeminiStreamKeepsOriginalToolNames(t *testing.T) {
	for _, name := range []string{"read/file", "read_file"} {
		t.Run(
			name, func(t *testing.T) {
				t.Parallel()
				for _, alt := range []string{"", "json"} {
					var state any
					translate := func(tool, response string) []byte {
						t.Helper()
						request := []byte(`{"tools":[{"functionDeclarations":[{"name":"` + tool + `"}]}]}`)
						if alt != "" {
							response = "[" + response + "]"
						}
						frames := sdktranslator.Default().TranslateStream(
							util.WithAlt(t.Context(), alt), sdktranslator.FormatAntigravity, sdktranslator.FormatGemini,
							"fixture", request, nil, []byte(response), &state,
						)
						if len(frames) != 1 {
							t.Fatalf("unexpected frames: %q", frames)
						}
						return frames[0]
					}
					translate(name, `{"response":{"responseId":"start"}}`)
					out := translate(
						"read+file", `{"response":{"candidates":[{"content":{"parts":[
					{"functionCall":{"name":"read_file"}},{"function_response":{"name":"read_file"}}
				]}}]}}`,
					)
					responses := gjson.ParseBytes(out).Array()
					if len(responses) == 0 {
						t.Fatalf("alt %q: missing response: %s", alt, out)
					}
					parts := responses[0].Get("candidates.0.content.parts")
					if parts.Get("0.functionCall.name").Str != name ||
						parts.Get("1.function_response.name").Str != name {
						t.Fatalf("alt %q: expected initial mapping for %q, got %s", alt, name, out)
					}
				}
			},
		)
	}
}

func TestConvertAntigravityResponseToGeminiNonStreamRestoresDisambiguatedNames(t *testing.T) {
	first := "mcp__plugin_cloudflare_cloudflare-builds__workers_builds_get_build"
	second := "mcp__plugin_cloudflare_cloudflare-builds__workers_builds_get_build_logs"
	original := []byte(`{"tools":[{"functionDeclarations":[
		{"name":"` + first + `"},
		{"name":"` + second + `"}
	]}]}`)
	mapped := util.SanitizedFunctionNameMap(original)[second]
	responseJSON := []byte(`{"response":{"candidates":[{"content":{"parts":[
		{"functionCall":{"name":"` + mapped + `","args":{}}},
		{"functionResponse":{"name":"` + mapped + `","response":{"result":"ok"}}}
	]}}]}}`)

	output := convertAntigravityResponseToGeminiNonStream(
		context.Background(),
		"gemini-3-flash",
		original,
		nil,
		responseJSON,
		nil,
	)
	if got := gjson.GetBytes(output, "candidates.0.content.parts.0.functionCall.name").String(); got != second {
		t.Fatalf("functionCall.name = %q, want %q. Output: %s", got, second, output)
	}
	if got := gjson.GetBytes(output, "candidates.0.content.parts.1.functionResponse.name").String(); got != second {
		t.Fatalf("functionResponse.name = %q, want %q. Output: %s", got, second, output)
	}
}

func TestConvertAntigravityResponseToGeminiRestoresExternalToolNameChain(t *testing.T) {
	const clientName = "external_external_read_file"
	const upstreamName = "external_external_external_read_file"
	original := []byte(`{"tools":[{"functionDeclarations":[{"name":"` + clientName + `"}]}]}`)
	response := `{"response":{"candidates":[{"content":{"parts":[
		{"functionCall":{"name":"` + upstreamName + `","args":{}}},
		{"functionResponse":{"name":"` + upstreamName + `","response":{"result":"ok"}}}
	]}}]}}`

	stream := convertAntigravityResponseToGemini(
		util.WithAlt(context.Background(), ""),
		"gemini-3-flash",
		original,
		nil,
		[]byte("data: "+response),
		nil,
	)
	if len(stream) != 1 {
		t.Fatalf("stream output count = %d, want 1", len(stream))
	}
	for _, path := range []string{
		"candidates.0.content.parts.0.functionCall.name",
		"candidates.0.content.parts.1.functionResponse.name",
	} {
		if got := gjson.GetBytes(stream[0], path).String(); got != clientName {
			t.Fatalf("stream %s = %q, want %q; output=%s", path, got, clientName, stream[0])
		}
	}

	nonStream := convertAntigravityResponseToGeminiNonStream(
		context.Background(),
		"gemini-3-flash",
		original,
		nil,
		[]byte(response),
		nil,
	)
	for _, path := range []string{
		"candidates.0.content.parts.0.functionCall.name",
		"candidates.0.content.parts.1.functionResponse.name",
	} {
		if got := gjson.GetBytes(nonStream, path).String(); got != clientName {
			t.Fatalf("non-stream %s = %q, want %q; output=%s", path, got, clientName, nonStream)
		}
	}
}

func TestRegisteredAntigravityGeminiOnlyCompletesSubstantiveResponses(t *testing.T) {
	for _, tt := range []struct {
		name, frames string
		wantTerminal bool
	}{
		{"empty", `{"response":{}}`, false},
		{
			"input usage only", `{"response":{"cpaUsageMetadata":{"promptTokenCount":3,"candidatesTokenCount":0}}}`,
			false,
		},
		{
			"output usage",
			`{"response":{"cpaUsageMetadata":{"promptTokenCount":3,"candidatesTokenCount":2},"responseId":"resp-a"}}`,
			false,
		},
		{
			"visible text",
			`{"response":{"candidates":[{"content":{"parts":[{"text":"hello"}]}}],"responseId":"resp-a"}}`, false,
		},
		{"real filter", `{"response":{"candidates":[{"finishReason":"SAFETY"}],"responseId":"resp-a"}}`, false},
		{
			"real error",
			`{"error":{"message":"not available"},"response":{"usageMetadata":{"candidatesTokenCount":2}}}`, false,
		},
	} {
		t.Run(
			tt.name, func(t *testing.T) {
				var state any
				translate := func(frame string) [][]byte {
					return sdktranslator.Default().TranslateStream(
						t.Context(), sdktranslator.FormatAntigravity, sdktranslator.FormatGemini,
						"fixture", nil, nil, []byte(frame), &state,
					)
				}
				initial := translate(tt.frames)
				if tt.name == "real error" && (len(initial) != 1 || gjson.GetBytes(
					initial[0], "error.message",
				).String() != "not available") {
					t.Fatalf("provider error was not delivered: %q", initial)
				}
				got := translate("[DONE]")
				if (len(got) == 1) != tt.wantTerminal {
					t.Fatalf("unexpected terminal: %q", got)
				}
				if tt.wantTerminal && (gjson.GetBytes(got[0], "candidates.0.finishReason").String() != "STOP" ||
					gjson.GetBytes(got[0], "responseId").String() != "resp-a") {
					t.Fatalf("terminal identity or reason changed: %s", got)
				}
				if again := translate("[DONE]"); len(again) != 0 {
					t.Fatalf("terminal repeated: %q", again)
				}
			},
		)
	}
	nonStream := sdktranslator.TranslateNonStream(
		t.Context(),
		sdktranslator.FormatAntigravity,
		sdktranslator.FormatGemini,
		"fixture",
		nil,
		nil,
		[]byte(
			(`{"response":{"candidates":[{"content":{"parts":[{"text":"a"}]}},{"finishReason":"MAX_TOKENS"},{` +
				`"content":{"parts":[{"text":"b"}]}},{"content":{"parts":[{}]}}]}}`),
		),
		nil,
	)
	for path, want := range map[string]string{"0": "", "1": "MAX_TOKENS", "2": "", "3": ""} {
		if got := gjson.GetBytes(nonStream, "candidates."+path+".finishReason").String(); got != want {
			t.Fatalf("candidate %s terminal = %q, want %q: %s", path, got, want, nonStream)
		}
	}
}

func TestAntigravityAltArraySDKPreservesResponses(t *testing.T) {
	request := []byte(`{"tools":[{"functionDeclarations":[{"name":"1lookup"}]}]}`)
	alias := util.SanitizedFunctionNameMap(request)["1lookup"]
	body := []byte(
		`[{"response":{"candidates":[{"content":{"parts":[{"functionCall":` +
			`{"name":` +
			`"` +
			alias +
			(`","args":{}}}]},"finishReason":"MAX_TOKENS"}],"cpaUsageMetadata":{"tot` +
				`alTokenCount":9}}},{"response":{"candidates":[{"content":{"parts":[{"t` +
				`ext":"second"}]}}],"usageMetadata":{"totalTokenCount":4}}}]`),
	)
	var state any
	out := sdktranslator.Default().TranslateStream(
		util.WithAlt(context.Background(), "json"), sdktranslator.FormatAntigravity, sdktranslator.FormatGemini,
		"fixture", request, nil, body, &state,
	)
	if len(out) != 1 || gjson.GetBytes(out[0], "#").Int() != 2 {
		t.Fatalf("array responses missing: %s", out)
	}
	for path, want := range map[string]string{
		"0.candidates.0.content.parts.0.functionCall.name": "1lookup", "0.candidates.0.finishReason": "MAX_TOKENS",
		"0.usageMetadata.totalTokenCount": "9", "1.candidates.0.content.parts.0.text": "second",
		"1.usageMetadata.totalTokenCount": "4",
	} {
		if got := gjson.GetBytes(out[0], path).String(); got != want {
			t.Fatalf("%s=%q want %q; %s", path, got, want, out[0])
		}
	}
	if gjson.GetBytes(out[0], "1.candidates.0.finishReason").Exists() || gjson.GetBytes(
		out[0], "0.cpaUsageMetadata",
	).Exists() {
		t.Fatalf("finish reason invented or internal usage retained: %s", out[0])
	}
}
