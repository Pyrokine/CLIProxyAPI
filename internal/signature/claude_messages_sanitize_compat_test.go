package signature

import (
	"testing"

	"github.com/tidwall/gjson"
)

func TestStripEmptyClaudeTextBlocksKeepsNonTextAndUnrelatedFields(t *testing.T) {
	const keep = `{"type":"text","text":"  "},{"type":"text","text":null},{"type":"text"},` +
		`{"type":"tool_use","input":{"type":"text","text":""}},` +
		`{"type":"thinking","thinking":""},{"type":"tool_result","content":""}`
	const empty = `{"type":"text","text":""}`
	payload := []byte(`{"messages":[{"content":[` + empty + `]},` +
		`{"content":[` + empty + `,` + keep + `,` + empty + `]},` +
		`{"content":""}],"system":[` + empty + `]}`)
	got := gjson.ParseBytes(StripEmptyClaudeTextBlocks(payload))
	if got.Get("messages.#").Int() != 2 || got.Get("messages.0.content").Raw != "["+keep+"]" ||
		got.Get("messages.1.content").Raw != `""` || got.Get("system.0").Raw != empty {
		t.Fatalf("unexpected history: %s", got.Raw)
	}
}

func TestSanitizeClaudeMessagesForClaudeUpstreamPreservesThinkingInCompatMode(t *testing.T) {
	tests := []struct {
		name      string
		input     []byte
		thinking  string
		signature string
	}{
		{
			name: "empty",
			input: []byte(
				`{"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"","signature":""}]}]}`,
			),
			signature: "",
		},
		{
			name: "opaque",
			input: []byte((`{"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"reason"` +
				`,"signature":"opaque-deepseek-id"}]}]}`)),
			thinking:  "reason",
			signature: "opaque-deepseek-id",
		},
	}
	for _, testCase := range tests {
		t.Run(
			testCase.name, func(t *testing.T) {
				withCompat, _ := SanitizeClaudeMessagesForClaudeUpstream(
					testCase.input,
					"deepseek-v4",
					true,
				)
				part := gjson.GetBytes(withCompat, "messages.0.content.0")
				if part.Get("type").String() != "thinking" ||
					part.Get("thinking").String() != testCase.thinking ||
					part.Get("signature").String() != testCase.signature {
					t.Fatalf("compat sanitizer changed thinking block: %s", withCompat)
				}
			},
		)
	}
}
