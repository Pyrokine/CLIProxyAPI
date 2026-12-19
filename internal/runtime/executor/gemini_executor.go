// Package executor provides runtime execution capabilities for various AI service providers.
// It includes stateless executors that handle API requests, streaming responses,
// token counting, and authentication refresh for different AI service providers.
package executor

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor/helps"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/signature"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/thinking"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/common"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/gemini/interactions"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const (
	// glEndpoint is the base URL for the Google Generative Language API.
	glEndpoint = "https://generativelanguage.googleapis.com"

	// glAPIVersion is the API version used for Gemini requests.
	glAPIVersion = "v1beta"

	// streamScannerBuffer is the buffer size for SSE stream scanning.
	streamScannerBuffer = 52_428_800

	// geminiInteractionsAPIRevision is the default API revision for native Interactions requests.
	geminiInteractionsAPIRevision = "2026-05-20"
)

// GeminiExecutor is a stateless executor for the official Gemini API using API keys.
// It handles both API key and OAuth bearer token authentication, supporting both
// regular and streaming requests to the Google Generative Language API.
type GeminiExecutor struct {
	// cfg holds the application configuration.
	cfg        *config.Config
	identifier string
}

// geminiRequest holds the prepared artifacts shared by Execute and ExecuteStream.
type geminiRequest struct {
	responseFormat, to sdktranslator.Format
	body               []byte
	httpReq            *http.Request
	reporter           *usageReporter
}

// NewGeminiExecutor creates a new Gemini executor instance.
//
// Parameters:
//   - cfg: The application configuration
//
// Returns:
//   - *GeminiExecutor: A new Gemini executor instance
func NewGeminiExecutor(cfg *config.Config) *GeminiExecutor {
	return &GeminiExecutor{cfg: cfg, identifier: "gemini"}
}

// NewGeminiInteractionsExecutor creates a Gemini executor bound to the native Interactions provider.
func NewGeminiInteractionsExecutor(cfg *config.Config) *GeminiExecutor {
	return &GeminiExecutor{cfg: cfg, identifier: "gemini-interactions"}
}

// Identifier returns the executor identifier.
func (e *GeminiExecutor) Identifier() string {
	if e == nil || strings.TrimSpace(e.identifier) == "" {
		return "gemini"
	}
	return e.identifier
}

// RequestToFormat reports the upstream request format used after auth selection.
func (e *GeminiExecutor) RequestToFormat(
	_ cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
) sdktranslator.Format {
	if strings.EqualFold(
		strings.TrimSpace(e.Identifier()), "gemini-interactions",
	) && nativeInteractionsSourceFormat(opts.SourceFormat) {
		return sdktranslator.FormatInteractions
	}
	return sdktranslator.FormatGemini
}

func capGeminiMaxOutputTokens(body []byte, modelName string) []byte {
	maxOut := gjson.GetBytes(body, "generationConfig.maxOutputTokens")
	if !maxOut.Exists() || maxOut.Type != gjson.Number {
		return body
	}
	modelInfo := registry.LookupModelInfo(modelName, "gemini")
	if modelInfo == nil {
		return body
	}
	limit := modelInfo.OutputTokenLimit
	if limit <= 0 {
		limit = modelInfo.MaxCompletionTokens
	}
	if limit <= 0 || maxOut.Float() <= float64(limit) {
		return body
	}
	body, _ = sjson.SetBytes(body, "generationConfig.maxOutputTokens", limit)
	return body
}

// PrepareRequest injects Gemini credentials into the outgoing HTTP request.
func (e *GeminiExecutor) PrepareRequest(req *http.Request, auth *cliproxyauth.Auth) error {
	if req == nil {
		return nil
	}
	apiKey, bearer := geminiCreds(auth)
	credentialName, credentialValue := "Authorization", ""
	if apiKey != "" {
		credentialName, credentialValue = "X-Goog-Api-Key", apiKey
	} else if bearer != "" {
		credentialValue = "Bearer " + bearer
	}
	util.ApplyCredentialHeader(req, credentialName, credentialValue)
	applyGeminiHeaders(req, auth)
	return nil
}

// HttpRequest injects Gemini credentials into the request and executes it.
func (e *GeminiExecutor) HttpRequest(ctx context.Context, auth *cliproxyauth.Auth, req *http.Request) (
	*http.Response,
	error,
) {
	if req == nil {
		return nil, fmt.Errorf("gemini executor: request is nil")
	}
	if ctx == nil {
		ctx = req.Context()
	}
	httpReq := req.WithContext(ctx)
	if err := e.PrepareRequest(httpReq, auth); err != nil {
		return nil, err
	}
	httpClient := newOriginBoundHTTPClient(ctx, e.cfg, auth)
	return httpClient.Do(httpReq)
}

func geminiAltQuery(alt string, stream bool) string {
	if alt != "" {
		return "?$alt=" + url.QueryEscape(alt)
	}
	if stream {
		return "?alt=sse"
	}
	return ""
}

// Filter before translation turns a Responses tool into native Gemini generation settings.
func filterGeminiImageTool(cfg *config.Config, req *cliproxyexecutor.Request, opts *cliproxyexecutor.Options) {
	if cfg == nil || opts.SourceFormat != sdktranslator.FormatOpenAIResponse ||
		!shouldStripImageGeneration(cfg.DisableImageGeneration, payloadRequestPath(*opts)) {
		return
	}
	strip := func(body []byte) []byte {
		tools := gjson.GetBytes(body, "tools").Array()
		for index, tool := range slices.Backward(tools) {
			if strings.EqualFold(strings.TrimSpace(tool.Get("type").Str), "image_generation") {
				body, _ = sjson.DeleteBytes(body, fmt.Sprintf("tools.%d", index))
			}
		}
		return removeToolChoiceFromPayloadWithRoot(body, "", "image_generation")
	}
	req.Payload = strip(req.Payload)
	opts.OriginalRequest = strip(opts.OriginalRequest)
}

// prepareGeminiRequest builds the translated, config-applied HTTP request shared by Execute and ExecuteStream.
func (e *GeminiExecutor) prepareGeminiRequest(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
	isStream bool,
) (*geminiRequest, error) {
	baseModel := thinking.ParseSuffix(req.Model).ModelName

	apiKey, bearer := geminiCreds(auth)

	reporter := newUsageReporter(ctx, e, baseModel, auth)
	ctx = reporter.withContext(ctx)

	from := opts.SourceFormat
	to := sdktranslator.FromString("gemini")
	filterGeminiImageTool(e.cfg, &req, &opts)
	isCompat := helps.APIKeyModelIsCompat(req)
	originalTranslated, body, err := translateRequestPairWithThinking(
		ctx, e.cfg, &req, opts, to, baseModel, e.Identifier(), isStream, isCompat,
	)
	if err != nil {
		return nil, err
	}

	body = fixGeminiImageAspectRatio(baseModel, body, "")
	requestedModel := payloadRequestedModel(opts, req.Model)
	body = helps.SetStringIfDifferent(body, "model", baseModel)
	body = signature.SanitizeGeminiRequestThoughtSignatures(
		body,
		"contents",
		isCompat,
	)

	action := "generateContent"
	if isStream {
		action = "streamGenerateContent"
	}
	if req.Metadata != nil {
		if a, _ := req.Metadata["action"].(string); a == "countTokens" {
			action = "countTokens"
		}
	}
	body = helps.EnsureGeminiLeadingUserContent(body, "contents")
	if action != "countTokens" {
		body = helps.DropGeminiTrailingThoughtOnlyContent(body, "contents")
		body = helps.EnsureGeminiTrailingUserContent(body, "contents")
	}
	baseURL := resolveGeminiBaseURL(auth)
	endpointURL := fmt.Sprintf("%s/%s/models/%s:%s", baseURL, glAPIVersion, baseModel, action)
	if isStream || action != "countTokens" {
		endpointURL += geminiAltQuery(opts.Alt, isStream)
	}

	body, _ = sjson.DeleteBytes(body, "session_id")
	body = applyPayloadConfigWithRequest(
		e.cfg, baseModel, to.String(), from.String(), "", body,
		originalTranslated, requestedModel, payloadRequestPath(opts), opts.Headers, e.Identifier(),
	)
	body = capGeminiMaxOutputTokens(body, baseModel)
	body = signature.SanitizeGeminiRequestThoughtSignatures(body, "contents", isCompat)
	reporter.setTranslatedReasoningEffort(body, to.String())

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointURL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	credentialName, credentialValue := "Authorization", ""
	if apiKey != "" {
		credentialName, credentialValue = "X-Goog-Api-Key", apiKey
	} else if bearer != "" {
		credentialValue = "Bearer " + bearer
	}
	util.ApplyCredentialHeader(httpReq, credentialName, credentialValue)
	applyGeminiHeaders(httpReq, auth, opts.Headers)
	recordUpstreamRequest(ctx, e.cfg, endpointURL, httpReq.Header.Clone(), body, e.Identifier(), auth)

	return &geminiRequest{
		responseFormat: cliproxyexecutor.ResponseFormatOrSource(opts),
		to:             to,
		body:           body,
		httpReq:        httpReq,
		reporter:       reporter,
	}, nil
}

// Execute performs a non-streaming request to the Gemini API.
func (e *GeminiExecutor) Execute(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
) (resp cliproxyexecutor.Response, err error) {
	if err := prepareNonCompactRequest(req, &opts); err != nil {
		return resp, err
	}
	if shouldExecuteNativeInteractions(auth, opts) {
		return e.executeInteractions(ctx, auth, req, opts)
	}

	prepared, err := e.prepareGeminiRequest(ctx, auth, req, opts, false)
	if err != nil {
		return resp, err
	}
	ctx = prepared.reporter.withContext(ctx)
	defer prepared.reporter.trackFailure(ctx, &err)

	httpClient := newOriginBoundHTTPClient(ctx, e.cfg, auth)
	httpResp, err := httpClient.Do(prepared.httpReq)
	if err != nil {
		recordAPIResponseError(ctx, e.cfg, err, httpResp)
		return resp, err
	}
	defer func() {
		if errClose := httpResp.Body.Close(); errClose != nil {
			log.Errorf("gemini executor: close response body error: %v", errClose)
		}
	}()
	recordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone(), httpResp)
	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		return resp, readGeminiHTTPError(ctx, e.cfg, httpResp)
	}
	data, err := io.ReadAll(io.LimitReader(httpResp.Body, 50<<20))
	if err != nil {
		err = markResponseStarted(err)
		recordAPIResponseError(ctx, e.cfg, err)
		return resp, err
	}
	appendAPIResponseChunk(ctx, e.cfg, data)
	observeResponseTokenEvent(ctx, data)
	prepared.reporter.observeResponseModel(data)
	if errOutput := checkGeminiAbnormalOutput(data); errOutput != nil {
		recordAPIResponseError(ctx, e.cfg, errOutput)
		prepared.reporter.publishFailureWithDetail(ctx, parseGeminiUsage(data), errOutput)
		return resp, errOutput
	}
	var param any
	out := sdktranslator.TranslateNonStream(
		ctx, prepared.to, prepared.responseFormat, req.Model, opts.OriginalRequest, prepared.body, data, &param,
	)
	if errTranslate := geminiResponseError(&param, out); errTranslate != nil {
		recordAPIResponseError(ctx, e.cfg, errTranslate)
		prepared.reporter.publishFailureWithDetail(ctx, parseGeminiUsage(data), errTranslate)
		return resp, errTranslate
	}
	prepared.reporter.publish(ctx, parseGeminiUsage(data))
	resp = cliproxyexecutor.Response{Payload: out, Headers: httpResp.Header.Clone()}
	return resp, nil
}

// ExecuteStream performs a streaming request to the Gemini API.
func (e *GeminiExecutor) ExecuteStream(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
) (_ *cliproxyexecutor.StreamResult, err error) {
	if err := prepareNonCompactRequest(req, &opts); err != nil {
		return nil, err
	}
	if shouldExecuteNativeInteractions(auth, opts) {
		return e.executeInteractionsStream(ctx, auth, req, opts)
	}

	prepared, err := e.prepareGeminiRequest(ctx, auth, req, opts, true)
	if err != nil {
		return nil, err
	}
	ctx = prepared.reporter.withContext(ctx)
	defer prepared.reporter.trackFailure(ctx, &err)

	return handleGeminiStreamResponse(
		ctx, e.cfg, e.Identifier(), newOriginBoundHTTPClient(ctx, e.cfg, auth), prepared.httpReq,
		prepared.to, prepared.responseFormat, req, opts, prepared.body, prepared.reporter,
	)
}

func handleGeminiStreamResponse(
	ctx context.Context,
	cfg *config.Config,
	provider string,
	httpClient *http.Client,
	httpReq *http.Request,
	to, from sdktranslator.Format,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
	body []byte,
	reporter *usageReporter,
) (*cliproxyexecutor.StreamResult, error) {
	httpResp, errDo := httpClient.Do(httpReq)
	if errDo != nil {
		recordAPIResponseError(ctx, cfg, errDo, httpResp)
		return nil, errDo
	}
	recordAPIResponseMetadata(ctx, cfg, httpResp.StatusCode, httpResp.Header.Clone(), httpResp)
	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		err := readGeminiHTTPError(ctx, cfg, httpResp)
		if errClose := httpResp.Body.Close(); errClose != nil {
			log.Errorf("%s executor: close response body error: %v", provider, errClose)
		}
		return nil, err
	}

	out := make(chan cliproxyexecutor.StreamChunk)
	go func() {
		defer close(out)
		var streamUsage streamUsageBuffer
		terminalDelivered := false
		streamError := func(scanner *bufio.Scanner) error {
			err := scannerOrContextError(ctx, scanner)
			if terminalDelivered && errors.Is(err, context.Canceled) {
				return nil
			}
			return err
		}
		defer func() {
			if errStream := streamError(nil); errStream != nil {
				recordAPIResponseError(ctx, cfg, errStream)
				reporter.publishFailureWithDetail(ctx, streamUsage.detail, errStream)
				return
			}
			publishCtx := ctx
			if terminalDelivered {
				publishCtx = context.WithoutCancel(ctx)
			}
			streamUsage.publish(publishCtx, reporter)
			reporter.ensurePublished(publishCtx)
		}()
		defer func() {
			if errClose := httpResp.Body.Close(); errClose != nil {
				log.Errorf("%s executor: close response body error: %v", provider, errClose)
			}
		}()
		reader := io.Reader(httpResp.Body)
		imagen := provider == "vertex" && isImagenModel(thinking.ParseSuffix(req.Model).ModelName)
		if imagen {
			raw, errRead := io.ReadAll(io.LimitReader(reader, streamScannerBuffer+1))
			if len(raw) > streamScannerBuffer {
				raw = raw[:streamScannerBuffer]
				errRead = errors.Join(errRead, errors.New("the Imagen response exceeds the size limit"))
			}
			appendAPIResponseChunk(ctx, cfg, raw)
			converted := []byte(nil)
			if errRead == nil {
				errRead = geminiAcceptedResponseError(raw, httpResp.Header)
			}
			if errRead == nil {
				converted, errRead = convertVertexImagenOutput(raw, thinking.ParseSuffix(req.Model).ModelName)
			}
			if errRead != nil {
				errRead = markResponseStarted(errRead)
				recordAPIResponseError(ctx, cfg, errRead)
				reporter.publishFailureWithDetail(ctx, parseGeminiUsage(raw), errRead)
				_ = sendStreamChunk(ctx, out, cliproxyexecutor.StreamChunk{Err: errRead})
				return
			}
			reader = bytes.NewReader(converted)
		}
		scanner := bufio.NewScanner(reader)
		scanner.Buffer(nil, streamScannerBuffer)
		var param any
		inputTokensHandled := opts.SourceFormat != sdktranslator.FormatClaude || from != sdktranslator.FormatClaude
		receivedResponse, receivedTerminal, visibleOutput, thoughtOutput := false, false, false, false
		abnormalFinish := ""
		var filterFrame []byte
		var promptBlocked bool
		requiresTerminal := provider == "gemini" || strings.HasPrefix(
			httpResp.Header.Get("Content-Type"), "text/event-stream",
		)
		preserveContinuation := from == sdktranslator.FormatGemini || from == sdktranslator.FormatGeminiCLI
		translationCtx := util.WithAlt(ctx, opts.Alt)
		emit := func(frame []byte) bool {
			lines := sdktranslator.TranslateStream(
				translationCtx, to, from, req.Model, opts.OriginalRequest, body, bytes.Clone(frame), &param,
			)
			lines = estimateClaudeStreamInputTokens(ctx, lines, opts.OriginalRequest, &inputTokensHandled)
			deliveredTerminal := false
			for _, line := range lines {
				if !sendStreamChunk(ctx, out, cliproxyexecutor.StreamChunk{Payload: line}) {
					if errStream := streamError(scanner); errStream != nil {
						recordAPIResponseError(ctx, cfg, errStream)
						reporter.publishFailureWithDetail(ctx, streamUsage.detail, errStream)
					}
					return false
				}
				deliveredTerminal = deliveredTerminal || isGeminiStreamTerminalChunk(line)
			}
			if errTranslate := geminiResponseError(&param, lines...); errTranslate != nil {
				recordAPIResponseError(ctx, cfg, errTranslate)
				reporter.publishFailureWithDetail(ctx, streamUsage.detail, errTranslate)
				_ = sendStreamChunk(ctx, out, cliproxyexecutor.StreamChunk{Err: errTranslate})
				return false
			}
			terminalDelivered = terminalDelivered || deliveredTerminal
			return true
		}
		var assembler antigravityStreamPayloadAssembler
		var frameErr error
		for scanner.Scan() {
			line := scanner.Bytes()
			if !imagen {
				appendAPIResponseChunk(ctx, cfg, line)
			}
			payload, errFrame := assembler.appendLine(line)
			if errFrame != nil {
				frameErr = errFrame
				break
			}
			if len(payload) == 0 || payload[0] != '{' {
				continue
			}
			observeResponseTokenEvent(ctx, payload)
			reporter.observeResponseModel(payload)
			streamUsage.observeGeminiStream(payload)
			if errUpstream := geminiAcceptedResponseError(payload, nil); errUpstream != nil {
				recordAPIResponseError(ctx, cfg, errUpstream)
				reporter.publishFailureWithDetail(ctx, streamUsage.detail, errUpstream)
				_ = sendStreamChunk(ctx, out, cliproxyexecutor.StreamChunk{Err: errUpstream})
				return
			}
			if bytes.Contains(payload, []byte(`"error"`)) {
				// Candidate frames can carry a non-fatal diagnostic alongside the answer.
				payload = deleteJSONField(payload, "error")
				payload = deleteJSONField(payload, "response.error")
			}
			receivedResponse = true
			frame := payload
			if !preserveContinuation || !requiresTerminal {
				cleaned, continuation := stripGeminiStreamContinuation(frame)
				requiresTerminal = requiresTerminal || continuation
				if !preserveContinuation {
					frame = cleaned
				}
			}
			if filter := geminiFilterReason(payload); filter != "" {
				if filter == "prompt_blocked" {
					promptBlocked = true
				} else if !terminalDelivered {
					filterFrame = bytes.Clone(frame)
				}
				continue
			}
			if promptBlocked || filterFrame != nil || abnormalFinish != "" {
				continue
			}
			terminal := isGeminiStreamTerminalChunk(payload)
			visible, reason := inspectGeminiOutput(payload)
			visibleOutput = visibleOutput || visible
			if reason != "" && !visibleOutput {
				abnormalFinish = reason
				continue
			}
			thought := geminiHasThoughtText(payload)
			thoughtOutput = thoughtOutput || thought
			if !visibleOutput && !thoughtOutput && gjson.ValidBytes(payload) {
				receivedTerminal = receivedTerminal || terminal
				continue
			}
			if !terminal && !(receivedTerminal && !visible && !thought) {
				// Send preview counts as CPA metadata; the final usage-only frame can follow STOP without a trace ID.
				frame, _ = stripUsageMetadataFromJSON(frame)
			}
			receivedTerminal = receivedTerminal || terminal
			if !emit(frame) {
				return
			}
		}
		if errScan := streamError(scanner); errScan != nil {
			recordAPIResponseError(ctx, cfg, errScan)
			reporter.publishFailureWithDetail(ctx, streamUsage.detail, errScan)
			_ = sendStreamChunk(ctx, out, cliproxyexecutor.StreamChunk{Err: errScan})
			return
		}
		if frameErr == nil {
			frameErr = assembler.finish()
		}
		var failure error
		switch {
		case frameErr != nil:
			failure = markResponseStarted(frameErr)
		case promptBlocked:
			failure = geminiPromptBlocked()
		case abnormalFinish != "" && filterFrame == nil:
			failure = geminiAbnormalOutputError(abnormalFinish)
		case requiresTerminal && !receivedTerminal && receivedResponse && filterFrame == nil:
			failure = codexIncompleteStreamError{
				code: http.StatusBadGateway, msg: "gemini executor: upstream stream ended before a terminal frame",
			}
		case !receivedResponse || !visibleOutput && !thoughtOutput && filterFrame == nil:
			failure = geminiAbnormalOutputError("empty upstream stream")
		}
		if failure != nil {
			recordAPIResponseError(ctx, cfg, failure)
			reporter.publishFailureWithDetail(ctx, streamUsage.detail, failure)
			_ = sendStreamChunk(ctx, out, cliproxyexecutor.StreamChunk{Err: failure})
			return
		}
		if filterFrame != nil {
			if !emit(filterFrame) {
				return
			}
		}
		if !(terminalDelivered && ctx.Err() != nil) {
			emit([]byte("[DONE]"))
		}
	}()
	return &cliproxyexecutor.StreamResult{Headers: httpResp.Header.Clone(), Chunks: out}, nil
}

func readGeminiHTTPError(ctx context.Context, cfg *config.Config, response *http.Response) error {
	const limit = 50 << 20
	body, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if len(body) > limit {
		body = body[:limit]
		err = errors.Join(err, errors.New("the Gemini HTTP error body exceeds the size limit"))
	}
	appendAPIResponseChunk(ctx, cfg, body)
	upstream := newGeminiStatusErr(response.StatusCode, body, response.Header)
	if err != nil {
		recordAPIResponseError(ctx, cfg, err)
		message := upstream.Error()
		return responseStartedError{cause: errors.Join(upstream, err), body: &message}
	}
	return upstream
}

func checkedGeminiTokenCount(ctx context.Context, cfg *config.Config, body []byte, headers http.Header) (int64, error) {
	if err := geminiAcceptedResponseError(body, headers); err != nil {
		recordAPIResponseError(ctx, cfg, err)
		return 0, err
	}
	count, err := parseUpstreamTokenCount(body, "totalTokens")
	if err != nil {
		err = openAICompatResponseFailure(err, cliproxyexecutor.ExecutionOutcomeUnknown)
		recordAPIResponseError(ctx, cfg, err)
	}
	return count, err
}

func geminiFilterReason(payload []byte) string {
	root := gjson.ParseBytes(payload)
	for _, prefix := range []string{"response.", ""} {
		feedback := common.GeminiField(root, gjson.Result.IsObject, prefix+"promptFeedback", prefix+"prompt_feedback")
		for _, field := range []string{"blockReason", "block_reason"} {
			reason := strings.ToUpper(strings.TrimSpace(feedback.Get(field).Str))
			if reason != "" && reason != "0" && reason != "BLOCK_REASON_UNSPECIFIED" {
				// The enum, not the provider's free-form explanation, is safe for public errors.
				return "prompt_blocked"
			}
		}
	}
	for _, candidate := range common.GeminiField(
		root, gjson.Result.IsArray, "response.candidates", "candidates",
	).Array() {
		switch reason := common.GeminiFinishReason(candidate); reason {
		case "SAFETY", "RECITATION", "BLOCKLIST", "PROHIBITED_CONTENT", "SPII",
			"IMAGE_SAFETY", "IMAGE_PROHIBITED_CONTENT":
			return reason
		}
	}
	return ""
}

func geminiHasThoughtText(payload []byte) bool {
	root := gjson.ParseBytes(payload)
	for _, candidate := range common.GeminiField(
		root, gjson.Result.IsArray, "response.candidates", "candidates",
	).Array() {
		for _, part := range candidate.Get("content.parts").Array() {
			if part.Get("thought").Bool() && strings.TrimSpace(part.Get("text").Str) != "" {
				return true
			}
		}
	}
	return false
}

func geminiPromptBlocked() error {
	return markResponseStarted(
		statusErr{
			code: http.StatusBadRequest, msg: "Gemini upstream blocked the prompt", requestScoped: true,
		},
	)
}

func inspectGeminiOutput(payload []byte) (visible bool, abnormalFinish string) {
	root := gjson.ParseBytes(payload)
	for _, candidate := range common.GeminiField(
		root, gjson.Result.IsArray, "response.candidates", "candidates",
	).Array() {
		switch reason := common.GeminiFinishReason(candidate); reason {
		case "MALFORMED_FUNCTION_CALL", "UNEXPECTED_TOOL_CALL", "MALFORMED_RESPONSE":
			abnormalFinish = reason
		}
		if grounding := common.GeminiField(
			candidate, gjson.Result.IsObject, "groundingMetadata", "grounding_metadata",
		); len(common.GeminiField(grounding, gjson.Result.IsArray, "groundingChunks", "grounding_chunks").Array()) > 0 {
			visible = true
		}
		for _, part := range candidate.Get("content.parts").Array() {
			if part.Get("thought").Bool() {
				continue
			}
			for _, field := range []string{
				"text", "functionCall.name", "function_call.name", "inlineData.data", "inline_data.data",
				"fileData.fileUri", "file_data.file_uri", "executableCode.code", "executable_code.code",
				"codeExecutionResult.outcome", "codeExecutionResult.output", "code_execution_result.outcome",
				"code_execution_result.output", "audioTranscription.text", "audio_transcription.text",
			} {
				if value := part.Get(field); value.Type == gjson.String && strings.TrimSpace(value.String()) != "" {
					visible = true
					break
				}
			}
		}
	}
	return visible, abnormalFinish
}

func checkGeminiAbnormalOutput(payload []byte) error {
	if geminiFilterReason(payload) == "prompt_blocked" {
		return geminiPromptBlocked()
	}
	if visible, reason := inspectGeminiOutput(payload); reason != "" && !visible {
		return geminiAbnormalOutputError(reason)
	}
	return nil
}

func geminiAbnormalOutputError(reason string) error {
	return markResponseStarted(
		statusErr{
			code: http.StatusBadGateway, msg: "Gemini upstream ended without output: " + reason, requestScoped: true,
		},
	)
}

func geminiAcceptedResponseError(payload []byte, headers http.Header) error {
	if !bytes.Contains(payload, []byte(`"error"`)) || !gjson.ValidBytes(payload) {
		return nil
	}
	payload = unwrapAntigravityRPCError(payload)
	root := gjson.ParseBytes(payload)
	if root.Get("candidates.#").Int() != 0 || root.Get("response.candidates.#").Int() != 0 {
		return nil
	}
	upstream := common.GeminiField(
		root, func(value gjson.Result) bool {
			return value.IsObject() || value.Type == gjson.String && strings.TrimSpace(value.Str) != ""
		}, "error", "response.error",
	)
	if !upstream.Exists() {
		return nil
	}
	err := newGeminiStatusErr(antigravityRPCStatus(upstream), payload, headers)
	// An in-band error follows HTTP acceptance and never authorizes replay across credentials.
	err.requestScoped = true
	return markResponseStarted(err)
}

func (e *GeminiExecutor) prepareInteractionsRequest(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	body []byte,
	headers http.Header,
	stream bool,
) (*http.Request, []byte, error) {
	apiKey, bearer := geminiCreds(auth)
	baseURL := resolveGeminiBaseURL(auth)
	requestURL := fmt.Sprintf("%s/%s/interactions", baseURL, glAPIVersion)
	if e.Identifier() == "vertex" {
		apiKey, baseURL = vertexAPICreds(auth)
		var projectID string
		if apiKey == "" {
			var saJSON []byte
			var err error
			projectID, _, saJSON, err = vertexCreds(auth)
			if err != nil {
				return nil, nil, err
			}
			bearer, err = vertexAccessToken(ctx, e.cfg, auth, saJSON)
			if err != nil {
				log.Errorf("vertex executor: interactions access token error: %v", err)
				return nil, nil, statusErr{code: http.StatusInternalServerError, msg: "internal server error"}
			}
			if strings.TrimSpace(bearer) == "" {
				return nil, nil, statusErr{code: http.StatusUnauthorized, msg: "missing access token"}
			}
		} else if auth != nil {
			projectID, _ = auth.Metadata["project_id"].(string)
		}
		baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
		if baseURL == "" {
			baseURL = "https://aiplatform.googleapis.com"
		}
		requestURL = baseURL + "/v1beta1/interactions"
		if projectID = strings.TrimSpace(projectID); projectID != "" {
			requestURL = fmt.Sprintf(
				"%s/v1beta1/projects/%s/locations/global/interactions", baseURL, url.PathEscape(projectID),
			)
		}
		if stream {
			requestURL += "?alt=sse"
		}
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, requestURL, bytes.NewReader(body))
	if err != nil {
		return nil, nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	credentialName, credentialValue := "Authorization", ""
	if apiKey != "" {
		credentialName, credentialValue = "X-Goog-Api-Key", apiKey
	} else if bearer != "" {
		credentialValue = "Bearer " + bearer
	}
	util.ApplyCredentialHeader(httpReq, credentialName, credentialValue)
	applyGeminiHeaders(httpReq, auth, headers)
	applyGeminiInteractionsRequestHeaders(httpReq, headers)
	applyGeminiInteractionsRevisionHeader(httpReq)
	if e.Identifier() == "gemini-interactions" && httpReq.Header.Get("Api-Revision") == geminiInteractionsAPIRevision {
		native, errFormat := interactions.ApplyNativeRequestFormat(body)
		if errFormat != nil {
			return nil, nil, errFormat
		}
		if !bytes.Equal(native, body) {
			body = native
			httpReq.Body = io.NopCloser(bytes.NewReader(body))
			httpReq.ContentLength = int64(len(body))
			httpReq.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
		}
	}
	return httpReq, body, nil
}

func (e *GeminiExecutor) sendGeminiInteractionsRequest(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	req *cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
	targetName string,
	reporter *usageReporter,
	stream bool,
) (*http.Response, []byte, *antigravityInteractionsTurn, error) {
	isCompat := helps.APIKeyModelIsCompat(*req)

	originalTranslated, body, err := translateGeminiInteractionsRequestPair(
		ctx, e.cfg, targetName, req.Payload, opts, stream, isCompat,
	)
	if err != nil {
		return nil, nil, nil, err
	}
	if gjson.GetBytes(body, "model").Exists() && targetName != "" {
		body = helps.SetStringIfDifferent(body, "model", targetName)
	}
	body, err = applyGeminiInteractionsThinking(body, *req)
	if err != nil {
		return nil, nil, nil, err
	}
	requestedModel := payloadRequestedModel(opts, req.Model)
	requestPath := payloadRequestPath(opts)
	fromProtocol := opts.SourceFormat.String()
	body, rules := applyPayloadConfigWithRequestTracked(
		e.cfg,
		targetName,
		sdktranslator.FormatInteractions.String(),
		fromProtocol,
		"",
		body,
		originalTranslated,
		requestedModel,
		requestPath,
		opts.Headers,
		e.Identifier(),
		"model", "input", "previous_interaction_id", "environment_id",
	)

	if err := bindFinalModelContext(req, auth, opts, gjson.GetBytes(body, "model").String()); err != nil {
		return nil, nil, nil, err
	}
	body = sanitizeGeminiInteractionsUnsupportedInputIDs(body)
	continuation, body, err := e.prepareAntigravityInteractionsContinuation(ctx, auth, *req, opts, body, rules)
	if err != nil {
		return nil, nil, nil, err
	}
	if stream {
		body = helps.SetBoolIfDifferent(body, "stream", true)
	}
	reporter.setTranslatedReasoningEffort(body, sdktranslator.FormatInteractions.String())

	httpReq, body, errRequest := e.prepareInteractionsRequest(ctx, auth, body, opts.Headers, stream)
	if errRequest != nil {
		return nil, nil, nil, errRequest
	}
	recordUpstreamRequest(ctx, e.cfg, httpReq.URL.String(), httpReq.Header.Clone(), body, e.Identifier(), auth)

	httpClient := newOriginBoundHTTPClient(ctx, e.cfg, auth)
	httpResp, errDo := httpClient.Do(httpReq)
	if errDo != nil {
		recordAPIResponseError(ctx, e.cfg, errDo, httpResp)
		return nil, nil, nil, errDo
	}
	return httpResp, body, continuation, nil
}

func (e *GeminiExecutor) executeInteractions(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
) (resp cliproxyexecutor.Response, err error) {
	targetName := thinking.ParseSuffix(req.Model).ModelName
	reporter := newUsageReporter(ctx, e, targetName, auth)
	ctx = reporter.withContext(ctx)
	defer reporter.trackFailure(ctx, &err)
	httpResp, body, continuation, err := e.sendGeminiInteractionsRequest(
		ctx, auth, &req, opts, targetName, reporter, false,
	)
	if err != nil {
		return resp, err
	}
	defer func() {
		if errClose := httpResp.Body.Close(); errClose != nil {
			log.Errorf("gemini executor: close interactions response body error: %v", errClose)
		}
	}()
	recordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone(), httpResp)
	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		return resp, readGeminiHTTPError(ctx, e.cfg, httpResp)
	}
	data, errRead := io.ReadAll(io.LimitReader(httpResp.Body, 50<<20))
	appendAPIResponseChunk(ctx, e.cfg, data)
	if errRead != nil {
		errRead = markResponseStarted(errRead)
		recordAPIResponseError(ctx, e.cfg, errRead)
		return resp, errRead
	}
	observeResponseTokenEvent(ctx, data)
	reporter.observeResponseModel(data)
	var param any
	out := sdktranslator.TranslateNonStream(
		ctx,
		sdktranslator.FormatInteractions,
		cliproxyexecutor.ResponseFormatOrSource(opts),
		req.Model,
		opts.OriginalRequest,
		body,
		data,
		&param,
	)
	if errTranslate := geminiResponseError(&param, data, out); errTranslate != nil {
		recordAPIResponseError(ctx, e.cfg, errTranslate)
		reporter.publishFailureWithDetail(ctx, parseInteractionsUsage(data), errTranslate)
		return resp, errTranslate
	}
	if err := ctx.Err(); err != nil {
		reporter.publishFailureWithDetail(ctx, parseInteractionsUsage(data), err)
		return resp, err
	}
	continuation.observe(data)
	continuation.commit()
	reporter.publish(ctx, parseInteractionsUsage(data))
	return cliproxyexecutor.Response{Payload: out, Headers: httpResp.Header.Clone()}, nil
}

func (e *GeminiExecutor) executeInteractionsStream(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
) (_ *cliproxyexecutor.StreamResult, err error) {
	targetName := thinking.ParseSuffix(req.Model).ModelName
	reporter := newUsageReporter(ctx, e, targetName, auth)
	ctx = reporter.withContext(ctx)
	defer reporter.trackFailure(ctx, &err)
	httpResp, body, continuation, err := e.sendGeminiInteractionsRequest(
		ctx, auth, &req, opts, targetName, reporter, true,
	)
	if err != nil {
		return nil, err
	}
	recordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone(), httpResp)
	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		err := readGeminiHTTPError(ctx, e.cfg, httpResp)
		if errClose := httpResp.Body.Close(); errClose != nil {
			log.Errorf("gemini executor: close interactions error response body error: %v", errClose)
		}
		return nil, err
	}

	out := make(chan cliproxyexecutor.StreamChunk)
	responseFormat := cliproxyexecutor.ResponseFormatOrSource(opts)
	go func() {
		defer close(out)
		var streamUsage streamUsageBuffer
		defer func() {
			if errStream := scannerOrContextError(ctx, nil); errStream != nil {
				recordAPIResponseError(ctx, e.cfg, errStream)
				reporter.publishFailureWithDetail(ctx, streamUsage.detail, errStream)
			} else {
				streamUsage.publish(ctx, reporter)
				reporter.ensurePublished(ctx)
			}
			if errClose := httpResp.Body.Close(); errClose != nil {
				log.Errorf("gemini executor: close interactions stream body error: %v", errClose)
			}
		}()
		scanner := bufio.NewScanner(httpResp.Body)
		scanner.Buffer(nil, streamScannerBuffer)
		scanner.Split(scanInteractionsSSELines)
		var param any
		inputTokensHandled := opts.SourceFormat != sdktranslator.FormatClaude ||
			responseFormat != sdktranslator.FormatClaude
		var frame []byte
		sawTerminalEvent, terminalDelivered := false, false
		sendChunk := func(chunk cliproxyexecutor.StreamChunk) bool {
			if sendStreamChunk(ctx, out, chunk) {
				return true
			}
			if errStream := scannerOrContextError(ctx, scanner); errStream != nil {
				recordAPIResponseError(ctx, e.cfg, errStream)
				reporter.publishFailureWithDetail(ctx, streamUsage.detail, errStream)
			}
			return false
		}
		emitFrame := func() bool {
			rawFrame := bytes.Clone(frame)
			trimmed := bytes.TrimSpace(rawFrame)
			frame = frame[:0]
			if len(trimmed) == 0 {
				return true
			}
			payload := geminiInteractionsSSEPayload(rawFrame)
			terminal, done := geminiInteractionsSSEDone(rawFrame, responseFormat == sdktranslator.FormatInteractions)
			if terminal {
				sawTerminalEvent = true
				if len(payload) == 0 {
					payload = []byte("[DONE]")
				}
			}
			if len(payload) == 0 && len(trimmed) > 0 && trimmed[0] == '{' {
				payload = trimmed
			}
			if len(payload) > 0 {
				continuation.observe(payload)
				observeResponseTokenEvent(ctx, payload)
				reporter.observeResponseModel(payload)
				detail, hasUsage, hasTier := parseInteractionsStreamUsageState(payload)
				writes := streamUsage.cacheWriteUsage
				writes.observe(
					cacheWriteUsageNode(
						interactionsUsageNode(gjson.ParseBytes(payload)), "cache_creation_tokens",
						"cacheCreationTokens", "cache_write_tokens", "cacheWriteTokens",
					), [4]gjson.Result{},
				)
				streamUsage.observe(detail, hasUsage, hasTier, writes)
			}
			if responseFormat == sdktranslator.FormatInteractions {
				visibleFrame := append(bytes.TrimRight(rawFrame, "\r\n"), '\n', '\n')
				if !sendChunk(cliproxyexecutor.StreamChunk{Payload: visibleFrame}) {
					return false
				}
				root := gjson.ParseBytes(payload)
				errorNode := root.Get("error")
				if (errorNode.Exists() && errorNode.Type != gjson.Null) || root.Get("status").String() == "failed" ||
					root.Get("interaction.status").
						String() ==
						"failed" || root.Get("event_type").String() == "interaction.failed" ||
					root.Get("type").String() == "interaction.failed" {
					errUpstream := newUpstreamStatusErr(http.StatusBadGateway, payload, httpResp.Header)
					recordAPIResponseError(ctx, e.cfg, errUpstream)
					reporter.publishFailureWithDetail(ctx, streamUsage.detail, errUpstream)
					_ = sendStreamChunk(ctx, out, cliproxyexecutor.StreamChunk{Err: errUpstream})
					return false
				}
				terminalDelivered = terminalDelivered || terminal
				if done && terminalDelivered {
					continuation.commit()
				}
				return !done
			}
			if len(payload) == 0 {
				return true
			}
			lines := sdktranslator.TranslateStream(
				ctx,
				sdktranslator.FormatInteractions,
				responseFormat,
				req.Model,
				opts.OriginalRequest,
				body,
				payload,
				&param,
			)
			lines = estimateClaudeStreamInputTokens(ctx, lines, opts.OriginalRequest, &inputTokensHandled)
			for i := range lines {
				if !sendChunk(cliproxyexecutor.StreamChunk{Payload: lines[i]}) {
					return false
				}
			}
			if errTranslate := sdktranslator.ResponseTranslationError(&param); errTranslate != nil {
				recordAPIResponseError(ctx, e.cfg, errTranslate)
				reporter.publishFailureWithDetail(ctx, streamUsage.detail, errTranslate)
				_ = sendChunk(cliproxyexecutor.StreamChunk{Err: errTranslate})
				return false
			}
			terminalDelivered = terminalDelivered || terminal && len(lines) != 0
			if done && terminalDelivered {
				continuation.commit()
			}
			return !done
		}
		for scanner.Scan() {
			line, terminated := bytes.CutSuffix(scanner.Bytes(), []byte("\n"))
			line = bytes.TrimSuffix(line, []byte("\r"))
			appendAPIResponseChunk(ctx, e.cfg, line)
			if len(bytes.TrimSpace(line)) == 0 {
				if terminated && !emitFrame() {
					return
				}
				continue
			}
			separatorBytes := 0
			if len(frame) > 0 {
				separatorBytes = 1
			}
			if len(frame)+separatorBytes+len(line) > streamScannerBuffer {
				errFrame := statusErr{
					code: http.StatusBadGateway,
					msg: fmt.Sprintf(
						"gemini interactions SSE frame exceeds maximum allowed size of %d bytes", streamScannerBuffer,
					),
				}
				recordAPIResponseError(ctx, e.cfg, errFrame)
				reporter.publishFailureWithDetail(ctx, streamUsage.detail, errFrame)
				_ = sendStreamChunk(ctx, out, cliproxyexecutor.StreamChunk{Err: errFrame})
				return
			}
			if separatorBytes != 0 {
				frame = append(frame, '\n')
			}
			frame = append(frame, line...)
		}
		if errScan := markResponseStarted(scanner.Err()); errScan != nil {
			recordAPIResponseError(ctx, e.cfg, errScan)
			reporter.publishFailureWithDetail(ctx, streamUsage.detail, errScan)
			_ = sendStreamChunk(ctx, out, cliproxyexecutor.StreamChunk{Err: errScan})
			return
		}
		if ctx.Err() != nil || !emitFrame() {
			return
		}
		if !sawTerminalEvent {
			errTerminal := codexIncompleteStreamError{
				code: http.StatusBadGateway, msg: "gemini interactions stream ended before terminal event",
			}
			recordAPIResponseError(ctx, e.cfg, errTerminal)
			reporter.publishFailureWithDetail(ctx, streamUsage.detail, errTerminal)
			_ = sendStreamChunk(ctx, out, cliproxyexecutor.StreamChunk{Err: errTerminal})
			return
		}
		if terminalDelivered && ctx.Err() == nil {
			continuation.commit()
		}
	}()
	return &cliproxyexecutor.StreamResult{Headers: httpResp.Header.Clone(), Chunks: out}, nil
}

// scanInteractionsSSELines keeps line endings so an unterminated whitespace tail cannot complete a frame.
func scanInteractionsSSELines(data []byte, atEOF bool) (int, []byte, error) {
	if i := bytes.IndexByte(data, '\n'); i >= 0 {
		return i + 1, data[:i+1], nil
	}
	if atEOF && len(data) != 0 {
		return len(data), data, nil
	}
	return 0, nil, nil
}

// CountTokens counts tokens for the given request using the Gemini API.
func (e *GeminiExecutor) CountTokens(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
) (cliproxyexecutor.Response, error) {
	baseModel := thinking.ParseSuffix(req.Model).ModelName

	apiKey, bearer := geminiCreds(auth)

	filterGeminiImageTool(e.cfg, &req, &opts)
	from := opts.SourceFormat
	to := sdktranslator.FromString("gemini")
	isCompat := helps.APIKeyModelIsCompat(req)
	if shouldExecuteNativeInteractions(auth, opts) && from == sdktranslator.FormatGemini {
		if _, err := translateGeminiInteractionsRequestBody(
			ctx, e.cfg, baseModel, req.Payload, opts, false, isCompat,
		); err != nil {
			return cliproxyexecutor.Response{}, err
		}
	}
	originalPayloadSource := req.Payload
	if len(opts.OriginalRequest) > 0 {
		originalPayloadSource = opts.OriginalRequest
	}
	originalTranslated, translatedReq, err := helps.TranslateRequestPairWithAPIKeyModelCompatibilityChecked(
		ctx, opts.Headers, e.cfg, from, to, baseModel, originalPayloadSource, req.Payload, false, isCompat, &req,
	)
	if err != nil {
		return cliproxyexecutor.Response{}, err
	}

	translatedReq, err = helps.ApplyThinkingWithSourcePayload(
		translatedReq, req.Payload, originalPayloadSource, req.Model, from.String(), to.String(), e.Identifier(), req,
	)
	if err != nil {
		return cliproxyexecutor.Response{}, err
	}

	translatedReq = fixGeminiImageAspectRatio(baseModel, translatedReq, "")
	translatedReq = signature.SanitizeGeminiRequestThoughtSignatures(
		translatedReq,
		"contents",
		isCompat,
	)
	respCtx := util.WithAlt(ctx, opts.Alt)
	translatedReq = helps.EnsureGeminiLeadingUserContent(translatedReq, "contents")
	translatedReq, _ = sjson.DeleteBytes(translatedReq, "tools")
	translatedReq, _ = sjson.DeleteBytes(translatedReq, "generationConfig")
	translatedReq, _ = sjson.DeleteBytes(translatedReq, "safetySettings")
	translatedReq = applyPayloadConfigWithRequest(
		e.cfg, baseModel, to.String(), from.String(), "", translatedReq,
		originalTranslated, payloadRequestedModel(opts, req.Model), payloadRequestPath(opts), opts.Headers,
		e.Identifier(),
	)
	translatedReq = signature.SanitizeGeminiRequestThoughtSignatures(translatedReq, "contents", isCompat)
	translatedReq = helps.SetStringIfDifferent(translatedReq, "model", baseModel)

	baseURL := resolveGeminiBaseURL(auth)
	endpointURL := fmt.Sprintf("%s/%s/models/%s:%s", baseURL, glAPIVersion, baseModel, "countTokens")

	requestBody := bytes.NewReader(translatedReq)

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointURL, requestBody)
	if err != nil {
		return cliproxyexecutor.Response{}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	credentialName, credentialValue := "Authorization", ""
	if apiKey != "" {
		credentialName, credentialValue = "X-Goog-Api-Key", apiKey
	} else if bearer != "" {
		credentialValue = "Bearer " + bearer
	}
	util.ApplyCredentialHeader(httpReq, credentialName, credentialValue)
	applyGeminiHeaders(httpReq, auth, opts.Headers)
	recordUpstreamRequest(ctx, e.cfg, endpointURL, httpReq.Header.Clone(), translatedReq, e.Identifier(), auth)

	httpClient := newOriginBoundHTTPClient(ctx, e.cfg, auth)
	resp, err := httpClient.Do(httpReq)
	if err != nil {
		recordAPIResponseError(ctx, e.cfg, err, resp)
		return cliproxyexecutor.Response{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	recordAPIResponseMetadata(ctx, e.cfg, resp.StatusCode, resp.Header.Clone(), resp)

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return cliproxyexecutor.Response{}, readGeminiHTTPError(ctx, e.cfg, resp)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 50<<20))
	appendAPIResponseChunk(ctx, e.cfg, data)
	if err != nil {
		err = markResponseStarted(err)
		recordAPIResponseError(ctx, e.cfg, err)
		return cliproxyexecutor.Response{}, err
	}
	count, err := checkedGeminiTokenCount(ctx, e.cfg, data, resp.Header)
	if err != nil {
		return cliproxyexecutor.Response{}, err
	}
	translated := sdktranslator.TranslateTokenCount(
		respCtx, to, cliproxyexecutor.ResponseFormatOrSource(opts), count, data,
	)
	return cliproxyexecutor.Response{Payload: translated, Headers: resp.Header.Clone()}, nil
}

// Refresh refreshes the authentication credentials (no-op for Gemini API key).
func (e *GeminiExecutor) Refresh(ctx context.Context, auth *cliproxyauth.Auth) (*cliproxyauth.Auth, error) {
	if refreshed, handled, err := refreshAuthViaHome(ctx, e.cfg, auth); handled {
		return refreshed, err
	}
	return auth, nil
}

func geminiCreds(a *cliproxyauth.Auth) (apiKey, bearer string) {
	if a == nil {
		return "", ""
	}
	if a.Attributes != nil {
		if v := a.Attributes["api_key"]; v != "" {
			apiKey = v
		}
	}
	if a.Metadata != nil {
		// TokenStorage.Token is a map that may contain access_token
		if v, ok := a.Metadata["access_token"].(string); ok && v != "" {
			bearer = v
		}
		if token, ok := a.Metadata["token"].(map[string]any); ok && token != nil {
			if v, ok2 := token["access_token"].(string); ok2 && v != "" {
				bearer = v
			}
		}
	}
	return
}

func resolveGeminiBaseURL(auth *cliproxyauth.Auth) string {
	base := glEndpoint
	if auth != nil && auth.Attributes != nil {
		if custom := strings.TrimSpace(auth.Attributes["base_url"]); custom != "" {
			base = strings.TrimRight(custom, "/")
		}
	}
	if base == "" {
		return glEndpoint
	}
	return base
}

func shouldExecuteNativeInteractions(auth *cliproxyauth.Auth, opts cliproxyexecutor.Options) bool {
	return nativeInteractionsSourceFormat(opts.SourceFormat) && isNativeInteractionsAuth(auth)
}

func nativeInteractionsSourceFormat(format sdktranslator.Format) bool {
	switch format {
	case sdktranslator.FormatInteractions,
		sdktranslator.FormatOpenAI,
		sdktranslator.FormatOpenAIResponse,
		sdktranslator.FormatClaude,
		sdktranslator.FormatGemini:
		return true
	default:
		return false
	}
}

// Gemini Interactions requires id on function_call, call_id on function_result,
// and rejects id on unrelated steps and content parts.
func sanitizeGeminiInteractionsUnsupportedInputIDs(body []byte) []byte {
	input := gjson.GetBytes(body, "input")
	if !input.IsArray() {
		return body
	}
	sanitizeItem := func(item gjson.Result, path string) {
		if item.Get("type").Str == "function_call" {
			if callID := item.Get("call_id").Str; strings.TrimSpace(callID) != "" &&
				strings.TrimSpace(item.Get("id").Str) == "" {
				body, _ = sjson.SetBytes(body, path+".id", callID)
			}
			if item.Get("call_id").Exists() {
				body, _ = sjson.DeleteBytes(body, path+".call_id")
			}
		} else if item.Get("id").Exists() {
			body, _ = sjson.DeleteBytes(body, path+".id")
		}
	}
	for i, item := range input.Array() {
		stepPath := fmt.Sprintf("input.%d", i)
		sanitizeItem(item, stepPath)
		if content := item.Get("content"); content.IsArray() {
			for j, part := range content.Array() {
				sanitizeItem(part, fmt.Sprintf("%s.content.%d", stepPath, j))
			}
		}
	}
	return body
}

func translateGeminiInteractionsRequestBody(
	ctx context.Context,
	cfg *config.Config,
	model string,
	payload []byte,
	opts cliproxyexecutor.Options,
	stream,
	isCompat bool,
) ([]byte, error) {
	if opts.SourceFormat == "" || opts.SourceFormat == sdktranslator.FormatInteractions {
		return bytes.Clone(payload), nil
	}
	return helps.TranslateRequestWithAPIKeyModelCompatibilityChecked(
		ctx,
		opts.Headers,
		cfg,
		opts.SourceFormat,
		sdktranslator.FormatInteractions,
		model,
		payload,
		stream,
		isCompat,
	)
}

func translateGeminiInteractionsRequestPair(
	ctx context.Context,
	cfg *config.Config,
	model string,
	payload []byte,
	opts cliproxyexecutor.Options,
	stream,
	isCompat bool,
) (original, working []byte, err error) {
	source := opts.OriginalRequest
	if len(source) == 0 {
		source = payload
	}
	if opts.SourceFormat == "" || opts.SourceFormat == sdktranslator.FormatInteractions {
		return bytes.Clone(source), bytes.Clone(payload), nil
	}
	return helps.TranslateRequestPairWithAPIKeyModelCompatibilityChecked(
		ctx, opts.Headers, cfg, opts.SourceFormat, sdktranslator.FormatInteractions,
		model, source, payload, stream, isCompat,
	)
}

func isNativeInteractionsAuth(auth *cliproxyauth.Auth) bool {
	if auth == nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(auth.Provider), "gemini-interactions")
}

func applyGeminiInteractionsThinking(body []byte, req cliproxyexecutor.Request) ([]byte, error) {
	return helps.ApplyThinkingWithSourcePayload(
		body,
		body,
		body,
		req.Model,
		sdktranslator.FormatInteractions.String(),
		sdktranslator.FormatInteractions.String(),
		"gemini",
		req,
	)
}

func applyGeminiInteractionsRevisionHeader(req *http.Request) {
	if req == nil {
		return
	}
	if req.Header.Get("Api-Revision") == "" {
		req.Header.Set("Api-Revision", geminiInteractionsAPIRevision)
	}
}

func applyGeminiInteractionsRequestHeaders(req *http.Request, headers http.Header) {
	if req == nil || headers == nil || req.Header.Get("Api-Revision") != "" {
		return
	}
	if revision := headers.Get("Api-Revision"); revision != "" {
		req.Header.Set("Api-Revision", revision)
	}
}

func geminiInteractionsSSEPayload(frame []byte) []byte {
	trimmed := bytes.TrimSpace(frame)
	if len(trimmed) == 0 {
		return nil
	}
	if bytes.HasPrefix(trimmed, []byte("{")) {
		return trimmed
	}
	lines := bytes.Split(frame, []byte{'\n'})
	var payload []byte
	for _, line := range lines {
		line = bytes.TrimRight(line, "\r")
		if !bytes.HasPrefix(bytes.TrimSpace(line), []byte("data:")) {
			continue
		}
		data := bytes.TrimSpace(line[bytes.Index(line, []byte("data:"))+len("data:"):])
		if len(data) == 0 || bytes.Equal(data, []byte("[DONE]")) {
			continue
		}
		if len(payload) > 0 {
			payload = append(payload, '\n')
		}
		payload = append(payload, data...)
	}
	if len(payload) == 0 {
		return nil
	}
	return payload
}

func geminiInteractionsSSEDone(frame []byte, nativeResponse bool) (bool, bool) {
	trimmed := bytes.TrimSpace(frame)
	if bytes.Equal(trimmed, []byte("[DONE]")) {
		return true, true
	}
	lines := bytes.Split(frame, []byte{'\n'})
	sawDoneEvent := false
	eventName := ""
	for _, line := range lines {
		line = bytes.TrimSpace(bytes.TrimRight(line, "\r"))
		if bytes.HasPrefix(line, []byte("event:")) {
			eventName = strings.TrimSpace(string(line[len("event:"):]))
		}
		if bytes.EqualFold(line, []byte("event: done")) {
			sawDoneEvent = true
			continue
		}
		if bytes.HasPrefix(line, []byte("data:")) {
			data := bytes.TrimSpace(line[len("data:"):])
			if bytes.Equal(data, []byte("[DONE]")) {
				return true, true
			}
		}
	}
	if sawDoneEvent {
		return true, true
	}
	payload := geminiInteractionsSSEPayload(frame)
	if !gjson.ValidBytes(payload) {
		return false, false
	}
	root := gjson.ParseBytes(payload)
	interaction := root.Get("interaction")
	if nativeResponse && eventName == "interaction.completed" && !interaction.Exists() {
		status := root.Get("status").String()
		return root.IsObject() && (status == "completed" || status == "requires_action") &&
			strings.TrimSpace(root.Get("id").String()) != "" && root.Get("steps").IsArray(), false
	}
	status := interaction.Get("status").String()
	return root.Get("event_type").String() == "interaction.completed" &&
		interaction.IsObject() && (status == "completed" || status == "requires_action") &&
		strings.TrimSpace(interaction.Get("id").String()) != "" && interaction.Get("steps").IsArray(), false
}

func applyGeminiHeaders(req *http.Request, auth *cliproxyauth.Auth, clientHeaders ...http.Header) {
	var attrs map[string]string
	if auth != nil {
		attrs = auth.Attributes
	}
	if len(clientHeaders) > 0 && clientHeaders[0] != nil {
		util.ApplyCustomHeadersFromAttrs(req, attrs, clientHeaders[0])
	} else {
		util.ApplyCustomHeadersFromAttrs(req, attrs)
	}
	if req != nil {
		req.Header.Del("Content-Length")
	}
}

func fixGeminiImageAspectRatio(modelName string, rawJSON []byte, prefix string) []byte {
	if modelName == "gemini-2.5-flash-image-preview" {
		aspectRatioResult := gjson.GetBytes(rawJSON, prefix+"generationConfig.imageConfig.aspectRatio")
		if aspectRatioResult.Exists() {
			contents := gjson.GetBytes(rawJSON, prefix+"contents")
			contentArray := contents.Array()
			if len(contentArray) > 0 {
				hasInlineData := false
			loopContent:
				for i := range contentArray {
					parts := contentArray[i].Get("parts").Array()
					for j := range parts {
						if parts[j].Get("inlineData").Exists() {
							hasInlineData = true
							break loopContent
						}
					}
				}

				if !hasInlineData {
					emptyImageBase64ed, _ := util.CreateWhiteImageBase64(aspectRatioResult.String())
					emptyImagePart := `{"inlineData":{"mime_type":"image/png","data":""}}`
					emptyImagePart, _ = sjson.Set(emptyImagePart, "inlineData.data", emptyImageBase64ed)
					newPartsJson := `[]`
					newPartsJson, _ = sjson.SetRaw(
						newPartsJson,
						"-1",
						`{"text": "Based on the following requirements, create an image within the uploaded `+
							`picture. The new content *MUST* completely cover the entire area of the `+
							`original picture, maintaining its exact proportions, and *NO* blank areas `+
							`should appear."}`,
					)
					newPartsJson, _ = sjson.SetRaw(newPartsJson, "-1", emptyImagePart)

					parts := contentArray[0].Get("parts").Array()
					for j := range parts {
						newPartsJson, _ = sjson.SetRaw(newPartsJson, "-1", parts[j].Raw)
					}

					rawJSON, _ = sjson.SetRawBytes(rawJSON, prefix+"contents.0.parts", []byte(newPartsJson))
					rawJSON, _ = sjson.SetRawBytes(
						rawJSON, prefix+"generationConfig.responseModalities", []byte(`["IMAGE", "TEXT"]`),
					)
				}
			}
			rawJSON, _ = sjson.DeleteBytes(rawJSON, prefix+"generationConfig.imageConfig")
		}
	}
	return rawJSON
}

func geminiResponseError(param *any, payloads ...[]byte) error {
	if err := sdktranslator.ResponseTranslationError(param); err != nil {
		return err
	}
	invalid := func() error {
		return markResponseStarted(
			statusErr{
				code: http.StatusBadGateway, msg: "gemini executor: invalid or failed upstream response",
			},
		)
	}
	for _, payload := range payloads {
		payload = bytes.TrimSpace(payload)
		if len(payload) == 0 {
			return invalid()
		}
		events := [][]byte{payload}
		if bytes.HasPrefix(payload, []byte("event:")) || bytes.HasPrefix(payload, []byte("data:")) {
			events = nil
			for len(payload) > 0 {
				size := sseFrameLen(payload)
				if size == 0 {
					size = len(payload)
				}
				data, present, valid := sseDataPayload(payload[:size])
				if present && len(data) > 0 {
					if !valid {
						return invalid()
					}
					events = append(events, data)
				}
				payload = payload[size:]
			}
		}
		for _, data := range events {
			data = jsonPayload(data)
			if len(data) == 0 || bytes.Equal(bytes.TrimSpace(data), []byte("[DONE]")) {
				continue
			}
			root := gjson.ParseBytes(data)
			upstreamError := root.Get("error")
			if !gjson.ValidBytes(data) || root.Get("type").String() == "response.failed" ||
				root.Get("status").String() == "failed" || root.Get("response.status").String() == "failed" ||
				root.Get("interaction.status").String() == "failed" ||
				(upstreamError.Exists() && upstreamError.Type != gjson.Null) {
				return invalid()
			}
		}
	}
	return nil
}
