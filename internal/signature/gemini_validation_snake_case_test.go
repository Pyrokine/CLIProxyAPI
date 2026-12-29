package signature

import (
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

func TestGeminiPairingAcceptsNamedWireCallsByUniqueID(t *testing.T) {
	input := `{"contents":[
		{"role":"model","parts":[{"function_call":{"id":"a","name":"lookup"}},{"functionCall":` +
		`{"id":"b","name":"lookup"}}]},
		{"role":"user","parts":[{"function_response":{"id":"b","name":"lookup"}},` +
		`{"functionResponse":{"id":"a","name":"lookup"}}]}
	]}`
	if err := ValidateGeminiFunctionCallPairing([]byte(input)); err != nil {
		t.Fatal(err)
	}
	invalid := strings.Replace(input, `"functionResponse":{"id":"a"`, `"functionResponse":{"id":"c"`, 1)
	if err := ValidateGeminiFunctionCallPairing([]byte(invalid)); err == nil {
		t.Fatal("unmatched tool result accepted")
	}
}

func TestGeminiSanitizerPrunesOnlyEmptySignatureCarrier(t *testing.T) {
	withSiblings := []byte(
		`{"extra_content":{"google":{"thought_signature":"removed","metadata":"retained"},"customer":{}}}`,
	)
	got := gjson.ParseBytes(deleteGeminiPartThoughtSignatureFields(withSiblings))
	if got.Get("extra_content.google.thought_signature").Exists() ||
		got.Get("extra_content.google.metadata").String() != "retained" ||
		!got.Get("extra_content.customer").IsObject() {
		t.Fatalf("signature carrier = %s", got.Raw)
	}
	onlySignature := []byte(`{"extra_content":{"google":{"thought_signature":"removed"}},"text":"hello"}`)
	got = gjson.ParseBytes(deleteGeminiPartThoughtSignatureFields(onlySignature))
	if got.Get("extra_content").Exists() || got.Get("text").String() != "hello" {
		t.Fatalf("signature carrier = %s", got.Raw)
	}
}

func TestGeminiTypedToolSignaturesAndContents(t *testing.T) {
	input := []byte(
		`{"contents":[{"role":" MODEL ","parts":[` +
			`{"text":"ordinary","functionCall":null,"functionResponse":null},` +
			`{"functionCall":null,"function_call":{"name":"lookup","args":{"n":9007199254740993}}}]}]}`,
	)
	out := SanitizeGeminiRequestThoughtSignatures(input, "contents")
	if gjson.GetBytes(out, "contents.0.parts.0.thoughtSignature").Exists() || gjson.GetBytes(
		out, "contents.0.parts.1.thoughtSignature",
	).Str != GeminiSkipThoughtSignatureValidator {
		t.Fatalf("bypass position: %s", out)
	}
	if err := validateGeminiThoughtSignatures(out, true); err != nil {
		t.Fatal(err)
	}
	if gjson.GetBytes(out, "contents.0.parts.1.function_call.args.n").Raw != "9007199254740993" {
		t.Fatalf("argument precision changed: %s", out)
	}
	for _, shadow := range []string{"null", "{}", "true"} {
		body := []byte(
			`{"contents":` + shadow + `,"request":{"contents":[{"role":"user","parts":[` +
				`{"functionResponse":null,"function_response":{"name":"orphan"}}]}]}}`,
		)
		if err := ValidateGeminiFunctionCallPairing(body); err == nil {
			t.Fatalf("invalid top contents hid orphan tool result: %s", body)
		}
	}
	body := []byte(`{"contents":[],"request":{"contents":[{"parts":[{"functionResponse":{"name":"orphan"}}]}]}}`)
	if err := ValidateGeminiFunctionCallPairing(body); err != nil {
		t.Fatalf("explicit empty array priority changed: %v", err)
	}
	carrier := deleteGeminiPartThoughtSignatureFields(
		[]byte(
			`{"text":"keep","extra_content":{"google":{"thoughtSignature":"remove","other":7}},` +
				`"functionCall":{"args":{"thoughtSignature":"keep"}}}`,
		),
	)
	if gjson.GetBytes(carrier, "extra_content.google.thoughtSignature").Exists() || gjson.GetBytes(
		carrier, "extra_content.google.other",
	).Int() != 7 || gjson.GetBytes(carrier, "functionCall.args.thoughtSignature").Str != "keep" {
		t.Fatalf("carrier cleanup: %s", carrier)
	}
}

func TestGeminiSignatureAliasPreservesValidNativeValue(t *testing.T) {
	signature := validGeminiThoughtSignatureForTest()
	body := []byte(
		`{"contents":[{"role":"model","parts":[{"functionCall":{"name":"lookup","args":{}},` +
			`"thoughtSignature":"foreign","extra_content":{"google":{` +
			`"thoughtSignature":"` + signature + `","unknown":true}}}]}]}`,
	)
	out := SanitizeGeminiRequestThoughtSignatures(body, "contents")
	if gjson.GetBytes(out, "contents.0.parts.0.thoughtSignature").Str != signature || gjson.GetBytes(
		out, "contents.0.parts.0.extra_content.google.thoughtSignature",
	).Exists() || !gjson.GetBytes(out, "contents.0.parts.0.extra_content.google.unknown").Bool() {
		t.Fatalf("valid native signature lost: %s", out)
	}
}
