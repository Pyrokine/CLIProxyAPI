package executor

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/logging"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/usage"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
)

type openAIChatRequest struct {
	responseFormat, to sdktranslator.Format
	body               []byte
	httpReq            *http.Request
	reporter           *usageReporter
}

func doOpenAIChatRequest(
	ctx context.Context, cfg *config.Config, auth *cliproxyauth.Auth, httpReq *http.Request,
) (*http.Response, error) {
	httpResp, err := newProxyAwareHTTPClient(ctx, cfg, auth, 0).Do(httpReq)
	if err != nil {
		recordAPIResponseError(ctx, cfg, err, httpResp)
	}
	return httpResp, err
}

func (prepared *openAIChatRequest) readResponse(
	ctx context.Context,
	cfg *config.Config,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
	httpResp *http.Response,
) (cliproxyexecutor.Response, error) {
	data, err := io.ReadAll(io.LimitReader(httpResp.Body, 50<<20))
	if err != nil {
		err = markResponseStarted(err)
		recordAPIResponseError(ctx, cfg, err)
		return cliproxyexecutor.Response{}, err
	}
	appendAPIResponseChunk(ctx, cfg, data)
	observeResponseTokenEvent(ctx, data)
	prepared.reporter.observeResponseModel(data)

	var param any
	// Note: TranslateNonStream uses req.Model (original with suffix) to preserve
	// the original model name in the response for client compatibility.
	out := sdktranslator.TranslateNonStream(
		ctx, prepared.to, prepared.responseFormat, req.Model, opts.OriginalRequest, prepared.body, data, &param,
	)
	if errTranslate := sdktranslator.ResponseTranslationError(&param); errTranslate != nil || len(out) == 0 {
		if errTranslate == nil {
			errTranslate = markResponseStarted(
				statusErr{
					code: http.StatusBadGateway, msg: "upstream response translation returned an empty payload",
				},
			)
		}
		recordAPIResponseError(ctx, cfg, errTranslate)
		prepared.reporter.publishFailureWithDetail(ctx, parseOpenAIUsage(data), errTranslate)
		return cliproxyexecutor.Response{}, errTranslate
	}
	prepared.reporter.publish(ctx, parseOpenAIUsage(data))
	return cliproxyexecutor.Response{Payload: out, Headers: httpResp.Header.Clone()}, nil
}

func (prepared *openAIChatRequest) translateStreamLine(
	ctx context.Context,
	cfg *config.Config,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
	streamUsage *streamUsageBuffer,
	line []byte,
	param *any,
) ([][]byte, error) {
	appendAPIResponseChunk(ctx, cfg, line)
	observeResponseTokenEvent(ctx, line)
	prepared.reporter.observeResponseModel(line)
	streamUsage.observeOpenAIStream(line)
	chunks := sdktranslator.TranslateStream(
		ctx, prepared.to, prepared.responseFormat, req.Model, opts.OriginalRequest, prepared.body,
		bytes.Clone(line), param,
	)
	return chunks, sdktranslator.ResponseTranslationError(param)
}

// A response body failure is not an admission rejection, even if it contains a retry hint.
type openAICompatResponseError struct {
	responseStartedError
	outcome cliproxyexecutor.ExecutionOutcome
}

func (e openAICompatResponseError) ExecutionDisposition() cliproxyexecutor.ExecutionDisposition {
	return (cliproxyexecutor.ExecutionDisposition{
		Outcome: e.outcome,
	}).Normalize(cliproxyexecutor.DispatchPhaseResponseStarted)
}

func openAICompatResponseFailure(err error, outcome cliproxyexecutor.ExecutionOutcome) error {
	return openAICompatResponseError{cause: err, outcome: outcome}
}

func (e *OpenAICompatExecutor) readResponseBody(ctx context.Context, resp *http.Response) ([]byte, error) {
	const limit = 50 << 20
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if len(body) > limit {
		body = body[:limit]
		if err == nil {
			err = statusErr{code: http.StatusBadGateway, msg: "upstream response exceeds the size limit"}
		}
	}
	if len(body) > 0 {
		appendAPIResponseChunk(ctx, e.cfg, body)
	}
	if err != nil {
		err = openAICompatResponseFailure(err, cliproxyexecutor.ExecutionOutcomeUnknown)
		recordAPIResponseError(ctx, e.cfg, err)
	}
	return body, err
}

func (e *OpenAICompatExecutor) readHTTPError(ctx context.Context, resp *http.Response) error {
	body, errRead := e.readResponseBody(ctx, resp)
	logWithRequestID(ctx).Debugf(
		"request error, error status: %d, error message: %s", resp.StatusCode,
		summarizeErrorBody(resp.Header.Get("Content-Type"), body),
	)
	upstream := openAICompatStatusError(resp.StatusCode, body, resp.Header)
	if errRead != nil {
		return openAICompatResponseError{
			cause: errors.Join(upstream, errRead), body: &upstream.msg,
		}
	}
	return upstream
}

func closeOpenAICompatBody(body io.Closer) {
	if err := body.Close(); err != nil {
		log.Errorf("openai compat executor: close response body error: %v", err)
	}
}

func openAICompatJSONError(body []byte, headers http.Header) error {
	root := gjson.ParseBytes(body)
	if !json.Valid(body) || !root.IsObject() {
		return openAICompatResponseFailure(
			statusErr{code: http.StatusBadGateway, msg: "invalid upstream JSON response"},
			cliproxyexecutor.ExecutionOutcomeUnknown,
		)
	}
	if openAICompatErrorEvent(root.Get("type").String()) || openAICompatHasResponseError(root) {
		return openAICompatResponseFailure(
			openAICompatStatusError(openAICompatEnvelopeStatus(root), body, headers),
			cliproxyexecutor.ExecutionOutcomeFailed,
		)
	}
	return nil
}

func openAICompatErrorEvent(name string) bool {
	switch name {
	case "error", "response.error", "response.failed", "image_generation.failed", "image_edit.failed":
		return true
	default:
		return false
	}
}

func openAICompatHasResponseError(root gjson.Result) bool {
	for _, path := range []string{"error", "response.error"} {
		if node := root.Get(path); node.Exists() && node.Type != gjson.Null {
			return true
		}
	}
	if root.Get("status").String() == "failed" || root.Get("response.status").String() == "failed" {
		return true
	}
	code := root.Get("code").String()
	return code != "" && code != "0" && root.Get("message").Type == gjson.String &&
		!root.Get("choices").Exists() && !root.Get("data").Exists() && !root.Get("output").Exists()
}

func openAICompatEnvelopeStatus(root gjson.Result) int {
	for _, path := range []string{
		"status", "status_code", "error.status", "error.status_code", "response.error.status",
		"response.error.status_code",
	} {
		if status, err := strconv.Atoi(root.Get(path).String()); err == nil && status >= 400 && status <= 599 {
			return status
		}
	}
	return http.StatusBadGateway
}

func openAICompatSSEErrorEvent(frame []byte) bool {
	for line := range bytes.SplitSeq(frame, []byte("\n")) {
		if event, ok := bytes.CutPrefix(bytes.TrimSpace(line), []byte("event:")); ok &&
			openAICompatErrorEvent(string(bytes.TrimSpace(event))) {
			return true
		}
	}
	return false
}

func openAICompatTerminal(payload []byte, format sdktranslator.Format) bool {
	for line := range bytes.SplitSeq(payload, []byte("\n")) {
		kind := gjson.GetBytes(jsonPayload(line), "type").String()
		if (format == sdktranslator.FormatClaude && kind == "message_stop") ||
			(format == sdktranslator.FormatOpenAIResponse &&
				(kind == "response.completed" || kind == "response.incomplete")) {
			return true
		}
	}
	return false
}

func observeOpenAIChatChoices(choices map[int64]bool, list gjson.Result) {
	for index, choice := range list.Array() {
		key := int64(index)
		if value := choice.Get("index"); value.Type == gjson.Number {
			key = value.Int()
		}
		finish := choice.Get("finish_reason")
		choices[key] = choices[key] || finish.Type == gjson.String && finish.String() != ""
	}
}

func forwardOpenAIChatStream(
	ctx context.Context,
	cfg *config.Config,
	response *http.Response,
	out chan<- cliproxyexecutor.StreamChunk,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
	translated []byte,
	reporter *usageReporter,
	requireFinish bool,
) {
	defer close(out)
	defer closeOpenAICompatBody(response.Body)
	responseFormat := cliproxyexecutor.ResponseFormatOrSource(opts)
	claude := responseFormat == sdktranslator.FormatClaude
	responses := responseFormat == sdktranslator.FormatOpenAIResponse
	var streamUsage streamUsageBuffer
	var param any
	inputTokensHandled := opts.SourceFormat != sdktranslator.FormatClaude || !claude
	terminalDelivered, claudeFinished := false, false
	responseChoices := make(map[int64]bool)
	var deliveredChatChoices map[int64]bool
	if requireFinish && responseFormat == sdktranslator.FormatOpenAI {
		deliveredChatChoices = make(map[int64]bool)
	}
	var earlyClaudeUsage []byte

	defer func() {
		if terminalDelivered {
			ctx = context.WithoutCancel(ctx)
		} else if err := ctx.Err(); err != nil {
			reporter.publishFailureWithDetail(ctx, streamUsage.detail, err)
			return
		}
		if !streamUsage.publish(ctx, reporter) {
			reporter.ensurePublished(ctx)
		}
	}()
	reportError := func(cause error, outcome cliproxyexecutor.ExecutionOutcome) {
		streamErr := openAICompatResponseFailure(cause, outcome)
		recordAPIResponseError(ctx, cfg, streamErr)
		reporter.publishFailureWithDetail(ctx, streamUsage.detail, streamErr)
		_ = sendStreamChunk(ctx, out, cliproxyexecutor.StreamChunk{Err: streamErr})
	}
	reportReadError := func(err error) {
		if len(deliveredChatChoices) > 0 && len(responseChoices) > 0 && isStreamCancellation(ctx, err) {
			terminalDelivered = true
			for key := range responseChoices {
				terminalDelivered = terminalDelivered && deliveredChatChoices[key]
			}
			if terminalDelivered {
				return
			}
		}
		reportError(err, cliproxyexecutor.ExecutionOutcomeUnknown)
	}
	truncated := func(message string) {
		reportError(statusErr{code: http.StatusBadGateway, msg: message}, cliproxyexecutor.ExecutionOutcomeUnknown)
	}
	scanner := bufio.NewScanner(response.Body)
	scanner.Split(scanSSEFrame)
	scanner.Buffer(nil, maxStreamUsageLineBytes)
	send := func(data []byte) bool {
		if isOpenAICompatTokenEvent(data) {
			logging.MarkFirstResponseToken(ctx)
		}
		chunks := sdktranslator.TranslateStream(
			ctx, sdktranslator.FormatOpenAI, responseFormat, req.Model, opts.OriginalRequest, translated,
			encodeSSEDataFrame(data), &param,
		)
		if err := sdktranslator.ResponseTranslationError(&param); err != nil {
			reportError(err, cliproxyexecutor.ExecutionOutcomeFailed)
			return false
		}
		for _, chunk := range estimateClaudeStreamInputTokens(ctx, chunks, opts.OriginalRequest, &inputTokensHandled) {
			if !sendStreamChunk(ctx, out, cliproxyexecutor.StreamChunk{Payload: chunk}) {
				if err := scannerOrContextError(ctx, scanner); err != nil && !terminalDelivered {
					reportReadError(err)
				}
				return false
			}
			if (claude || responses) && openAICompatTerminal(chunk, responseFormat) {
				terminalDelivered = true
			}
			if deliveredChatChoices != nil {
				for line := range bytes.SplitSeq(chunk, []byte("\n")) {
					observeOpenAIChatChoices(deliveredChatChoices, gjson.GetBytes(jsonPayload(line), "choices"))
				}
			}
		}
		return true
	}

	done := []byte("[DONE]")
	errorEvent := false
	for scanner.Scan() {
		frame := scanner.Bytes()
		appendAPIResponseChunk(ctx, cfg, frame)
		data, hasData, valid := sseDataPayload(frame)
		errorEvent = errorEvent || openAICompatSSEErrorEvent(frame)
		if !hasData || len(data) == 0 {
			for line := range bytes.SplitSeq(frame, []byte("\n")) {
				trimmed := bytes.TrimSpace(line)
				if bytes.HasPrefix(trimmed, []byte("{")) || bytes.HasPrefix(trimmed, []byte("[")) {
					root := gjson.ParseBytes(trimmed)
					if json.Valid(trimmed) && (errorEvent || openAICompatHasResponseError(root)) {
						observeOpenAICompatUsage(&streamUsage, reporter, trimmed)
						reportError(
							openAICompatStatusError(openAICompatEnvelopeStatus(root), trimmed, response.Header),
							cliproxyexecutor.ExecutionOutcomeFailed,
						)
					} else if err := scanner.Err(); err != nil {
						reportError(err, cliproxyexecutor.ExecutionOutcomeUnknown)
					} else {
						truncated(string(trimmed))
					}
					return
				}
			}
			continue
		}
		if !valid || ((claude || responses) && !isCompleteSSEFrame(frame)) {
			if err := scanner.Err(); err != nil {
				reportError(err, cliproxyexecutor.ExecutionOutcomeUnknown)
				return
			}
			message := "invalid upstream SSE JSON payload"
			var incomplete json.RawMessage
			switch {
			case !valid && bytes.HasSuffix(data, done):
				message = "incomplete data before [DONE]"
			case valid, errors.Is(json.NewDecoder(bytes.NewReader(data)).Decode(&incomplete), io.ErrUnexpectedEOF):
				message = "incomplete SSE data frame"
			}
			truncated(message)
			return
		}
		isDone := bytes.Equal(data, done)
		if errorEvent && isDone {
			truncated("upstream error event ended before [DONE]")
			return
		}
		observeResponseTokenEvent(ctx, data)
		observeOpenAICompatUsage(&streamUsage, reporter, data)
		root := gjson.ParseBytes(data)
		if errorEvent || openAICompatErrorEvent(root.Get("type").String()) || openAICompatHasResponseError(root) {
			reportError(
				openAICompatStatusError(openAICompatEnvelopeStatus(root), data, response.Header),
				cliproxyexecutor.ExecutionOutcomeFailed,
			)
			return
		}
		if responses || requireFinish {
			observeOpenAIChatChoices(responseChoices, root.Get("choices"))
		}
		if claude {
			finish := root.Get("choices.0.finish_reason")
			claudeFinished = claudeFinished || finish.Type == gjson.String && finish.String() != ""
			if usageNode := root.Get("usage"); usageNode.IsObject() {
				if !claudeFinished && !root.Get("choices.0").Exists() {
					// The Claude translator stops on a usage-only frame. Wait for a source terminal marker.
					earlyClaudeUsage = append(append([]byte(`{"choices":[],"usage":`), usageNode.Raw...), '}')
					continue
				}
				earlyClaudeUsage = nil
			}
			if isDone && len(earlyClaudeUsage) > 0 && !send(earlyClaudeUsage) {
				return
			}
		}
		if !send(data) {
			return
		}
		if terminalDelivered || (isDone && !claude && !responses) {
			terminalDelivered = true
			return
		}
		if isDone {
			break
		}
	}
	if err := scannerOrContextError(ctx, scanner); err != nil {
		reportReadError(err)
		return
	}
	if errorEvent {
		truncated("upstream SSE error event has no data")
		return
	}
	if !claude && !responses && !requireFinish {
		return
	}
	canFinish := claudeFinished
	if responses {
		state, ok := param.(interface{ CanFinalizeResponseStream() bool })
		canFinish = ok && state.CanFinalizeResponseStream()
	} else if requireFinish && !claude {
		canFinish = len(responseChoices) > 0
	}
	for _, finished := range responseChoices {
		canFinish = canFinish && finished
	}
	if canFinish {
		if len(earlyClaudeUsage) > 0 && !send(earlyClaudeUsage) {
			return
		}
		if !terminalDelivered && !send(done) {
			return
		}
		if !claude && !responses {
			terminalDelivered = true
		}
	}
	if !terminalDelivered {
		truncated("upstream stream closed before a completed response")
	}
}

func observeOpenAICompatUsage(buffer *streamUsageBuffer, reporter *usageReporter, payload []byte) {
	if !json.Valid(payload) {
		return
	}
	reporter.observeResponseModel(payload)
	root := gjson.ParseBytes(payload)
	node := firstValidUsageObject(root, openAIStyleUsageTokenFieldsExist, "usage", "response.usage")
	var detail usage.Detail
	writes := buffer.cacheWriteUsage
	if node.Exists() {
		detail = parseOpenAIStyleUsageNode(node)
		writes.observeOpenAI(node)
	}
	detail.ResponseServiceTier = extractResponseServiceTierFromValidJSON(payload)
	buffer.observe(detail, node.Exists(), detail.ResponseServiceTier != "", writes)
}

// The image stream keeps its original chunks; only the accounting observer assembles SSE frames.
type openAICompatImageObserver struct {
	frame    []byte
	lineData bool
	overflow bool
}

func (o *openAICompatImageObserver) feed(chunk []byte, observe func([]byte)) {
	for len(chunk) > 0 {
		line, after, newline := bytes.Cut(chunk, []byte("\n"))
		o.lineData = o.lineData || len(bytes.TrimRight(line, "\r")) > 0
		if !o.overflow {
			if len(o.frame)+len(line)+1 > maxStreamUsageLineBytes {
				o.frame = nil
				o.overflow = true
				log.Warnf(
					"openai compat image usage SSE frame exceeded %d bytes and was ignored", maxStreamUsageLineBytes,
				)
			} else {
				o.frame = append(o.frame, line...)
				if newline {
					o.frame = append(o.frame, '\n')
				}
			}
		}
		if newline {
			if !o.lineData {
				if len(o.frame) > 0 {
					observe(o.frame)
				}
				o.frame = o.frame[:0]
				o.overflow = false
			}
			o.lineData = false
		}
		chunk = after
	}
}

func (e *OpenAICompatExecutor) forwardImageStream(
	ctx context.Context, response *http.Response, out chan<- cliproxyexecutor.StreamChunk, reporter *usageReporter,
) {
	defer close(out)
	defer closeOpenAICompatBody(response.Body)
	var observed streamUsageBuffer
	var observer openAICompatImageObserver
	var responseErr error
	observe := func(frame []byte) {
		if data, hasData, valid := sseDataPayload(frame); hasData && valid {
			observeOpenAICompatUsage(&observed, reporter, data)
			root := gjson.ParseBytes(data)
			if openAICompatSSEErrorEvent(frame) || openAICompatErrorEvent(root.Get("type").String()) ||
				openAICompatHasResponseError(root) {
				responseErr = openAICompatResponseFailure(
					openAICompatStatusError(openAICompatEnvelopeStatus(root), data, response.Header),
					cliproxyexecutor.ExecutionOutcomeFailed,
				)
			}
		}
	}
	buffer := make([]byte, 32*1024)
	for {
		n, err := response.Body.Read(buffer)
		if n > 0 {
			chunk := bytes.Clone(buffer[:n])
			appendAPIResponseLogChunk(ctx, e.cfg, chunk)
			delivered := sendStreamChunk(ctx, out, cliproxyexecutor.StreamChunk{Payload: chunk})
			observer.feed(chunk, observe)
			if !delivered && err == nil {
				err = ctx.Err()
			}
		}
		if err == nil && responseErr == nil {
			continue
		}
		if err != nil && responseErr == nil {
			observe(observer.frame)
		}
		if err != nil && err != io.EOF {
			responseErr = openAICompatResponseFailure(err, cliproxyexecutor.ExecutionOutcomeUnknown)
			recordAPIResponseError(ctx, e.cfg, responseErr)
			reporter.publishFailureWithDetail(ctx, observed.detail, responseErr)
			_ = sendStreamChunk(ctx, out, cliproxyexecutor.StreamChunk{Err: responseErr})
		} else if responseErr != nil {
			recordAPIResponseError(ctx, e.cfg, responseErr)
			reporter.publishFailureWithDetail(ctx, observed.detail, responseErr)
		} else if !observed.publish(ctx, reporter) {
			reporter.ensurePublished(ctx)
		}
		return
	}
}
