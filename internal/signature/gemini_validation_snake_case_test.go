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
