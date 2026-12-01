package util_test

import (
	"testing"

	_ "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
)

func TestClaudeToolResultPreservesFailureMediaAndOrder(t *testing.T) {
	const pdfData = "JVBERi0xLjcKJSVFT0YK"
	const href = "https://example.test/document.pdf"
	const model = "gemini-3-flash-preview"
	input := []byte(`{
		"tools":[{"name":"Retrieve","input_schema":{"type":"object","properties":{}}}],
		"messages":[
			{"role":"user","content":"retrieve both records"},
			{"role":"assistant","content":[
				{"type":"tool_use","id":"toolu_first","name":"Retrieve","input":{}},
				{"type":"tool_use","id":"toolu_second","name":"Retrieve","input":{}}
			]},
			{"role":"user","content":[
				{"type":"tool_result","tool_use_id":"toolu_second","content":"available"},
				{"type":"tool_result","tool_use_id":"toolu_first","is_error":true,"content":[
					{"type":"text","text":"partial failure"},
					{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"` +
		pdfData + `"}},
					{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":""}},
					{"type":"document","source":{"type":"url","url":"` + href + `"}}
				]}
			]}
		]
	}`)
	ctx := sdktranslator.WithPluginHooks(t.Context(), nil)
	for _, tc := range []struct {
		format   sdktranslator.Format
		contents string
	}{
		{sdktranslator.FormatGemini, "contents"},
		{sdktranslator.FormatAntigravity, "request.contents"},
		{sdktranslator.FormatGeminiCLI, "request.contents"},
	} {
		t.Run(
			string(tc.format), func(t *testing.T) {
				translated, err := sdktranslator.TranslateRequestChecked(
					ctx, sdktranslator.FormatClaude, tc.format, model, input, false,
				)
				if err != nil {
					t.Fatal(err)
				}
				var results, siblingMedia []gjson.Result
				for _, message := range gjson.GetBytes(translated, tc.contents).Array() {
					for _, part := range message.Get("parts").Array() {
						if result := part.Get("functionResponse"); result.Exists() {
							results = append(results, result)
						}
						if part.Get("inlineData").Exists() {
							siblingMedia = append(siblingMedia, part)
						}
					}
				}
				if len(results) != 2 ||
					results[0].Get("id").String() != "toolu_first" || results[1].Get("id").String() != "toolu_second" {
					t.Fatalf("result order = %v", results)
				}
				failed, succeeded := results[0], results[1]
				if failed.Get(
					"response.result",
				).Exists() || failed.Get("response.error.0.text").String() != "partial failure" ||
					succeeded.Get("response.error").Exists() ||
					succeeded.Get("response.result").String() != "available" {
					t.Fatalf("result status or text was changed: %v", results)
				}
				media, mimePath := failed.Get("parts").Array(), "inlineData.mimeType"
				if tc.format == sdktranslator.FormatGeminiCLI {
					media, mimePath = siblingMedia, "inlineData.mime_type"
				}
				if len(media) != 1 || media[0].Get(mimePath).String() != "application/pdf" ||
					media[0].Get("inlineData.data").String() != pdfData ||
					failed.Get("response.error.1.source.data").Type != gjson.String ||
					failed.Get("response.error.2.source.url").String() != href {
					t.Fatalf("inline document or opaque reference was changed: %s", failed.Raw)
				}
			},
		)
	}
}
