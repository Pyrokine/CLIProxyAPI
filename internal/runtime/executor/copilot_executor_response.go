package executor

import (
	"bufio"
	"bytes"
	"context"
	"net/http"
	"strings"
	"sync"

	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
)

func (e *CopilotExecutor) Execute(
	ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
) (_ cliproxyexecutor.Response, err error) {
	p, err := e.prepare(ctx, auth, req, opts, false, false)
	if err != nil {
		return cliproxyexecutor.Response{}, err
	}
	reporter := newUsageReporter(ctx, e, p.route.ModelID, auth)
	ctx = reporter.withContext(ctx)
	defer reporter.trackFailure(ctx, &err)
	resp, err := e.send(ctx, auth, opts, p, reporter, false)
	if err != nil {
		return cliproxyexecutor.Response{}, err
	}
	defer closeCopilotResponseBody(ctx, resp.Body)
	token, _ := auth.Metadata["access_token"].(string)
	body, err := e.readCopilotResponse(ctx, resp.Body, token)
	observed := ParsePluginExecutorResponseUsage(p.upstream.String(), body)
	if err != nil {
		reporter.publishFailureWithDetail(ctx, observed, err)
		return cliproxyexecutor.Response{}, err
	}
	fail := func(cause error) (cliproxyexecutor.Response, error) {
		cause = markResponseStarted(cause)
		recordAPIResponseError(ctx, e.cfg, cause)
		reporter.publishFailureWithDetail(ctx, observed, cause)
		return cliproxyexecutor.Response{}, cause
	}
	if !copilotJSONObject(body) {
		return fail(statusErr{code: http.StatusBadGateway, msg: "copilot: invalid upstream JSON response"})
	}
	root := gjson.ParseBytes(body)
	if failure := copilotGenerationError(root, resp.Header); failure != nil {
		return fail(failure)
	}
	if !copilotValidResponse(root, p.upstream) {
		return fail(statusErr{code: http.StatusBadGateway, msg: "copilot: upstream response did not complete"})
	}
	observeResponseTokenEvent(ctx, body)
	reporter.observeResponseModel(body)
	if p.grok != nil {
		converted, errRestore := p.grok.restore(body)
		if errRestore != nil {
			return fail(statusErr{code: http.StatusBadGateway, msg: errRestore.Error()})
		}
		body = converted[len(converted)-1]
	}
	visible := body
	if p.upstream != p.downstream {
		visible, err = copilotVisibleResponse(body, p.upstream)
		if err != nil {
			return fail(err)
		}
	}
	var state any
	out := p.responses.TranslateNonStream(
		ctx, p.upstream, p.downstream, req.Model, p.original, p.conversationBody(), visible, &state,
	)
	if errTranslate := translator.ResponseTranslationError(&state); errTranslate != nil {
		return fail(errTranslate)
	}
	if !copilotJSONObject(out) {
		return fail(statusErr{code: http.StatusBadGateway, msg: "copilot: unable to translate upstream response"})
	}
	if err = ctx.Err(); err != nil {
		return fail(err)
	}
	e.replay.save(p.replayKey, buildCopilotReplayTurn(p, body))
	reporter.publish(ctx, observed)
	reporter.ensurePublished(ctx)
	return cliproxyexecutor.Response{Payload: out, Headers: copilotResponseHeaders(resp.Header)}, nil
}

func (e *CopilotExecutor) ExecuteStream(
	ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
) (_ *cliproxyexecutor.StreamResult, err error) {
	p, err := e.prepare(ctx, auth, req, opts, true, false)
	if err != nil {
		return nil, err
	}
	reporter := newUsageReporter(ctx, e, p.route.ModelID, auth)
	ctx = reporter.withContext(ctx)
	reporter.markStream()
	defer reporter.trackFailure(ctx, &err)
	resp, err := e.send(ctx, auth, opts, p, reporter, true)
	if err != nil {
		return nil, err
	}
	out := make(chan cliproxyexecutor.StreamChunk)
	token, _ := auth.Metadata["access_token"].(string)
	go e.readCopilotStream(ctx, req.Model, p, resp, reporter, token, out)
	return &cliproxyexecutor.StreamResult{Headers: copilotResponseHeaders(resp.Header), Chunks: out}, nil
}

func (e *CopilotExecutor) readCopilotStream(
	ctx context.Context, model string, p copilotPrepared,
	resp *http.Response, reporter *usageReporter, token string, out chan<- cliproxyexecutor.StreamChunk,
) {
	defer close(out)
	defer closeCopilotResponseBody(ctx, resp.Body)
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 32<<10), 16<<20)
	scanner.Split(scanSSEFrame)
	usage := NewPluginExecutorStreamUsage(p.upstream.String())
	capture := newCopilotStreamReplay(p)
	var state any
	fail := func(cause error) {
		cause = markResponseStarted(cause)
		recordAPIResponseError(ctx, e.cfg, cause)
		detail, _ := usage.Detail()
		reporter.publishFailureWithDetail(ctx, detail, cause)
		_ = sendStreamChunk(ctx, out, cliproxyexecutor.StreamChunk{Err: cause})
	}
	translate := func(frame []byte) bool {
		chunks := p.responses.TranslateStream(
			ctx, p.upstream, p.downstream, model, p.original, p.conversationBody(), frame, &state,
		)
		if errTranslate := translator.ResponseTranslationError(&state); errTranslate != nil {
			fail(errTranslate)
			return false
		}
		if !sendStreamPayloads(ctx, out, chunks) {
			fail(ctx.Err())
			return false
		}
		return true
	}
	chatFinished, terminal := false, false
	for scanner.Scan() {
		frame := bytes.Clone(scanner.Bytes())
		if token != "" {
			frame = bytes.ReplaceAll(frame, []byte(token), []byte("[redacted]"))
		}
		appendAPIResponseChunk(ctx, e.cfg, frame)
		data, hasData, valid := sseDataPayload(frame)
		if !hasData {
			continue
		}
		if !valid || !isCompleteSSEFrame(frame) {
			fail(statusErr{code: http.StatusBadGateway, msg: "copilot: invalid upstream event frame"})
			return
		}
		done := bytes.Equal(data, []byte("[DONE]"))
		if done && (p.upstream != translator.FormatOpenAI || !chatFinished) {
			fail(statusErr{code: http.StatusBadGateway, msg: "copilot: unexpected upstream completion marker"})
			return
		}
		if !done {
			if !copilotJSONObject(data) {
				fail(statusErr{code: http.StatusBadGateway, msg: "copilot: invalid upstream event payload"})
				return
			}
			root := gjson.ParseBytes(data)
			usage.ObserveLine(data)
			reporter.observeResponseModel(data)
			observeResponseTokenEvent(ctx, data)
			if failure := copilotGenerationError(root, resp.Header); failure != nil {
				fail(failure)
				return
			}
			for line := range bytes.SplitSeq(frame, []byte{'\n'}) {
				kind, ok := strings.CutPrefix(strings.TrimSpace(string(line)), "event:")
				if ok && strings.TrimSpace(kind) == "error" {
					fail(statusErr{code: http.StatusBadGateway, msg: "copilot: upstream reported a stream error"})
					return
				}
			}
			switch p.upstream {
			case translator.FormatOpenAI:
				for _, choice := range root.Get("choices").Array() {
					chatFinished = chatFinished || choice.Get("finish_reason").String() != ""
				}
			case translator.FormatClaude:
				terminal = root.Get("type").String() == "message_stop"
			case translator.FormatOpenAIResponse:
				kind := root.Get("type").String()
				terminal = kind == "response.completed" || kind == "response.incomplete"
				if terminal && !root.Get("response").IsObject() {
					fail(statusErr{code: http.StatusBadGateway, msg: "copilot: missing terminal response"})
					return
				}
			}
		}
		terminal = terminal || done
		payloads := [][]byte{data}
		if !done && p.grok != nil {
			var errRestore error
			payloads, errRestore = p.grok.restore(data)
			if errRestore != nil {
				fail(statusErr{code: http.StatusBadGateway, msg: errRestore.Error()})
				return
			}
		}
		for _, payload := range payloads {
			if !done {
				capture.observe(p, payload, gjson.ParseBytes(payload))
			}
			input := frame
			if p.upstream != p.downstream {
				if !done {
					visible, err := copilotVisibleResponse(payload, p.upstream)
					if err != nil {
						fail(err)
						return
					}
					payload = visible
				}
				input = encodeSSEDataFrame(payload)
			} else if p.grok != nil {
				input = copilotGrokSSEFrame(payload)
			}
			if !translate(input) {
				return
			}
		}
		if terminal {
			break
		}
	}
	if !terminal {
		if err := scannerOrContextError(ctx, scanner); err != nil {
			fail(err)
			return
		}
		if p.upstream != translator.FormatOpenAI || !chatFinished {
			fail(statusErr{code: http.StatusBadGateway, msg: "copilot: upstream stream ended before a terminal event"})
			return
		}
		if !translate(encodeSSEDataFrame([]byte("[DONE]"))) {
			return
		}
	}
	detail, known := usage.Detail()
	complete := func(saveReplay bool) {
		if saveReplay {
			e.replay.save(p.replayKey, capture.turn(p))
		}
		completed := context.WithoutCancel(ctx)
		if known {
			reporter.publish(completed, detail)
		} else {
			reporter.ensurePublished(completed)
		}
	}
	if !cliproxyexecutor.StreamDeliveryAcknowledgement(ctx) {
		complete(ctx.Err() == nil)
		return
	}

	// The transport outcome and token counts describe the same upstream attempt.
	var once sync.Once
	acknowledge := func(errDelivery error) {
		once.Do(
			func() {
				if errDelivery == nil {
					errDelivery = context.Cause(ctx)
				}
				if errDelivery != nil {
					reporter.publishFailureWithDetail(ctx, detail, errDelivery)
					return
				}
				complete(true)
			},
		)
	}
	stopWatching := context.AfterFunc(ctx, func() { acknowledge(context.Cause(ctx)) })
	if !sendStreamChunk(
		ctx, out, cliproxyexecutor.StreamChunk{
			Terminal: true,
			Acknowledge: func(err error) {
				stopWatching()
				acknowledge(err)
			},
		},
	) {
		stopWatching()
		acknowledge(context.Cause(ctx))
	}
}

func copilotValidResponse(root gjson.Result, format translator.Format) bool {
	switch format {
	case translator.FormatOpenAI:
		return root.Get("choices").IsArray() && root.Get("choices.0.message").IsObject()
	case translator.FormatClaude:
		return root.Get("type").String() == "message" && root.Get("content").IsArray()
	case translator.FormatOpenAIResponse:
		status := root.Get("status").String()
		return root.Get("output").IsArray() && (status == "completed" || status == "incomplete")
	default:
		return false
	}
}

func copilotGenerationError(root gjson.Result, headers http.Header) error {
	failure := root.Get("error")
	if !failure.Exists() || failure.Type == gjson.Null {
		failure = root.Get("response.error")
	}
	kind := root.Get("type").String()
	if (!failure.Exists() || failure.Type == gjson.Null) && kind != "error" && kind != "response.error" &&
		kind != "response.failed" && root.Get("status").String() != "failed" {
		return nil
	}
	code, typ := failure.Get("code").String(), failure.Get("type").String()
	if code == "rate_limit_exceeded" || root.Get("code").String() == "rate_limit_exceeded" ||
		typ == "rate_limit_error" {
		return newUpstreamStatusErrMessage(http.StatusTooManyRequests, "copilot: upstream rate limit", headers)
	}
	return newUpstreamStatusErrMessage(http.StatusBadGateway, "copilot: upstream reported a generation error", headers)
}

func copilotResponseHeaders(headers http.Header) http.Header {
	out := headers.Clone()
	out.Del("Content-Length")
	out.Del("Content-Encoding")
	out.Del("Set-Cookie")
	out.Del("Authorization")
	return out
}
