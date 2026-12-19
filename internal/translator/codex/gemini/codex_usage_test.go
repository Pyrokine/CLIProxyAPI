package gemini

import (
	"testing"

	"github.com/tidwall/gjson"
)

func TestCodexGeminiUsagePartition(t *testing.T) {
	frame := `{"type":"response.completed","response":{"usage":{"input_tokens":20,"output_tokens":8,` +
		`"input_tokens_details":{"cached_tokens":7,"cache_write_tokens":2},` +
		`"output_tokens_details":{"reasoning_tokens":3},"total_tokens":31}}}`
	var state any
	chunks := ConvertCodexResponseToGemini(t.Context(), "test", nil, nil, []byte("data: "+frame), &state)
	if len(chunks) != 1 {
		t.Fatalf("chunks=%d", len(chunks))
	}
	full := ConvertCodexResponseToGeminiNonStream(t.Context(), "test", nil, nil, []byte(frame), nil)
	for _, payload := range [][]byte{chunks[0], full} {
		usage := gjson.GetBytes(payload, "usageMetadata")
		for field, want := range map[string]int64{
			"promptTokenCount": 20, "candidatesTokenCount": 5, "thoughtsTokenCount": 3,
			"cachedContentTokenCount": 7, "totalTokenCount": 31,
		} {
			if usage.Get(field).Int() != want {
				t.Fatalf("field=%s usage=%s", field, usage.Raw)
			}
		}
	}
}
