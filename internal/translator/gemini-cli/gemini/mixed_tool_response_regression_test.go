package gemini

import (
	"context"
	"testing"

	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
)

func TestGeminiCLISDKPreservesMixedToolResultParts(t *testing.T) {
	request := []byte((`{"model":"fixture","contents":[{"role":"model","parts":[{"functionCall":{"id":"call-a"` +
		`,"name":"lookup","args":{}}}]},{"role":"user","parts":[{"functionResponse":{"id":"call-a","name":"` +
		`lookup","response":{"result":"ok"}}},{"text":"visible"},{"inlineData":{"mimeType":"image/png","data"` +
		`:"YQ=="}}]}]}`))
	out, err := sdktranslator.TranslateRequestChecked(
		context.Background(), sdktranslator.FormatGemini, sdktranslator.FormatGeminiCLI, "fixture", request, false,
	)
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{
		"request.contents.1.parts.0.functionResponse.id": "call-a", "request.contents.2.parts.0.text": "visible",
		"request.contents.2.parts.1.inlineData.data": "YQ==",
	} {
		if got := gjson.GetBytes(out, path).String(); got != want {
			t.Fatalf("%s=%q want %q; %s", path, got, want, out)
		}
	}
}

func TestGeminiCLISDKBackfillsToolResultNamesByCallID(t *testing.T) {
	request := []byte(`{
		"model":"fixture","contents":[
			{"role":"model","parts":[
				{"functionCall":{"id":"call-a","name":"first","args":{}}},
				{"functionCall":{"id":"call-b","name":"second","args":{}}},
				{"functionCall":{"id":"call-c","name":"third","args":{}}},
				{"functionCall":{"name":"fourth","args":{}}},
				{"functionCall":{"id":"call-e","name":"fifth","args":{}}}
			]},
			{"role":"user","parts":[
				{"functionResponse":{"id":"call-b","response":{"result":"b"}}},
				{"functionResponse":{"id":"call-a","name":"","response":{"result":"a"}}},
				{"functionResponse":{"id":"other","response":{"result":"unknown"}}},
				{"functionResponse":{"response":{"result":"legacy"}}},
				{"functionResponse":{"id":"call-e","name":"supplied","response":{"result":"e"}}}
			]}
		]
	}`)
	out, err := sdktranslator.TranslateRequestChecked(
		t.Context(), sdktranslator.FormatGemini, sdktranslator.FormatGeminiCLI, "fixture", request, false,
	)
	if err != nil {
		t.Fatal(err)
	}
	parts := gjson.GetBytes(out, "request.contents.1.parts").Array()
	wantNames := []string{"second", "first", "", "fourth", "supplied"}
	if len(parts) != len(wantNames) {
		t.Fatalf("tool results = %v, want %d", parts, len(wantNames))
	}
	for i, want := range wantNames {
		if got := parts[i].Get("functionResponse.name").String(); got != want {
			t.Errorf("result %d name = %q, want %q", i, got, want)
		}
	}
}
