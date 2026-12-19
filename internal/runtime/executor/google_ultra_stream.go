package executor

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/constant"
	exec "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func googleUltraProtocolError(message string) error {
	return markResponseStarted(statusErr{code: http.StatusBadGateway, msg: "google-ultra: " + message})
}

func (c *googleUltraCall) eventError(ctx context.Context, payload []byte, final bool) error {
	root := gjson.ParseBytes(payload)
	if !gjson.ValidBytes(payload) || !root.IsObject() {
		return googleUltraProtocolError("invalid interaction")
	}
	kind, state := root.Get("event_type").Str, root.Get("status").Str
	if state == "" {
		state = root.Get("interaction.status").Str
	}
	problem := root.Get("error")
	if !problem.Exists() || problem.Type == gjson.Null {
		problem = root.Get("interaction.error")
	}
	if problem.Exists() && problem.Type != gjson.Null || kind == "error" || kind == "interaction.failed" ||
		state == "failed" || state == "cancelled" {
		code := problem.Get("status").Str
		if code == "" {
			code = problem.Get("code").String()
		}
		status := http.StatusBadGateway
		switch strings.ToUpper(code) {
		case "UNAVAILABLE", "503":
			status = http.StatusServiceUnavailable
		case "DEADLINE_EXCEEDED", "504":
			status = http.StatusGatewayTimeout
		case "RESOURCE_EXHAUSTED", "429":
			status = http.StatusTooManyRequests
		case "PERMISSION_DENIED", "403":
			status = http.StatusForbidden
		case "UNAUTHENTICATED", "401":
			status = http.StatusUnauthorized
		case "INVALID_ARGUMENT", "400":
			status = http.StatusBadRequest
		}
		return c.upstreamError(ctx, status, payload)
	}
	if final && state != "completed" && state != "requires_action" && state != "incomplete" {
		return googleUltraProtocolError("missing or invalid final interaction status")
	}
	return nil
}

func (c *googleUltraCall) readEvents(ctx context.Context, consume func([]byte, bool) error) error {
	scanner := bufio.NewScanner(c.response.Body)
	scanner.Split(scanSSEFrame)
	scanner.Buffer(nil, streamScannerBuffer)
	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return err
		}
		frame := scanner.Bytes()
		appendAPIResponseChunk(ctx, c.executor.cfg, frame)
		payload := geminiInteractionsSSEPayload(frame)
		if len(payload) == 0 {
			continue
		}
		if bytes.Equal(bytes.TrimSpace(payload), []byte("[DONE]")) {
			break
		}
		if !gjson.ValidBytes(payload) {
			return googleUltraProtocolError("invalid event")
		}
		kind := gjson.GetBytes(payload, "event_type").Str
		if kind == "" {
			kind = gjson.GetBytes(payload, "type").Str
		}
		if kind == "interaction.complete" {
			kind = "interaction.completed"
		}
		if kind != "" && kind != gjson.GetBytes(payload, "event_type").Str {
			var err error
			payload, err = sjson.SetBytes(payload, "event_type", kind)
			if err != nil {
				return googleUltraProtocolError("invalid event")
			}
		}
		terminal := kind == "interaction.completed" || kind == "interaction.requires_action"
		if err := c.eventError(ctx, payload, terminal); err != nil {
			return err
		}
		if err := consume(payload, terminal); err != nil {
			return err
		}
		if terminal {
			return ctx.Err()
		}
	}
	if err := scannerOrContextError(ctx, scanner); err != nil {
		return err
	}
	return codexIncompleteStreamError{code: http.StatusBadGateway, msg: "google-ultra: stream ended before completion"}
}

func (c *googleUltraCall) readInteraction(ctx context.Context) ([]byte, error) {
	if strings.Contains(strings.ToLower(c.response.Header.Get("Content-Type")), "text/event-stream") {
		var assembled googleUltraSteps
		err := c.readEvents(ctx, assembled.add)
		if err != nil {
			return nil, err
		}
		return assembled.finish()
	}
	payload, err := io.ReadAll(io.LimitReader(c.response.Body, streamScannerBuffer+1))
	appendAPIResponseChunk(ctx, c.executor.cfg, payload)
	if err != nil {
		return nil, markResponseStarted(err)
	}
	if len(payload) > streamScannerBuffer {
		return nil, googleUltraProtocolError("oversized interaction response")
	}
	if err := c.eventError(ctx, payload, true); err != nil {
		return nil, err
	}
	if interaction := gjson.GetBytes(payload, "interaction"); interaction.IsObject() {
		return []byte(interaction.Raw), nil
	}
	return payload, nil
}

func (c *googleUltraCall) stream(ctx context.Context, out chan<- exec.StreamChunk) {
	defer close(out)
	defer closeHTTPResponseBody(c.response, "google-ultra: close stream response body")
	meter := NewPluginExecutorStreamUsage(constant.Interactions)
	format := exec.ResponseFormatOrSource(c.opts)
	estimated := c.opts.SourceFormat != translator.FormatClaude || format != translator.FormatClaude
	var param any
	var assembled googleUltraSteps
	err := c.readEvents(
		ctx, func(payload []byte, terminal bool) error {
			observeResponseTokenEvent(ctx, payload)
			c.reporter.observeResponseModel(payload)
			meter.ObserveLine(payload)
			if c.replay != nil && (assembled.size+len(payload) > 256<<10 || assembled.add(payload, terminal) != nil) {
				c.replay = nil
			}
			var lines [][]byte
			if format == translator.FormatInteractions {
				lines = [][]byte{encodeSSEDataFrame(payload)}
			} else {
				lines = translator.TranslateStream(
					ctx, translator.FormatInteractions, format, c.req.Model,
					c.opts.OriginalRequest, c.body, payload, &param,
				)
				if err := translator.ResponseTranslationError(&param); err != nil {
					return err
				}
				lines = estimateClaudeStreamInputTokens(ctx, lines, c.opts.OriginalRequest, &estimated)
			}
			if terminal && len(lines) == 0 {
				return googleUltraProtocolError("missing translated completion")
			}
			if !sendStreamPayloads(ctx, out, lines) {
				return ctx.Err()
			}
			return nil
		},
	)
	detail, _ := meter.Detail()
	if err != nil {
		recordAPIResponseError(ctx, c.executor.cfg, err)
		c.reporter.publishFailureWithDetail(ctx, detail, err)
		if ctx.Err() == nil {
			sendStreamChunk(ctx, out, exec.StreamChunk{Err: err})
		}
		return
	}
	if c.replay != nil {
		if interaction, err := assembled.finish(); err == nil && ctx.Err() == nil {
			c.replay.remember(gjson.ParseBytes(interaction))
		}
	}
	c.reporter.publish(ctx, detail)
}

// Some endpoints answer a non-streaming request with SSE and omit steps from the final snapshot.
type googleUltraSteps struct {
	steps        map[int]*googleUltraStep
	active, size int
	final        gjson.Result
}

type googleUltraStep struct {
	fields              map[string]json.RawMessage
	text, summary, args strings.Builder
	stopped             bool
}

func (s *googleUltraSteps) add(payload []byte, terminal bool) error {
	s.size += len(payload)
	if s.size > streamScannerBuffer {
		return googleUltraProtocolError("oversized interaction stream")
	}
	root := gjson.ParseBytes(payload)
	if terminal {
		s.final = root.Get("interaction")
		if !s.final.IsObject() {
			return googleUltraProtocolError("missing final interaction")
		}
		return nil
	}
	kind := root.Get("event_type").Str
	if kind != "step.start" && kind != "step.stop" && kind != "step.delta" {
		return nil
	}
	if s.steps == nil {
		s.steps = make(map[int]*googleUltraStep)
	}
	index := root.Get("index")
	if !index.Exists() {
		index = root.Get("step.index")
	}
	if index.Exists() {
		if index.Type != gjson.Number || index.Float() < 0 || index.Float() > 4095 ||
			float64(index.Int()) != index.Float() {
			return googleUltraProtocolError("invalid step index")
		}
		s.active = int(index.Int())
	} else if prev := s.steps[s.active]; prev != nil && (prev.stopped || kind == "step.start") {
		if s.active >= 4095 {
			return googleUltraProtocolError("too many interaction steps")
		}
		s.active++
	}
	step := s.steps[s.active]
	if step == nil {
		if len(s.steps) >= 4096 {
			return googleUltraProtocolError("too many interaction steps")
		}
		step = &googleUltraStep{fields: make(map[string]json.RawMessage)}
		s.steps[s.active] = step
	}
	if snapshot := root.Get("step"); snapshot.IsObject() {
		for key, value := range snapshot.Map() {
			if value.Type != gjson.Null && key != "index" {
				step.fields[key] = json.RawMessage(value.Raw)
			}
		}
	}
	step.stopped = kind == "step.stop"
	if kind != "step.delta" {
		return nil
	}
	delta := root.Get("delta")
	switch delta.Get("type").Str {
	case "text":
		step.text.WriteString(delta.Get("text").Str)
	case "thought", "thought_summary", "raw_thought":
		text := delta.Get("text").Str
		if text == "" {
			text = delta.Get("content.text").Str
		}
		step.summary.WriteString(text)
	case "thought_signature":
		if sig := delta.Get("signature"); sig.Type == gjson.String {
			step.fields["signature"] = json.RawMessage(sig.Raw)
		}
	case "arguments_delta":
		step.args.WriteString(delta.Get("arguments").Str)
	}
	return nil
}

func (s *googleUltraSteps) finish() ([]byte, error) {
	if !s.final.IsObject() {
		return nil, googleUltraProtocolError("missing final interaction")
	}
	if len(s.steps) == 0 || s.final.Get("steps.#").Int() > 0 {
		return []byte(s.final.Raw), nil
	}
	items := make([]map[string]json.RawMessage, 0, len(s.steps))
	for i := 0; i < 4096 && len(items) < len(s.steps); i++ {
		step := s.steps[i]
		if step == nil {
			continue
		}
		fields := step.fields
		if step.args.Len() > 0 {
			args := step.args.String()
			if !gjson.Valid(args) || !gjson.Parse(args).IsObject() {
				return nil, googleUltraProtocolError("invalid tool arguments")
			}
			fields["arguments"] = json.RawMessage(args)
		}
		if fields["type"] == nil {
			switch {
			case fields["arguments"] != nil:
				fields["type"] = json.RawMessage(`"function_call"`)
			case fields["signature"] != nil || step.summary.Len() > 0:
				fields["type"] = json.RawMessage(`"thought"`)
			default:
				fields["type"] = json.RawMessage(`"model_output"`)
			}
		}
		for key, text := range map[string]string{"content": step.text.String(), "summary": step.summary.String()} {
			if text == "" || gjson.ParseBytes(fields[key]).Get("0.text").Str != "" {
				continue
			}
			part, err := json.Marshal([]map[string]string{{"type": "text", "text": text}})
			if err != nil {
				return nil, err
			}
			fields[key] = part
		}
		items = append(items, fields)
	}
	return sjson.SetBytes([]byte(s.final.Raw), "steps", items)
}
