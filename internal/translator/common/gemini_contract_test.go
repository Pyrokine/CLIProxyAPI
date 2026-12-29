package common

import (
	"fmt"
	"testing"

	"github.com/tidwall/gjson"
)

func TestGeminiTypedAliasesAndTerminals(t *testing.T) {
	for _, invalid := range []string{`null`, `true`, `3`, `"call"`, `[]`} {
		part := gjson.Parse(
			fmt.Sprintf(
				`{"functionCall":%s,"function_call":{"name":"lookup"},`+
					`"functionResponse":%s,"function_response":{"name":"lookup"}}`,
				invalid, invalid,
			),
		)
		if !GeminiFunctionCall(part).IsObject() || !GeminiFunctionResponse(part).IsObject() {
			t.Fatalf("valid alias hidden: %s", part.Raw)
		}
		if GeminiFunctionCall(gjson.Parse(`[{"functionCall":{}}]`)).Exists() {
			t.Fatal("array parent treated as part")
		}
	}
	for _, reason := range []string{
		`null`, `true`, `false`, `{}`, `[]`, `0`, `"0"`, `0.0`, `"UNSPECIFIED"`, `"FINISH_REASON_UNSPECIFIED"`,
		`"CONTINUATION"`, `" "`,
	} {
		root := gjson.Parse(`{"candidates":[{"finishReason":` + reason + `}]}`)
		if got := GeminiTerminalFinish(root); got != "" {
			t.Fatalf("placeholder %s -> %q", reason, got)
		}
		root = gjson.Parse(
			`{"response":{"candidates":[{"finishReason":` + reason +
				`,"finish_reason":" max_tokens "}]}}`,
		)
		if got := GeminiTerminalFinish(root); got != "MAX_TOKENS" {
			t.Fatalf("alias %s -> %q", root.Raw, got)
		}
	}
	for _, tc := range []struct{ raw, want string }{
		{`{"response":{"candidates":null},"candidates":[{}, {"finish_reason":"STOP"}]}`, "STOP"},
		{`{"response":{"candidates":[]},"candidates":[{"finish_reason":"STOP"}]}`, ""},
		{`{"response":{"candidates":{}},"candidates":[null, {"finish_reason":"MAX_TOKENS"}]}`, "MAX_TOKENS"},
	} {
		if got := GeminiTerminalFinish(gjson.Parse(tc.raw)); got != tc.want {
			t.Fatalf("%s -> %q, want %q", tc.raw, got, tc.want)
		}
	}
}

func TestGeminiFunctionResponseObjectsAndReferences(t *testing.T) {
	for _, raw := range []string{`null`, `[]`, `[1,true]`, `1`, `true`, `"text"`, `{"n":9007199254740993}`} {
		part := SetGeminiFunctionResponseResult(
			[]byte(`{"functionResponse":{"response":{"stale":true},"name":"lookup","other":42}}`),
			"functionResponse.response", gjson.Parse(raw),
		)
		response := gjson.GetBytes(part, "functionResponse.response")
		if !response.IsObject() || response.Get("stale").Exists() || gjson.GetBytes(
			part, "functionResponse.other",
		).Int() != 42 {
			t.Fatalf("invalid response: %s", part)
		}
		if gjson.Parse(raw).IsObject() {
			if response.Raw != raw {
				t.Fatalf("object changed: %s", part)
			}
		} else if response.Get("result").Raw != raw {
			t.Fatalf("wrapped value changed: %s", part)
		}
	}
	for _, raw := range []string{"", "not-json", "{broken"} {
		out := SetGeminiFunctionResponseRaw([]byte(`{"functionResponse":{}}`), "functionResponse.response", raw)
		if gjson.GetBytes(out, "functionResponse.response.result").Str != raw {
			t.Fatalf("raw text lost: %s", out)
		}
	}
	out := SetGeminiFunctionResponseResult(
		[]byte(`{"functionResponse":{}}`), "functionResponse.response", gjson.Parse(`{"schema":{"$ref":"#/Item"}}`),
	)
	if gjson.GetBytes(out, "functionResponse.response.result").Str != `{"schema":{"$ref":"#/Item"}}` {
		t.Fatalf("schema reference expanded: %s", out)
	}
	media := []byte(`{"functionResponse":{"parts":[{"inlineData":{"displayName":"image-one",` +
		`"mimeType":"image/png","data":"AQID"}}]}}`)
	out = SetGeminiFunctionResponseResult(
		media, "functionResponse.response", gjson.Parse(`{"image":{"$ref":"image-one"}}`),
	)
	if gjson.GetBytes(out, "functionResponse.response.image.$ref").Str != "image-one" {
		t.Fatalf("media reference lost: %s", out)
	}
	child := SetGeminiFunctionResponseResult([]byte(`{}`), "functionResponse.response.result", gjson.Parse(`[1]`))
	if gjson.GetBytes(child, "functionResponse.response.result").Raw != `[1]` {
		t.Fatalf("child result wrapped twice: %s", child)
	}
}

func TestGeminiNativePartPreservesSiblingAndObjectResults(t *testing.T) {
	for _, raw := range []string{
		`{"functionResponse":null,"function_response":{"name":"lookup","response":[1],` +
			`"parts":[{"inlineData":{"displayName":"a","data":"AQID","mimeType":"image/png"}}]},` +
			`"unknown":{"n":9007199254740993}}`,
		`{"inlineData":null,"inline_data":{"mime_type":"image/png","data":"AQID",` +
			`"displayName":"a","unknown":7},"unknown":{"n":9007199254740993}}`,
	} {
		out := GeminiInteractionsNativePart(gjson.Parse(raw))
		if gjson.GetBytes(out, "unknown.n").Raw != "9007199254740993" {
			t.Fatalf("sibling changed: %s", out)
		}
		if gjson.Parse(raw).Get("function_response").Exists() && !gjson.GetBytes(
			out, "functionResponse.response",
		).IsObject() {
			t.Fatalf("native response not object: %s", out)
		}
		if gjson.Parse(raw).Get("inline_data").Exists() && gjson.GetBytes(out, "inlineData.displayName").Str != "a" {
			t.Fatalf("media fields lost: %s", out)
		}
	}
}

func TestGeminiRoleAndOutputAccounting(t *testing.T) {
	parts := [][]byte{
		[]byte(`{"role":" MODEL ","parts":[{"functionCall":{"name":"lookup"}}]}`),
		[]byte(`{"role":" USER ","parts":[{"text":"later"},{"functionResponse":null,` +
			`"function_response":{"name":"lookup","response":{}}}]}`),
	}
	out := SplitGeminiFunctionResponseTurns(parts)
	if len(out) != 3 || !ContentHasGeminiFunctionResponse(out[1]) || gjson.GetBytes(
		out[2], "parts.0.text",
	).Str != "later" {
		t.Fatalf("role grouping: %s", JoinRawArray(out))
	}
	for _, tc := range []struct {
		raw  string
		want bool
	}{
		{`{"usageMetadata":null,"usage_metadata":{"candidates_token_count":2}}`, true},
		{`{"cpa_usage_metadata":{"thoughts_token_count":1}}`, true},
		{`{"usage_metadata":{"prompt_token_count":5}}`, false},
		{`{"response":{"cpaUsageMetadata":{"thoughtsTokenCount":2}}}`, true},
		{`{"response":{"candidates":[]},"usageMetadata":{"candidatesTokenCount":1}}`, true},
		{`{"response":{"candidates":[{"content":{"parts":[{"text":"answer"}]}}]}}`, true},
		{`{"response":{"candidates":[]},"candidates":[{"content":{"parts":[{"text":"ignored"}]}}]}`, false},
		{`{"candidates":[{"groundingMetadata":null,"grounding_metadata":{"grounding_chunks":[{}]}}]}`, true},
		{`{"candidates":[{"content":{"parts":[{"functionCall":null,"functionResponse":null}]}}]}`, false},
	} {
		if got := HasAntigravityResponsePayload(gjson.Parse(tc.raw)); got != tc.want {
			t.Fatalf("output %s -> %v", tc.raw, got)
		}
	}
	usage := NormalizeGeminiUsage(
		gjson.Parse(
			`{"candidatesTokenCount":null,` +
				`"candidates_token_count":9007199254740993,"other":true}`,
		),
	)
	if usage.Get("candidatesTokenCount").Raw != "9007199254740993" || !usage.Get("other").Bool() {
		t.Fatalf("usage changed: %s", usage.Raw)
	}
}
