package executor

import (
	"testing"

	"github.com/tidwall/gjson"
)

func TestAntigravityAggregateKeepsFinishAndGroundingAcrossTail(t *testing.T) {
	payload, err := (&AntigravityExecutor{}).convertStreamToNonStream(
		[]byte(
			`{"response":{"candidates":[{"content":{"parts":[{"text":"answer"},{"thought":` +
				`true,"inlineData":{"mimeType":"image/png","data":"AAAA"}}]},"finishReason":` +
				`"MAX_TOKENS","groundingMetadata":{"groundingChunks":[{"web":{"uri":"https:` +
				`//example.test"}}]},"citationMetadata":{"citations":[{"uri":"https://example.test"}]}}]}}` + "\n" +
				`{"response":{"candidates":[{"finishReason":null,"groundingMetadata":` +
				`{"groundingChunks":[]},"citationMetadata":null}],"usageMetadata":` +
				`{"promptTokenCount":8,"candidatesTokenCount":2,"totalTokenCount":10}}}`,
		),
	)
	if err != nil {
		t.Fatal(err)
	}
	if gjson.GetBytes(payload, "response.candidates.0.finishReason").Str != "MAX_TOKENS" ||
		gjson.GetBytes(
			payload,
			"response.candidates.0.groundingMetadata.groundingChunks.0.web.uri",
		).Str != "https://example.test" ||
		gjson.GetBytes(
			payload,
			"response.candidates.0.citationMetadata.citations.0.uri",
		).Str != "https://example.test" ||
		!gjson.GetBytes(payload, "response.candidates.0.content.parts.1.inlineData").IsObject() ||
		gjson.GetBytes(payload, "response.usageMetadata.totalTokenCount").Int() != 10 {
		t.Fatalf("late metadata erased the aggregate result: %s", payload)
	}
	for _, reason := range []string{"false", "[]", `" "`, "null"} {
		if antigravityStreamPayloadTerminal([]byte(`{"response":{"candidates":[{"finishReason":` + reason + `}]}}`)) {
			t.Fatalf("nonterminal reason %s marked the stream complete", reason)
		}
	}
}
