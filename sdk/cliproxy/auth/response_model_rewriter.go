package auth

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"

	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

var modelFieldPaths = []string{"model", "modelVersion", "response.model", "response.modelVersion", "message.model"}

const maxPendingBufSize = 1 << 20

func rewriteModelInResponse(data []byte, targetModel string) []byte {
	if targetModel == "" || len(data) == 0 {
		return data
	}
	for _, path := range modelFieldPaths {
		if gjson.GetBytes(data, path).Exists() {
			data, _ = sjson.SetBytes(data, path, targetModel)
		}
	}
	return data
}

func confirmedClaudeFallbackModel(data []byte) string {
	model := strings.TrimSpace(gjson.GetBytes(data, "response.model").String())
	if model == "" {
		model = strings.TrimSpace(gjson.GetBytes(data, "model").String())
	}
	if model == "" {
		return ""
	}
	for _, parent := range [...]string{"choices.0.message.", "choices.0.delta.", "response.", ""} {
		latest := gjson.GetBytes(data, parent+"fallback")
		if !latest.IsObject() {
			chain := gjson.GetBytes(data, parent+"fallbacks")
			if !chain.IsArray() {
				continue
			}
			hops := chain.Array()
			if len(hops) == 0 {
				continue
			}
			latest = hops[len(hops)-1]
		}
		if strings.TrimSpace(latest.Get("to.model").String()) == model {
			return model
		}
	}
	return ""
}

func rewriteSSEPayloadLines(payload []byte, targetModel string) []byte {
	if targetModel == "" || len(payload) == 0 {
		return payload
	}
	return rewriteSSEPayloadLinesWith(
		payload, func(data []byte) []byte {
			return rewriteModelInResponse(data, targetModel)
		},
	)
}

func rewriteSSEPayloadLinesWith(payload []byte, rewrite func([]byte) []byte) []byte {
	lines := bytes.Split(payload, []byte("\n"))
	out := make([][]byte, 0, len(lines))
	for _, line := range lines {
		prefix, jsonData, ok := extractSSEDataLine(line)
		if ok && len(jsonData) > 0 && jsonData[0] == '{' && gjson.ValidBytes(jsonData) {
			rewritten := rewrite(jsonData)
			line = append(append([]byte{}, prefix...), rewritten...)
		}
		out = append(out, line)
	}
	joined := bytes.Join(out, []byte("\n"))
	if len(payload) > 0 && payload[len(payload)-1] == '\n' && (len(joined) == 0 || joined[len(joined)-1] != '\n') {
		joined = append(joined, '\n')
	}
	return joined
}

// StreamRewriteOptions configures the stream rewriter.
type StreamRewriteOptions struct {
	RewriteModel string
}

// StreamRewriter rewrites model names in streaming SSE responses.
type StreamRewriter struct {
	options               StreamRewriteOptions
	pendingBuf            []byte
	loggedPaths           map[string]struct{}
	rewrittenEvents       int
	finishedLogged        bool
	keepClaudeFallback    bool
	confirmedServingModel string
}

// NewStreamRewriter creates a new stream rewriter.
//
//goland:noinspection GoUnnecessarilyExportedIdentifiers
func NewStreamRewriter(options StreamRewriteOptions) *StreamRewriter {
	return &StreamRewriter{options: options}
}

func (r *StreamRewriter) rewriteModel(data []byte) []byte {
	if r == nil || r.options.RewriteModel == "" || len(data) == 0 {
		return data
	}
	if r.keepClaudeFallback {
		if model := confirmedClaudeFallbackModel(data); model != "" {
			r.confirmedServingModel = model
		}
	}
	rewrote := false
	for _, path := range modelFieldPaths {
		field := gjson.GetBytes(data, path)
		if !field.Exists() ||
			r.confirmedServingModel != "" && strings.TrimSpace(field.String()) == r.confirmedServingModel {
			continue
		}
		updated, err := sjson.SetBytes(data, path, r.options.RewriteModel)
		if err != nil {
			log.WithError(err).Warnf("response rewriter: model rewrite failed at %s", path)
			continue
		}
		data = updated
		rewrote = true
		if _, logged := r.loggedPaths[path]; !logged {
			if r.loggedPaths == nil {
				r.loggedPaths = make(map[string]struct{})
			}
			r.loggedPaths[path] = struct{}{}
			log.Debugf(
				"response rewriter: stream started, rewrote model at path %s to %s", path, r.options.RewriteModel,
			)
		}
	}
	if rewrote {
		r.rewrittenEvents++
	}
	return data
}

func (r *StreamRewriter) rewriteSSEPayloadLines(payload []byte) []byte {
	if r == nil || r.options.RewriteModel == "" || len(payload) == 0 {
		return payload
	}
	return rewriteSSEPayloadLinesWith(payload, r.rewriteModel)
}

func (r *StreamRewriter) logFinishedOnce() {
	if r == nil || r.finishedLogged || r.rewrittenEvents == 0 {
		return
	}
	r.finishedLogged = true
	log.Debugf("response rewriter: stream finished, rewrote %d events to %s", r.rewrittenEvents, r.options.RewriteModel)
}

// RewriteChunk rewrites model names in a single SSE chunk.
//
//goland:noinspection GoUnnecessarilyExportedIdentifiers
func (r *StreamRewriter) RewriteChunk(chunk []byte) []byte {
	if r.options.RewriteModel == "" {
		return chunk
	}

	if len(r.pendingBuf) > 0 {
		if lastLine := r.pendingBuf[bytes.LastIndexByte(r.pendingBuf, '\n')+1:]; bytes.HasPrefix(
			lastLine,
			[]byte("event:"),
		) &&
			bytes.HasPrefix(chunk, []byte("data:")) {
			r.pendingBuf = append(r.pendingBuf, '\n')
		}
		chunk = append(r.pendingBuf, chunk...)
		r.pendingBuf = nil
	}

	if len(chunk) > maxPendingBufSize {
		return chunk
	}
	chunk = normalizeGluedSSEEvents(chunk)
	if len(chunk) > maxPendingBufSize {
		return chunk
	}

	trimmed := bytes.TrimSpace(chunk)
	if len(trimmed) > 0 && trimmed[0] == '{' && gjson.ValidBytes(trimmed) {
		return r.rewriteModel(trimmed)
	}

	lastDoubleNewline := bytes.LastIndex(chunk, []byte("\n\n"))

	var processChunk []byte
	if lastDoubleNewline >= 0 {
		afterComplete := chunk[lastDoubleNewline+2:]
		if len(afterComplete) > 0 && !bytes.Equal(afterComplete, []byte("\n")) {
			processChunk = chunk[:lastDoubleNewline+2]
			r.pendingBuf = bytes.Clone(afterComplete)
		} else {
			processChunk = chunk
		}
	} else if gjson.ValidBytes(extractLastDataPayload(chunk)) {
		processChunk = chunk
	} else if len(bytes.TrimSpace(chunk)) == 0 {
		return chunk
	} else if len(chunk) > 0 {
		r.pendingBuf = bytes.Clone(chunk)
		return nil
	}
	if processChunk == nil {
		return chunk
	}

	lines := bytes.Split(processChunk, []byte("\n"))
	result := make([][]byte, 0, len(lines))
	var pendingEvent []byte

	for _, line := range lines {
		if bytes.HasPrefix(line, []byte("event:")) {
			pendingEvent = line
			continue
		}

		dataPrefix, jsonData, found := extractSSEDataLine(line)
		if found && len(jsonData) > 0 && jsonData[0] == '{' {
			if !gjson.ValidBytes(jsonData) {
				if pendingEvent != nil {
					r.pendingBuf = append(pendingEvent, '\n')
					r.pendingBuf = append(r.pendingBuf, line...)
					pendingEvent = nil
				} else {
					r.pendingBuf = append(r.pendingBuf, line...)
				}
				continue
			}

			if pendingEvent != nil {
				result = append(result, pendingEvent)
				pendingEvent = nil
			}

			rewritten := r.rewriteModel(jsonData)
			result = append(result, append(dataPrefix, rewritten...))
			continue
		}

		if pendingEvent != nil {
			result = append(result, pendingEvent)
			pendingEvent = nil
		}
		result = append(result, line)
	}

	if pendingEvent != nil {
		result = append(result, pendingEvent)
	}

	joined := bytes.Join(result, []byte("\n"))
	if len(joined) == 0 && len(chunk) > 0 {
		return r.rewriteSSEPayloadLines(chunk)
	}
	if bytes.Contains(chunk, []byte("[DONE]")) {
		r.logFinishedOnce()
	}
	return joined
}

func extractLastDataPayload(chunk []byte) []byte {
	lines := bytes.Split(chunk, []byte("\n"))
	for _, line := range slices.Backward(lines) {
		if _, jsonData, found := extractSSEDataLine(line); found && len(jsonData) > 0 {
			return jsonData
		}
	}
	return nil
}

func extractSSEDataLine(line []byte) (prefix []byte, jsonData []byte, ok bool) {
	if jsonData, found := bytes.CutPrefix(line, []byte("data: ")); found {
		return []byte("data: "), jsonData, true
	}
	if jsonData, found := bytes.CutPrefix(line, []byte("data:")); found {
		return []byte("data:"), jsonData, true
	}
	return nil, nil, false
}

func normalizeGluedSSEEvents(chunk []byte) []byte {
	if !bytes.Contains(chunk, []byte("}event:")) && !bytes.Contains(chunk, []byte("}data:")) &&
		!bytes.Contains(chunk, []byte("}\r\nevent:")) {
		return chunk
	}
	var normalized []byte
	copied := 0
	for offset := 0; offset < len(chunk); {
		if _, payload, found := extractSSEDataLine(chunk[offset:]); found {
			decoder := json.NewDecoder(bytes.NewReader(payload))
			var data json.RawMessage
			if errDecode := decoder.Decode(&data); errDecode == nil && len(data) > 0 && data[0] == '{' {
				end := len(chunk) - len(payload) + int(decoder.InputOffset())
				separator := ""
				switch {
				case bytes.HasPrefix(chunk[end:], []byte("event:")):
					separator = "\n\n"
				case bytes.HasPrefix(chunk[end:], []byte("data:")):
					separator = "\n"
				case bytes.HasPrefix(chunk[end:], []byte("\r\nevent:")):
					end += 2
					separator = "\r\n"
				}
				if separator != "" {
					normalized = append(normalized, chunk[copied:end]...)
					normalized = append(normalized, separator...)
					copied = end
					offset = end
					continue
				}
			}
		}
		newline := bytes.IndexByte(chunk[offset:], '\n')
		if newline < 0 {
			break
		}
		offset += newline + 1
	}
	if normalized == nil {
		return chunk
	}
	return append(normalized, chunk[copied:]...)
}

// Finish flushes any buffered partial SSE data at the end of a stream.
//
//goland:noinspection GoUnnecessarilyExportedIdentifiers
func (r *StreamRewriter) Finish() []byte {
	if r == nil {
		return nil
	}
	if len(r.pendingBuf) == 0 {
		r.logFinishedOnce()
		return nil
	}
	pending := append(bytes.Clone(r.pendingBuf), '\n', '\n')
	r.pendingBuf = nil
	out := r.RewriteChunk(pending)
	if len(r.pendingBuf) > 0 {
		out = append(out, r.rewriteSSEPayloadLines(r.pendingBuf)...)
		r.pendingBuf = nil
	}
	r.logFinishedOnce()
	return out
}
