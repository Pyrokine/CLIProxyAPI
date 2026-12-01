package claude

import (
	"context"
	"maps"
	"slices"
	"strings"

	translatorcommon "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/common"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func isCodexCommentaryMessage(item gjson.Result) bool {
	return isCodexAssistantMessage(item) && item.Get("phase").Str == "commentary"
}

func isCodexAssistantMessage(item gjson.Result) bool {
	role := item.Get("role").Str
	return item.Get("type").Str == "message" && (role == "assistant" || role == "")
}

func codexCommentaryParts(item gjson.Result) []string {
	content := item.Get("content")
	if content.Type == gjson.String && content.Str != "" {
		return []string{content.Str}
	}
	var parts []string
	if content.IsArray() {
		for _, part := range content.Array() {
			if text := part.Get("text").Str; part.Get("type").Str == "output_text" && text != "" {
				parts = append(parts, text)
			}
		}
	}
	return parts
}

type codexClaudeCommentaryItem struct {
	keys   []string
	parts  map[int64]*strings.Builder
	marked bool
}

func (item *codexClaudeCommentaryItem) matches(keys []string) bool {
	if item == nil {
		return false
	}
	if len(item.keys) == 0 || len(keys) == 0 {
		return true
	}
	for _, candidate := range keys {
		if strings.HasPrefix(candidate, "item:") && strings.HasPrefix(item.keys[0], "item:") {
			return candidate == item.keys[0]
		}
	}
	for _, key := range keys {
		if slices.Contains(item.keys, key) {
			return true
		}
	}
	return false
}

func (item *codexClaudeCommentaryItem) defers(event gjson.Result, eventType string) bool {
	if item == nil || len(item.keys) == 0 {
		return false
	}
	switch eventType {
	case "response.completed", "response.done", "response.incomplete", "response.failed", "response.error", "error":
		return false
	case "response.output_item.added", "response.output_item.done":
		return event.Get("item.type").Str != "message" || !item.matches(codexClaudeBlockKeys(event, event.Get("item")))
	case "response.content_part.added",
		"response.content_part.done",
		"response.output_text.delta",
		"response.output_text.done",
		"response.refusal.delta",
		"response.refusal.done":
		return !item.matches(codexClaudeBlockKeys(event, gjson.Result{}))
	default:
		return true
	}
}

func (item *codexClaudeCommentaryItem) capture(index int64, text string, delta bool) {
	if text == "" {
		return
	}
	part := item.parts[index]
	if part == nil {
		if item.parts == nil {
			item.parts = make(map[int64]*strings.Builder)
		}
		part = &strings.Builder{}
		item.parts[index] = part
	}
	if !delta {
		part.Reset()
	}
	part.WriteString(text)
}

func (params *convertCodexResponseToClaudeParams) collectCommentary(event gjson.Result, eventType string) bool {
	pending := params.Commentary
	if pending == nil || !pending.matches(codexClaudeBlockKeys(event, gjson.Result{})) {
		return false
	}
	index := event.Get("content_index").Int()
	switch eventType {
	case "response.output_text.delta":
		pending.capture(index, event.Get("delta").Str, true)
	case "response.output_text.done":
		pending.capture(index, event.Get("text").Str, false)
	case "response.content_part.added", "response.content_part.done":
		part := event.Get("part")
		if part.Get("type").Str != "output_text" {
			return false
		}
		pending.capture(index, part.Get("text").Str, false)
	default:
		return false
	}
	return true
}

func (params *convertCodexResponseToClaudeParams) finishUnmarkedMessage(event, item gjson.Result) []byte {
	pending := params.Commentary
	params.Commentary = nil
	if content := item.Get("content"); len(content.Array()) != 0 || content.Str != "" {
		return emitCodexDoneOnlyMessageText(params, event, item)
	}
	output := emitPendingCodexThinkingBlock(params)
	output = append(output, finalizeCodexThinkingBlock(params)...)
	for _, index := range slices.Sorted(maps.Keys(pending.parts)) {
		block := codexClaudeTextBlockForContent(params, event, item, index, true)
		output = append(output, startCodexClaudeTextBlock(params, block)...)
		output = append(output, appendCodexClaudeTextDelta(block, pending.parts[index].String())...)
		output = append(output, stopCodexClaudeTextBlock(block)...)
	}
	return output
}

func (params *convertCodexResponseToClaudeParams) finishPendingMessage() []byte {
	if params.Commentary == nil {
		return nil
	}
	if !params.Commentary.marked {
		return params.finishUnmarkedMessage(gjson.Result{}, gjson.Result{})
	}
	return params.finishCommentary(nil, nil, false)
}

func (params *convertCodexResponseToClaudeParams) finishCommentary(
	keys []string, parts []string, complete bool,
) []byte {
	pending := params.Commentary
	if pending.matches(keys) {
		if len(parts) == 0 {
			for _, index := range slices.Sorted(maps.Keys(pending.parts)) {
				parts = append(parts, pending.parts[index].String())
			}
		}
		keys = append(keys, pending.keys...)
		params.Commentary = nil
	}
	if len(parts) == 0 {
		return nil
	}
	for _, key := range keys {
		if params.CommentaryDelivered[key] {
			return nil
		}
	}
	if params.CommentaryDelivered == nil {
		params.CommentaryDelivered = make(map[string]bool)
	}
	for _, key := range keys {
		params.CommentaryDelivered[key] = true
	}
	policy := params.CommentaryPolicy
	if !complete {
		policy = translatorcommon.CodexCommentaryPolicy{Visible: policy.Visible}
	}
	text, carrier := policy.Carry(parts)
	if len(keys) == 0 {
		if params.AnonymousCommentary == nil {
			params.AnonymousCommentary = make(map[string]int)
		}
		params.AnonymousCommentary[text]++
	}

	output := emitPendingCodexThinkingBlock(params)
	output = append(output, finalizeCodexThinkingBlock(params)...)
	output = append(output, stopOpenCodexClaudeTextBlocks(params)...)
	output = append(output, startCodexThinkingBlock(params)...)
	delta := []byte(`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":""}}`)
	delta, _ = sjson.SetBytes(delta, "index", params.ThinkingBlockIndex)
	delta, _ = sjson.SetBytes(delta, "delta.thinking", text)
	output = translatorcommon.AppendSSEEventBytes(output, "content_block_delta", delta, 2)
	params.ThinkingSignature = carrier
	output = append(output, finalizeCodexThinkingBlock(params)...)
	if policy.Visible {
		block := &codexClaudeTextBlock{}
		output = append(output, startCodexClaudeTextBlock(params, block)...)
		output = append(output, appendCodexClaudeTextDelta(block, text)...)
		output = append(output, stopCodexClaudeTextBlock(block)...)
	}
	return output
}

func completeCodexCommentaryOutput(
	ctx context.Context, params *convertCodexResponseToClaudeParams, original, request []byte,
	response gjson.Result, param *any,
) []byte {
	items := response.Get("output").Array()
	if !slices.ContainsFunc(items, isCodexCommentaryMessage) && params.Commentary == nil {
		return nil
	}
	anonymous := maps.Clone(params.AnonymousCommentary)
	snapshotOnly := params.BlockIndex == 0 && len(params.FunctionBlockOrder) == 0
	var output []byte
	for index, item := range items {
		itemType := item.Get("type").Str
		phase := item.Get("phase").Str
		done := []byte(`{"type":"response.output_item.done"}`)
		done, _ = sjson.SetBytes(done, "output_index", index)
		done, _ = sjson.SetRawBytes(done, "item", []byte(item.Raw))
		if isCodexCommentaryMessage(item) {
			text := strings.Join(codexCommentaryParts(item), "")
			if item.Get("id").Str == "" && anonymous[text] > 0 {
				anonymous[text]--
				continue
			}
		} else if itemType == "message" {
			keys := codexClaudeBlockKeys(gjson.ParseBytes(done), item)
			if !snapshotOnly &&
				!params.Commentary.matches(keys) && !(phase == "final_answer" && len(params.TextBlockOrder) == 0) {
				continue
			}
		} else if !snapshotOnly || (itemType != "function_call" && itemType != "web_search_call") {
			continue
		}
		for _, chunk := range ConvertCodexResponseToClaude(
			ctx, "", original, request, append([]byte("data: "), done...), param,
		) {
			output = append(output, chunk...)
		}
	}
	return output
}

func appendCodexCommentaryNonStream(out []byte, policy translatorcommon.CodexCommentaryPolicy, parts []string) []byte {
	if len(parts) == 0 {
		return out
	}
	text, carrier := policy.Carry(parts)
	block := []byte(`{"type":"thinking","thinking":"","signature":""}`)
	block, _ = sjson.SetBytes(block, "thinking", text)
	block, _ = sjson.SetBytes(block, "signature", carrier)
	out, _ = sjson.SetRawBytes(out, "content.-1", block)
	if policy.Visible {
		visible, _ := sjson.SetBytes([]byte(`{"type":"text","text":""}`), "text", text)
		out, _ = sjson.SetRawBytes(out, "content.-1", visible)
	}
	return out
}
