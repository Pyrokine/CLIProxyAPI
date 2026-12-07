// Package executor provides runtime execution capabilities for various AI service providers.
// This file implements the AI Studio executor that routes requests through a websocket-backed
// transport for the AI Studio provider.
package executor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"strings"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor/helps"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/signature"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/thinking"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/wsrelay"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// AIStudioExecutor routes AI Studio requests through a websocket-backed transport.
type AIStudioExecutor struct {
	provider string
	relay    *wsrelay.Manager
	cfg      *config.Config
}

// NewAIStudioExecutor creates a new AI Studio executor instance.
//
// Parameters:
//   - cfg: The application configuration
//   - provider: The provider name
//   - relay: The WebSocket relay manager
//
// Returns:
//   - *AIStudioExecutor: A new AI Studio executor instance
func NewAIStudioExecutor(cfg *config.Config, provider string, relay *wsrelay.Manager) *AIStudioExecutor {
	return &AIStudioExecutor{provider: strings.ToLower(provider), relay: relay, cfg: cfg}
}

// Identifier returns the executor identifier.
func (e *AIStudioExecutor) Identifier() string { return "aistudio" }

// PrepareRequest prepares the HTTP request for execution.
func (e *AIStudioExecutor) PrepareRequest(req *http.Request, auth *cliproxyauth.Auth) error {
	applyGeminiHeaders(req, auth)
	return nil
}

// HttpRequest forwards an arbitrary HTTP request through the WebSocket relay.
func (e *AIStudioExecutor) HttpRequest(ctx context.Context, auth *cliproxyauth.Auth, req *http.Request) (
	*http.Response,
	error,
) {
	if req == nil {
		return nil, fmt.Errorf("aistudio executor: request is nil")
	}
	if ctx == nil {
		ctx = req.Context()
	}
	if e.relay == nil {
		return nil, fmt.Errorf("aistudio executor: ws relay is nil")
	}
	if auth == nil || auth.ID == "" {
		return nil, fmt.Errorf("aistudio executor: missing auth")
	}
	httpReq := req.WithContext(ctx)
	if httpReq.URL == nil || strings.TrimSpace(httpReq.URL.String()) == "" {
		return nil, fmt.Errorf("aistudio executor: request URL is empty")
	}
	applyGeminiHeaders(httpReq, auth, req.Header.Clone())

	var body []byte
	if httpReq.Body != nil {
		b, errRead := io.ReadAll(io.LimitReader(httpReq.Body, (50<<20)+1))
		if errRead != nil {
			return nil, errRead
		}
		if len(b) > 50<<20 {
			return nil, statusErr{
				code: http.StatusRequestEntityTooLarge, msg: "aistudio executor: request body exceeds 50 MiB",
			}
		}
		body = b
		httpReq.Body = io.NopCloser(bytes.NewReader(b))
	}

	wsReq := &wsrelay.HTTPRequest{
		Method:  httpReq.Method,
		URL:     httpReq.URL.String(),
		Headers: httpReq.Header.Clone(),
		Body:    body,
	}
	wsResp, errRelay := e.relay.NonStream(ctx, auth.ID, wsReq)
	if errRelay != nil {
		return nil, errRelay
	}
	if wsResp == nil {
		return nil, fmt.Errorf("aistudio executor: ws response is nil")
	}

	statusText := http.StatusText(wsResp.Status)
	if statusText == "" {
		statusText = "Unknown"
	}
	responseRequest := (&http.Request{}).WithContext(context.WithValue(ctx, bridgeResponseURLContextKey{}, true))
	if endpoint := util.SanitizeUpstreamURL(wsResp.FinalURL); endpoint != "" {
		responseRequest.URL, _ = url.Parse(endpoint)
	}
	resp := &http.Response{
		StatusCode:    wsResp.Status,
		Status:        fmt.Sprintf("%d %s", wsResp.Status, statusText),
		Header:        wsResp.Headers.Clone(),
		Body:          io.NopCloser(bytes.NewReader(wsResp.Body)),
		ContentLength: int64(len(wsResp.Body)),
		Request:       responseRequest,
	}
	return resp, nil
}

func recordAIStudioResponseMetadata(
	ctx context.Context,
	cfg *config.Config,
	status int,
	headers http.Header,
	finalURL string,
) {
	recordAPIResponseMetadata(ctx, cfg, status, headers)
	usageReporterFromContext(ctx).observeResponseURL(finalURL, "bridge_final_url", "not_provided")
}

type aistudioPrepared struct {
	baseModel     string
	reporter      *usageReporter
	translatedReq []byte
	body          translatedPayload
	endpoint      string
	wsReq         *wsrelay.HTTPRequest
	authID        string
}

func aistudioRequestHeaders(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	clientHeaders http.Header,
) http.Header {
	headers := http.Header{"Content-Type": []string{"application/json"}}
	req := &http.Request{Header: headers}
	if ctx != nil {
		req = req.WithContext(ctx)
	}
	applyGeminiHeaders(req, auth, clientHeaders)
	return req.Header
}

func (e *AIStudioExecutor) prepareRequest(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
	stream bool,
) (_ *aistudioPrepared, err error) {
	if opts.Alt == "responses/compact" {
		return nil, statusErr{code: http.StatusNotImplemented, msg: "/responses/compact not supported"}
	}
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	reporter := newUsageReporter(ctx, e, baseModel, auth)
	ctx = reporter.withContext(ctx)
	defer reporter.trackFailure(ctx, &err)

	translatedReq, body, err := e.translateRequest(ctx, req, opts, stream)
	if err != nil {
		return nil, err
	}
	reporter.setTranslatedReasoningEffort(body.payload, body.toFormat.String())

	endpoint := e.buildEndpoint(baseModel, body.action, opts.Alt)
	wsReq := &wsrelay.HTTPRequest{
		Method:  http.MethodPost,
		URL:     endpoint,
		Headers: aistudioRequestHeaders(ctx, auth, opts.Headers),
		Body:    body.payload,
	}
	var authID string
	if auth != nil {
		authID = auth.ID
	}
	recordUpstreamRequest(ctx, e.cfg, endpoint, wsReq.Headers.Clone(), body.payload, e.Identifier(), auth)

	return &aistudioPrepared{
		baseModel:     baseModel,
		reporter:      reporter,
		translatedReq: translatedReq,
		body:          body,
		endpoint:      endpoint,
		wsReq:         wsReq,
		authID:        authID,
	}, nil
}

// Execute performs a non-streaming request to the AI Studio API.
func (e *AIStudioExecutor) Execute(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
) (resp cliproxyexecutor.Response, err error) {
	opts.OriginalRequest = originalRequestPayload(req, opts)
	p, err := e.prepareRequest(ctx, auth, req, opts, false)
	if err != nil {
		return resp, err
	}
	ctx = p.reporter.withContext(ctx)
	defer p.reporter.trackFailure(ctx, &err)

	wsResp, err := e.relay.NonStream(ctx, p.authID, p.wsReq)
	var observed streamUsageBuffer
	if wsResp != nil {
		recordAIStudioResponseMetadata(ctx, e.cfg, wsResp.Status, wsResp.Headers.Clone(), wsResp.FinalURL)
		observeAIStudioReceivedData(ctx, p.reporter, &observed, wsResp.StreamBody)
		observeAIStudioReceivedData(ctx, p.reporter, &observed, wsResp.Body)
		if len(wsResp.Body) > 0 {
			appendAPIResponseChunk(ctx, e.cfg, wsResp.Body)
		}
	}
	if err != nil {
		recordAPIResponseError(ctx, e.cfg, err)
		p.reporter.publishFailureWithDetail(ctx, observed.detail, err)
		return resp, err
	}
	if wsResp == nil {
		return resp, fmt.Errorf("aistudio executor: ws response is nil")
	}
	if wsResp.Status < 200 || wsResp.Status >= 300 {
		err = newUpstreamStatusErr(wsResp.Status, wsResp.Body, wsResp.Headers)
		p.reporter.publishFailureWithDetail(ctx, observed.detail, err)
		return resp, err
	}
	if errOutput := checkGeminiAbnormalOutput(wsResp.Body); errOutput != nil {
		recordAPIResponseError(ctx, e.cfg, errOutput)
		p.reporter.publishFailureWithDetail(ctx, observed.detail, errOutput)
		return resp, errOutput
	}
	var param any
	out := sdktranslator.TranslateNonStream(
		ctx, p.body.toFormat, cliproxyexecutor.ResponseFormatOrSource(opts), req.Model, opts.OriginalRequest,
		p.translatedReq, wsResp.Body, &param,
	)
	if errTranslate := geminiResponseError(&param, wsResp.Body, out); errTranslate != nil {
		recordAPIResponseError(ctx, e.cfg, errTranslate)
		p.reporter.publishFailureWithDetail(ctx, observed.detail, errTranslate)
		return resp, errTranslate
	}
	p.reporter.publish(ctx, observed.detail)
	resp = cliproxyexecutor.Response{Payload: ensureColonSpacedJSON(out), Headers: wsResp.Headers.Clone()}
	return resp, nil
}

// ExecuteStream performs a streaming request to the AI Studio API.
func (e *AIStudioExecutor) ExecuteStream(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
) (_ *cliproxyexecutor.StreamResult, err error) {
	opts.OriginalRequest = originalRequestPayload(req, opts)
	p, err := e.prepareRequest(ctx, auth, req, opts, true)
	if err != nil {
		return nil, err
	}
	ctx = p.reporter.withContext(ctx)
	defer p.reporter.trackFailure(ctx, &err)

	streamCtx, cancelStream := context.WithCancel(ctx)
	defer func() {
		if err != nil {
			cancelStream()
		}
	}()
	wsStream, err := e.relay.Stream(streamCtx, p.authID, p.wsReq)
	if err != nil {
		recordAPIResponseError(ctx, e.cfg, err)
		return nil, err
	}
	firstEvent, ok := <-wsStream
	if !ok ||
		firstEvent.Type == wsrelay.MessageTypeStreamEnd && firstEvent.Status == 0 && len(firstEvent.Payload) == 0 {
		err = ctx.Err()
		if err == nil {
			err = statusErr{
				code: http.StatusBadGateway, msg: "aistudio executor: relay stream closed before confirming start",
				requestScoped: true,
			}
		}
		recordAPIResponseError(ctx, e.cfg, err)
		return nil, err
	}
	if firstEvent.Status > 0 && (firstEvent.Status < http.StatusOK || firstEvent.Status >= http.StatusMultipleChoices) {
		recordAIStudioResponseMetadata(ctx, e.cfg, firstEvent.Status, firstEvent.Headers.Clone(), firstEvent.FinalURL)
		const maxErrorBody = 64 << 10
		var body bytes.Buffer
		var observed streamUsageBuffer
		var frames aiStudioRelayFrames
		observe := func(frame []byte) bool {
			observeAIStudioReceivedData(ctx, p.reporter, &observed, frame)
			return true
		}
		appendErrorBody := func(data []byte) {
			appendAPIResponseChunk(ctx, e.cfg, data)
			body.Write(data[:min(len(data), maxErrorBody-body.Len())])
			frames.feed(data, observe, func(error) bool { return false })
		}
		appendErrorBody(firstEvent.Payload)
		relayErr := firstEvent.Err
		if firstEvent.Type != wsrelay.MessageTypeStreamEnd && relayErr == nil {
			for event := range wsStream {
				appendErrorBody(event.Payload)
				if event.Err != nil {
					relayErr = event.Err
					break
				}
				if event.Type == wsrelay.MessageTypeStreamEnd {
					break
				}
			}
		}
		observeAIStudioReceivedData(ctx, p.reporter, &observed, frames.pending)
		if relayErr == nil {
			relayErr = scannerOrContextError(ctx, nil)
		}
		if relayErr == nil {
			relayErr = newUpstreamStatusErrMessage(firstEvent.Status, body.String(), firstEvent.Headers)
		}
		p.reporter.publishFailureWithDetail(ctx, observed.detail, relayErr)
		return nil, relayErr
	}
	out := make(chan cliproxyexecutor.StreamChunk)
	go func(first wsrelay.StreamEvent) {
		defer close(out)
		defer cancelStream()
		var streamUsage streamUsageBuffer
		var frames aiStudioRelayFrames
		var streamFailure error
		defer func() {
			if streamFailure == nil {
				streamFailure = scannerOrContextError(ctx, nil)
			}
			if streamFailure != nil {
				cancelStream()
				observe := func(frame []byte) bool {
					observeAIStudioReceivedData(ctx, p.reporter, &streamUsage, frame)
					return true
				}
				for event := range wsStream {
					frames.feed(event.Payload, observe, func(error) bool { return false })
					if event.Err != nil && errors.Is(streamFailure, context.Canceled) {
						streamFailure = errors.Join(streamFailure, event.Err)
					}
				}
				observeAIStudioReceivedData(ctx, p.reporter, &streamUsage, frames.pending)
				recordAPIResponseError(ctx, e.cfg, streamFailure)
				p.reporter.publishFailureWithDetail(ctx, streamUsage.detail, streamFailure)
				return
			}
			streamUsage.publish(ctx, p.reporter)
			p.reporter.ensurePublished(ctx)
		}()
		var param any
		inputTokensHandled := opts.SourceFormat != sdktranslator.FormatClaude ||
			cliproxyexecutor.ResponseFormatOrSource(opts) != sdktranslator.FormatClaude
		metadataLogged, done := false, false
		visibleOutput, thoughtOutput, sawCandidate, finished, filtered := false, false, false, false, false
		abnormalFinish := ""
		emptyCandidate := func() bool {
			return sawCandidate && !visibleOutput && !thoughtOutput && !filtered
		}
		failStream := func(errStream error) bool {
			streamFailure = errStream
			_ = sendStreamChunk(ctx, out, cliproxyexecutor.StreamChunk{Err: errStream})
			return false
		}
		emitFrame := func(payload []byte) bool {
			lines := sdktranslator.TranslateStream(
				ctx, p.body.toFormat, cliproxyexecutor.ResponseFormatOrSource(opts), req.Model, opts.OriginalRequest,
				p.translatedReq, payload, &param,
			)
			lines = estimateClaudeStreamInputTokens(ctx, lines, opts.OriginalRequest, &inputTokensHandled)
			if errTranslate := geminiResponseError(&param, lines...); errTranslate != nil {
				return failStream(errTranslate)
			}
			for _, line := range lines {
				if !sendStreamChunk(ctx, out, cliproxyexecutor.StreamChunk{Payload: ensureColonSpacedJSON(line)}) {
					return false
				}
			}
			return true
		}
		processFrame := func(frame []byte) bool {
			payload := bytes.TrimSpace(frame)
			if !bytes.Equal(payload, []byte("[DONE]")) && !json.Valid(payload) {
				data, present, valid := sseDataPayload(frame)
				if !present && isAIStudioRelaySSE(payload) {
					return true
				}
				if !present || !valid {
					return failStream(aiStudioRelayError("invalid upstream frame"))
				}
				payload = data
			}
			if bytes.Equal(payload, []byte("[DONE]")) {
				done = true
				return true
			}
			frames.seenData = true
			observeResponseTokenEvent(ctx, payload)
			p.reporter.observeResponseModel(payload)
			streamUsage.observeGeminiStream(payload)
			if gjson.GetBytes(payload, "error").IsObject() {
				return failStream(aiStudioRelayError("upstream provider returned an error in the stream"))
			}
			filter := geminiFilterReason(payload)
			if filter == "prompt_blocked" {
				return failStream(geminiPromptBlocked())
			}
			visible, reason := inspectGeminiOutput(payload)
			visibleOutput = visibleOutput || visible
			if reason != "" && !visibleOutput {
				abnormalFinish = reason
				return true
			}
			sawCandidate = sawCandidate || gjson.GetBytes(payload, "candidates.0").IsObject()
			thoughtOutput = thoughtOutput || geminiHasThoughtText(payload)
			filtered = filtered || filter != ""
			terminal := isGeminiStreamTerminalChunk(payload)
			finished = finished || terminal
			if done || terminal && emptyCandidate() {
				return true
			}
			return emitFrame(payload)
		}
		finishStream := func(relayEnded bool) bool {
			if len(bytes.TrimSpace(frames.pending)) > 0 && !processFrame(frames.pending) {
				return false
			}
			if abnormalFinish != "" && !visibleOutput {
				return failStream(geminiAbnormalOutputError(abnormalFinish))
			}
			if emptyCandidate() {
				return failStream(geminiAbnormalOutputError("empty upstream stream"))
			}
			if !relayEnded && !done && !finished && (visibleOutput || thoughtOutput || !frames.seenData) {
				return failStream(aiStudioRelayError("stream closed before a terminal event"))
			}
			if ctx.Err() == nil {
				_ = emitFrame([]byte("[DONE]"))
			}
			return false
		}
		processEvent := func(event wsrelay.StreamEvent) bool {
			accepted := metadataLogged || frames.seenData || event.Status >= http.StatusOK && event.Status < http.StatusMultipleChoices
			if event.Err != nil || event.Status > 0 && (event.Status < http.StatusOK || event.Status >= http.StatusMultipleChoices) {
				observe := func(frame []byte) bool {
					observeAIStudioReceivedData(ctx, p.reporter, &streamUsage, frame)
					return true
				}
				frames.feed(event.Payload, observe, func(error) bool { return false })
			}
			if event.FinalURL != "" {
				p.reporter.observeResponseURL(event.FinalURL, "bridge_final_url", "not_provided")
			}
			if event.Status > 0 &&
				(!metadataLogged || event.Status < http.StatusOK || event.Status >= http.StatusMultipleChoices) {
				recordAIStudioResponseMetadata(ctx, e.cfg, event.Status, event.Headers.Clone(), event.FinalURL)
				metadataLogged = true
			}
			if len(event.Payload) > 0 {
				appendAPIResponseChunk(ctx, e.cfg, event.Payload)
			}
			if event.Err != nil {
				wrapped := fmt.Errorf("wsrelay: %w", event.Err)
				if accepted {
					wrapped = markResponseStarted(wrapped)
				}
				return failStream(wrapped)
			}
			if event.Status > 0 && (event.Status < http.StatusOK || event.Status >= http.StatusMultipleChoices) {
				upstreamErr := newGeminiStatusErr(event.Status, event.Payload, event.Headers)
				upstreamErr.requestScoped = upstreamErr.requestScoped || accepted
				return failStream(upstreamErr)
			}
			switch event.Type {
			case wsrelay.MessageTypeStreamStart, wsrelay.MessageTypeStreamChunk:
				if !frames.feed(event.Payload, processFrame, failStream) {
					return false
				}
				if done {
					return finishStream(false)
				}
			case wsrelay.MessageTypeStreamEnd, wsrelay.MessageTypeHTTPResp:
				if !frames.feed(event.Payload, processFrame, failStream) {
					return false
				}
				return finishStream(true)
			case wsrelay.MessageTypeError:
				return failStream(aiStudioRelayError("relay reported an error without a cause"))
			}
			return true
		}
		if !processEvent(first) {
			return
		}
		for event := range wsStream {
			if !processEvent(event) {
				return
			}
		}
		if errStream := scannerOrContextError(ctx, nil); errStream != nil {
			failStream(errStream)
			return
		}
		finishStream(false)
	}(firstEvent)
	return &cliproxyexecutor.StreamResult{Headers: firstEvent.Headers.Clone(), Chunks: out}, nil
}

func observeAIStudioReceivedData(
	ctx context.Context,
	reporter *usageReporter,
	observed *streamUsageBuffer,
	data []byte,
) {
	observe := func(frame []byte) bool {
		payload := bytes.TrimSpace(frame)
		if !json.Valid(payload) {
			var present, valid bool
			payload, present, valid = sseDataPayload(frame)
			if !present || !valid || !json.Valid(payload) {
				return true
			}
		}
		root := gjson.ParseBytes(payload)
		items := []gjson.Result{root}
		if root.IsArray() {
			items = root.Array()
		}
		for _, item := range items {
			value := []byte(item.Raw)
			observeResponseTokenEvent(ctx, value)
			reporter.observeResponseModel(value)
			observed.observeGeminiStream(value)
		}
		return true
	}
	var frames aiStudioRelayFrames
	frames.feed(data, observe, func(error) bool { return false })
	if len(frames.pending) > 0 {
		observe(frames.pending)
	}
}

type aiStudioRelayFrames struct {
	pending  []byte
	seenData bool
}

func isAIStudioRelaySSE(data []byte) bool {
	for _, prefix := range []string{"data:", "event:", "id:", "retry:", ":"} {
		if bytes.HasPrefix(data, []byte(prefix)) {
			return true
		}
	}
	return false
}

func (b *aiStudioRelayFrames) feed(chunk []byte, emit func([]byte) bool, fail func(error) bool) bool {
	if len(chunk) == 0 {
		return true
	}
	if len(chunk) > streamScannerBuffer-len(b.pending) {
		return fail(aiStudioRelayError("upstream frame exceeds the size limit"))
	}
	offset := max(0, len(b.pending)-3)
	b.pending = append(b.pending, chunk...)
	if bytes.Equal(bytes.TrimSpace(b.pending), []byte("[DONE]")) || json.Valid(b.pending) {
		value := b.pending
		b.pending = nil
		return emit(value)
	}
	if !isAIStudioRelaySSE(bytes.TrimSpace(b.pending)) {
		return true
	}
	for length := sseFrameLen(b.pending[offset:]); length > 0; length = sseFrameLen(b.pending) {
		length += offset
		frame := b.pending[:length]
		b.pending = b.pending[length:]
		if !emit(frame) {
			return false
		}
		offset = 0
	}
	if len(b.pending) == 0 {
		b.pending = nil
	}
	return true
}

func aiStudioRelayError(message string) error {
	return markResponseStarted(
		statusErr{code: http.StatusBadGateway, msg: "aistudio executor: " + message, requestScoped: true},
	)
}

// CountTokens counts tokens for the given request using the AI Studio API.
func (e *AIStudioExecutor) CountTokens(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
) (cliproxyexecutor.Response, error) {
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	countReq := req
	countMetadata := make(map[string]any, len(req.Metadata)+1)
	maps.Copy(countMetadata, req.Metadata)
	countMetadata["action"] = "countTokens"
	countReq.Metadata = countMetadata
	_, body, err := e.translateRequest(ctx, countReq, opts, false)
	if err != nil {
		return cliproxyexecutor.Response{}, err
	}

	endpoint := e.buildEndpoint(baseModel, "countTokens", "")
	wsReq := &wsrelay.HTTPRequest{
		Method:  http.MethodPost,
		URL:     endpoint,
		Headers: aistudioRequestHeaders(ctx, auth, opts.Headers),
		Body:    body.payload,
	}
	var authID string
	if auth != nil {
		authID = auth.ID
	}
	recordUpstreamRequest(ctx, e.cfg, endpoint, wsReq.Headers.Clone(), body.payload, e.Identifier(), auth)
	resp, err := e.relay.NonStream(ctx, authID, wsReq)
	if err != nil {
		recordAPIResponseError(ctx, e.cfg, err)
		return cliproxyexecutor.Response{}, err
	}
	recordAIStudioResponseMetadata(ctx, e.cfg, resp.Status, resp.Headers.Clone(), resp.FinalURL)
	if len(resp.Body) > 0 {
		appendAPIResponseChunk(ctx, e.cfg, resp.Body)
	}
	if resp.Status < 200 || resp.Status >= 300 {
		return cliproxyexecutor.Response{}, newUpstreamStatusErr(resp.Status, resp.Body, resp.Headers)
	}
	totalTokens := gjson.GetBytes(resp.Body, "totalTokens").Int()
	if totalTokens <= 0 {
		return cliproxyexecutor.Response{}, fmt.Errorf("wsrelay: totalTokens missing in response")
	}
	translated := sdktranslator.TranslateTokenCount(
		ctx, body.toFormat, cliproxyexecutor.ResponseFormatOrSource(opts), totalTokens, resp.Body,
	)
	return cliproxyexecutor.Response{Payload: translated}, nil
}

// Refresh refreshes the authentication credentials (no-op for AI Studio).
func (e *AIStudioExecutor) Refresh(ctx context.Context, auth *cliproxyauth.Auth) (*cliproxyauth.Auth, error) {
	if refreshed, handled, err := refreshAuthViaHome(ctx, e.cfg, auth); handled {
		return refreshed, err
	}
	return auth, nil
}

type translatedPayload struct {
	payload  []byte
	action   string
	toFormat sdktranslator.Format
}

func (e *AIStudioExecutor) translateRequest(
	ctx context.Context,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
	stream bool,
) ([]byte, translatedPayload, error) {
	baseModel := thinking.ParseSuffix(req.Model).ModelName

	from := opts.SourceFormat
	to := sdktranslator.FromString("gemini")
	originalPayloadSource := req.Payload
	if len(opts.OriginalRequest) > 0 {
		originalPayloadSource = opts.OriginalRequest
	}
	originalPayload := originalPayloadSource
	originalTranslated, payload, err := helps.TranslateRequestPairWithAPIKeyModelCompatibilityChecked(
		ctx, opts.Headers, e.cfg, from, to, baseModel, originalPayload, req.Payload, stream,
		helps.APIKeyModelIsCompat(req), &req,
	)
	if err != nil {
		return nil, translatedPayload{}, err
	}
	payload, err = helps.ApplyThinkingWithSourcePayload(
		payload, req.Payload, originalPayloadSource, req.Model, from.String(), to.String(), e.Identifier(), req,
	)
	if err != nil {
		return nil, translatedPayload{}, err
	}
	payload = fixGeminiImageAspectRatio(baseModel, payload, "")
	requestedModel := payloadRequestedModel(opts, req.Model)
	payload, _ = sjson.DeleteBytes(payload, "generationConfig.maxOutputTokens")
	payload, _ = sjson.DeleteBytes(payload, "generationConfig.responseMimeType")
	payload, _ = sjson.DeleteBytes(payload, "generationConfig.responseJsonSchema")
	payload = signature.SanitizeGeminiRequestThoughtSignatures(payload, "contents")
	metadataAction := "generateContent"
	if req.Metadata != nil {
		if action, _ := req.Metadata["action"].(string); action == "countTokens" {
			metadataAction = action
		}
	}
	action := metadataAction
	if stream && action != "countTokens" {
		action = "streamGenerateContent"
	}
	payload, _ = sjson.DeleteBytes(payload, "session_id")
	payload = helps.EnsureGeminiLeadingUserContent(payload, "contents")
	if action != "countTokens" {
		payload = helps.EnsureGeminiTrailingUserContent(payload, "contents")
	}
	payload = normalizeAIStudioThinkingLevel(payload)
	if action == "countTokens" {
		payload, _ = sjson.DeleteBytes(payload, "generationConfig")
		payload, _ = sjson.DeleteBytes(payload, "tools")
		payload, _ = sjson.DeleteBytes(payload, "safetySettings")
	}
	payload = applyPayloadConfigWithRequest(
		e.cfg, baseModel, to.String(), from.String(), "", payload,
		originalTranslated, requestedModel, payloadRequestPath(opts), opts.Headers, e.Identifier(),
	)
	return payload, translatedPayload{payload: payload, action: action, toFormat: to}, nil
}

// normalizeAIStudioThinkingLevel normalizes supported thinking levels to Google's uppercase wire values.
func normalizeAIStudioThinkingLevel(payload []byte) []byte {
	const path = "generationConfig.thinkingConfig.thinkingLevel"
	level := gjson.GetBytes(payload, path)
	if level.Type != gjson.String {
		return payload
	}

	normalized := strings.ToUpper(level.String())
	switch normalized {
	case "MINIMAL", "LOW", "MEDIUM", "HIGH":
	default:
		return payload
	}
	if normalized == level.String() {
		return payload
	}

	result, errSet := sjson.SetBytes(payload, path, normalized)
	if errSet != nil {
		return payload
	}
	return result
}

func (e *AIStudioExecutor) buildEndpoint(model, action, alt string) string {
	base := fmt.Sprintf("%s/%s/models/%s:%s", glEndpoint, glAPIVersion, model, action)
	if action == "streamGenerateContent" {
		if alt == "" {
			return base + "?alt=sse"
		}
		return base + "?$alt=" + url.QueryEscape(alt)
	}
	if alt != "" && action != "countTokens" {
		return base + "?$alt=" + url.QueryEscape(alt)
	}
	return base
}

// ensureColonSpacedJSON normalizes JSON objects so that colons are followed by a single space while
// keeping the payload otherwise compact. Non-JSON inputs are returned unchanged.
func ensureColonSpacedJSON(payload []byte) []byte {
	trimmed := bytes.TrimSpace(payload)
	if len(trimmed) == 0 {
		return payload
	}

	var formatted bytes.Buffer
	if err := json.Indent(&formatted, trimmed, "", "  "); err != nil {
		return payload
	}
	indented := formatted.Bytes()

	compacted := make([]byte, 0, len(indented))
	inString := false
	skipSpace := false

	for i := range indented {
		ch := indented[i]
		if ch == '"' {
			// A quote is escaped only when preceded by an odd number of consecutive backslashes.
			// Three preceding backslashes escape the quote; four close the string.
			backslashes := 0
			for j := i - 1; j >= 0 && indented[j] == '\\'; j-- {
				backslashes++
			}
			if backslashes%2 == 0 {
				inString = !inString
			}
		}

		if !inString {
			if ch == '\n' || ch == '\r' {
				skipSpace = true
				continue
			}
			if skipSpace {
				if ch == ' ' || ch == '\t' {
					continue
				}
				skipSpace = false
			}
		}

		compacted = append(compacted, ch)
	}

	return compacted
}
