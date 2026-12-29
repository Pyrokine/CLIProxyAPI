package executor

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"

	translatorcommon "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/common"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
	"github.com/tiktoken-go/tokenizer"
)

var (
	claudeInputTokenizerOnce  sync.Once
	claudeInputTokenizerCodec tokenizer.Codec
	claudeInputTokenizerErr   error
)

func claudeInputTokenizer() (tokenizer.Codec, error) {
	claudeInputTokenizerOnce.Do(
		func() {
			claudeInputTokenizerCodec, claudeInputTokenizerErr = tokenizer.Get(tokenizer.O200kBase)
		},
	)
	return claudeInputTokenizerCodec, claudeInputTokenizerErr
}

func estimateClaudeStreamInputTokens(
	ctx context.Context, chunks [][]byte, originalRequest []byte, handled *bool, finalFormat ...gjson.Result,
) [][]byte {
	if *handled || ctx.Err() != nil {
		return chunks
	}
	for index, chunk := range chunks {
		offset := 0
		for _, line := range bytes.SplitAfter(chunk, []byte{'\n'}) {
			data := bytes.TrimSpace(line)
			if bytes.HasPrefix(data, []byte("data:")) {
				payload := bytes.TrimSpace(data[len("data:"):])
				if gjson.GetBytes(payload, "type").String() == "message_start" {
					*handled = true
					if gjson.GetBytes(payload, "message.usage.input_tokens").Int() != 0 {
						return chunks
					}
					// Only a format observed on the translated request contributes to a stream estimate.
					var outputFormat gjson.Result
					if len(finalFormat) > 0 {
						outputFormat = finalFormat[0]
					}
					var marker string
					if state := codexCompactionFromContext(ctx); state != nil && state.claude != nil {
						marker = state.claude.marker
					}
					count, err := countClaudeTextTokens(originalRequest, marker, outputFormat)
					if err != nil {
						logWithRequestID(ctx).WithError(err).Warn("failed to estimate Claude input tokens")
						return chunks
					}
					if count == 0 {
						return chunks
					}
					updated, err := sjson.SetBytes(payload, "message.usage.input_tokens", count)
					if err != nil {
						logWithRequestID(ctx).WithError(err).Warn("failed to write Claude stream input token estimate")
						return chunks
					}
					start := offset + bytes.Index(line, payload)
					out := make([]byte, 0, len(chunk)+len(updated)-len(payload))
					out = append(out, chunk[:start]...)
					out = append(out, updated...)
					chunks[index] = append(out, chunk[start+len(payload):]...)
					return chunks
				}
			}
			offset += len(line)
		}
	}
	return chunks
}

func countClaudeInputTokens(payload []byte, finalFormat ...gjson.Result) (int64, error) {
	return countClaudeTextTokens(payload, "", finalFormat...)
}

func countClaudeTextTokens(payload []byte, marker string, finalFormat ...gjson.Result) (int64, error) {
	enc, err := claudeInputTokenizer()
	if err != nil {
		return 0, fmt.Errorf("initialize O200kBase tokenizer: %w", err)
	}
	count, err := countClaudeInputTokensWithCodec(enc, payload, marker, finalFormat...)
	if err != nil {
		return 0, fmt.Errorf("count Claude input tokens: %w", err)
	}
	return count, nil
}

func countClaudeInputTokensWithCodec(
	enc tokenizer.Codec, payload []byte, marker string, finalFormat ...gjson.Result,
) (int64, error) {
	if enc == nil {
		return 0, fmt.Errorf("encoder is nil")
	}
	segments, err := collectClaudeInputTokenSegments(payload, finalFormat...)
	if err != nil {
		return 0, err
	}
	if len(segments) == 0 {
		return 0, nil
	}
	text := strings.Join(segments, "\n")
	if marker != "" {
		// JSON 解码后再移除已验证的原生记录，避免将转义后的密文计为文字
		text = strings.Replace(text, marker, "", 1)
	}
	count, err := enc.Count(text)
	if err != nil {
		return 0, err
	}
	return int64(count), nil
}

func collectClaudeInputTokenSegments(payload []byte, finalFormat ...gjson.Result) ([]string, error) {
	if len(bytes.TrimSpace(payload)) == 0 {
		return nil, nil
	}
	if !gjson.ValidBytes(payload) {
		return nil, fmt.Errorf("invalid Claude request JSON")
	}

	root := gjson.ParseBytes(payload)
	segments := make([]string, 0, 32)
	collectClaudeSystemTokenSegments(root.Get("system"), &segments)
	collectClaudeMessageTokenSegments(root.Get("messages"), &segments)
	collectClaudeToolTokenSegments(root.Get("tools"), &segments)
	collectClaudeToolChoiceTokenSegments(root.Get("tool_choice"), &segments)
	format := root.Get("output_config.format")
	if len(finalFormat) > 0 {
		format = finalFormat[0]
	}
	if schema := translatorcommon.ClaudeOutputJSONSchema(format); schema.Exists() {
		appendClaudeTokenString(&segments, format.Get("type").String())
		appendClaudeTokenJSON(&segments, schema)
	}
	return segments, nil
}

func collectClaudeSystemTokenSegments(system gjson.Result, segments *[]string) {
	if system.Type == gjson.String {
		appendClaudeTokenString(segments, system.String())
		return
	}
	if !system.IsArray() {
		return
	}
	system.ForEach(
		func(_, part gjson.Result) bool {
			if part.Type == gjson.String {
				appendClaudeTokenString(segments, part.String())
			} else if part.Get("type").String() == "text" {
				appendClaudeTokenString(segments, part.Get("text").String())
			}
			return true
		},
	)
}

func collectClaudeMessageTokenSegments(messages gjson.Result, segments *[]string) {
	if !messages.IsArray() {
		return
	}
	messages.ForEach(
		func(_, message gjson.Result) bool {
			appendClaudeTokenString(segments, message.Get("role").String())
			collectClaudeContentTokenSegments(message.Get("content"), segments)
			return true
		},
	)
}

func collectClaudeContentTokenSegments(content gjson.Result, segments *[]string) {
	if !content.Exists() {
		return
	}
	if content.Type == gjson.String {
		appendClaudeTokenString(segments, content.String())
		return
	}
	if content.IsArray() {
		content.ForEach(
			func(_, part gjson.Result) bool {
				collectClaudeContentTokenSegments(part, segments)
				return true
			},
		)
		return
	}
	if !content.IsObject() {
		return
	}

	switch content.Get("type").String() {
	case "text":
		appendClaudeTokenString(segments, content.Get("text").String())
	case "thinking":
		appendClaudeTokenString(segments, content.Get("thinking").String())
	case "document":
		collectClaudeDocumentTokenSegments(content, segments)
	case "tool_use", "server_tool_use", "mcp_tool_use":
		appendClaudeTokenString(segments, content.Get("id").String())
		appendClaudeTokenString(segments, content.Get("name").String())
		appendClaudeTokenJSON(segments, content.Get("input"))
	case "tool_result",
		"mcp_tool_result",
		"web_search_tool_result",
		"web_fetch_tool_result",
		"code_execution_tool_result",
		"bash_code_execution_tool_result",
		"text_editor_code_execution_tool_result":
		appendClaudeTokenString(segments, content.Get("tool_use_id").String())
		appendClaudeTokenString(segments, content.Get("tool_call_id").String())
		collectClaudeContentTokenSegments(content.Get("content"), segments)
	case "web_search_result", "search_result":
		if source := content.Get("source"); source.Type == gjson.String {
			appendClaudeTokenString(segments, source.String())
		}
		appendClaudeTokenString(segments, content.Get("title").String())
		appendClaudeTokenString(segments, content.Get("url").String())
		appendClaudeTokenString(segments, content.Get("page_age").String())
		collectClaudeContentTokenSegments(content.Get("content"), segments)
	case "web_fetch_result":
		appendClaudeTokenString(segments, content.Get("url").String())
		appendClaudeTokenString(segments, content.Get("retrieved_at").String())
		collectClaudeContentTokenSegments(content.Get("content"), segments)
	case "code_execution_result", "bash_code_execution_result", "text_editor_code_execution_result":
		appendClaudeTokenString(segments, content.Get("stdout").String())
		appendClaudeTokenString(segments, content.Get("stderr").String())
		appendClaudeTokenString(segments, content.Get("return_code").String())
		collectClaudeContentTokenSegments(content.Get("content"), segments)
		collectClaudeContentTokenSegments(content.Get("output"), segments)
	case "tool_reference":
		appendClaudeTokenString(segments, content.Get("tool_name").String())
	case "image", "input_audio", "audio", "video", "redacted_thinking":
		return
	case "":
		appendClaudeTokenJSON(segments, content)
	default:
		appendClaudeTokenString(segments, content.Get("text").String())
	}
}

func collectClaudeDocumentTokenSegments(document gjson.Result, segments *[]string) {
	source := document.Get("source")
	if source.Get("type").String() != "text" {
		return
	}
	appendClaudeTokenString(segments, document.Get("title").String())
	appendClaudeTokenString(segments, document.Get("context").String())
	appendClaudeTokenString(segments, source.Get("data").String())
	appendClaudeTokenString(segments, source.Get("content").String())
}

func collectClaudeToolTokenSegments(tools gjson.Result, segments *[]string) {
	if !tools.IsArray() {
		return
	}
	tools.ForEach(
		func(_, tool gjson.Result) bool {
			appendClaudeTokenString(segments, tool.Get("type").String())
			appendClaudeTokenString(segments, tool.Get("name").String())
			appendClaudeTokenString(segments, tool.Get("description").String())
			appendClaudeTokenJSON(segments, tool.Get("input_schema"))
			return true
		},
	)
}

func collectClaudeToolChoiceTokenSegments(toolChoice gjson.Result, segments *[]string) {
	if !toolChoice.Exists() {
		return
	}
	if toolChoice.Type == gjson.String {
		appendClaudeTokenString(segments, toolChoice.String())
		return
	}
	appendClaudeTokenString(segments, toolChoice.Get("type").String())
	appendClaudeTokenString(segments, toolChoice.Get("name").String())
}

func appendClaudeTokenString(segments *[]string, value string) {
	if segments == nil {
		return
	}
	if trimmed := strings.TrimSpace(value); trimmed != "" {
		*segments = append(*segments, trimmed)
	}
}

func appendClaudeTokenJSON(segments *[]string, value gjson.Result) {
	if !value.Exists() {
		return
	}
	if value.Type == gjson.String {
		appendClaudeTokenString(segments, value.String())
		return
	}
	raw := strings.TrimSpace(value.Raw)
	if raw == "" {
		return
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, []byte(raw)); err == nil {
		appendClaudeTokenString(segments, compact.String())
		return
	}
	appendClaudeTokenString(segments, raw)
}
