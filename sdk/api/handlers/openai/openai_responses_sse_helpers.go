package openai

import (
	"bytes"
	"encoding/json"
	"errors"
	"strconv"
	"strings"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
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
	object := util.ParseGJSONBytesNoCopy(payload)
	if !object.IsObject() {
		return ""
	}
	if eventType := strings.TrimSpace(object.Get("type").String()); eventType != "" {
		return eventType
	}
	return responsesSSEEventName(frame)
}

// Only numbered private events consume a position in the upstream sequence.
func responsesSequenceNumber(payload []byte) (int64, bool) {
	value := gjson.GetBytes(payload, "sequence_number")
	if value.Type != gjson.Number {
		return 0, false
	}
	number, err := strconv.ParseInt(value.Raw, 10, 64)
	return number, err == nil && number >= 0
}

func shiftResponsesSequence(payload []byte, dropped int64) ([]byte, error) {
	if dropped > 0 {
		if seq, ok := responsesSequenceNumber(payload); ok && seq > 0 {
			return sjson.SetBytes(payload, "sequence_number", max(0, seq-dropped))
		}
	}
	return payload, nil
}

// A refusal carries public details alongside the output accumulated before the content filter stopped generation.
func sanitizeResponsesRefusal(payload []byte, prefix string) ([]byte, bool, error) {
	root := util.ParseGJSONBytesNoCopy(payload)
	if root.Get(prefix+"status").Str != "incomplete" ||
		root.Get(prefix+"incomplete_details.reason").Str != "content_filter" {
		return payload, false, nil
	}
	explicitError := prefix != "" &&
		(root.Get("error").Type != gjson.Null || root.Get("body.error").Type != gjson.Null ||
			root.Get("code").Exists() && root.Get("message").Exists())
	detail := root.Get(prefix + "error").Map()
	if len(detail) != 2 || detail["code"].Str == "" || detail["message"].Str == "" {
		return payload, false, nil
	}
	for key, value := range detail {
		if clean := util.RedactCredentialSecrets(redactOpenAIUpstreamErrorText(value.Str)); clean != value.Str {
			var err error
			payload, err = sjson.SetBytes(payload, prefix+"error."+key, clean)
			if err != nil {
				return nil, false, err
			}
		}
	}
	return payload, !explicitError, nil
}

func replaceResponsesSSEEvent(frame []byte, kind string) []byte {
	lines := bytes.Split(frame, []byte("\n"))
	kept := lines[:0]
	for _, line := range lines {
		if !bytes.HasPrefix(line, []byte("event:")) {
			kept = append(kept, line)
		} else if kind != "" && !strings.ContainsAny(kind, "\r\n") {
			kept = append(kept, []byte("event: "+kind))
			kind = ""
		}
	}
	return bytes.Join(kept, []byte("\n"))
}

func responsesErrorEvent(kind string) bool {
	return kind == wsEventTypeError || kind == wsEventTypeFailed || kind == "response.error"
}

// A terminal header must not turn a typed delta into an error or hide an explicit failure.
func prepareResponsesPayload(payload []byte, header, kind string) ([]byte, string, error) {
	if kind == "response.failed" || kind == "error" {
		return payload, kind, nil
	}
	failure := kind == "response.error" || responsesErrorEvent(header) &&
		(kind == "response.completed" || kind == "response.done" || kind == "response.incomplete" ||
			strings.HasSuffix(kind, ".error") || strings.HasSuffix(kind, "_error"))
	if kind == "response.incomplete" {
		clean, refusal, err := sanitizeResponsesRefusal(payload, "response.")
		if err != nil || refusal && !failure {
			return clean, kind, err
		}
		payload = clean
	}
	if !failure {
		root := util.ParseGJSONBytesNoCopy(payload)
		failure = root.Get("code").Exists() && root.Get("message").Exists()
		for _, path := range []string{"error", "response.error", "body.error"} {
			if node := root.Get(path); node.IsObject() || strings.TrimSpace(node.Str) != "" {
				failure = true
				break
			}
		}
	}
	if failure {
		clean, err := sjson.SetBytes(payload, "type", "error")
		return clean, "error", err
	}
	return payload, kind, nil
}

func (a *sseFrameAccumulator) prepareResponsesFrame(frame []byte) ([]byte, []byte) {
	header := responsesSSEEventName(frame)
	payload, hasData, valid := responsesSSEDataPayload(frame)
	kind := strings.TrimSpace(gjson.GetBytes(payload, "type").Str)
	if shouldFilterPrivateResponsesSSEEvent(header, a.isCodexClient) ||
		shouldFilterPrivateResponsesSSEEvent(kind, a.isCodexClient) {
		if _, numbered := responsesSequenceNumber(payload); valid && numbered {
			a.droppedSeq++
		}
		return nil, nil
	}
	if hasData && !valid {
		a.pending = nil
		a.err = errors.New("responses SSE stream ended with malformed data")
		return nil, nil
	}
	if kind == "" {
		kind = header
	}
	switch header {
	case "response.completed", "response.done", "response.incomplete":
		if !util.ParseGJSONBytesNoCopy(payload).IsObject() {
			a.err = errors.New("responses SSE terminal event is missing its data object")
			return nil, nil
		}
	}
	if kind == "response.created" {
		a.droppedSeq = 0
		a.outputItems, a.unindexedOutputItems = nil, nil
	}
	original := payload
	payload, a.err = shiftResponsesSequence(payload, a.droppedSeq)
	if a.err != nil {
		return nil, nil
	}
	payload, kind, a.err = prepareResponsesPayload(payload, header, kind)
	if a.err != nil {
		return nil, nil
	}
	if header != "" && header != kind {
		frame = replaceResponsesSSEEvent(frame, kind)
	}
	if !bytes.Equal(original, payload) {
		frame = replaceResponsesSSEData(frame, payload)
	}
	if responsesErrorEvent(kind) {
		frame, a.err = sanitizeOpenAIUpstreamErrorFrame(frame)
		if a.err != nil {
			return nil, nil
		}
		cleaned, _, _ := responsesSSEDataPayload(frame)
		a.sawResponsesTerminal = true
		a.failure = imageSSEEventError(cleaned)
		payload = nil
	}
	if a.frameExceedsLimit(len(frame)) {
		return nil, nil
	}
	return frame, payload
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
			for part := range bytes.SplitSeq(payload, []byte("\n")) {
				out = append(out, append([]byte("data: "), part...))
			}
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
