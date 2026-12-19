package openai

import (
	"bytes"
	"encoding/json"
	"strings"

	"github.com/tidwall/gjson"
)

func responsesSSEFrameLen(chunk []byte) int {
	if len(chunk) == 0 {
		return 0
	}
	lf := bytes.Index(chunk, []byte("\n\n"))
	crlf := bytes.Index(chunk, []byte("\n\r\n"))
	switch {
	case lf < 0:
		if crlf < 0 {
			return 0
		}
		return crlf + 3
	case crlf < 0:
		return lf + 2
	case lf < crlf:
		return lf + 2
	default:
		return crlf + 3
	}
}

func responsesSSEPrefixLenForPending(pending, chunk []byte) int {
	if len(chunk) == 0 {
		return 0
	}
	tailLen := min(len(pending), 3)
	headLen := min(len(chunk), 3)
	bridge := make([]byte, 0, tailLen+headLen)
	bridge = append(bridge, pending[len(pending)-tailLen:]...)
	bridge = append(bridge, chunk[:headLen]...)
	if frameLen := responsesSSEFrameLen(bridge); frameLen > tailLen {
		return frameLen - tailLen
	}
	return responsesSSEFrameLen(chunk)
}

func responsesSSEHasField(chunk []byte, prefix []byte) bool {
	s := chunk
	for len(s) > 0 {
		line := s
		if i := bytes.IndexByte(s, '\n'); i >= 0 {
			line = s[:i]
			s = s[i+1:]
		} else {
			s = nil
		}
		line = bytes.TrimSpace(line)
		if bytes.HasPrefix(line, prefix) {
			return true
		}
	}
	return false
}

func responsesSSEEventName(frame []byte) string {
	var event string
	for len(frame) > 0 {
		line := frame
		if index := bytes.IndexByte(frame, '\n'); index >= 0 {
			line = frame[:index]
			frame = frame[index+1:]
		} else {
			frame = nil
		}
		line = bytes.TrimRight(line, "\r")
		if bytes.HasPrefix(line, []byte("event:")) {
			event = strings.TrimSpace(string(line[len("event:"):]))
		}
	}
	return event
}

func responsesSSEType(frame, payload []byte) string {
	object := gjson.ParseBytes(payload)
	if !object.IsObject() {
		return ""
	}
	if eventType := strings.TrimSpace(object.Get("type").String()); eventType != "" {
		return eventType
	}
	return responsesSSEEventName(frame)
}

func skipResponsesEmptyMetadataBeforeFrame(frame []byte) []byte {
	first, rest, _ := bytes.Cut(frame, []byte("\n"))
	if !bytes.Equal(bytes.TrimSpace(first), []byte("event: response.metadata")) {
		return frame
	}
	payloadField, ok := bytes.CutPrefix(rest, []byte("data:"))
	if !ok {
		return frame
	}
	next := bytes.TrimLeft(payloadField, " \t\r\n")
	// Drop a placeholder only when the remainder is a complete terminal frame.
	if payload, hasData, valid := responsesSSEDataPayload(next); hasData && valid {
		switch responsesSSEType(next, payload) {
		case "response.completed", "response.done", "response.incomplete", "response.failed", "error":
			return next
		}
	}
	return frame
}

func replaceResponsesSSEData(frame, payload []byte) []byte {
	lines := bytes.Split(frame, []byte("\n"))
	out := make([][]byte, 0, len(lines))
	wroteData := false
	for _, line := range lines {
		trimmed := bytes.TrimSpace(bytes.TrimRight(line, "\r"))
		if !bytes.HasPrefix(trimmed, []byte("data:")) {
			out = append(out, line)
			continue
		}
		if !wroteData {
			out = append(out, append([]byte("data: "), payload...))
			wroteData = true
		}
	}
	return bytes.Join(out, []byte("\n"))
}

func shouldFilterPrivateResponsesSSEEvent(event string, isCodexClient bool) bool {
	event = strings.TrimSpace(event)
	if strings.HasPrefix(
		event, "responsesapi.",
	) || event == "codex.rate_limits" || event == "response.subscription_usage" {
		return true
	}
	return !isCodexClient && (strings.HasPrefix(event, "codex.") || event == "response.metadata")
}

func responsesSSEDataPayload(chunk []byte) ([]byte, bool, bool) {
	var dataLines [][]byte
	s := chunk
	for len(s) > 0 {
		line := s
		if i := bytes.IndexByte(s, '\n'); i >= 0 {
			line = s[:i]
			s = s[i+1:]
		} else {
			s = nil
		}
		line = bytes.TrimSpace(bytes.TrimRight(line, "\r"))
		if !bytes.HasPrefix(line, []byte("data:")) {
			continue
		}
		dataLines = append(dataLines, bytes.TrimSpace(line[len("data:"):]))
	}
	if len(dataLines) == 0 {
		return nil, false, true
	}
	payload := bytes.Join(dataLines, []byte("\n"))
	if len(payload) == 0 {
		return nil, false, true
	}
	if bytes.Equal(payload, []byte("[DONE]")) {
		return payload, true, true
	}
	return payload, true, json.Valid(payload)
}

// Only repair transport boundary insertions when the original frame contains invalid JSON.
type sseFragmentInsertion struct {
	start, size int
	comment     bool
}

func recoverResponsesSSEFrame(frame []byte, insertions []sseFragmentInsertion) []byte {
	if len(insertions) == 0 {
		return frame
	}
	if _, hasData, valid := responsesSSEDataPayload(frame); !hasData || valid {
		return frame
	}
	recovered := make([]byte, 0, len(frame))
	for _, insertion := range insertions {
		if insertion.comment {
			recovered = append(recovered, frame[insertion.start:insertion.start+insertion.size]...)
			recovered = append(recovered, '\n')
		}
	}
	start := 0
	for _, insertion := range insertions {
		recovered = append(recovered, frame[start:insertion.start]...)
		start = insertion.start + insertion.size
	}
	recovered = append(recovered, frame[start:]...)
	if _, hasData, valid := responsesSSEDataPayload(recovered); hasData && valid {
		return recovered
	}
	return frame
}

func responsesPayloadErrorStatus(payload []byte, fallback int) int {
	for _, path := range []string{
		"status_code", "status", "error.status_code", "error.status", "response.status_code",
		"response.error.status_code", "response.error.status",
	} {
		if status := gjson.GetBytes(payload, path).Int(); status >= 400 && status <= 599 {
			return int(status)
		}
	}
	return fallback
}
