package chat_completions

import (
	"testing"

	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
)

func TestRegisteredAntigravityWritesContentBeforeTerminal(t *testing.T) {
	var state any
	translate := func(raw string) [][]byte {
		return sdktranslator.TranslateStream(
			t.Context(), sdktranslator.FormatAntigravity, sdktranslator.FormatOpenAI,
			"synthetic-model", nil, nil, []byte(raw), &state,
		)
	}
	frames := translate(
		`{"response":{"responseId":"reply-1","modelVersion":"synthetic-model","candidates":[` +
			`{"content":{"parts":[{"text":"answer"},{"functionCall":{"name":"lookup","args":{"page":2}}}]},` +
			`"finishReason":"STOP"}],` +
			(`"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":2,"totalTokenCount":5,` +
				`"cachedContentTokenCount":0}}}`),
	)
	if len(frames) != 2 {
		t.Fatalf("want a content chunk followed by a terminal: %q", frames)
	}
	payload, terminal := gjson.ParseBytes(frames[0]), gjson.ParseBytes(frames[1])
	if payload.Get("choices.0.delta.content").String() != "answer" ||
		payload.Get("choices.0.delta.tool_calls.0.function.name").String() != "lookup" ||
		payload.Get("choices.0.finish_reason").Type != gjson.Null || payload.Get("usage").Exists() {
		t.Fatalf("unexpected payload chunk: %s", frames[0])
	}
	if terminal.Get(
		"choices.0.delta",
	).Raw != "{}" || terminal.Get("choices.0.finish_reason").String() != "tool_calls" ||
		terminal.Get("id").String() != "reply-1" || terminal.Get("model").String() != "synthetic-model" ||
		terminal.Get("usage.total_tokens").Int() != 5 {
		t.Fatalf("unexpected terminal chunk: %s", frames[1])
	}
	if cache := terminal.Get("usage.prompt_tokens_details.cached_tokens"); !cache.Exists() || cache.Int() != 0 {
		t.Fatalf("terminal lost explicit zero cached tokens: %s", frames[1])
	}
	if repeated := translate("[DONE]"); len(repeated) != 0 {
		t.Fatalf("terminal emitted twice: %q", repeated)
	}
}

func TestRegisteredAntigravityTerminalPreservesUsageAndIdentity(t *testing.T) {
	for _, tc := range []struct {
		name, usage string
		wantUsage   bool
		wantCached  bool
	}{
		{name: "text without usage"},
		{
			name:      "ordinary usage",
			usage:     `"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":2,"totalTokenCount":5}`,
			wantUsage: true,
		},
		{
			name:      "filtered usage",
			usage:     `"cpaUsageMetadata":{"promptTokenCount":3,"candidatesTokenCount":2,"totalTokenCount":5}`,
			wantUsage: true,
		},
		{
			name: "explicit zero cache",
			usage: `"cpaUsageMetadata":{"promptTokenCount":3,"candidatesTokenCount":2,` +
				`"totalTokenCount":5,"cachedContentTokenCount":` +
				`0}`,
			wantUsage: true, wantCached: true,
		},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				var state any
				translate := func(raw string) [][]byte {
					return sdktranslator.TranslateStream(
						t.Context(), sdktranslator.FormatAntigravity, sdktranslator.FormatOpenAI,
						"synthetic-model", nil, nil, []byte(raw), &state,
					)
				}
				translate(
					`{"response":{"responseId":"response-1","modelVersion":"synthetic-model` +
						`","candidates":[{"content":{"parts":[{"text":"answer"}]}}]}}`,
				)
				if tc.usage != "" {
					translate(`{"response":{` + tc.usage + `}}`)
				}
				if premature := translate("data: [DONE]"); len(premature) != 0 {
					t.Fatalf("missing upstream terminal became success: %q", premature)
				}
				translate(`{"response":{"candidates":[{"finishReason":"STOP"}]}}`)
				var terminal [][]byte
				terminal = append(terminal, translate("data: [DONE]")...)
				if len(terminal) != 1 {
					t.Fatalf("terminal count = %d, want 1: %q", len(terminal), terminal)
				}
				root := gjson.ParseBytes(terminal[0])
				if root.Get("id").String() != "response-1" || root.Get("model").String() != "synthetic-model" ||
					root.Get("choices.0.finish_reason").String() != "stop" {
					t.Fatalf("terminal identity or reason changed: %s", terminal[0])
				}
				if content := root.Get("choices.0.delta.content"); content.Type != gjson.Null {
					t.Fatalf("terminal repeated content: %s", terminal[0])
				}
				if root.Get("usage").Exists() != tc.wantUsage ||
					(tc.wantUsage && root.Get("usage.total_tokens").Int() != 5) {
					t.Fatalf("terminal usage changed: %s", terminal[0])
				}
				if cached := root.Get("usage.prompt_tokens_details.cached_tokens"); cached.Exists() != tc.wantCached ||
					cached.Int() != 0 {
					t.Fatalf("explicit zero cache presence changed: %s", terminal[0])
				}
				if duplicate := translate("[DONE]"); len(duplicate) != 0 {
					t.Fatalf("duplicate terminal: %q", duplicate)
				}
			},
		)
	}
	var empty any
	if chunks := sdktranslator.TranslateStream(
		t.Context(), sdktranslator.FormatAntigravity, sdktranslator.FormatOpenAI,
		"synthetic-model", nil, nil, []byte("[DONE]"), &empty,
	); len(chunks) != 0 {
		t.Fatalf("empty stream produced success: %q", chunks)
	}
}
