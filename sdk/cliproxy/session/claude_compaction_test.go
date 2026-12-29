package session

import (
	"strings"
	"testing"

	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
)

func TestClaudeGPTCompactionMarker(t *testing.T) {
	const marker = ClaudeGPTCompactionPrefix + "sample"
	const example = ClaudeGPTCompactionPrefix + "<opaque-record>"
	for _, tt := range []struct {
		content, want string
	}{
		{`"` + marker + `"`, marker},
		{`"Summary:\r\n  ` + marker + `\r\nnext"`, marker},
		{`[{"type":"text","text":"\u0063pa-gpt-compact-v1:sample"}]`, marker},
		{`"example: ` + marker + `"`, ""},
		{`"Summary:\n    ` + example + `\nnext"`, ""},
		{`"` + example + `\r\n` + ClaudeGPTCompactionPrefix + `\u003crecord_id\u003e"`, ""},
		{`[{"type":"text","text":"` + example + `"},{"type":"text","text":"` + marker + `"}]`, marker},
		{`"` + marker + `\n` + example + `"`, marker},
		{`"` + marker + `!"`, marker + "!"},
		{`"` + example + `extra"`, example + "extra"},
		{`"` + ClaudeGPTCompactionPrefix + `<opaque-record"`, ClaudeGPTCompactionPrefix + "<opaque-record"},
		{`"gAAAAABpM0Yj-opaque="`, ""},
		{`[{"type":"tool_result","content":"` + marker + `"}]`, ""},
		{`[{"type":"thinking","thinking":"` + marker + `"}]`, ""},
	} {
		req := cliproxyexecutor.Request{
			Payload: []byte(`{"system":"` + marker + `","messages":[` +
				`{"role":"assistant","content":"` + marker + `"},{"role":"user","content":` + tt.content + `}]}`),
		}
		got, err := ClaudeGPTCompactionMarker(req, cliproxyexecutor.Options{SourceFormat: translator.FormatClaude})
		if err != nil || got != tt.want {
			t.Errorf("content=%s: marker=%q err=%v", tt.content, got, err)
		}
	}
}

func TestClaudeGPTCompactionMarkerRejectsInvalidHistory(t *testing.T) {
	const marker = ClaudeGPTCompactionPrefix + "sample"
	const example = ClaudeGPTCompactionPrefix + "<opaque-record>"
	body := func(text string) []byte {
		return []byte(`{"messages":[{"role":"user","content":"` + text + `"}]}`)
	}
	for _, tt := range []struct {
		name, text string
		original   []byte
	}{
		{"empty", ClaudeGPTCompactionPrefix, nil},
		{"oversized", ClaudeGPTCompactionPrefix + strings.Repeat("x", 1<<20), nil},
		{"duplicate", marker + `\n` + example + `\n` + marker, nil},
		{"removed", example, body(marker)},
		{"inserted", marker, body(example)},
	} {
		opts := cliproxyexecutor.Options{SourceFormat: translator.FormatClaude, OriginalRequest: tt.original}
		got, err := ClaudeGPTCompactionMarker(cliproxyexecutor.Request{Payload: body(tt.text)}, opts)
		if err == nil || got != "" {
			t.Errorf("%s: expected invalid history", tt.name)
		}
	}
}
