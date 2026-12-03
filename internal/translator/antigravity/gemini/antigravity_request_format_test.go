package gemini

import (
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

func TestAntigravityGeminiAliasPriorityAndParallelResults(t *testing.T) {
	body := []byte(`{
		"systemInstruction":{"parts":[{"text":"canonical"}]},
		"system_instruction":{"parts":[{"text":"alternate"}]},
		"generation_config":{"response_schema":{"type":"STRING"},"responseJsonSchema":{"type":"integer"}},
		"contents":[
			{"role":"user","parts":[{"text":"hello"}]},
			{"role":"assistant","parts":[{"function_call":{"call_id":"a","name":"first"}},` +
		`{"functionCall":{"id":"b","name":"second"}}]},
			{"role":"user","parts":[{"function_response":{"callId":"b","response":{"result":"B"}}}]},
			{"role":"user","parts":[{"functionResponse":{"id":"a","response":{"result":"A"}}}]}
		]}`)
	out := ConvertGeminiRequestToAntigravity("gemini-test", body, false)
	for path, want := range map[string]string{
		"request.systemInstruction.parts.0.text":            "canonical",
		"request.generation_config.responseSchema.type":     "string",
		"request.contents.1.role":                           "model",
		"request.contents.2.parts.0.functionResponse.name":  "first",
		"request.contents.2.parts.1.function_response.name": "second",
	} {
		if got := gjson.GetBytes(out, path).Str; !strings.EqualFold(got, want) {
			t.Errorf("%s = %q, want %q; request: %s", path, got, want, out)
		}
	}
	if gjson.GetBytes(out, "request.system_instruction").Exists() ||
		gjson.GetBytes(out, "request.generation_config.responseJsonSchema").Exists() {
		t.Fatalf("duplicate alias remained in %s", out)
	}
}

func TestAntigravityClaudeScrubsNestedSignatureAliases(t *testing.T) {
	body := []byte(`{"request":{"contents":[{"role":"model","parts":[
		{"function_call":{"name":"call","thought_signature":"untrusted"},"extra_content":` +
		`{"google":{"thought_signature":"untrusted"}}},
		{"text":"retained","extra_content":{"google":{"thought_signature":"untrusted","other":"keep"},"field":4}}
	]}]}}`)
	out := SanitizeAntigravityClaudeGeminiRequestSignatures("claude-sonnet-4-6", body)
	if strings.Contains(string(out), "untrusted") ||
		gjson.GetBytes(out, "request.contents.0.parts.0.extra_content").Exists() {
		t.Fatalf("unexpected signature or empty wrapper: %s", out)
	}
	if gjson.GetBytes(out, "request.contents.0.parts.0.function_call.name").Str != "call" ||
		gjson.GetBytes(out, "request.contents.0.parts.1.extra_content.google.other").Str != "keep" {
		t.Fatalf("tool or unrelated sibling was lost: %s", out)
	}
}
