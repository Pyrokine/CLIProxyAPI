package gemini

import (
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	"github.com/tidwall/gjson"
)

func TestGeminiNativeUsageTail(t *testing.T) {
	for _, tc := range []struct {
		finish, alt    string
		native, expect bool
	}{
		{"STOP", "", false, true},
		{"CONTINUATION", "", false, false},
		{"STOP", "json", false, false},
		{"STOP", "", true, false},
	} {
		var state any
		emit := func(raw string) [][]byte {
			return passthroughGeminiResponseStream(util.WithAlt(t.Context(), tc.alt), "", nil, nil, []byte(raw), &state)
		}
		emit(`{"response_id":"r","model_version":"m","cpa_usage_metadata":{"totalTokenCount":8}}`)
		emit(`{"candidates":[{"finish_reason":"` + tc.finish + `"}]}`)
		if tc.native {
			emit(`{"usageMetadata":{"totalTokenCount":11}}`)
		}
		tail := emit("[DONE]")
		if (len(tail) == 1) != tc.expect || len(emit("[DONE]")) != 0 {
			t.Fatalf("%+v: %q", tc, tail)
		}
		if tc.expect &&
			(gjson.GetBytes(tail[0], "usageMetadata.totalTokenCount").Int() != 8 ||
				gjson.GetBytes(tail[0], "responseId").Str != "r" ||
				gjson.GetBytes(tail[0], "modelVersion").Str != "m") {
			t.Fatalf("tail: %s", tail)
		}
	}
}
