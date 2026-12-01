package claude

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/signature"
	translatorcommon "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/common"
	sdk "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
)

const commentaryTestReasoning = "gAAAAAAAAAAAERERERERERERERERERERESIiIiIiIiIiIiIiIiIiIiIzMzMzMzMzMzMzMz" +
	"MzMzMzMzMzMzMzMzMzMzMzMzMzMw"

func TestRegisteredClaudeCodexCommentaryReplay(t *testing.T) {
	terminal := []byte(`{"type":"response.completed","response":{"id":"resp","status":"completed","output":[
		{"type":"reasoning","summary":[{"text":"existing reasoning"}],"encrypted_content":"` +
		commentaryTestReasoning + (`"},
		{"type":"message","role":"assistant","phase":"commentary","content":[
			{"type":"output_text","text":"  進捗\n"},{"type":"private","text":"opaque fixture"},
			{"type":"output_text","text":"ready  "}]},
		{"type":"message","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":" ` +
		` 進捗\nready  "}]},
		{"type":"function_call","call_id":"call_unchanged","name":"read_file","arguments":"{}"}
	],"usage":{"input_tokens":8,"input_tokens_details":{"cached_tokens":3},"output_tokens":4}}}`))
	for _, enabled := range []bool{false, true} {
		t.Run(
			fmt.Sprintf("visible_%t", enabled), func(t *testing.T) {
				ctx := translatorcommon.WithCodexCommentary(
					t.Context(), enabled, "caller", "conv", "selected-credential",
				)
				var param any
				out := sdk.TranslateNonStream(
					ctx, sdk.FormatCodex, sdk.FormatClaude, "gpt-fixture", nil, nil, terminal, &param,
				)
				assertCodexDeferredFields(
					t, out, map[string]string{
						"content.0.thinking": "existing reasoning", "content.0.signature": commentaryTestReasoning,
						"content.1.thinking": "  進捗\nready  ", "usage.input_tokens": "5",
						"usage.cache_read_input_tokens": "3",
						"usage.output_tokens":           "4", "stop_reason": "tool_use",
					},
				)
				carrier := gjson.GetBytes(out, "content.1.signature").Str
				visibleCount := 1
				if enabled {
					visibleCount++
				}
				if !strings.HasPrefix(carrier, signature.CodexCommentaryMarker+":") ||
					strings.Contains(string(out), "opaque fixture") ||
					len(gjson.GetBytes(out, `content.#(type=="text")#`).Array()) != visibleCount {
					t.Fatalf("unexpected visible output or commentary carrier: %s", out)
				}
				// Claude can return the visible block in an adjacent assistant message.
				blocks := gjson.GetBytes(out, "content").Array()
				var first, rest []string
				for index, block := range blocks {
					if index < 2 {
						first = append(first, block.Raw)
					} else {
						rest = append(rest, block.Raw)
					}
				}
				history := []byte(fmt.Sprintf(
					`{"model":"gpt-self-reported","tools":[{"name":"read_file","input_schema":{"type":"object"}}`+
						`],"messages":[
			{"role":"user","content":"start"},{"role":"assistant","content":[%s]},{"role":"assistant","content":[%s]},
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_unchanged","content":"ok"}]}]}`,
					strings.Join(first, ","), strings.Join(rest, ","),
				))
				// Deduplication follows the signed display bit from that response, even after a config change.
				replayCtx := translatorcommon.WithCodexCommentary(
					t.Context(), !enabled, "caller", "conv", "selected-credential",
				)
				translated, err := sdk.TranslateRequestChecked(
					replayCtx, sdk.FormatClaude, sdk.FormatCodex, "gpt-fixture", history, true,
				)
				if err != nil {
					t.Fatal(err)
				}
				assertCodexDeferredFields(
					t, translated, map[string]string{
						"input.#": "6", "input.1.encrypted_content": commentaryTestReasoning,
						"input.2.phase":          "commentary",
						"input.2.content.0.text": "  進捗\n", "input.2.content.1.text": "ready  ",
						"input.3.content.0.text": "  進捗\nready  ", "input.3.phase": "",
						"input.4.call_id": "call_unchanged",
						"input.5.call_id": "call_unchanged",
					},
				)
				for name, candidate := range map[string][]byte{
					"other-conversation": history,
					"literal": []byte(strings.Replace(
						string(history), carrier, signature.CodexCommentaryMarker, 1,
					)),
					"modified-text": []byte(strings.Replace(string(history), `進捗\nready`, `changed\nready`, 1)),
				} {
					candidateCtx := replayCtx
					if name == "other-conversation" {
						candidateCtx = translatorcommon.WithCodexCommentary(
							t.Context(), enabled, "caller", "elsewhere", "selected-credential",
						)
					}
					result := ConvertClaudeRequestToCodexEnvelope(
						candidateCtx, sdk.RequestEnvelope{Body: candidate, Model: "gpt-fixture"}, true,
					)
					if result.Err != nil || strings.Contains(string(result.Body), signature.CodexCommentaryMarker) ||
						gjson.GetBytes(result.Body, `input.#(phase=="commentary")`).Exists() ||
						!gjson.GetBytes(result.Body, `input.#(type=="reasoning").encrypted_content`).Exists() ||
						!strings.Contains(string(result.Body), "ready") {
						t.Errorf(
							"%s: marker or visible history crossed the boundary: %v %s", name, result.Err, result.Body,
						)
					}
				}
			},
		)
	}
}

func TestRegisteredClaudeCodexCommentaryStreamTerminal(t *testing.T) {
	chunks := []string{
		`{"type":"response.created","response":{"id":"resp","model":"gpt-fixture"}}`,
		`{"type":"response.output_item.added","output_index":0,"item":{"type":"reasoning","id":"r"}}`,
		`{"type":"response.reasoning_summary_text.delta","delta":"existing reasoning"}`,
		(`{"type":"response.output_item.done","output_index":0,"item":{` +
			`"type":"reasoning","id":"r","encrypted_content":"`) + commentaryTestReasoning + `"}}`,
		(`{"type":"response.output_item.added","output_index":1,"item":{"type":"message","id":"m",` +
			`"role":"assistant","phase":"commentary"}}`),
		`{"type":"response.output_text.delta","item_id":"m","content_index":0,"delta":"part 1 "}`,
		`{"type":"response.output_text.done","item_id":"m","content_index":1,"text":"part 2"}`,
		`{"type":"response.output_item.done","item":{"type":"message","id":"m"}}`,
		(`{"type":"response.output_item.done","output_index":2,"item":{"type":"message","id":"d",` +
			`"phase":"commentary","content":[{"type":"output_text","text":"done only"}]}}`),
		`{"type":"response.incomplete","response":{"status":"incomplete","incomplete_details":{` +
			`"reason":"max_output_tokens"},
			"output":[{"type":"reasoning","id":"r"},{"type":"message","id":"m","phase":"commentary"},
			{"type":"message","id":"d","phase":"commentary","content":[{"type":"output_text","text":"done only"}]},
			{"type":"message","id":"f","phase":"final_answer","content":[{"type":"output_text","text":"final"}]}],
			"usage":{"input_tokens":10,"output_tokens":6,"output_tokens_details":{"reasoning_tokens":2}}}}`,
		`{"type":"response.completed","response":{"usage":{"output_tokens":100}}}`,
	}
	for _, visible := range []bool{false, true} {
		t.Run(
			fmt.Sprintf("visible_%t", visible), func(t *testing.T) {
				ctx := translatorcommon.WithCodexCommentary(t.Context(), visible, "synthetic-tenant-scope")
				events := registeredCommentaryEvents(t, ctx, chunks)
				assertCodexClaudeBlockLifecycle(t, events)
				var texts, thoughts, signatures []string
				for _, event := range events {
					switch event.Data.Get("delta.type").Str {
					case "thinking_delta":
						thoughts = append(thoughts, event.Data.Get("delta.thinking").Str)
					case "signature_delta":
						signatures = append(signatures, event.Data.Get("delta.signature").Str)
					case "text_delta":
						texts = append(texts, event.Data.Get("delta.text").Str)
					}
					if event.Name == "message_delta" && (event.Data.Get("delta.stop_reason").Str != "max_tokens" ||
						event.Data.Get("usage.output_tokens").Int() != 6) {
						t.Fatalf("terminal changed: %s", event.Data.Raw)
					}
				}
				want := []string{"final"}
				if visible {
					want = append([]string{"part 1 part 2", "done only"}, want...)
				}
				if !slices.Equal(texts, want) || !slices.Equal(
					thoughts, []string{"existing reasoning", "part 1 part 2", "done only"},
				) ||
					len(signatures) != 3 || signatures[0] != commentaryTestReasoning ||
					!signature.IsCodexCommentaryMarker(
						signatures[1],
					) || !signature.IsCodexCommentaryMarker(signatures[2]) {
					t.Fatalf("texts=%q thoughts=%q signatures=%q", texts, thoughts, signatures)
				}
			},
		)
	}
}

func TestRegisteredClaudeCodexCommentaryLatePhaseAndInterleaving(t *testing.T) {
	chunks := []string{
		(`{"type":"response.output_item.added","output_index":0,"item":{"type":"message","id":"progress",` +
			`"role":"assistant"}}`),
		`{"type":"response.output_text.delta","item_id":"progress","delta":"check "}`,
		(`{"type":"response.output_item.added","output_index":1,"item":{"type":"message","id":"final",` +
			`"phase":"final_answer"}}`),
		`{"type":"response.output_text.delta","item_id":"final","delta":"finish"}`,
		`{"type":"response.output_text.delta","item_id":"progress","delta":"fixtures"}`,
		(`{"type":"response.output_item.done","output_index":0,"item":{"type":"message","id":"progress",` +
			`"phase":"commentary"}}`),
		(`{"type":"response.output_item.done","output_index":1,"item":{"type":"message","id":"final",` +
			`"phase":"final_answer","content":[{"type":"output_text","text":"finish"}]}}`),
		(`{"type":"response.output_item.added","output_index":2,"item":{"type":"message","id":"no-phase",` +
			`"role":"assistant"}}`),
		`{"type":"response.output_text.delta","item_id":"no-phase","delta":"ordinary"}`,
		`{"type":"response.output_item.done","output_index":2,"item":{"type":"message","id":"no-phase"}}`,
		`{"type":"response.completed","response":{"status":"completed","usage":{"output_tokens":5}}}`,
	}
	ctx := translatorcommon.WithCodexCommentary(t.Context(), false, "synthetic")
	before := registeredCommentaryEvents(t, ctx, chunks[:5])
	if len(codexClaudeEventsByName(before, "content_block_delta")) != 0 {
		t.Fatalf("an unclassified progress item or following item was emitted: %+v", before)
	}
	events := registeredCommentaryEvents(t, ctx, chunks)
	assertCodexClaudeBlockLifecycle(t, events)
	var content []string
	for _, event := range codexClaudeEventsByName(events, "content_block_delta") {
		switch event.Data.Get("delta.type").Str {
		case "thinking_delta":
			content = append(content, "thinking:"+event.Data.Get("delta.thinking").Str)
		case "text_delta":
			content = append(content, "text:"+event.Data.Get("delta.text").Str)
		}
	}
	if !slices.Equal(content, []string{"thinking:check fixtures", "text:finish", "text:ordinary"}) {
		t.Fatalf("phase or text order changed: %q", content)
	}
}

func registeredCommentaryEvents(t *testing.T, ctx context.Context, input []string) []codexClaudeSSEEvent {
	t.Helper()
	var param any
	var events []codexClaudeSSEEvent
	for _, event := range input {
		for _, fragment := range sdk.TranslateStream(
			ctx, sdk.FormatCodex, sdk.FormatClaude, "gpt-fixture", nil, nil,
			[]byte("data: "+event), &param,
		) {
			for line := range strings.SplitSeq(string(fragment), "\n") {
				if raw, ok := strings.CutPrefix(line, "data: "); ok {
					payload := gjson.Parse(raw)
					events = append(events, codexClaudeSSEEvent{payload.Get("type").Str, payload})
				}
			}
		}
	}
	if err := sdk.ResponseTranslationError(&param); err != nil {
		t.Fatal(err)
	}
	return events
}
