package executor

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/common"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func sendStreamChunk(
	ctx context.Context,
	out chan<- cliproxyexecutor.StreamChunk,
	chunk cliproxyexecutor.StreamChunk,
) bool {
	select {
	case out <- chunk:
		return true
	case <-ctx.Done():
		return false
	}
}

func sendStreamPayloads(ctx context.Context, out chan<- cliproxyexecutor.StreamChunk, payloads [][]byte) bool {
	for i := range payloads {
		if !sendStreamChunk(ctx, out, cliproxyexecutor.StreamChunk{Payload: payloads[i]}) {
			return false
		}
	}
	return true
}

func sendOpenAIChatStreamError(
	ctx context.Context,
	cfg *config.Config,
	out chan<- cliproxyexecutor.StreamChunk,
	reporter *usageReporter,
	streamUsage *streamUsageBuffer,
	err error,
) {
	recordAPIResponseError(ctx, cfg, err)
	reporter.publishFailureWithDetail(ctx, streamUsage.detail, err)
	_ = sendStreamChunk(ctx, out, cliproxyexecutor.StreamChunk{Err: err})
}

func scannerOrContextError(ctx context.Context, scanner *bufio.Scanner) error {
	if scanner != nil {
		if err := scanner.Err(); err != nil {
			return markResponseStarted(err)
		}
	}
	if ctx != nil && ctx.Err() != nil {
		return markResponseStarted(ctx.Err())
	}
	return nil
}

func isStreamCancellation(ctx context.Context, err error) bool {
	return errors.Is(err, context.Canceled) ||
		(ctx != nil && errors.Is(ctx.Err(), context.Canceled) && errors.Is(err, context.Cause(ctx)))
}

func sseFrameLen(data []byte) int {
	lf := bytes.Index(data, []byte("\n\n"))
	crlf := bytes.Index(data, []byte("\r\n\r\n"))
	switch {
	case lf < 0:
		if crlf < 0 {
			return 0
		}
		return crlf + 4
	case crlf < 0:
		return lf + 2
	case lf < crlf:
		return lf + 2
	default:
		return crlf + 4
	}
}

func scanSSEFrame(data []byte, atEOF bool) (advance int, token []byte, err error) {
	if frameLen := sseFrameLen(data); frameLen > 0 {
		return frameLen, data[:frameLen], nil
	}
	if atEOF && len(data) > 0 {
		return len(data), data, nil
	}
	return 0, nil, nil
}

func isCompleteSSEFrame(frame []byte) bool {
	return len(frame) > 0 && sseFrameLen(frame) == len(frame)
}

func sseDataPayload(frame []byte) ([]byte, bool, bool) {
	var dataLines [][]byte
	for len(frame) > 0 {
		line := frame
		if lineEnd := bytes.IndexByte(frame, '\n'); lineEnd >= 0 {
			line = frame[:lineEnd]
			frame = frame[lineEnd+1:]
		} else {
			frame = nil
		}
		line = bytes.TrimSpace(bytes.TrimRight(line, "\r"))
		if !bytes.HasPrefix(line, dataTag) {
			continue
		}
		dataLines = append(dataLines, bytes.TrimSpace(line[len(dataTag):]))
	}
	if len(dataLines) == 0 {
		return nil, false, true
	}
	payload := bytes.Join(dataLines, []byte("\n"))
	if len(payload) == 0 {
		return payload, true, false
	}
	if bytes.Equal(payload, []byte("[DONE]")) {
		return payload, true, true
	}
	return payload, true, json.Valid(payload)
}

func encodeSSEDataFrame(payload []byte) []byte {
	if json.Valid(payload) {
		var compact bytes.Buffer
		if err := json.Compact(&compact, payload); err == nil {
			payload = compact.Bytes()
		}
	}
	out := make([]byte, 0, len(dataTag)+1+len(payload)+2)
	out = append(out, dataTag...)
	out = append(out, ' ')
	out = append(out, payload...)
	out = append(out, '\n', '\n')
	return out
}

// normalizeResponsesDone converts a legacy terminal event for translators that expect Responses types.
func normalizeResponsesDone(payload []byte) []byte {
	root := gjson.ParseBytes(payload)
	if root.Get("type").String() != "response.done" {
		return payload
	}
	kind := "response.completed"
	switch strings.ToLower(strings.TrimSpace(root.Get("response.status").String())) {
	case "incomplete":
		kind = "response.incomplete"
	case "failed":
		kind = "response.failed"
	}
	updated, err := sjson.SetBytes(payload, "type", kind)
	if err != nil {
		return payload
	}
	return updated
}

func geminiTerminalFinish(reason gjson.Result) bool {
	if !reason.Exists() {
		return false
	}
	return common.GeminiFinishReason(gjson.Parse(`{"finishReason":`+reason.Raw+`}`)) != ""
}

func stripGeminiStreamContinuation(frame []byte) ([]byte, bool) {
	payload := jsonPayload(frame)
	root := gjson.ParseBytes(payload)
	cleaned := payload
	for _, path := range []string{"candidates", "response.candidates"} {
		if candidates := root.Get(path); candidates.IsArray() {
			candidates.ForEach(
				func(index, candidate gjson.Result) bool {
					if candidate.IsObject() {
						for _, field := range []string{"finishReason", "finish_reason"} {
							if value := candidate.Get(field); value.Exists() && !geminiTerminalFinish(value) {
								cleaned, _ = sjson.DeleteBytes(cleaned, path+"."+index.String()+"."+field)
							}
						}
					}
					return true
				},
			)
		}
	}
	if len(cleaned) == len(payload) {
		return frame, false
	}
	if bytes.HasPrefix(bytes.TrimSpace(frame), dataTag) {
		return append([]byte("data: "), cleaned...), true
	}
	return cleaned, true
}
