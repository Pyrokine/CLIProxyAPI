package pluginhost

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor/helps"
	translatorcommon "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/common"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/pluginabi"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/pluginapi"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
)

const maxPluginSSEEventBytes = 8 << 20

func executorSSEStart(raw []byte, partial bool) bool {
	if len(raw) == 0 {
		return false
	}
	for _, prefix := range []string{":", "data:", "event:", "id:", "retry:"} {
		if bytes.HasPrefix(raw, []byte(prefix)) || (partial && bytes.HasPrefix([]byte(prefix), raw)) {
			return true
		}
	}
	line := raw
	if end := bytes.IndexAny(raw, "\r\n"); end >= 0 {
		line = raw[:end]
	}
	return len(line) > 0 && line[0] >= ' ' && len(line) < len(raw) &&
		!bytes.ContainsAny(line, "{}[]\"") &&
		(bytes.ContainsRune(line, ':') || bytes.Equal(line, []byte("data")) || bytes.Equal(
			line, []byte("event"),
		) || bytes.Equal(line, []byte("id")) || bytes.Equal(line, []byte("retry")))
}

func executorSSEData(raw []byte) ([]byte, bool) {
	if !executorSSEStart(raw, false) {
		return nil, false
	}
	raw = bytes.ReplaceAll(raw, []byte("\r\n"), []byte{'\n'})
	raw = bytes.ReplaceAll(raw, []byte{'\r'}, []byte{'\n'})
	var lines [][]byte
	for line := range bytes.SplitSeq(raw, []byte{'\n'}) {
		if data, ok := bytes.CutPrefix(line, []byte("data:")); ok {
			lines = append(lines, bytes.TrimPrefix(data, []byte{' '}))
		} else if bytes.Equal(line, []byte("data")) {
			lines = append(lines, nil)
		}
	}
	return bytes.Join(lines, []byte{'\n'}), true
}

func executorStreamTerminal(data []byte) bool {
	if bytes.Equal(bytes.TrimSpace(data), []byte("[DONE]")) {
		return true
	}
	record := gjson.ParseBytes(data)
	switch record.Get("event_type").Str {
	case "interaction.completed",
		"interaction.done",
		"interaction.failed",
		"interaction.cancelled",
		"interaction.canceled",
		"response.failed",
		"error",
		"finish":
		return true
	}
	switch record.Get("type").String() {
	case "response.completed",
		"response.done",
		"response.failed",
		"response.incomplete",
		"response.cancelled",
		"response.canceled",
		"message_stop",
		"error":
		return true
	}
	if translatorcommon.GeminiTerminalFinish(record) != "" {
		return true
	}
	for _, field := range []string{"choices"} {
		items := record.Get(field).Array()
		if len(items) == 0 {
			continue
		}
		allFinished := true
		for _, item := range items {
			if item.Get("finish_reason").String() == "" && item.Get("finishReason").String() == "" {
				allFinished = false
				break
			}
		}
		if allFinished {
			return true
		}
	}
	return false
}

func executorStreamHasOutput(data []byte) bool {
	if !gjson.ValidBytes(data) {
		return false
	}
	record := gjson.ParseBytes(data)
	if record.Get("event_type").Str != "" || record.Get("interaction").IsObject() || record.Get("error").IsObject() {
		return translatorcommon.InteractionsTokenEvent(record)
	}
	event := record.Get("type").String()
	if event == "response.output_item.done" {
		return helps.ResponsesOutputItemHasToken(record.Get("item"))
	}
	if strings.HasPrefix(event, "response.") && strings.HasSuffix(event, ".delta") {
		return record.Get("delta").String() != ""
	}
	for _, path := range []string{
		"delta.text", "delta.thinking", "delta.partial_json", "content_block.text", "content_block.name",
	} {
		if record.Get(path).String() != "" {
			return true
		}
	}
	for _, choice := range record.Get("choices").Array() {
		delta := choice.Get("delta")
		if delta.Get("content").String() != "" || delta.Get("reasoning_content").String() != "" ||
			len(delta.Get("tool_calls").Array()) != 0 || choice.Get("text").String() != "" {
			return true
		}
	}
	for _, candidate := range translatorcommon.GeminiField(
		record, gjson.Result.IsArray, "response.candidates", "candidates",
	).Array() {
		for _, part := range candidate.Get("content.parts").Array() {
			if part.Get("text").String() != "" || part.Get("thoughtText").String() != "" ||
				translatorcommon.GeminiFunctionCall(part).Get("name").String() != "" ||
				translatorcommon.GeminiField(
					part, gjson.Result.IsObject, "inlineData", "inline_data",
				).Get("data").String() != "" {
				return true
			}
		}
	}
	return false
}

func deframeExecutorStream(
	ctx context.Context, in <-chan pluginapi.ExecutorStreamChunk, format sdktranslator.Format, strict bool,
) <-chan pluginapi.ExecutorStreamChunk {
	out := make(chan pluginapi.ExecutorStreamChunk)
	go func() {
		defer close(out)
		measurements := measurementsFromContext(ctx)
		var pending []byte
		var sawData, terminal, skipLF, framing bool
		scan, line := 0, 0
		truncated := func(message string) {
			if ctx.Err() == nil {
				_ = sendExecutorPluginStreamChunk(
					ctx, out, pluginapi.ExecutorStreamChunk{
						Err: rpcError{
							Code: pluginabi.ErrorCodeStreamTruncated, message: message,
							httpStatus: http.StatusBadGateway,
						},
					},
				)
			}
		}
		emit := func(payload []byte) bool {
			if data, framed := executorSSEData(payload); framed {
				payload = bytes.ReplaceAll(payload, []byte("\r\n"), []byte{'\n'})
				payload = bytes.ReplaceAll(payload, []byte{'\r'}, []byte{'\n'})
				if len(data) != 0 {
					sawData = true
					terminal = terminal || executorStreamTerminal(data)
				}
			}
			return sendExecutorPluginStreamChunk(ctx, out, pluginapi.ExecutorStreamChunk{Payload: payload})
		}
		legacyDataLine := func(payload []byte) bool {
			if strict || !bytes.HasPrefix(payload, []byte("data:")) {
				return false
			}
			data, _ := executorSSEData(payload)
			return json.Valid(data) || bytes.Equal(bytes.TrimSpace(data), []byte("[DONE]"))
		}
		for {
			select {
			case <-ctx.Done():
				return
			case chunk, ok := <-in:
				if !ok {
					requiresTerminal := format == sdktranslator.FormatOpenAI ||
						format == sdktranslator.FormatOpenAIResponse ||
						format == sdktranslator.FormatCodex ||
						format == sdktranslator.FormatClaude
					if len(pending) != 0 {
						if legacyDataLine(pending) {
							if !emit(pending) {
								return
							}
							pending = nil
						}
					}
					if len(pending) != 0 || (strict && requiresTerminal && sawData && !terminal) {
						truncated("plugin stream ended before its final event")
					}
					return
				}
				if len(chunk.UsageMeasurements) > 0 {
					if !measurements.observe(chunk.UsageMeasurements, false) {
						truncated("plugin stream measurements arrived after completion")
						return
					}
					if len(chunk.Payload) == 0 && chunk.Err == nil {
						continue
					}
				}
				if chunk.Err != nil {
					_ = sendExecutorPluginStreamChunk(ctx, out, chunk)
					return
				}
				payload := chunk.Payload
				if skipLF && len(payload) > 0 {
					payload = bytes.TrimPrefix(payload, []byte{'\n'})
					skipLF = false
					if len(payload) == 0 {
						continue
					}
				}
				if !framing && len(pending) == 0 && !executorSSEStart(payload, true) {
					if !emit(payload) {
						return
					}
					continue
				}
				framing = true
				for len(payload) > 0 {
					n := min(len(payload), maxPluginSSEEventBytes-len(pending))
					pending = append(pending, payload[:n]...)
					payload = payload[n:]
					for scan < len(pending) {
						remaining := bytes.IndexAny(pending[scan:], "\r\n")
						if remaining < 0 {
							scan = len(pending)
							break
						}
						end := scan + remaining
						scan = end + 1
						if pending[end] == '\r' {
							if scan < len(pending) && pending[scan] == '\n' {
								scan++
							} else if scan == len(pending) {
								skipLF = true
							}
						}
						legacyBoundary := line == 0 && bytes.HasPrefix(
							pending[scan:], []byte("data:"),
						) && legacyDataLine(pending[:scan])
						if end == line || (end == line+1 && pending[line] == '\r') || legacyBoundary {
							if !emit(pending[:scan]) {
								return
							}
							pending = pending[scan:]
							scan, line = 0, 0
						} else {
							line = scan
						}
					}
					if len(pending) == maxPluginSSEEventBytes {
						truncated("plugin stream event exceeds the framing limit")
						return
					}
				}
				// Older producers emit one data field per call without an SSE delimiter.
				if (line == 0 || line == len(pending)) && legacyDataLine(pending) {
					if !emit(pending) {
						return
					}
					pending, scan = nil, 0
				}
			}
		}
	}()
	return out
}
