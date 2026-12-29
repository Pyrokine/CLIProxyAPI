package executor

import (
	"bufio"
	"bytes"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	claudeauth "github.com/Pyrokine/CLIProxyAPI/v6/internal/auth/claude"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/buildinfo"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/cache"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/clienterror"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/logging"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/misc"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor/helps"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/signature"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/thinking"
	chatclaude "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/claude/openai/chat-completions"
	responsesclaude "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/claude/openai/responses"
	translatorcommon "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/common"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	cliproxysession "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/session"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/usage"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/andybalholm/brotli"
	"github.com/google/uuid"
	"github.com/klauspost/compress/zstd"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"github.com/gin-gonic/gin"
)

// ClaudeExecutor routes Anthropic Claude requests over the messages API.
// If api_key is unavailable on auth, it falls back to legacy via ClientAdapter.
type ClaudeExecutor struct {
	cfg                 *config.Config
	requestLogProvider  string
	oauthProfileFetcher claudeOAuthProfileFetcher
	webSearchResults    *cache.ClaudeSearchReplayCache
}

type claudeDeviceProfileContextKey struct{}

const claudeFingerprintSalt = "59cf53e54c78"

const maxClaudeResponseBytes = 50 << 20

func shouldSanitizeClaudeMessagesForUpstream(baseModel string) bool {
	return signature.ProviderFromModelName(baseModel) == signature.ProviderClaude
}

func logClaudeSignatureSanitizeReport(ctx context.Context, model string, report signature.SanitizeReport) {
	if report.DroppedBlocks == 0 && report.DroppedSignatures == 0 && report.ReplacedSignatures == 0 {
		return
	}
	fields := log.Fields{
		"component": "signature_sanitizer", "executor": "claude", "action": "sanitize_claude_messages",
		"target_provider": string(report.TargetProvider), "target_model": model, "preserved": report.Preserved,
		"dropped_blocks": report.DroppedBlocks, "dropped_signatures": report.DroppedSignatures,
		"replaced_signatures": report.ReplacedSignatures,
	}
	if len(report.Decisions) > 0 {
		decision := report.Decisions[0]
		fields["first_block_kind"] = string(decision.BlockKind)
		fields["first_detected_provider"] = string(decision.DetectedProvider)
		fields["first_reason"] = decision.Reason
	}
	logWithRequestID(ctx).WithFields(fields).Debug("claude executor: sanitized signature history before upstream")
}

func restoreClaudeResponseModel(payload []byte, model string) []byte {
	if strings.TrimSpace(model) == "" {
		return payload
	}
	if gjson.ValidBytes(payload) {
		switch gjson.GetBytes(payload, "type").String() {
		case "message":
			return helps.SetStringIfDifferent(payload, "model", model)
		case "message_start":
			return helps.SetStringIfDifferent(payload, "message.model", model)
		}
		return payload
	}
	lines := bytes.Split(payload, []byte("\n"))
	changed := false
	for index, line := range lines {
		body := jsonPayload(line)
		if gjson.GetBytes(body, "type").String() != "message_start" {
			continue
		}
		updated := helps.SetStringIfDifferent(body, "message.model", model)
		if !bytes.Equal(body, updated) {
			lines[index] = bytes.Replace(line, body, updated, 1)
			changed = true
		}
	}
	if changed {
		return bytes.Join(lines, []byte("\n"))
	}
	return payload
}

func NewClaudeExecutor(cfg *config.Config) *ClaudeExecutor {
	e := &ClaudeExecutor{cfg: cfg}
	if cfg != nil && cfg.Client.Codex.WebSearchResultCache.Enabled {
		ttl, limit, err := cfg.Client.Codex.WebSearchResultCache.Bounds()
		if err != nil {
			log.WithError(err).Warn("Claude web search replay disabled by invalid cache configuration")
		} else {
			e.webSearchResults = cache.NewClaudeSearchReplayCache(limit, ttl)
		}
	}
	return e
}

func (e *ClaudeExecutor) Identifier() string { return "claude" }

func (e *ClaudeExecutor) modelLevelCooling() bool {
	return e != nil && e.cfg != nil && e.cfg.Claude.ModelLevelCooling
}

func (e *ClaudeExecutor) upstreamRequestLogProvider() string {
	if provider := strings.TrimSpace(e.requestLogProvider); provider != "" {
		return provider
	}
	return e.Identifier()
}

// PrepareRequest injects Claude credentials into the outgoing HTTP request.
func (e *ClaudeExecutor) PrepareRequest(req *http.Request, auth *cliproxyauth.Auth) error {
	if req == nil {
		return nil
	}
	apiKey, _ := claudeCreds(auth)
	useAPIKey := !claudeCredentialUsesOAuth(auth, apiKey)
	isAnthropicBase := helps.IsAnthropicUpstreamURL(req.URL)
	if isAnthropicBase && useAPIKey {
		util.ApplyCredentialHeader(req, "X-Api-Key", apiKey)
	} else {
		bearer := ""
		if strings.TrimSpace(apiKey) != "" {
			bearer = "Bearer " + apiKey
		}
		util.ApplyCredentialHeader(req, "Authorization", bearer)
	}
	var attrs map[string]string
	if auth != nil {
		attrs = auth.Attributes
	}
	util.ApplyCustomHeadersFromAttrs(req, attrs)
	enforceDeepSeekAnthropicHeaders(req, apiKey)
	return nil
}

// HttpRequest injects Claude credentials into the request and executes it.
func (e *ClaudeExecutor) HttpRequest(ctx context.Context, auth *cliproxyauth.Auth, req *http.Request) (
	*http.Response,
	error,
) {
	if req == nil {
		return nil, fmt.Errorf("claude executor: request is nil")
	}
	if ctx == nil {
		ctx = req.Context()
	}
	httpReq := req.WithContext(ctx)
	if err := e.PrepareRequest(httpReq, auth); err != nil {
		return nil, err
	}
	httpClient := newClaudeUtlsHTTPClient(ctx, e.cfg, auth, 0)
	return e.doClaudeUpstreamRequest(httpClient, httpReq, nil)
}

// claudeRequest holds the prepared artifacts from prepareClaudeRequest.
type claudeRequest struct {
	apiKey                   string
	to, responseFormat       sdktranslator.Format
	translationStream        bool // whether the upstream response uses SSE
	upstreamBody             []byte
	bodyForTranslation       []byte
	oauthToolNamesReverseMap map[string]string
	thread                   *claudeThreadResponse
	diagnosticsState         claudeDiagnosticsRequestState
	advisorState             *claudeAdvisorRequestState
	webSearchReplay          *claudeWebSearchReplay
	fastRequest              bool
	thinkingReplayScope      claudeThinkingReplayScope
	httpReq                  *http.Request
	reporter                 *usageReporter
}

type claudeUpstreamHTTPError struct {
	cause error
}

func (e claudeUpstreamHTTPError) Error() string {
	if e.cause == nil {
		return ""
	}
	return e.cause.Error()
}

func (e claudeUpstreamHTTPError) StatusCode() int {
	type statusCoder interface {
		StatusCode() int
	}
	if cause, ok := e.cause.(statusCoder); ok {
		return cause.StatusCode()
	}
	return 0
}

//goland:noinspection GoUnnecessarilyExportedIdentifiers
func (e claudeUpstreamHTTPError) Unwrap() error {
	return e.cause
}

type claudeUpstreamSSEError struct {
	statusErr
	errorType string
}

//goland:noinspection GoUnnecessarilyExportedIdentifiers
func (e claudeUpstreamSSEError) Unwrap() error {
	return e.statusErr
}

func (e claudeUpstreamSSEError) rejectsReplayState() bool {
	switch strings.ToLower(strings.TrimSpace(e.errorType)) {
	case "invalid_request_error", "bad_request_error":
		return true
	default:
		return false
	}
}

type claudeStreamOutcome uint8

const (
	claudeStreamOutcomeIncomplete claudeStreamOutcome = iota
	claudeStreamOutcomeComplete
	claudeStreamOutcomeUpstreamError
	claudeStreamOutcomeValidationFailure
	claudeStreamOutcomeReadFailure
	claudeStreamOutcomeCanceled
)

type claudeStreamObserver interface {
	ObserveClaudeSSELine([]byte)
	FinishClaudeStream(claudeStreamOutcome)
}

type claudeStreamingValidator struct {
	refusal         *statusErr
	contentBlocks   map[int64]bool
	responses       bool
	hasData         bool
	hasMessageStart bool
	hasMessageDelta bool
	hasMessageStop  bool
}

func (v *claudeStreamingValidator) observe(line []byte) error {
	line = bytes.TrimSpace(line)
	if len(line) == 0 || !bytes.HasPrefix(line, []byte("data:")) {
		return nil
	}
	payload := bytes.TrimSpace(line[len("data:"):])
	if len(payload) == 0 || bytes.Equal(payload, []byte("[DONE]")) {
		return nil
	}
	v.hasData = true
	if !gjson.ValidBytes(payload) {
		return statusErr{code: http.StatusBadGateway, msg: "claude executor: upstream returned malformed stream data"}
	}
	root := gjson.ParseBytes(payload)
	switch root.Get("type").String() {
	case "error":
		errorType := strings.TrimSpace(root.Get("error.type").String())
		message := strings.TrimSpace(root.Get("error.message").String())
		if message == "" {
			message = errorType
		}
		if message == "" {
			message = "unknown upstream error"
		}
		upstream := newUpstreamStatusErr(http.StatusBadGateway, payload, nil)
		if !upstream.IsRequestScoped() {
			upstream.msg = "claude executor: upstream returned error event: " + message
		}
		failure := claudeUpstreamSSEError{statusErr: upstream, errorType: errorType}
		if upstream.IsRequestScoped() && v.hasMessageStart {
			return acceptedRequestError{responseStartedError{cause: failure}}
		}
		return failure
	case "message_start":
		if v.hasMessageStart || v.hasMessageDelta || v.hasMessageStop {
			return statusErr{
				code: http.StatusBadGateway, msg: "claude executor: duplicate or out-of-order message_start",
			}
		}
		message := root.Get("message")
		if strings.TrimSpace(message.Get("id").String()) == "" ||
			strings.TrimSpace(message.Get("model").String()) == "" {
			return statusErr{
				code: http.StatusBadGateway,
				msg:  "claude executor: upstream stream message_start is missing id or model",
			}
		}
		v.hasMessageStart = true
	case "content_block_start", "content_block_delta", "content_block_stop":
		indexValue := root.Get("index")
		index := indexValue.Int()
		valid := v.hasMessageStart && !v.hasMessageDelta && !v.hasMessageStop &&
			indexValue.Type == gjson.Number && index >= 0 && indexValue.Float() == float64(index)
		if valid {
			switch root.Get("type").String() {
			case "content_block_start":
				_, exists := v.contentBlocks[index]
				valid = !exists
				if valid {
					if v.contentBlocks == nil {
						v.contentBlocks = make(map[int64]bool)
					}
					v.contentBlocks[index] = true
				}
			case "content_block_delta":
				valid = v.contentBlocks[index]
			case "content_block_stop":
				valid = v.contentBlocks[index]
				if valid {
					v.contentBlocks[index] = false
				}
			}
		}
		if !valid {
			return statusErr{code: http.StatusBadGateway, msg: "claude executor: invalid content block lifecycle"}
		}
	case "message_delta", "message_stop":
		if root.Get("type").Str == "message_delta" {
			delta := root.Get("delta")
			if refusal := claudePolicyRefusal(delta, v.responses); refusal != nil {
				if !v.responses || delta.Get("stop_reason").Str != "refusal" {
					return acceptedRequestError{
						responseStartedError{cause: claudeUpstreamSSEError{statusErr: *refusal}},
					}
				}
				v.refusal = refusal
			}
		}
		for _, open := range v.contentBlocks {
			if open {
				return statusErr{
					code: http.StatusBadGateway, msg: "claude executor: message completed with an open content block",
				}
			}
		}
		if root.Get("type").String() == "message_delta" {
			v.hasMessageDelta = true
		} else {
			v.hasMessageStop = true
		}
	}
	return nil
}

func claudePolicyRefusal(message gjson.Result, responses bool) *statusErr {
	if responses && message.Get("stop_reason").Str == "refusal" {
		return &statusErr{code: http.StatusBadRequest, msg: "Claude declined the request", requestScoped: true}
	}
	details := message.Get("stop_details")
	if !details.IsObject() {
		return nil
	}
	category := strings.ToLower(strings.TrimSpace(details.Get("category").Str))
	policyCategory := false
	switch category {
	case "cyber", "bio", "frontier_llm", "reasoning_extraction", "general_harms":
		policyCategory = true
	}
	explanation := strings.TrimSpace(details.Get("explanation").Str)
	if details.Get("type").Str != "refusal" && !policyCategory &&
		!(message.Get("stop_reason").Str == "refusal" && explanation != "") {
		return nil
	}
	text := "Claude declined the request under its content policy"
	if explanation != "" {
		text += ": " + logging.SafeDiagnosticForLog(explanation)
	}
	err := statusErr{code: http.StatusBadRequest, msg: text, requestScoped: true}
	return &err
}

func (v *claudeStreamingValidator) finish() error {
	if !v.hasData {
		return statusErr{code: http.StatusBadGateway, msg: "claude executor: upstream returned empty stream response"}
	}
	if !v.hasMessageStart {
		return statusErr{
			code: http.StatusBadGateway, msg: "claude executor: upstream stream response is missing message_start",
		}
	}
	if !v.hasMessageDelta && !v.hasMessageStop {
		return statusErr{
			code: http.StatusBadGateway,
			msg:  "claude executor: upstream stream response ended before message completion",
		}
	}
	if !v.hasMessageStop {
		return statusErr{
			code: http.StatusBadGateway,
			msg:  "claude executor: upstream stream response is missing message_stop",
		}
	}
	return nil
}

func normalizeClaudeSSEFrame(frame []byte) []byte {
	count, standalone := 0, true
	for line := range bytes.Lines(frame) {
		if data, ok := bytes.CutPrefix(bytes.TrimSpace(line), dataTag); ok {
			count++
			data = bytes.TrimSpace(data)
			standalone = standalone && (gjson.ValidBytes(data) || bytes.Equal(data, []byte("[DONE]")))
		}
	}
	if count < 2 || standalone {
		// Some compatible upstreams emit one complete JSON event per line without separators.
		return frame
	}
	payload, _, valid := sseDataPayload(frame)
	if !valid {
		for line := range bytes.Lines(frame) {
			if data, ok := bytes.CutPrefix(bytes.TrimSpace(line), dataTag); ok {
				data = bytes.TrimSpace(data)
				if len(data) > 0 && !gjson.ValidBytes(data) && !bytes.Equal(data, []byte("[DONE]")) {
					return line
				}
			}
		}
		return frame
	}
	var normalized bytes.Buffer
	written := false
	for line := range bytes.Lines(frame) {
		if bytes.HasPrefix(bytes.TrimSpace(line), dataTag) {
			if !written {
				normalized.WriteString("data: ")
				normalized.Write(bytes.ReplaceAll(payload, []byte("\n"), []byte(" ")))
				normalized.WriteByte('\n')
				written = true
			}
			continue
		}
		normalized.Write(line)
	}
	return normalized.Bytes()
}

func consumeClaudeStream(
	ctx context.Context,
	cfg *config.Config,
	body io.Reader,
	out chan cliproxyexecutor.StreamChunk,
	reporter *usageReporter,
	restoreOAuthToolNames bool,
	oauthCancellation bool,
	reverseMap map[string]string,
	fastRequest bool,
	statusCode int,
	responses bool,
	transform func([]byte) ([][]byte, error),
	observer claudeStreamObserver,
	threads ...*claudeThreadResponse,
) {
	var gate claudeThreadStream
	if len(threads) > 0 {
		gate.response = threads[0]
	}
	var streamUsage claudeStreamUsageBuffer
	outcome := claudeStreamOutcomeIncomplete
	defer func() {
		if observer != nil {
			observer.FinishClaudeStream(outcome)
		}
		publishCtx := ctx
		if outcome == claudeStreamOutcomeComplete {
			publishCtx = context.WithoutCancel(ctx)
		}
		if !streamUsage.publish(publishCtx, reporter) {
			reporter.ensurePublished(publishCtx)
		}
	}()

	validator := &claudeStreamingValidator{responses: responses}
	terminalDelivered := false
	scanner := bufio.NewScanner(body)
	scanner.Buffer(nil, maxClaudeResponseBytes)
	scanner.Split(scanSSEFrame)
stream:
	for scanner.Scan() {
		frame := scanner.Bytes()
		appendAPIResponseChunk(ctx, cfg, frame)
		for line := range bytes.Lines(normalizeClaudeSSEFrame(frame)) {
			line = bytes.TrimRight(line, "\r\n")
			observeResponseTokenEvent(ctx, line)
			if observer != nil {
				observer.ObserveClaudeSSELine(line)
			}
			streamUsage.observe(line)
			if errValidate := validator.observe(line); errValidate != nil {
				if _, ok := errors.AsType[claudeUpstreamSSEError](errValidate); ok {
					outcome = claudeStreamOutcomeUpstreamError
				} else {
					outcome = claudeStreamOutcomeValidationFailure
				}
				errValidate = wrapClaudeFastRequestError(
					fastRequest, statusCode, gate.response.afterResponse(errValidate),
				)
				sendClaudeStreamError(ctx, cfg, out, reporter, &streamUsage, errValidate)
				return
			}
			reporter.observeResponseModel(line)
			if restoreOAuthToolNames {
				restoredLine, errRestore := restoreClaudeOAuthToolNamesFromStreamLine(line, reverseMap)
				if errRestore != nil {
					outcome = claudeStreamOutcomeValidationFailure
					errRestore = fmt.Errorf("restore Claude OAuth tool name from streaming response: %w", errRestore)
					errRestore = wrapClaudeFastRequestError(
						fastRequest, statusCode, gate.response.afterResponse(errRestore),
					)
					sendClaudeStreamError(ctx, cfg, out, reporter, &streamUsage, errRestore)
					return
				}
				line = restoredLine
			}
			payloads, errTranslate := transform(bytes.Clone(line))
			if errTranslate == nil && validator.refusal == nil {
				payloads, errTranslate = gate.forward(ctx, validator, line, payloads)
			}
			if errTranslate != nil {
				outcome = claudeStreamOutcomeValidationFailure
				errTranslate = wrapClaudeFastRequestError(
					fastRequest, statusCode, gate.response.afterResponse(errTranslate),
				)
				sendClaudeStreamError(ctx, cfg, out, reporter, &streamUsage, errTranslate)
				return
			}
			if ctx.Err() != nil || !sendStreamPayloads(ctx, out, payloads) {
				if errStream := scannerOrContextError(ctx, scanner); errStream != nil {
					canceled := false
					if cancelErr := newClaudeOAuthCancellationError(
						ctx, oauthCancellation, errStream,
					); cancelErr != nil {
						errStream = cancelErr
						canceled = true
					} else {
						errStream = wrapClaudeFastRequestError(
							fastRequest, statusCode, gate.response.afterResponse(errStream),
						)
					}
					recordAPIResponseError(ctx, cfg, errStream)
					streamUsage.publishFailure(ctx, reporter, errStream)
					if canceled {
						sendClaudeCancellationResult(out, errStream)
					}
				}
				outcome = claudeStreamOutcomeCanceled
				return
			}
			if validator.hasMessageStop && ((len(payloads) > 0 && bytes.HasSuffix(
				payloads[len(payloads)-1], []byte("\n\n"),
			)) || len(bytes.TrimSpace(line)) == 0) {
				terminalDelivered = true
				break stream
			}
		}
	}
	if errScan := scanner.Err(); errScan != nil && !terminalDelivered {
		if ctx != nil && ctx.Err() != nil {
			outcome = claudeStreamOutcomeCanceled
		} else {
			outcome = claudeStreamOutcomeReadFailure
		}
		if cancelErr := newClaudeOAuthCancellationError(ctx, oauthCancellation, errScan); cancelErr != nil {
			errScan = cancelErr
			recordAPIResponseError(ctx, cfg, errScan)
			streamUsage.publishFailure(ctx, reporter, errScan)
			sendClaudeCancellationResult(out, errScan)
			return
		}
		errScan = wrapClaudeFastRequestError(fastRequest, statusCode, gate.response.afterResponse(errScan))
		sendClaudeStreamError(ctx, cfg, out, reporter, &streamUsage, errScan)
		return
	}
	errValidate := validator.finish()
	if errValidate == nil && gate.response != nil && !terminalDelivered {
		errValidate = invalidClaudeThreadResponse()
	}
	if errValidate != nil {
		outcome = claudeStreamOutcomeIncomplete
		errValidate = wrapClaudeFastRequestError(fastRequest, statusCode, gate.response.afterResponse(errValidate))
		sendClaudeStreamError(ctx, cfg, out, reporter, &streamUsage, errValidate)
		return
	}
	if validator.refusal != nil {
		outcome = claudeStreamOutcomeUpstreamError
		streamUsage.publishFailure(ctx, reporter, *validator.refusal)
		return
	}
	outcome = claudeStreamOutcomeComplete
}

func sendClaudeCancellationResult(out chan cliproxyexecutor.StreamChunk, err error) {
	timer := time.NewTimer(100 * time.Millisecond)
	defer timer.Stop()
	select {
	case out <- cliproxyexecutor.StreamChunk{Err: err}:
	case <-timer.C:
	}
}

func sendClaudeStreamError(
	ctx context.Context,
	cfg *config.Config,
	out chan<- cliproxyexecutor.StreamChunk,
	reporter *usageReporter,
	streamUsage *claudeStreamUsageBuffer,
	err error,
) {
	recordAPIResponseError(ctx, cfg, err)
	streamUsage.publishFailure(ctx, reporter, err)
	_ = sendStreamChunk(ctx, out, cliproxyexecutor.StreamChunk{Err: err})
}

func claudePayloadRuleSource(from sdktranslator.Format, original, translated []byte) []byte {
	var budgetFields []string
	switch from {
	case sdktranslator.FormatOpenAI:
		budgetFields = []string{"max_tokens", "max_completion_tokens"}
	case sdktranslator.FormatOpenAIResponse:
		budgetFields = []string{"max_output_tokens"}
	case sdktranslator.FormatGemini:
		budgetFields = []string{
			"generationConfig.maxOutputTokens",
			"generationConfig.max_output_tokens",
			"generation_config.maxOutputTokens",
			"generation_config.max_output_tokens",
		}
	default:
		return translated
	}
	for _, field := range budgetFields {
		if value := gjson.GetBytes(original, field); value.Type == gjson.Number && value.Int() > 0 &&
			!strings.ContainsAny(value.Raw, ".eE") {
			return translated
		}
	}
	// A translation default supplies the wire budget but does not override payload.default.
	if source, err := sjson.DeleteBytes(translated, "max_tokens"); err == nil {
		return source
	}
	return translated
}

func (e *ClaudeExecutor) claudeConversationContext(
	ctx context.Context, from sdktranslator.Format, auth *cliproxyauth.Auth, model, apiKey string,
	confirmed, enableTools bool,
) context.Context {
	policy, settings := resolveClaudeWirePolicy(e.cfg, auth, apiKey, confirmed)
	_, legacy := claudeLegacySystemReminderModels[claudeCanonicalModel(model)]
	if legacy || !policy.Cloak || settings.strictMode || rebuildMidSystemMessageEnabled(e.cfg, auth) {
		return ctx
	}
	if from == sdktranslator.FormatOpenAI {
		return chatclaude.WithMidSessionSystem(ctx)
	}
	return responsesclaude.WithMidConversation(ctx, enableTools && !isClaudeSonnet5Model(model))
}

// prepareClaudeRequest builds the translated, cloaked, and header-enriched HTTP request
// shared by Execute and ExecuteStream. The downstream response format determines
// whether Execute requests Claude SSE, while ExecuteStream always forces SSE.
func (e *ClaudeExecutor) prepareClaudeRequest(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
	forceStream bool,
) (*claudeRequest, error) {
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	provider := e.upstreamRequestLogProvider()

	apiKey, baseURL := claudeCreds(auth)
	if baseURL == "" {
		baseURL = "https://api.anthropic.com"
	}
	fingerprint := resolveClaudeFingerprintPolicy(e.cfg, auth, apiKey)

	reporter := newUsageReporter(ctx, e, baseModel, auth)
	ctx = reporter.withContext(ctx)
	reporter.provider = provider
	from := opts.SourceFormat
	responseFormat := cliproxyexecutor.ResponseFormatOrSource(opts)
	to := sdktranslator.FromString("claude")
	upstreamStream := forceStream || responseFormat != to
	isCompat := helps.APIKeyModelIsCompat(req)
	thread, err := e.claudeThreadForRequest(ctx, auth, req, opts, baseURL, isCompat)
	if err != nil {
		return nil, err
	}
	threadContinuation := false
	var oauthToolNamesReverseMap map[string]string
	if thread != nil && thread.Request.PreviousID != "" {
		threadContinuation = true
		oauthToolNamesReverseMap = thread.Aliases
	}

	originalPayloadSource := req.Payload
	if len(opts.OriginalRequest) > 0 {
		originalPayloadSource = opts.OriginalRequest
	}
	originalPayload := originalPayloadSource
	if provider == "claude" && sourceFormatEqual(from, sdktranslator.FormatClaude) {
		if speed := gjson.GetBytes(originalPayload, "speed"); speed.Type == gjson.String {
			reporter.requestSpeed = strings.TrimSpace(speed.String())
		}
	}
	incomingHeaders, claudeCodeDetection := detectIncomingClaudeCodeRequest(
		ctx,
		opts.Headers,
		originalPayload,
		false,
		e.cfg,
	)
	confirmedClaudeCode := claudeCodeDetection.Confirmed
	if helps.ClaudeDeviceProfileStabilizationEnabled(e.cfg) && confirmedClaudeCode {
		profile, errProfile := helps.ResolveClaudeDeviceProfileRequired(ctx, auth, apiKey, incomingHeaders, e.cfg)
		if errProfile != nil {
			return nil, errProfile
		}
		ctx = context.WithValue(ctx, claudeDeviceProfileContextKey{}, profile)
	}
	claudeSessionID := ""
	if fingerprint.ProfileClaudeCodeCLI {
		claudeSessionID = helps.ClaudeAgentSessionUUIDForRequest(
			incomingHeaders,
			originalPayload,
			req.Payload,
			confirmedClaudeCode,
			claudeDiagnosticsCredentialIdentity(auth),
			opts.Metadata,
			req.Metadata,
		)
	}
	if responseFormat == sdktranslator.FormatOpenAIResponse {
		ctx = e.withNativeToolSearch(ctx, auth, req, opts)
	}
	translationCtx, outputFormat := e.claudeOutputFormatContext(
		ctx, from, baseModel, apiKey, baseURL, auth, isCompat,
	)
	if outputFormat != nil {
		translationCtx = e.claudeConversationContext(
			translationCtx, from, auth, baseModel, apiKey, confirmedClaudeCode, true,
		)
	}
	originalTranslated, body, err := helps.TranslateRequestPairWithAPIKeyModelCompatibilityChecked(
		translationCtx, opts.Headers, e.cfg, from, to, baseModel, originalPayload, req.Payload, upstreamStream,
		isCompat, &req,
	)
	if err != nil {
		return nil, err
	}
	upstreamModel := baseModel
	if e.requestLogProvider == "kimi" || e.requestLogProvider == "kimi-ai" {
		upstreamModel = normalizeKimiUpstreamModel(baseModel)
	}
	body = helps.SetStringIfDifferent(body, "model", upstreamModel)
	body = helps.NormalizeClaudeToolCallIDs(body)
	preThinkingErr := claudeSonnet55ThinkingError(body)
	if isClaudeFableModel(upstreamModel) || isClaudeHaiku55Model(upstreamModel) {
		preThinkingErr = nil
		if sourceFormatEqual(from, sdktranslator.FormatClaude) {
			_, preThinkingErr = normalizeClaudeThinkingRequest(body, isCompat)
		}
	}

	requestedBetweenTools := gjson.GetBytes(body, "thinking.type").String() == "between_tools"
	body, err = helps.ApplyThinkingWithSourcePayload(
		body, req.Payload, originalPayloadSource, req.Model, from.String(), to.String(), provider, req,
	)
	if err != nil {
		return nil, err
	}
	generatedSonnetDisable := isClaudeSonnet55Model(upstreamModel) && !requestedBetweenTools &&
		gjson.GetBytes(body, "thinking.type").String() == "between_tools"
	if rebuildMidSystemMessageEnabled(e.cfg, auth) {
		body = rebuildMidSystemMessagesToTopLevel(body)
	}

	// Apply cloaking (system prompt injection, fake user ID, sensitive word obfuscation)
	// based on client type and configuration.
	explicitCacheMode := isExplicitPromptCacheMode(originalPayload, req.Payload, body)
	bodyBeforeCloaking := body
	initialProbeOrHelper := helps.IsClaudeProbeOrHelperRequest(bodyBeforeCloaking)
	var cloaked bool
	body, cloaked, err = applyCloaking(
		ctx,
		e.cfg,
		auth,
		body,
		baseModel,
		apiKey,
		confirmedClaudeCode,
		explicitCacheMode,
	)
	if err != nil {
		return nil, err
	}
	systemPlacementState := captureClaudeCodeSystemPlacement(bodyBeforeCloaking, body, cloaked)
	fableState := captureClaudeCodeFableState(
		bodyBeforeCloaking,
		body,
		cloaked,
	)

	diagnosticsState := claudeDiagnosticsRequestState{}
	contextManagementState := claudeCodeContextManagementState{
		eligible:    thread == nil && cloaked && isAnthropicUpstreamBase(baseURL),
		callerOwned: gjson.GetBytes(body, "context_management").Exists(),
	}
	if contextManagementState.eligible {
		body, contextManagementState.automaticallyInjected = injectClaudeCodeContextManagement(body)
	}

	body = disableThinkingIfToolChoiceForced(body)
	body = reconcileClaudeCodeContextManagement(body, contextManagementState)
	if !isCompat && isAnthropicUpstreamBase(baseURL) {
		body = signature.StripEmptyClaudeTextBlocks(body)
	}

	requestedModel := payloadRequestedModel(opts, req.Model)
	originalTranslated = claudePayloadRuleSource(from, originalPayload, originalTranslated)
	originalTranslated, err = stripPromptCacheOptions(originalTranslated)
	if err != nil {
		return nil, fmt.Errorf("remove Claude prompt cache options: %w", err)
	}
	body, err = stripPromptCacheOptions(body)
	if err != nil {
		return nil, fmt.Errorf("remove Claude prompt cache options: %w", err)
	}
	var touchedPayloadPaths map[string]bool
	body, touchedPayloadPaths = applyPayloadConfigWithRequestTracked(
		e.cfg,
		baseModel,
		to.String(),
		from.String(),
		"",
		body,
		originalTranslated,
		requestedModel,
		payloadRequestPath(opts), opts.Headers, e.Identifier(),
		"context_management", "diagnostics", "system", "messages", "max_tokens", "output_config", "tools",
		"betas", "fallbacks", "thinking.type", "thinking.budget_tokens", "thinking.display", "thinking",
		translatorcommon.ClaudeOutputFormatPath,
	)

	if err := bindFinalModelContext(&req, auth, opts, gjson.GetBytes(body, "model").String()); err != nil {
		return nil, err
	}
	contextManagementState.payloadRuleTouched = touchedPayloadPaths["context_management"]
	body = reconcileClaudeCodeSystemPlacementAfterPayload(body, systemPlacementState)
	body, err = e.reconcileClaudeOutputFormat(
		body, outputFormat, touchedPayloadPaths, auth, apiKey, cloaked, confirmedClaudeCode,
	)
	if err != nil {
		return nil, err
	}
	isProbeOrHelper := helps.IsClaudeProbeOrHelperRequest(body)
	if initialProbeOrHelper &&
		!touchedPayloadPaths["system"] &&
		!touchedPayloadPaths["messages"] &&
		!touchedPayloadPaths["max_tokens"] &&
		!touchedPayloadPaths["output_config"] &&
		!touchedPayloadPaths["tools"] {
		isProbeOrHelper = true
	}
	body = reconcileClaudeCodeFableModelAfterPayload(
		body,
		fableState,
		touchedPayloadPaths,
		cloaked,
		isProbeOrHelper,
	)

	finalModel := gjson.GetBytes(body, "model").String()
	if generatedSonnetDisable && !isClaudeSonnet55Model(finalModel) && !touchedPayloadPaths["thinking.type"] &&
		gjson.GetBytes(body, "thinking.type").String() == "between_tools" {
		body = helps.SetStringIfDifferent(body, "thinking.type", "disabled")
	}
	_, compacting := ctx.Value(claudeCompactionSummaryContextKey{}).(antigravityCompactionRequestContext)
	if e.cfg != nil && e.cfg.Claude.ServerSideFallback && provider == "claude" && cloaked &&
		isAnthropicUpstreamBase(baseURL) && !isCompat && !isProbeOrHelper && !claudeCodeDetection.HelperProfile &&
		thread == nil && !compacting && !touchedPayloadPaths["fallbacks"] && !gjson.GetBytes(
		body, "fallbacks",
	).Exists() {
		var fallback string
		switch {
		case isClaudeOpus55Model(finalModel):
			fallback = `[{"model":"claude-opus-4-8"}]`
		case claudeCanonicalModel(finalModel) == "claude-fable-5-1",
			claudeCanonicalModel(finalModel) == "claude-mythos-5-1":
			fallback = `[{"model":"claude-opus-5"}]`
		}
		if fallback != "" {
			body, err = sjson.SetRawBytes(body, "fallbacks", []byte(fallback))
			if err != nil {
				return nil, fmt.Errorf("set Claude server-side fallback: %w", err)
			}
		}
	}
	if err := e.validateNativeToolSearchModel(ctx, baseModel, req, body); err != nil {
		return nil, err
	}
	// 通用思考转换会将显式禁用和手动预算改为 effort，原生请求按最终型号校验调用方的设置
	if !isCompat && isClaude56Model(finalModel) && sourceFormatEqual(from, sdktranslator.FormatClaude) {
		if err := claude56ThinkingError(finalModel, req.Payload, touchedPayloadPaths); err != nil {
			return nil, err
		}
	}
	if (isClaudeSonnet55Model(finalModel) || isClaudeFableModel(finalModel) || isClaudeHaiku55Model(finalModel)) &&
		!touchedPayloadPaths["thinking.type"] && preThinkingErr != nil {
		return nil, preThinkingErr
	}
	body, err = normalizeClaudeThinkingRequest(body, isCompat)
	if err != nil {
		return nil, err
	}
	// Disable thinking if tool_choice forces tool use (Anthropic API constraint)
	body = disableThinkingIfToolChoiceForced(body)
	body = reconcileClaudeCodeContextManagement(body, contextManagementState)
	body = normalizeClaudeSamplingForUpstream(body, confirmedClaudeCode, isCompat)

	var thinkingReplayScope claudeThinkingReplayScope
	if sourceFormatEqual(from, sdktranslator.FormatClaude) {
		replayReq := req
		replayReq.Model = gjson.GetBytes(body, "model").String()
		replayReq.Payload = body
		if provider == "kimi" || provider == "kimi-ai" ||
			auth != nil && strings.EqualFold(strings.TrimSpace(auth.Provider), "kimi") {
			replayReq, thinkingReplayScope, err = prepareKimiThinkingReplayRequest(ctx, auth, replayReq, opts)
			if err != nil {
				return nil, err
			}
		} else {
			replayReq, thinkingReplayScope = prepareClaudeThinkingReplayRequest(ctx, auth, replayReq, opts)
		}
		body = replayReq.Payload
	}

	body, webSearchReplay, err := e.prepareClaudeWebSearchReplay(ctx, auth, req, opts, apiKey, baseURL, body)
	if err != nil {
		return nil, err
	}
	body, advisorState, err := prepareClaudeAdvisorRequest(ctx, auth, req, opts, apiKey, baseURL, body, true)
	if err != nil {
		return nil, err
	}

	explicitCacheMode = explicitCacheMode || isExplicitPromptCacheMode(body)
	cpaOwnsCacheControl := !explicitCacheMode && shouldEnsureCacheControl(
		body,
		cloaked,
		confirmedClaudeCode,
	)
	cacheRuleSource := []byte(`{}`)
	for _, section := range []string{"system", "messages", "tools"} {
		if touchedPayloadPaths[section] {
			if value := gjson.GetBytes(body, section); value.Exists() {
				cacheRuleSource, err = sjson.SetRawBytes(cacheRuleSource, section, []byte(value.Raw))
				if err != nil {
					return nil, fmt.Errorf("preserve Claude payload cache controls: %w", err)
				}
			}
		}
	}
	if cpaOwnsCacheControl {
		body = ensureCacheControl(body, touchedPayloadPaths["system"])
	}

	// Enforce Anthropic's cache_control block limit (max 4 breakpoints per request).
	// Cloaking and ensureCacheControl may push the total over 4 when the client
	// (e.g. Amp CLI) already sends multiple cache_control blocks.
	body = enforceCacheControlLimit(body, 4)

	billingFallbackAdded := false
	if !threadContinuation && cloaked && fingerprint.ProfileClaudeCodeCLI && !isProbeOrHelper &&
		claudeCCHSigningEnabled(
			apiKey, fingerprint.ProfileClaudeCodeCLI, baseURL,
		) && claudeBodyNeedsBillingFallback(body) {
		if billing := gjson.GetBytes(body, "system.0.text").String(); !strings.HasPrefix(
			billing, "x-anthropic-billing-header:",
		) {
			fallback := generateClaudeBillingHeader(
				true, helps.DefaultClaudeVersion(e.cfg), claudeBillingFingerprintMessageText(body),
				"cli", getClaudeWorkloadFromContext(ctx),
			)
			body, err = prependClaudeBillingSystemBlock(body, fallback)
			if err != nil {
				return nil, err
			}
			billingFallbackAdded = true
		}
	}
	isSubagent := helps.IsClaudeSubagentRequest(incomingHeaders, body)
	if !threadContinuation && cloaked && fingerprint.ProfileClaudeCodeCLI && isSubagent && !isProbeOrHelper {
		body = injectClaudeSubagentBillingTag(body)
	}
	subagent1h := isSubagent && helps.ClaudeSubagentRequests1h(incomingHeaders, body)
	if cpaOwnsCacheControl {
		ttl := "5m"
		if fingerprint.ProfileClaudeCodeCLI && (!isSubagent || subagent1h) && !isProbeOrHelper {
			ttl = claudeCloakCacheTTL(e.cfg, auth)
		}
		body = upgradeClaudeCacheControlTTL(body, ttl, bodyBeforeCloaking, cacheRuleSource)
	}
	if isAnthropicUpstreamBase(baseURL) {
		body, err = normalizeClaudeCacheScope(body)
		if err != nil {
			return nil, err
		}
	}
	// Payload rules may rewrite stream. Keep the request body, transport headers,
	// response parser, and downstream response format on one authority.
	streamField := gjson.GetBytes(body, "stream")
	if !claudeCodeDetection.HelperProfile || streamField.Exists() || upstreamStream {
		body = helps.SetBoolIfDifferent(body, "stream", upstreamStream)
	}

	// Fill an omitted max_tokens from the final model metadata.
	body = capMaxTokens(body, gjson.GetBytes(body, "model").String())
	body = signature.StripCodexCommentaryMarkers(body)
	if shouldSanitizeClaudeMessagesForUpstream(baseModel) || isCompat {
		var report signature.SanitizeReport
		body, report = signature.SanitizeClaudeMessagesForClaudeUpstream(body, baseModel, isCompat)
		logClaudeSignatureSanitizeReport(ctx, baseModel, report)
	}

	wirePolicy, _ := resolveClaudeWirePolicy(e.cfg, auth, apiKey, confirmedClaudeCode)
	if profile, resolved := ctx.Value(claudeDeviceProfileContextKey{}).(helps.ClaudeDeviceProfile); resolved &&
		isAnthropicUpstreamBase(baseURL) && !wirePolicy.ExplicitNever && !touchedPayloadPaths["system"] {
		body, err = stabilizeClaudeBillingVersion(body, originalPayload, profile)
		if err != nil {
			return nil, fmt.Errorf("stabilize Claude billing version: %w", err)
		}
	}
	if cloaked || confirmedClaudeCode && fingerprint.ProfileClaudeCodeCLI && isAnthropicUpstreamBase(baseURL) &&
		!claudeCodeDetection.HelperProfile && !wirePolicy.ExplicitNever {
		hasExecutionMetadata := false
		for _, metadata := range []map[string]any{opts.Metadata, req.Metadata} {
			if value, ok := metadata[cliproxyexecutor.ExecutionSessionMetadataKey].(string); ok &&
				strings.TrimSpace(value) != "" {
				hasExecutionMetadata = true
				break
			}
		}
		if isProbeOrHelper {
			body = helps.StripClaudeBillingTags(body)
		} else if fingerprint.ProfileClaudeCodeCLI && !threadContinuation {
			continuityBody := bodyBeforeCloaking
			if initialProbeOrHelper {
				continuityBody = body
			}
			caller := usage.APIKeyIdentityFromContext(ctx)
			if caller == "" {
				caller = metadataString(opts.Metadata, cliproxyexecutor.CallerScopeMetadataKey)
			}
			if caller == "" {
				caller = metadataString(req.Metadata, cliproxyexecutor.CallerScopeMetadataKey)
			}
			body, diagnosticsState = prepareClaudeContinuity(
				body, continuityBody, auth, claudeSessionID, caller, hasExecutionMetadata,
				claudeCCHSigningEnabled(
					apiKey, fingerprint.ProfileClaudeCodeCLI, baseURL,
				) && (!touchedPayloadPaths["system"] || billingFallbackAdded),
				isAnthropicUpstreamBase(baseURL), touchedPayloadPaths["diagnostics"],
			)
			if diagnosticsState.key != "" {
				current := claudeCodeCurrentTime(e.cfg, auth)
				currentDate := current.Format("2006-01-02")
				dateSessionID := helps.ClaudeCalendarSession(
					incomingHeaders, originalPayload, req.Payload, confirmedClaudeCode, opts.Metadata, req.Metadata,
				)
				legacyKey, _, _ := helps.BeginClaudeDiagnostics(
					claudeDiagnosticsCredentialIdentity(auth), dateSessionID,
				)
				dateKey, _, _ := helps.BeginClaudeDiagnostics("calendar", dateSessionID)
				pinnedDate := helps.PinClaudeSessionDate(dateKey, currentDate, legacyKey)
				if pinnedDate != currentDate && !touchedPayloadPaths["messages"] {
					pinnedTime, errDate := time.ParseInLocation("2006-01-02", pinnedDate, current.Location())
					if errDate != nil {
						return nil, fmt.Errorf("claude executor: invalid pinned session date: %w", errDate)
					}
					body = injectClaudeCodeCurrentDate(body, pinnedTime, explicitCacheMode)
				}
			}
		}
		_, settings := resolveClaudeWirePolicy(e.cfg, auth, apiKey, confirmedClaudeCode)
		if cloaked && len(settings.sensitiveWords) > 0 {
			body = obfuscateSensitiveWords(body, buildSensitiveWordMatcher(settings.sensitiveWords))
		}
	}
	// Extract betas from body and convert to header
	bodyBetas, body := extractAndRemoveBetas(body)
	extraBetas := appendClaudeFastModeBeta(body, slices.Clone(bodyBetas))
	if thinking.HasContext1MTag(req.Model) && !containsTrimmedString(extraBetas, "context-1m-2025-08-07") {
		extraBetas = append(extraBetas, "context-1m-2025-08-07")
	}
	bodyForTranslation := body
	bodyForUpstream := body
	if !threadContinuation && fingerprint.ProfileClaudeCodeCLI && cloaked {
		bodyForUpstream, oauthToolNamesReverseMap = prepareClaudeOAuthToolNamesForUpstream(
			bodyForUpstream, resolveClaudeMCPAliasOptions(ctx),
		)
	}
	if fingerprint.ProfileClaudeCodeCLI {
		bodyForUpstream, err = applyClaudeCLIIdentity(bodyForUpstream, auth, apiKey, claudeSessionID, fingerprint)
		if err != nil {
			return nil, fmt.Errorf("apply Claude credential metadata: %w", err)
		}
	}
	if !fingerprint.ProfileClaudeCodeCLI && isKimiMessagesUpstream(auth, baseURL) {
		bodyForUpstream = stripKimiClaudeAttribution(bodyForUpstream)
	}
	if compaction, ok := ctx.Value(claudeCompactionSummaryContextKey{}).(antigravityCompactionRequestContext); ok {
		finalModel := strings.TrimSpace(gjson.GetBytes(bodyForUpstream, "model").String())
		if (!compaction.summary && finalModel != compaction.scope.Model) ||
			(compaction.replayModel != "" && finalModel != compaction.replayModel) {
			return nil, statusErr{
				code: http.StatusBadRequest, msg: "compaction capsule final model scope mismatch",
				requestScoped: true, dispatchPhase: cliproxyexecutor.DispatchPhaseNotSent,
			}
		}
		compaction.scope.Model = finalModel
	}
	bodyForUpstream = finalizeClaudeCompactionSummaryBody(ctx, bodyForUpstream)
	bodyForUpstream, err = sanitizeClaudeWebSearchDomains(bodyForUpstream)
	if err != nil {
		return nil, err
	}
	if !isCompat && isAnthropicUpstreamBase(baseURL) && !touchedPayloadPaths["thinking"] {
		bodyForUpstream, err = applyClaudePreservedThinkingBinding(bodyForUpstream)
		if err != nil {
			return nil, fmt.Errorf("set Claude preserved thinking policy: %w", err)
		}
	}
	if !threadContinuation && claudeCCHSigningEnabled(apiKey, fingerprint.ProfileClaudeCodeCLI, baseURL) {
		fallback := ""
		if claudeBodyNeedsBillingFallback(bodyForUpstream) {
			fallback = generateClaudeBillingHeader(
				true, helps.DefaultClaudeVersion(e.cfg), claudeBillingFingerprintMessageText(bodyForUpstream), "cli",
				getClaudeWorkloadFromContext(ctx),
			)
		}
		bodyForUpstream, err = finalizeAnthropicMessagesBodyCCH(bodyForUpstream, fallback)
		if err != nil {
			return nil, err
		}
	} else if fingerprint.ProfileClaudeCodeCLI {
		bodyForUpstream = stripClaudeBillingCCH(bodyForUpstream)
	}
	if errMidSystem := validateClaudeMidSystemMessageModel(
		bodyForUpstream,
		confirmedClaudeCode,
		isAnthropicUpstreamBase(baseURL),
	); errMidSystem != nil {
		return nil, errMidSystem
	}
	reporter.setTranslatedReasoningEffort(bodyForUpstream, to.String())

	url := fmt.Sprintf("%s/v1/messages?beta=true", baseURL)
	translationCtx = translatorcommon.WithClaudeGeminiCompat(
		translationCtx, isCompat && responseFormat == sdktranslator.FormatGemini,
	)
	httpReq, err := http.NewRequestWithContext(translationCtx, http.MethodPost, url, bytes.NewReader(bodyForUpstream))
	if err != nil {
		return nil, err
	}
	if errHeaders := applyClaudeHeadersWithNativeProfile(
		httpReq,
		auth,
		apiKey,
		upstreamStream,
		extraBetas,
		bodyForUpstream,
		e.cfg,
		incomingHeaders,
		confirmedClaudeCode && !cloaked,
		claudeCodeDetection.HelperProfile,
		claudeSessionID,
	); errHeaders != nil {
		return nil, errHeaders
	}
	if thread != nil {
		if _, err := cliproxyauth.ClaudeThreadExecution(ctx, auth, opts); err != nil {
			return nil, err
		}
	}
	threadResponse, err := bindClaudeThreadWire(
		httpReq, auth, thread, apiKey, bodyForUpstream, incomingHeaders, bodyBetas,
		touchedPayloadPaths["betas"], cloaked, confirmedClaudeCode, fingerprint, oauthToolNamesReverseMap,
	)
	if err != nil {
		return nil, err
	}
	fastRequest := isAnthropicUpstreamBase(baseURL) && claudeRequestIsFast(httpReq, bodyForUpstream)
	recordUpstreamRequest(
		ctx,
		e.cfg,
		url,
		httpReq.Header.Clone(),
		bodyForUpstream,
		e.upstreamRequestLogProvider(),
		auth,
	)

	return &claudeRequest{
		apiKey:                   apiKey,
		to:                       to,
		responseFormat:           responseFormat,
		translationStream:        upstreamStream,
		upstreamBody:             bodyForUpstream,
		bodyForTranslation:       bodyForTranslation,
		oauthToolNamesReverseMap: oauthToolNamesReverseMap,
		thread:                   threadResponse,
		diagnosticsState:         diagnosticsState,
		advisorState:             advisorState,
		webSearchReplay:          webSearchReplay,
		fastRequest:              fastRequest,
		thinkingReplayScope:      thinkingReplayScope,
		httpReq:                  httpReq,
		reporter:                 reporter,
	}, nil
}

func claudeHTTPErrorStatus(request *http.Request, response *http.Response, body []byte) int {
	status := response.StatusCode
	if clienterror.IsAnthropicCreditBalanceTooLow(status, body) &&
		request != nil && helps.IsAnthropicUpstreamURL(request.URL) &&
		(response.Request == nil || helps.IsAnthropicUpstreamURL(response.Request.URL)) &&
		!clienterror.IsContentPolicyError(statusErr{msg: string(body)}) {
		return http.StatusPaymentRequired
	}
	return status
}

func (e *ClaudeExecutor) openClaudeResponse(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	request *claudeRequest,
) (*http.Response, io.ReadCloser, error) {
	ctx = request.reporter.withContext(ctx)
	httpClient := newClaudeUtlsHTTPClient(ctx, e.cfg, auth, 0)
	if request.thread != nil {
		// The prepared body and binding are valid only for this exact endpoint.
		threadClient := *httpClient
		threadClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		httpClient = &threadClient
	}
	// The caller closes a successful body; this path closes error responses.
	//goland:noinspection GoResourceLeak
	httpResp, err := e.doClaudeUpstreamRequest(httpClient, request.httpReq, request.upstreamBody)
	if err != nil {
		recordAPIResponseError(ctx, e.cfg, err, httpResp)
		return nil, nil, wrapClaudeFastRequestError(request.fastRequest, 0, err)
	}
	recordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone(), httpResp)
	request.diagnosticsState.requestID = helps.HeaderValueCaseInsensitive(httpResp.Header, "Request-Id")
	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		// Decompress error responses and support both declared and magic-byte-detected compression.
		errBody, errDecode := decodeRejectedClaudeResponse(httpResp)
		if errDecode != nil {
			recordAPIResponseError(ctx, e.cfg, errDecode)
			message := fmt.Sprintf("failed to decode error response body: %v", errDecode)
			logWithRequestID(ctx).Warn(message)
			localErr := newUpstreamStatusErrMessage(httpResp.StatusCode, message, httpResp.Header)
			localErr.requestScoped = true
			return nil, nil, wrapClaudeFastRequestError(
				request.fastRequest,
				httpResp.StatusCode,
				claudeUpstreamHTTPError{localErr},
			)
		}
		body, errRead := io.ReadAll(io.LimitReader(errBody, maxClaudeResponseBytes))
		if len(body) > 0 {
			appendAPIResponseChunk(ctx, e.cfg, body)
		}
		if errRead != nil {
			recordAPIResponseError(ctx, e.cfg, errRead)
			message := fmt.Sprintf("failed to read error response body: %v", errRead)
			logWithRequestID(ctx).Warn(message)
			if errClose := errBody.Close(); errClose != nil {
				log.Errorf("response body close error: %v", errClose)
			}
			failure := newUpstreamStatusErrMessage(httpResp.StatusCode, message, httpResp.Header).asRequestRejection()
			return nil, nil, wrapClaudeFastRequestError(
				request.fastRequest, httpResp.StatusCode, claudeUpstreamHTTPError{failure},
			)
		}
		logWithRequestID(ctx).Debugf(
			"request error, error status: %d, error message: %s", httpResp.StatusCode,
			summarizeErrorBody(httpResp.Header.Get("Content-Type"), body),
		)
		if errClose := errBody.Close(); errClose != nil {
			log.Errorf("response body close error: %v", errClose)
		}
		status := claudeHTTPErrorStatus(request.httpReq, httpResp, body)
		if request.fastRequest && status == httpResp.StatusCode {
			return nil, nil, newClaudeFastDirectResponseError(httpResp, body, e.modelLevelCooling())
		}
		if request.thread != nil && status == http.StatusNotFound &&
			gjson.GetBytes(body, "error.details.error_code").Str == "thread_not_found" {
			return nil, nil, claudeUpstreamHTTPError{
				newUpstreamStatusErr(
					status, body, httpResp.Header,
				).asRequestRejection(),
			}
		}
		return nil, nil, claudeUpstreamHTTPError{
			classifyClaudeUpstreamError(status, body, e.modelLevelCooling(), httpResp.Header),
		}
	}
	decodedBody, errDecode := decodeResponseBody(httpResp.Body, claudeResponseContentEncoding(httpResp.Header))
	if errDecode != nil {
		recordAPIResponseError(ctx, e.cfg, errDecode)
		return nil, nil, wrapClaudeFastRequestError(
			request.fastRequest, httpResp.StatusCode, request.thread.afterResponse(errDecode),
		)
	}
	return httpResp, decodedBody, nil
}

func (e *ClaudeExecutor) Execute(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
) (resp cliproxyexecutor.Response, err error) {
	opts.OriginalRequest = originalRequestPayload(req, opts)
	compaction, compactionRequested, errCompaction := e.prepareClaudeCompaction(auth, &req, &opts)
	if errCompaction != nil {
		return resp, errCompaction
	}
	if compaction.scope != nil {
		ctx = context.WithValue(ctx, claudeCompactionSummaryContextKey{}, compaction)
	}
	if compactionRequested {
		return e.executeClaudeCompaction(ctx, auth, req, opts, compaction.scope)
	}

	cr, err := e.prepareClaudeRequest(ctx, auth, req, opts, false)
	if err != nil {
		return resp, err
	}
	ctx = cr.reporter.withContext(ctx)
	defer cr.reporter.trackFailure(ctx, &err)
	defer func() {
		clearClaudeThinkingReplayAfterError(ctx, cr.thinkingReplayScope, err)
	}()

	httpResp, decodedBody, err := e.openClaudeResponse(ctx, auth, cr)
	if err != nil {
		return resp, err
	}
	defer func() {
		if errClose := decodedBody.Close(); errClose != nil {
			log.Errorf("response body close error: %v", errClose)
		}
	}()
	data, err := io.ReadAll(io.LimitReader(decodedBody, maxClaudeResponseBytes+1))
	if err != nil {
		if len(data) > 0 {
			appendAPIResponseChunk(ctx, e.cfg, data[:min(len(data), maxClaudeResponseBytes)])
		}
		recordAPIResponseError(ctx, e.cfg, err)
		return resp, wrapClaudeFastRequestError(cr.fastRequest, httpResp.StatusCode, cr.thread.afterResponse(err))
	}
	if len(data) > maxClaudeResponseBytes {
		err = newUpstreamStatusErrMessage(
			http.StatusBadGateway,
			"claude executor: upstream response exceeds 50 MiB limit",
			httpResp.Header,
		)
		recordAPIResponseError(ctx, e.cfg, err)
		return resp, wrapClaudeFastRequestError(cr.fastRequest, httpResp.StatusCode, cr.thread.afterResponse(err))
	}
	appendAPIResponseChunk(ctx, e.cfg, data)
	var streamUsage claudeStreamUsageBuffer
	var refusal *statusErr
	if cr.translationStream {
		validator := &claudeStreamingValidator{responses: cr.responseFormat == sdktranslator.FormatOpenAIResponse}
		var normalized bytes.Buffer
		for remaining := data; len(remaining) > 0; {
			frameLen := sseFrameLen(remaining)
			if frameLen == 0 {
				frameLen = len(remaining)
			}
			frame := normalizeClaudeSSEFrame(remaining[:frameLen])
			remaining = remaining[frameLen:]
			for rawLine := range bytes.Lines(frame) {
				line := bytes.TrimRight(rawLine, "\r\n")
				streamUsage.observe(line)
				if errValidate := validator.observe(line); errValidate != nil {
					recordAPIResponseError(ctx, e.cfg, errValidate)
					streamUsage.publishFailure(ctx, cr.reporter, errValidate)
					err = wrapClaudeFastRequestError(
						cr.fastRequest, httpResp.StatusCode, cr.thread.afterResponse(errValidate),
					)
					return resp, err
				}
				observeResponseTokenEvent(ctx, line)
				cr.reporter.observeResponseModel(line)
				ending := rawLine[len(line):]
				if len(cr.oauthToolNamesReverseMap) > 0 {
					restoredLine, errRestore := restoreClaudeOAuthToolNamesFromStreamLine(
						line,
						cr.oauthToolNamesReverseMap,
					)
					if errRestore != nil {
						errRestore = fmt.Errorf(
							"restore Claude OAuth tool name from streaming response: %w", errRestore,
						)
						recordAPIResponseError(ctx, e.cfg, errRestore)
						streamUsage.publishFailure(ctx, cr.reporter, errRestore)
						err = wrapClaudeFastRequestError(
							cr.fastRequest, httpResp.StatusCode, cr.thread.afterResponse(errRestore),
						)
						return resp, err
					}
					line = restoredLine
				}
				normalized.Write(line)
				normalized.Write(ending)
			}
		}
		if errValidate := validator.finish(); errValidate != nil {
			recordAPIResponseError(ctx, e.cfg, errValidate)
			streamUsage.publishFailure(ctx, cr.reporter, errValidate)
			err = wrapClaudeFastRequestError(cr.fastRequest, httpResp.StatusCode, cr.thread.afterResponse(errValidate))
			return resp, err
		}
		refusal = validator.refusal
		data = normalized.Bytes()
	} else {
		observeResponseTokenEvent(ctx, data)
		cr.reporter.observeResponseModel(data)
		if gjson.ValidBytes(data) {
			root := gjson.ParseBytes(data)
			var upstream error
			switch root.Get("type").Str {
			case "error":
				upstream = classifyClaudeUpstreamError(
					http.StatusBadGateway, data, e.modelLevelCooling(), httpResp.Header,
				)
			case "message":
				refusal = claudePolicyRefusal(root, cr.responseFormat == sdktranslator.FormatOpenAIResponse)
				if refusal != nil && (cr.responseFormat != sdktranslator.FormatOpenAIResponse ||
					root.Get("stop_reason").Str != "refusal") {
					upstream = *refusal
				}
			}
			if upstream != nil {
				err = acceptedRequestError{responseStartedError{cause: upstream}}
				err = wrapClaudeFastRequestError(cr.fastRequest, httpResp.StatusCode, err)
				recordAPIResponseError(ctx, e.cfg, err)
				cr.reporter.publishFailureWithDetail(ctx, parseClaudeUsage(data), err)
				return resp, err
			}
		}
		if len(cr.oauthToolNamesReverseMap) > 0 {
			var errRestore error
			data, errRestore = restoreClaudeOAuthToolNamesFromResponse(
				data,
				cr.oauthToolNamesReverseMap,
			)
			if errRestore != nil {
				errRestore = fmt.Errorf("restore Claude OAuth tool name from response: %w", errRestore)
				recordAPIResponseError(ctx, e.cfg, errRestore)
				err = wrapClaudeFastRequestError(
					cr.fastRequest, httpResp.StatusCode, cr.thread.afterResponse(errRestore),
				)
				return resp, err
			}
		}
	}
	if e.requestLogProvider == "kimi" || e.requestLogProvider == "kimi-ai" {
		data = restoreClaudeResponseModel(data, req.Model)
	}
	var param any
	out := sdktranslator.TranslateNonStream(
		cr.httpReq.Context(),
		cr.to,
		cr.responseFormat,
		req.Model,
		opts.OriginalRequest,
		cr.bodyForTranslation,
		data,
		&param,
	)
	errTranslate := sdktranslator.ResponseTranslationError(&param)
	if errTranslate == nil && len(out) == 0 {
		errTranslate = wrapClaudeFastRequestError(
			cr.fastRequest, httpResp.StatusCode, cr.thread.afterResponse(
				statusErr{
					code: http.StatusBadGateway, msg: "claude executor: upstream returned empty response",
				},
			),
		)
	}
	if errTranslate != nil {
		recordAPIResponseError(ctx, e.cfg, errTranslate)
		if cr.translationStream {
			streamUsage.publishFailure(ctx, cr.reporter, errTranslate)
		} else {
			cr.reporter.publishFailureWithDetail(ctx, parseClaudeUsage(data), errTranslate)
		}
		return resp, errTranslate
	}
	if refusal != nil {
		if cr.translationStream {
			streamUsage.publishFailure(ctx, cr.reporter, *refusal)
		} else {
			cr.reporter.publishFailureWithDetail(ctx, parseClaudeUsage(data), *refusal)
		}
		return cliproxyexecutor.Response{Payload: out, Headers: httpResp.Header.Clone()}, nil
	}
	if errThread := cr.thread.finishMessage(ctx, data, out); errThread != nil {
		err = wrapClaudeFastRequestError(cr.fastRequest, httpResp.StatusCode, cr.thread.afterResponse(errThread))
		recordAPIResponseError(ctx, e.cfg, err)
		cr.reporter.publishFailureWithDetail(ctx, parseClaudeUsage(data), err)
		return resp, err
	}
	messageID := claudeMessageIDFromResponse(data)
	if cr.translationStream {
		messageID = claudeMessageIDFromSSE(data)
		if !streamUsage.publish(ctx, cr.reporter) {
			cr.reporter.ensurePublished(ctx)
		}
	} else {
		cr.reporter.publish(ctx, parseClaudeUsage(data))
	}
	commitClaudeDiagnostics(cr.diagnosticsState, messageID)
	cacheClaudeThinkingReplayResponse(ctx, cr.thinkingReplayScope, data)
	cr.advisorState.recordResponse(ctx, data, cr.translationStream)
	cr.webSearchReplay.recordResponse(ctx, data, cr.translationStream)
	resp = cliproxyexecutor.Response{Payload: out, Headers: httpResp.Header.Clone()}
	return resp, nil
}

func (e *ClaudeExecutor) ExecuteStream(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
) (*cliproxyexecutor.StreamResult, error) {
	opts.OriginalRequest = originalRequestPayload(req, opts)
	compaction, compactionRequested, errCompaction := e.prepareClaudeCompaction(auth, &req, &opts)
	if errCompaction != nil {
		return nil, errCompaction
	}
	if compaction.scope != nil {
		ctx = context.WithValue(ctx, claudeCompactionSummaryContextKey{}, compaction)
	}
	if compactionRequested {
		return e.executeClaudeCompactionStream(ctx, auth, req, opts, compaction.scope)
	}

	return e.executeStreamWithObserver(ctx, auth, req, opts, nil)
}

func (e *ClaudeExecutor) executeStreamWithObserver(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
	observer claudeStreamObserver,
) (_ *cliproxyexecutor.StreamResult, err error) {
	if opts.Alt == "responses/compact" {
		return nil, statusErr{code: http.StatusNotImplemented, msg: "/responses/compact not supported"}
	}

	cr, err := e.prepareClaudeRequest(ctx, auth, req, opts, true)
	if err != nil {
		return nil, err
	}
	oauthToken := isClaudeOAuthToken(cr.apiKey)
	defer func() {
		if cancelErr := newClaudeOAuthCancellationError(ctx, oauthToken, err); cancelErr != nil {
			err = cancelErr
		}
	}()
	ctx = cr.reporter.withContext(ctx)
	defer cr.reporter.trackFailure(ctx, &err)
	defer func() {
		clearClaudeThinkingReplayAfterError(ctx, cr.thinkingReplayScope, err)
	}()

	httpResp, decodedBody, err := e.openClaudeResponse(ctx, auth, cr)
	if err != nil {
		return nil, err
	}
	observer = combineClaudeStreamObservers(
		observer,
		newClaudeThinkingReplayStreamObserver(ctx, cr.thinkingReplayScope),
		newClaudeDiagnosticsStreamObserver(cr.diagnosticsState),
	)
	if cr.webSearchReplay != nil {
		observer = combineClaudeStreamObservers(observer, cr.webSearchReplay)
	}
	if cr.advisorState != nil {
		observer = combineClaudeStreamObservers(observer, cr.advisorState)
	}
	out := make(chan cliproxyexecutor.StreamChunk)
	var nativeFrame []byte
	transform := func(line []byte) ([][]byte, error) {
		if len(line) > 0 {
			nativeFrame = append(nativeFrame, line...)
			nativeFrame = append(nativeFrame, '\n')
			if cr.thread != nil || gjson.GetBytes(jsonPayload(line), "type").Str != "message_stop" {
				return nil, nil
			}
		}
		if len(nativeFrame) == 0 {
			return nil, nil
		}
		frame := append(nativeFrame, '\n')
		nativeFrame = nil
		return [][]byte{frame}, nil
	}
	if cr.responseFormat != cr.to {
		var param any
		transform = func(line []byte) ([][]byte, error) {
			chunks := sdktranslator.TranslateStream(
				cr.httpReq.Context(),
				cr.to,
				cr.responseFormat,
				req.Model,
				opts.OriginalRequest,
				cr.bodyForTranslation,
				line,
				&param,
			)
			return chunks, sdktranslator.ResponseTranslationError(&param)
		}
	}
	if e.requestLogProvider == "kimi" || e.requestLogProvider == "kimi-ai" {
		translate := transform
		transform = func(line []byte) ([][]byte, error) {
			return translate(restoreClaudeResponseModel(line, req.Model))
		}
	}
	go func() {
		defer close(out)
		defer func() {
			if errClose := decodedBody.Close(); errClose != nil {
				log.Errorf("response body close error: %v", errClose)
			}
		}()
		consumeClaudeStream(
			ctx,
			e.cfg,
			decodedBody,
			out,
			cr.reporter,
			len(cr.oauthToolNamesReverseMap) > 0,
			oauthToken,
			cr.oauthToolNamesReverseMap,
			cr.fastRequest,
			httpResp.StatusCode,
			cr.responseFormat == sdktranslator.FormatOpenAIResponse,
			transform,
			observer,
			cr.thread,
		)
	}()
	return &cliproxyexecutor.StreamResult{Headers: httpResp.Header.Clone(), Chunks: out}, nil
}

func (e *ClaudeExecutor) CountTokens(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
) (cliproxyexecutor.Response, error) {
	opts.CountTokens = true
	if _, err := cliproxysession.ParseClaudeThreadRequest(req, opts); err != nil {
		return cliproxyexecutor.Response{}, err
	}
	apiKey, baseURL := claudeCreds(auth)
	if baseURL == "" {
		baseURL = "https://api.anthropic.com"
	}
	if strings.TrimSpace(apiKey) != "" && isAnthropicUpstreamBase(baseURL) {
		return e.countTokensUpstream(ctx, auth, req, opts)
	}
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	from := opts.SourceFormat
	to := sdktranslator.FromString("claude")
	stream := from != to
	isCompat := helps.APIKeyModelIsCompat(req)
	ctx = e.withNativeToolSearch(ctx, auth, req, opts)
	originalPayload := req.Payload
	if len(opts.OriginalRequest) > 0 {
		originalPayload = opts.OriginalRequest
	}
	originalTranslated, body, err := helps.TranslateRequestPairWithAPIKeyModelCompatibilityChecked(
		ctx, opts.Headers, e.cfg, from, to, baseModel, originalPayload, req.Payload, stream, isCompat, &req,
	)
	if err != nil {
		return cliproxyexecutor.Response{}, err
	}
	body = helps.SetStringIfDifferent(body, "model", baseModel)
	body = helps.NormalizeClaudeToolCallIDs(body)
	if !isCompat && isAnthropicUpstreamBase(baseURL) {
		body = signature.StripEmptyClaudeTextBlocks(body)
	}
	body = applyPayloadConfigWithRequest(
		e.cfg, baseModel, to.String(), from.String(), "", body, originalTranslated,
		payloadRequestedModel(opts, req.Model), "/v1/messages/count_tokens", opts.Headers, e.Identifier(),
	)

	if err := bindFinalModelContext(&req, auth, opts, gjson.GetBytes(body, "model").String()); err != nil {
		return cliproxyexecutor.Response{}, err
	}
	if err := e.validateNativeToolSearchModel(ctx, baseModel, req, body); err != nil {
		return cliproxyexecutor.Response{}, err
	}
	if rebuildMidSystemMessageEnabled(e.cfg, auth) {
		body = rebuildMidSystemMessagesToTopLevel(body)
	}
	body = signature.StripCodexCommentaryMarkers(body)
	if shouldSanitizeClaudeMessagesForUpstream(baseModel) || isCompat {
		var report signature.SanitizeReport
		body, report = signature.SanitizeClaudeMessagesForClaudeUpstream(body, baseModel, isCompat)
		logClaudeSignatureSanitizeReport(ctx, baseModel, report)
	}
	body, err = normalizeClaudeThinkingRequest(body, isCompat)
	if err != nil {
		return cliproxyexecutor.Response{}, err
	}
	body, err = stripPromptCacheOptions(body)
	if err != nil {
		return cliproxyexecutor.Response{}, fmt.Errorf("remove Claude prompt cache options: %w", err)
	}
	body, err = sanitizeClaudeWebSearchDomains(body)
	if err != nil {
		return cliproxyexecutor.Response{}, err
	}
	body, err = normalizeClaudeAdvisorToolModels(body)
	if err != nil {
		return cliproxyexecutor.Response{}, err
	}
	if errValidate := validateClaudeTokenCountRequest(body, !isAnthropicUpstreamBase(baseURL)); errValidate != nil {
		return cliproxyexecutor.Response{}, errValidate
	}
	count, err := countClaudeInputTokens(body)
	if err != nil {
		return cliproxyexecutor.Response{}, fmt.Errorf("claude executor: local token counting failed: %w", err)
	}
	usageJSON := []byte(fmt.Sprintf(`{"input_tokens":%d}`, count))
	out := sdktranslator.TranslateTokenCount(ctx, to, cliproxyexecutor.ResponseFormatOrSource(opts), count, usageJSON)
	return cliproxyexecutor.Response{Payload: out}, nil
}

type claudeTokenCountValidationError struct {
	statusErr
}

func (claudeTokenCountValidationError) IsRequestScoped() bool {
	return true
}

func newClaudeTokenCountValidationError(message string) error {
	return claudeTokenCountValidationError{statusErr{code: http.StatusBadRequest, msg: message}}
}

func validateClaudeTokenCountRequest(body []byte, allowMidSystem bool) error {
	if !gjson.ValidBytes(body) {
		return newClaudeTokenCountValidationError("invalid Claude token count request JSON")
	}
	root := gjson.ParseBytes(body)
	if !root.IsObject() {
		return newClaudeTokenCountValidationError("Claude token count request must be a JSON object")
	}
	if root.Get("thread").Exists() {
		return cliproxysession.ClaudeThreadCountError()
	}
	messages := root.Get("messages")
	if !messages.IsArray() || len(messages.Array()) == 0 {
		return newClaudeTokenCountValidationError("Claude token count request messages must be a non-empty array")
	}
	for _, message := range messages.Array() {
		if !message.IsObject() {
			return newClaudeTokenCountValidationError("Claude token count request messages must contain objects")
		}
		role := message.Get("role").String()
		if role != "user" && role != "assistant" && !(allowMidSystem && role == "system") {
			allowed := "Claude token count request message role must be user or assistant"
			if allowMidSystem {
				allowed = "Claude token count request message role must be user, assistant, or system"
			}
			return newClaudeTokenCountValidationError(allowed)
		}
		content := message.Get("content")
		if content.Type == gjson.String {
			continue
		}
		if !content.IsArray() {
			return newClaudeTokenCountValidationError(
				"Claude token count request message content must be a string or array",
			)
		}
		for _, block := range content.Array() {
			if !block.IsObject() || block.Get("type").Type != gjson.String || block.Get("type").String() == "" {
				return newClaudeTokenCountValidationError(
					"Claude token count request content blocks must be typed objects",
				)
			}
		}
	}
	return nil
}

func (e *ClaudeExecutor) countTokensUpstream(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
	checkWire ...func([]byte, *http.Request) error,
) (cliproxyexecutor.Response, error) {
	baseModel := thinking.ParseSuffix(req.Model).ModelName

	apiKey, baseURL := claudeCreds(auth)
	if baseURL == "" {
		baseURL = "https://api.anthropic.com"
	}
	fingerprint := resolveClaudeFingerprintPolicy(e.cfg, auth, apiKey)
	originalPayload := req.Payload
	if len(opts.OriginalRequest) > 0 {
		originalPayload = opts.OriginalRequest
	}
	incomingHeaders, claudeCodeDetection := detectIncomingClaudeCodeRequest(
		ctx,
		opts.Headers,
		originalPayload,
		true,
		e.cfg,
	)
	confirmedClaudeCode := claudeCodeDetection.Confirmed
	claudeSessionID := ""
	if fingerprint.ProfileClaudeCodeCLI {
		claudeSessionID = helps.ClaudeAgentSessionUUIDForRequest(
			incomingHeaders,
			originalPayload,
			req.Payload,
			confirmedClaudeCode,
			claudeDiagnosticsCredentialIdentity(auth),
			opts.Metadata,
			req.Metadata,
		)
	}

	from := opts.SourceFormat
	to := sdktranslator.FromString("claude")
	// Use streaming translation to preserve function calling, except for claude.
	stream := from != to
	isCompat := helps.APIKeyModelIsCompat(req)
	ctx = e.withNativeToolSearch(ctx, auth, req, opts)
	translationCtx, outputFormat := e.claudeOutputFormatContext(
		ctx, from, baseModel, apiKey, baseURL, auth, isCompat,
	)
	if outputFormat != nil {
		translationCtx = e.claudeConversationContext(
			translationCtx, from, auth, baseModel, apiKey, confirmedClaudeCode, false,
		)
	}
	originalTranslated, body, err := helps.TranslateRequestPairWithAPIKeyModelCompatibilityChecked(
		translationCtx, opts.Headers, e.cfg, from, to, baseModel, originalPayload, req.Payload, stream, isCompat, &req,
	)
	if err != nil {
		return cliproxyexecutor.Response{}, err
	}
	body = helps.SetStringIfDifferent(body, "model", baseModel)
	body = helps.NormalizeClaudeToolCallIDs(body)
	if !isCompat && isAnthropicUpstreamBase(baseURL) {
		body = signature.StripEmptyClaudeTextBlocks(body)
	}
	explicitCacheMode := isExplicitPromptCacheMode(originalPayload, req.Payload, body)
	originalTranslated, err = stripPromptCacheOptions(originalTranslated)
	if err != nil {
		return cliproxyexecutor.Response{}, fmt.Errorf("remove Claude prompt cache options: %w", err)
	}
	body, err = stripPromptCacheOptions(body)
	if err != nil {
		return cliproxyexecutor.Response{}, fmt.Errorf("remove Claude prompt cache options: %w", err)
	}
	body, touchedPayloadPaths := applyPayloadConfigWithRequestTracked(
		e.cfg, baseModel, to.String(), from.String(), "", body, originalTranslated,
		payloadRequestedModel(opts, req.Model), "/v1/messages/count_tokens", opts.Headers, e.Identifier(),
		"thinking", "system", translatorcommon.ClaudeOutputFormatPath,
	)

	finalModel := gjson.GetBytes(body, "model").String()
	if err := bindFinalModelContext(&req, auth, opts, finalModel); err != nil {
		return cliproxyexecutor.Response{}, err
	}
	if err := e.validateNativeToolSearchModel(ctx, baseModel, req, body); err != nil {
		return cliproxyexecutor.Response{}, err
	}
	body, err = e.reconcileClaudeOutputFormat(
		body, outputFormat, touchedPayloadPaths, auth, apiKey, false, confirmedClaudeCode,
	)
	if err != nil {
		return cliproxyexecutor.Response{}, err
	}
	native56 := !isCompat && isClaude56Model(finalModel)
	if native56 {
		body = normalizeClaudeSamplingForUpstream(body, confirmedClaudeCode, isCompat)
	}
	if native56 || isClaudeSonnet55Model(finalModel) ||
		isClaudeFableModel(finalModel) || isClaudeHaiku55Model(finalModel) {
		if !native56 || sourceFormatEqual(from, sdktranslator.FormatClaude) {
			body, err = normalizeClaudeThinkingRequest(body, isCompat)
			if err != nil {
				return cliproxyexecutor.Response{}, err
			}
		}
		thinkingModel := thinking.PreserveRequestModelDecorations(finalModel, req.Model)
		thinkingRequest := []cliproxyexecutor.Request{req}
		if selected, bound := cliproxyauth.ResolvedModelInfo(req); bound && !strings.EqualFold(baseModel, finalModel) &&
			!strings.EqualFold(thinking.ParseSuffix(selected.ID).ModelName, finalModel) {
			thinkingRequest = nil
		}
		body, err = helps.ApplyThinkingWithSourcePayload(
			body, req.Payload, originalPayload, thinkingModel, from.String(), to.String(), e.Identifier(),
			thinkingRequest...,
		)
		if err != nil {
			return cliproxyexecutor.Response{}, err
		}
	}
	if rebuildMidSystemMessageEnabled(e.cfg, auth) {
		body = rebuildMidSystemMessagesToTopLevel(body)
	}

	directAnthropic := isAnthropicUpstreamBase(baseURL)
	explicitCacheMode = explicitCacheMode || isExplicitPromptCacheMode(body)
	var cloaked bool
	if directAnthropic || fingerprint.ProfileClaudeCodeCLI {
		policy, settings := resolveClaudeWirePolicy(e.cfg, auth, apiKey, confirmedClaudeCode)
		cloaked = policy.Cloak
		if cloaked {
			if !settings.strictMode {
				if errSystem := validateClaudeCallerSystemBlocks(gjson.GetBytes(body, "system")); errSystem != nil {
					return cliproxyexecutor.Response{}, errSystem
				}
			}
			body = relocateClaudeSystemPromptForCountTokens(body, settings.strictMode, explicitCacheMode, !policy.OAuth)
			if len(settings.sensitiveWords) > 0 {
				matcher := buildSensitiveWordMatcher(settings.sensitiveWords)
				body = obfuscateSensitiveWords(body, matcher)
			}
		}
	}

	// Keep count_tokens requests compatible with Anthropic cache-control constraints too.
	if directAnthropic && !confirmedClaudeCode && !explicitCacheMode {
		body, _ = materializeClaudeRootCacheControl(body, touchedPayloadPaths["system"])
	}
	body = enforceCacheControlLimit(body, 4)
	if !explicitCacheMode {
		body = normalizeCacheControlTTL(body, originalPayload)
	}

	if directAnthropic {
		body, err = normalizeClaudeCacheScope(body)
		if err != nil {
			return cliproxyexecutor.Response{}, err
		}
	}
	// Extract betas from body and convert to header (for count_tokens too)
	var extraBetas []string
	extraBetas, body = extractAndRemoveBetas(body)
	extraBetas = append(extraBetas, claudeTokenCountingBeta)
	if fingerprint.ProfileClaudeCodeCLI && cloaked {
		body, _ = prepareClaudeOAuthToolNamesForUpstream(body, resolveClaudeMCPAliasOptions(ctx))
	}
	body = signature.StripCodexCommentaryMarkers(body)
	if shouldSanitizeClaudeMessagesForUpstream(baseModel) || isCompat {
		var report signature.SanitizeReport
		body, report = signature.SanitizeClaudeMessagesForClaudeUpstream(body, baseModel, isCompat)
		logClaudeSignatureSanitizeReport(ctx, baseModel, report)
	}
	if directAnthropic || fingerprint.ProfileClaudeCodeCLI {
		body, _ = sjson.DeleteBytes(body, "metadata")
		body, _ = sjson.DeleteBytes(body, "context_management")
		body, _ = sjson.DeleteBytes(body, "diagnostics")
	}

	if !fingerprint.ProfileClaudeCodeCLI && isKimiMessagesUpstream(auth, baseURL) {
		body = stripKimiClaudeAttribution(body)
	}
	body, err = normalizeClaudeThinkingRequest(body, isCompat)
	if err != nil {
		return cliproxyexecutor.Response{}, err
	}
	if errMidSystem := validateClaudeMidSystemMessageModel(
		body,
		confirmedClaudeCode,
		directAnthropic,
	); errMidSystem != nil {
		return cliproxyexecutor.Response{}, errMidSystem
	}
	body, err = sanitizeClaudeWebSearchDomains(body)
	if err != nil {
		return cliproxyexecutor.Response{}, err
	}
	body, _, err = e.prepareClaudeWebSearchReplay(ctx, auth, req, opts, apiKey, baseURL, body)
	if err != nil {
		return cliproxyexecutor.Response{}, err
	}
	body, _, err = prepareClaudeAdvisorRequest(ctx, auth, req, opts, apiKey, baseURL, body, false)
	if err != nil {
		return cliproxyexecutor.Response{}, err
	}
	if errValidate := validateClaudeTokenCountRequest(body, true); errValidate != nil {
		return cliproxyexecutor.Response{}, errValidate
	}
	if directAnthropic && !isCompat && !touchedPayloadPaths["thinking"] {
		body, err = applyClaudePreservedThinkingBinding(body)
		if err != nil {
			return cliproxyexecutor.Response{}, fmt.Errorf("set Claude preserved thinking policy: %w", err)
		}
	}
	url := fmt.Sprintf("%s/v1/messages/count_tokens?beta=true", baseURL)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return cliproxyexecutor.Response{}, err
	}
	if errHeaders := applyClaudeHeadersWithNativeProfile(
		httpReq,
		auth,
		apiKey,
		false,
		extraBetas,
		body,
		e.cfg,
		incomingHeaders,
		confirmedClaudeCode && !cloaked,
		claudeCodeDetection.HelperProfile,
		claudeSessionID,
	); errHeaders != nil {
		return cliproxyexecutor.Response{}, errHeaders
	}
	for _, check := range checkWire {
		if err := check(body, httpReq); err != nil {
			return cliproxyexecutor.Response{}, err
		}
	}
	recordUpstreamRequest(
		ctx,
		e.cfg,
		url,
		httpReq.Header.Clone(),
		body,
		e.upstreamRequestLogProvider(),
		auth,
	)

	httpClient := newClaudeUtlsHTTPClient(ctx, e.cfg, auth, 0)
	if len(checkWire) != 0 {
		httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	}
	// The response body is closed on both the success and error paths below.
	//goland:noinspection GoResourceLeak
	resp, err := e.doClaudeUpstreamRequest(httpClient, httpReq, body)
	if err != nil {
		recordAPIResponseError(ctx, e.cfg, err, resp)
		return cliproxyexecutor.Response{}, err
	}
	recordAPIResponseMetadata(ctx, e.cfg, resp.StatusCode, resp.Header.Clone(), resp)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// Decompress error responses — pass the Content-Encoding value (maybe empty)
		// and let decodeResponseBody handle both header-declared and magic-byte-detected
		// compression.
		errBody, decErr := decodeRejectedClaudeResponse(resp)
		if decErr != nil {
			recordAPIResponseError(ctx, e.cfg, decErr)
			msg := fmt.Sprintf("failed to decode error response body: %v", decErr)
			logWithRequestID(ctx).Warn(msg)
			localErr := newUpstreamStatusErrMessage(resp.StatusCode, msg, resp.Header)
			localErr.requestScoped = true
			return cliproxyexecutor.Response{}, localErr
		}
		b, readErr := io.ReadAll(io.LimitReader(errBody, maxClaudeResponseBytes))
		if len(b) > 0 {
			appendAPIResponseChunk(ctx, e.cfg, b)
		}
		if errClose := errBody.Close(); errClose != nil {
			log.Errorf("response body close error: %v", errClose)
		}
		if readErr != nil {
			recordAPIResponseError(ctx, e.cfg, readErr)
			msg := fmt.Sprintf("failed to read error response body: %v", readErr)
			logWithRequestID(ctx).Warn(msg)
			return cliproxyexecutor.Response{}, newUpstreamStatusErrMessage(
				resp.StatusCode, msg, resp.Header,
			).asRequestRejection()
		}
		return cliproxyexecutor.Response{}, classifyClaudeUpstreamError(
			claudeHTTPErrorStatus(httpReq, resp, b), b, e.modelLevelCooling(), resp.Header,
		)
	}
	decodedBody, err := decodeResponseBody(resp.Body, claudeResponseContentEncoding(resp.Header))
	if err != nil {
		err = markResponseStarted(err)
		recordAPIResponseError(ctx, e.cfg, err)
		return cliproxyexecutor.Response{}, err
	}
	defer func() {
		if errClose := decodedBody.Close(); errClose != nil {
			log.Errorf("response body close error: %v", errClose)
		}
	}()
	data, err := io.ReadAll(io.LimitReader(decodedBody, maxClaudeResponseBytes))
	if len(data) > 0 {
		appendAPIResponseChunk(ctx, e.cfg, data)
	}
	if err != nil {
		err = markResponseStarted(err)
		recordAPIResponseError(ctx, e.cfg, err)
		return cliproxyexecutor.Response{}, err
	}
	count, errCount := parseUpstreamTokenCount(data, "input_tokens")
	if errCount != nil {
		return cliproxyexecutor.Response{}, errCount
	}
	out := sdktranslator.TranslateTokenCount(ctx, to, cliproxyexecutor.ResponseFormatOrSource(opts), count, data)
	return cliproxyexecutor.Response{Payload: out, Headers: resp.Header.Clone()}, nil
}

func claudeRefreshToken(auth *cliproxyauth.Auth) string {
	if auth == nil {
		return ""
	}
	for _, key := range []string{"refresh_token", "refreshToken"} {
		if token := strings.TrimSpace(claudeauth.ReadMetadataString(&auth.Metadata, key)); token != "" {
			return token
		}
	}
	return ""
}

func (e *ClaudeExecutor) Refresh(ctx context.Context, auth *cliproxyauth.Auth) (*cliproxyauth.Auth, error) {
	log.Debugf("claude executor: refresh called")
	if refreshed, handled, err := refreshAuthViaHome(ctx, e.cfg, auth); handled {
		return refreshed, err
	}
	if auth == nil {
		return nil, fmt.Errorf("claude executor: auth is nil")
	}
	refreshToken := claudeRefreshToken(auth)
	if refreshToken == "" {
		return nil, cliproxyauth.ErrCredentialRefreshUnavailable
	}
	svc := claudeauth.NewAuthWithProxyURL(e.cfg, auth.ProxyURL)
	td, err := svc.RefreshTokensWithRetry(ctx, refreshToken, 3)
	if err != nil {
		return nil, err
	}
	claudeauth.ApplyTokenData(auth, td)
	return auth, nil
}

// extractAndRemoveBetas extracts the "betas" array from the body and removes it.
// Returns the extracted betas as a string slice and the modified body.
func containsTrimmedString(values []string, target string) bool {
	target = strings.TrimSpace(target)
	if target == "" {
		return false
	}
	for _, value := range values {
		if strings.EqualFold(strings.TrimSpace(value), target) {
			return true
		}
	}
	return false
}

func extractAndRemoveBetas(body []byte) ([]string, []byte) {
	betasResult := gjson.GetBytes(body, "betas")
	if !betasResult.Exists() {
		return nil, body
	}
	var betas []string
	if betasResult.IsArray() {
		for _, item := range betasResult.Array() {
			if s := strings.TrimSpace(item.String()); s != "" {
				betas = append(betas, s)
			}
		}
	} else if s := strings.TrimSpace(betasResult.String()); s != "" {
		betas = append(betas, s)
	}
	body, _ = sjson.DeleteBytes(body, "betas")
	return betas, body
}

func appendClaudeFastModeBeta(body []byte, betas []string) []string {
	speed := gjson.GetBytes(body, "speed")
	if speed.Type != gjson.String || !strings.EqualFold(strings.TrimSpace(speed.String()), "fast") {
		return betas
	}
	for _, beta := range betas {
		if strings.TrimSpace(beta) == claudeFastModeBeta {
			return betas
		}
	}
	return append(betas, claudeFastModeBeta)
}

type claudeModelRequestError struct {
	statusErr
}

func (claudeModelRequestError) IsRequestScoped() bool { return true }

func newClaudeModelRequestError(message string) error {
	return claudeModelRequestError{statusErr{code: http.StatusBadRequest, msg: message}}
}

func applyClaudePreservedThinkingBinding(body []byte) ([]byte, error) {
	root := gjson.ParseBytes(body)
	model := claudeCanonicalModel(root.Get("model").String())
	haiku, sonnet := isClaudeHaiku55Model(model), isClaudeSonnet55Model(model)
	preservesThinking := haiku || sonnet || isClaudeOpus55Model(model) || isClaude56Model(model)
	if !preservesThinking {
		for _, fable := range []string{"claude-fable-5-1", "claude-fable-5-2", "claude-fable-5.1", "claude-fable-5.2"} {
			if suffix, ok := strings.CutPrefix(
				model, fable,
			); ok && (suffix == "" || suffix[0] == '-' || suffix[0] == '[') {
				preservesThinking = true
				break
			}
		}
	}
	choice := root.Get("tool_choice.type").String()
	if !preservesThinking || choice == "any" || choice == "tool" {
		return body, nil
	}
	settings := root.Get("thinking")
	if settings.Exists() {
		mode := settings.Get("type").String()
		if mode != "adaptive" && (mode != "enabled" || haiku || sonnet) {
			return body, nil
		}
		binding := settings.Get("block_binding")
		if binding.Exists() && (!binding.IsObject() || binding.Get("prefix_mismatch_behavior").Exists()) {
			return body, nil
		}
	}
	found := false
	root.Get("messages").ForEach(
		func(_, message gjson.Result) bool {
			if message.Get("role").String() != "assistant" {
				return true
			}
			message.Get("content").ForEach(
				func(_, block gjson.Result) bool {
					switch block.Get("type").String() {
					case "thinking":
						found = strings.TrimSpace(block.Get("signature").String()) != ""
					case "redacted_thinking":
						found = strings.TrimSpace(block.Get("data").String()) != ""
					}
					return !found
				},
			)
			return !found
		},
	)
	if !found {
		return body, nil
	}
	if !settings.Exists() {
		return sjson.SetRawBytes(
			body, "thinking", []byte(`{"type":"adaptive","block_binding":{"prefix_mismatch_behavior":"drop_block"}}`),
		)
	}
	return sjson.SetBytes(body, "thinking.block_binding.prefix_mismatch_behavior", "drop_block")
}

func claude56ThinkingError(model string, body []byte, touched map[string]bool) error {
	mode := gjson.GetBytes(body, "thinking.type")
	if !touched["thinking.type"] && mode.Exists() && mode.Str != "adaptive" {
		return newClaudeModelRequestError(model + " requires adaptive thinking")
	}
	if !touched["thinking.budget_tokens"] && gjson.GetBytes(body, "thinking.budget_tokens").Exists() {
		return newClaudeModelRequestError(model + " does not support manual thinking budgets")
	}
	return nil
}

func normalizeClaudeThinkingRequest(body []byte, isCompat bool) ([]byte, error) {
	model := gjson.GetBytes(body, "model").String()
	strictFable := isClaudeFableModel(model) && (strings.Contains(model, "-5-2") || strings.Contains(model, "-5.2"))
	claude56 := isClaude56Model(model)
	if !isCompat && (claude56 || strictFable || isClaudeHaiku55Model(model)) {
		thinkingType := gjson.GetBytes(body, "thinking.type").String()
		if thinkingType == "enabled" || (strictFable && thinkingType == "disabled") {
			return body, newClaudeModelRequestError(model + " requires adaptive thinking")
		}
		if strictFable || claude56 {
			if choice := gjson.GetBytes(body, "tool_choice.type").String(); choice == "any" || choice == "tool" {
				return body, newClaudeModelRequestError(model + " does not support forced tool_choice")
			}
		}
		if claude56 {
			return body, claude56ThinkingError(model, body, nil)
		}
		if isClaudeHaiku55Model(model) && thinkingType == "disabled" {
			if effort := gjson.GetBytes(body, "output_config.effort").String(); effort == "xhigh" || effort == "max" {
				return body, newClaudeModelRequestError(model + " with thinking disabled supports at most high effort")
			}
		}
		return body, nil
	}
	if !isClaudeSonnet55Model(model) {
		return body, nil
	}
	if choice := gjson.GetBytes(body, "tool_choice.type").String(); choice == "any" || choice == "tool" {
		return body, newClaudeModelRequestError(
			`claude-sonnet-5-5 does not support tool_choice type "any" or "tool"`,
		)
	}

	if gjson.GetBytes(body, "thinking.type").String() == "disabled" {
		body, _ = sjson.SetBytes(body, "thinking.type", "between_tools")
		for _, field := range []string{"thinking.display", "thinking.budget_tokens", "thinking.block_binding"} {
			body, _ = sjson.DeleteBytes(body, field)
		}
	}
	return body, claudeSonnet55ThinkingError(body)
}

func claudeSonnet55ThinkingError(body []byte) error {
	switch gjson.GetBytes(body, "thinking.type").String() {
	case "enabled":
		return newClaudeModelRequestError("claude-sonnet-5-5 does not support manual thinking budgets")
	case "between_tools":
		for _, field := range []string{"thinking.display", "thinking.budget_tokens", "thinking.block_binding"} {
			if gjson.GetBytes(body, field).Exists() {
				return newClaudeModelRequestError("claude-sonnet-5-5 between_tools does not accept " + field)
			}
		}
		if effort := gjson.GetBytes(body, "output_config.effort"); effort.Exists() &&
			effort.String() != "low" && effort.String() != "medium" && effort.String() != "high" {
			return newClaudeModelRequestError(
				"claude-sonnet-5-5 between_tools supports only low, medium, or high effort",
			)
		}
	}
	return nil
}

// disableThinkingIfToolChoiceForced checks if tool_choice forces tool use and disables thinking.
// Anthropic API does not allow thinking when tool_choice is set to "any" or a specific tool.
// See: https://docs.anthropic.com/en/docs/build-with-claude/extended-thinking#important-considerations
func disableThinkingIfToolChoiceForced(body []byte) []byte {
	toolChoiceType := gjson.GetBytes(body, "tool_choice.type").String()
	// "auto" is allowed with thinking, but "any" or "tool" (specific tool) are not
	if toolChoiceType == "any" || toolChoiceType == "tool" {
		// Remove thinking configuration entirely to avoid API error.
		body, _ = sjson.DeleteBytes(body, "thinking")
		body, _ = sjson.DeleteBytes(body, "output_config.effort")
		if outputConfig := gjson.GetBytes(
			body, "output_config",
		); outputConfig.Exists() && outputConfig.IsObject() && len(outputConfig.Map()) == 0 {
			body, _ = sjson.DeleteBytes(body, "output_config")
		}
	}
	return body
}

func normalizeClaudeSamplingForUpstream(body []byte, nativeOwned, isCompat bool) []byte {
	model := gjson.GetBytes(body, "model").String()
	if !isCompat && (isClaude56Model(model) || isClaudeFableModel(model) || isClaudeHaiku55Model(model)) {
		for _, field := range []string{"temperature", "top_p", "top_k"} {
			body, _ = sjson.DeleteBytes(body, field)
		}
		return body
	}
	thinkingActive := false
	switch strings.ToLower(strings.TrimSpace(gjson.GetBytes(body, "thinking.type").String())) {
	case "enabled", "adaptive", "auto":
		thinkingActive = true
	}

	if !nativeOwned {
		body, _ = sjson.DeleteBytes(body, "temperature")
		body, _ = sjson.DeleteBytes(body, "top_p")
		if thinkingActive {
			body, _ = sjson.DeleteBytes(body, "top_k")
		}
		return body
	}

	if thinkingActive {
		if temperature := gjson.GetBytes(body, "temperature"); temperature.Exists() && temperature.Num != 1 {
			body, _ = sjson.DeleteBytes(body, "temperature")
		}
		if topP := gjson.GetBytes(body, "top_p"); topP.Exists() && topP.Num < 0.95 {
			body, _ = sjson.DeleteBytes(body, "top_p")
		}
		body, _ = sjson.DeleteBytes(body, "top_k")
		return body
	}
	if gjson.GetBytes(body, "temperature").Exists() &&
		gjson.GetBytes(body, "top_p").Exists() {
		body, _ = sjson.DeleteBytes(body, "top_p")
	}
	return body
}

type compositeReadCloser struct {
	io.Reader
	closers []func() error
}

func (c *compositeReadCloser) Close() error {
	var firstErr error
	for i := range c.closers {
		if c.closers[i] == nil {
			continue
		}
		if err := c.closers[i](); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func newClaudeZstdReader(reader io.Reader) (*zstd.Decoder, error) {
	return zstd.NewReader(
		reader,
		zstd.WithDecoderConcurrency(1),
		zstd.WithDecoderMaxWindow(maxClaudeResponseBytes),
		zstd.WithDecoderMaxMemory(maxClaudeResponseBytes+(8<<20)),
	)
}

func claudeResponseContentEncoding(header http.Header) string {
	return strings.Join(header.Values("Content-Encoding"), ",")
}

// 响应读取方管理解码器，请求取消仍由传输层关闭原始正文
type sniffingResponseBody struct {
	body    io.ReadCloser
	decoded io.ReadCloser
	err     error
}

func (b *sniffingResponseBody) Read(p []byte) (int, error) {
	if b.body == nil {
		return 0, io.ErrClosedPipe
	}
	if len(p) == 0 {
		return 0, nil
	}
	if b.decoded == nil && b.err == nil {
		b.decoded, b.err = sniffClaudeResponseBody(b.body)
	}
	if b.err != nil {
		return 0, b.err
	}
	return b.decoded.Read(p)
}

func (b *sniffingResponseBody) Close() error {
	body := b.body
	b.body = nil
	if body == nil {
		return nil
	}
	var err error
	if b.decoded != nil {
		err = b.decoded.Close()
		b.decoded = nil
	}
	if closeErr := body.Close(); err == nil {
		err = closeErr
	}
	return err
}

func sniffClaudeResponseBody(body io.Reader) (io.ReadCloser, error) {
	buffered := bufio.NewReader(body)
	first, err := buffered.Peek(1)
	if err != nil {
		return nil, err
	}
	var encoding string
	var prefix []byte
	switch first[0] {
	case 0x1f:
		encoding, prefix = "gzip", []byte{0x1f, 0x8b}
	case 0x28:
		encoding, prefix = "zstd", []byte{0x28, 0xb5, 0x2f, 0xfd}
	default:
		return io.NopCloser(buffered), nil
	}
	magic, err := buffered.Peek(len(prefix))
	if err != nil && err != io.EOF {
		return nil, err
	}
	if !bytes.Equal(magic, prefix) {
		return io.NopCloser(buffered), nil
	}
	// 传输正文由外层读取器管理，解码初始化失败时也由外层关闭
	decoded, err := decodeResponseBody(io.NopCloser(buffered), encoding)
	if err != nil {
		return nil, fmt.Errorf("magic-byte %s: %w", encoding, err)
	}
	return decoded, nil
}

// HTTP 拒绝响应仍在解码阶段区分初始化失败与读取失败，保留各自的重派规则
func decodeRejectedClaudeResponse(resp *http.Response) (io.ReadCloser, error) {
	decoded, err := decodeResponseBody(resp.Body, claudeResponseContentEncoding(resp.Header))
	if err != nil {
		return nil, err
	}
	if lazy, ok := decoded.(*sniffingResponseBody); ok {
		lazy.decoded, lazy.err = sniffClaudeResponseBody(lazy.body)
		if lazy.err != nil && lazy.err != io.EOF {
			if errClose := lazy.Close(); errClose != nil {
				log.Errorf("claude executor: close response body failed (%T)", errClose)
			}
			return nil, lazy.err
		}
	}
	return decoded, nil
}

// decodeResponseBody transfers ownership of body to the returned reader or closes it on error.
func decodeResponseBody(body io.ReadCloser, contentEncoding string) (io.ReadCloser, error) {
	if body == nil {
		return nil, fmt.Errorf("response body is nil")
	}
	if contentEncoding == "" {
		return &sniffingResponseBody{body: body}, nil
	}

	encodings := strings.Split(contentEncoding, ",")
	reader := io.Reader(body)
	decoderClosers := make([]func() error, 0, len(encodings))
	cleanup := func() {
		for _, decoderCloser := range slices.Backward(decoderClosers) {
			if errClose := decoderCloser(); errClose != nil {
				log.Errorf("claude executor: close response decoder failed (%T)", errClose)
			}
		}
		if errClose := body.Close(); errClose != nil {
			log.Errorf("claude executor: close response body failed (%T)", errClose)
		}
	}
	for _, encoding := range slices.Backward(encodings) {
		encoding := strings.TrimSpace(strings.ToLower(encoding))
		switch encoding {
		case "", "identity":
			continue
		case "gzip":
			// Ownership transfers to decoderClosers and then to the returned compositeReadCloser.
			// noinspection GoResourceLeak
			gzipReader, errGzip := gzip.NewReader(reader)
			if errGzip != nil {
				cleanup()
				return nil, fmt.Errorf("failed to create gzip reader: %w", errGzip)
			}
			reader = gzipReader
			decoderClosers = append(decoderClosers, gzipReader.Close)
		case "deflate":
			// Ownership transfers to decoderClosers and then to the returned compositeReadCloser.
			// noinspection GoResourceLeak
			deflateReader, errDeflate := newClaudeDeflateReader(reader)
			if errDeflate != nil {
				cleanup()
				return nil, errDeflate
			}
			reader = deflateReader
			decoderClosers = append(decoderClosers, deflateReader.Close)
		case "br":
			reader = brotli.NewReader(reader)
		case "zstd":
			decoder, errZstd := newClaudeZstdReader(reader)
			if errZstd != nil {
				cleanup()
				return nil, fmt.Errorf("failed to create zstd reader: %w", errZstd)
			}
			reader = decoder
			decoderClosers = append(
				decoderClosers, func() error {
					decoder.Close()
					return nil
				},
			)
		default:
			cleanup()
			return nil, fmt.Errorf("unsupported content encoding %q", encoding)
		}
	}
	if len(decoderClosers) == 0 && reader == body {
		return body, nil
	}
	closers := make([]func() error, 0, len(decoderClosers)+1)
	for _, decoderCloser := range slices.Backward(decoderClosers) {
		closers = append(closers, decoderCloser)
	}
	closers = append(closers, body.Close)
	return &compositeReadCloser{Reader: reader, closers: closers}, nil
}

func newClaudeDeflateReader(reader io.Reader) (io.ReadCloser, error) {
	buffered := bufio.NewReader(reader)
	header, errPeek := buffered.Peek(2)
	if errPeek == nil && isZlibHeader(header) {
		zlibReader, errZlib := zlib.NewReader(buffered)
		if errZlib != nil {
			return nil, fmt.Errorf("failed to create zlib deflate reader: %w", errZlib)
		}
		return zlibReader, nil
	}
	return flate.NewReader(buffered), nil
}

func isZlibHeader(header []byte) bool {
	if len(header) < 2 {
		return false
	}
	cmf, flg := header[0], header[1]
	return cmf&0x0f == 8 && cmf>>4 <= 7 && (uint16(cmf)<<8|uint16(flg))%31 == 0
}

func isDeepSeekAnthropicRequest(r *http.Request) bool {
	if r == nil || r.URL == nil || !strings.EqualFold(r.URL.Hostname(), "api.deepseek.com") {
		return false
	}
	path := strings.ToLower(strings.TrimSpace(r.URL.Path))
	return path == "/anthropic" || strings.HasPrefix(path, "/anthropic/")
}

func enforceDeepSeekAnthropicHeaders(r *http.Request, apiKey string) {
	if !isDeepSeekAnthropicRequest(r) {
		return
	}
	r.Header.Del("Anthropic-Version")
	util.ApplyCredentialHeader(r, "X-Api-Key", apiKey)
}

func claudeCredentialUsesOAuth(auth *cliproxyauth.Auth, apiKey string) bool {
	if isClaudeOAuthToken(apiKey) {
		return true
	}
	if auth != nil && auth.AuthKind() == cliproxyauth.AuthKindAPIKey {
		return false
	}
	hasAPIKeyAttr := auth != nil &&
		auth.Attributes != nil &&
		strings.TrimSpace(auth.Attributes["api_key"]) != ""
	return !hasAPIKeyAttr
}

func applyClaudeHeaders(
	r *http.Request,
	auth *cliproxyauth.Auth,
	apiKey string,
	stream bool,
	extraBetas []string,
	body []byte,
	cfg *config.Config,
	incomingHeaders http.Header,
	confirmedClaudeCode bool,
	sessionIDs ...string,
) error {
	return applyClaudeHeadersWithNativeProfile(
		r,
		auth,
		apiKey,
		stream,
		extraBetas,
		body,
		cfg,
		incomingHeaders,
		confirmedClaudeCode,
		false,
		sessionIDs...,
	)
}

func applyClaudeHeadersWithNativeProfile(
	r *http.Request,
	auth *cliproxyauth.Auth,
	apiKey string,
	stream bool,
	extraBetas []string,
	body []byte,
	cfg *config.Config,
	incomingHeaders http.Header,
	confirmedClaudeCode bool,
	helperProfile bool,
	sessionIDs ...string,
) error {
	if r == nil {
		return nil
	}
	hdrDefault := func(cfgVal, fallback string) string {
		if cfgVal != "" {
			return cfgVal
		}
		return fallback
	}

	var hd config.ClaudeHeaderDefaults
	if cfg != nil {
		hd = cfg.ClaudeHeaderDefaults
	}

	credentialUsesBearer := claudeCredentialUsesOAuth(auth, apiKey)
	useAPIKey := !credentialUsesBearer
	fingerprint := resolveClaudeFingerprintPolicy(cfg, auth, apiKey)
	wirePolicy, _ := resolveClaudeWirePolicy(
		cfg,
		auth,
		apiKey,
		confirmedClaudeCode,
	)
	applyCLIFingerprint := fingerprint.ProfileClaudeCodeCLI || wirePolicy.Cloak
	preserveCallerFingerprint := !applyCLIFingerprint && !confirmedClaudeCode
	useOAuthBetas := fingerprint.UseOAuthBetas
	isAnthropicBase := helps.IsAnthropicUpstreamURL(r.URL)
	if isAnthropicBase && useAPIKey {
		util.ApplyCredentialHeader(r, "X-Api-Key", apiKey)
	} else {
		bearer := ""
		if strings.TrimSpace(apiKey) != "" {
			bearer = "Bearer " + apiKey
		}
		util.ApplyCredentialHeader(r, "Authorization", bearer)
	}
	r.Header.Set("Content-Type", "application/json")

	if incomingHeaders == nil {
		if ginCtx, ok := util.GinContextValue(r.Context()).(*gin.Context); ok && ginCtx != nil &&
			ginCtx.Request != nil {
			incomingHeaders = ginCtx.Request.Header
		}
	}
	stabilizeDeviceProfile := helps.ClaudeDeviceProfileStabilizationEnabled(cfg)
	var deviceProfile helps.ClaudeDeviceProfile
	if stabilizeDeviceProfile && confirmedClaudeCode {
		var resolved bool
		deviceProfile, resolved = r.Context().Value(claudeDeviceProfileContextKey{}).(helps.ClaudeDeviceProfile)
		if !resolved {
			var errDeviceProfile error
			deviceProfile, errDeviceProfile = helps.ResolveClaudeDeviceProfileRequired(
				r.Context(), auth, apiKey, incomingHeaders, cfg,
			)
			if errDeviceProfile != nil {
				return errDeviceProfile
			}
		}
	}

	incomingBetas := strings.TrimSpace(
		strings.Join(
			helps.HeaderValuesCaseInsensitive(incomingHeaders, "Anthropic-Beta"),
			",",
		),
	)
	countTokens := r.URL != nil && strings.HasSuffix(r.URL.Path, "/count_tokens")
	requestedBetas := claudeRequestedBetas(incomingBetas, extraBetas)
	advisorNeeded := requestedBetas[claudeAdvisorToolBeta] || claudeBodyHasAdvisorTool(body)

	baseBetas := incomingBetas
	if !preserveCallerFingerprint {
		baseBetas = claudeCodeCLIBetas(body, requestedBetas, useOAuthBetas)
		if countTokens {
			baseBetas = claudeCountTokensBetasForCredential(useOAuthBetas)
			if advisorNeeded {
				baseBetas = withClaudeAdvisorToolBeta(baseBetas)
			}
		}
	}
	if confirmedClaudeCode && incomingBetas != "" {
		baseBetas = incomingBetas
		if advisorNeeded {
			baseBetas = withClaudeAdvisorToolBeta(baseBetas)
		}
		if useOAuthBetas && !helperProfile {
			if countTokens {
				baseBetas = withClaudeCountTokensOAuthBeta(baseBetas)
			} else {
				isSubagent := helps.IsClaudeSubagentRequest(incomingHeaders, body)
				isProbeOrHelper := helps.IsClaudeProbeOrHelperRequest(body)
				subagent1h := isSubagent &&
					helps.ClaudeSubagentRequests1h(incomingHeaders, body)
				includeExtendedCacheTTL := (!isSubagent || subagent1h) && !isProbeOrHelper &&
					(requestedBetas[claudeExtendedCacheTTLBeta] || helps.ClaudePayloadHas1hTTL(body))
				baseBetas = withClaudeOAuthCredentialBetas(
					baseBetas,
					includeExtendedCacheTTL,
				)
			}
		}
	}
	if isAnthropicBase && confirmedClaudeCode && !countTokens && !helperProfile && !wirePolicy.ExplicitNever {
		baseBetas = mergeClaudeFirstPartyBetas(baseBetas, claudeCodeCLIBetas(body, requestedBetas, useOAuthBetas))
	}
	if preserveCallerFingerprint && advisorNeeded {
		baseBetas = withClaudeAdvisorToolBeta(baseBetas)
	}
	if !claudeRequestSupportsEffort(body, nil) {
		baseBetas = withoutClaudeBeta(baseBetas, claudeEffortBeta)
	}
	existingSet := make(map[string]bool)
	for beta := range strings.SplitSeq(baseBetas, ",") {
		if beta = strings.TrimSpace(beta); beta != "" {
			existingSet[beta] = true
		}
	}
	appendBeta := func(beta string) {
		beta = strings.TrimSpace(beta)
		if beta == "" || existingSet[beta] {
			return
		}
		if strings.TrimSpace(baseBetas) == "" {
			baseBetas = beta
		} else {
			baseBetas += "," + beta
		}
		existingSet[beta] = true
	}
	if responsesclaude.NativeToolSearchActive(r.Context()) && claudeBodyUsesAdvancedToolUse(body) {
		appendBeta(claudeAdvancedToolUseBeta)
	}
	if preserveCallerFingerprint {
		if !countTokens && strings.EqualFold(
			strings.TrimSpace(gjson.GetBytes(body, "speed").String()),
			"fast",
		) {
			appendBeta(claudeFastModeBeta)
		}
		for _, beta := range extraBetas {
			appendBeta(beta)
		}
	} else {
		if !confirmedClaudeCode && incomingBetas != "" {
			for beta := range strings.SplitSeq(incomingBetas, ",") {
				beta = strings.TrimSpace(beta)
				if beta == "" || (isAnthropicBase && isManagedClaudeBeta(beta)) {
					continue
				}
				appendBeta(beta)
			}
		}
		if !isAnthropicBase {
			for _, beta := range extraBetas {
				appendBeta(beta)
			}
		}
	}
	applyBetaHeader := func() {
		if !claudeRequestSupportsEffort(body, nil) {
			baseBetas = withoutClaudeBeta(baseBetas, claudeEffortBeta)
		}
		requestProbeOrHelper := helps.IsClaudeProbeOrHelperRequest(body)
		if requestProbeOrHelper && !helperProfile {
			baseBetas = withoutClaudeBeta(baseBetas, claudeServerSideFallbackBeta)
			baseBetas = withoutClaudeBeta(baseBetas, claudeDefaultFallbackBeta)
			baseBetas = withoutClaudeBeta(baseBetas, claudeThinkingDisplayUpdatesBeta)
			baseBetas = withoutClaudeBeta(baseBetas, claudeExtendedCacheTTLBeta)
		}
		if isAnthropicBase && !countTokens && !requestProbeOrHelper && !helperProfile {
			fallbacks := gjson.GetBytes(body, "fallbacks")
			switch {
			case fallbacks.Str == "default" || requestedBetas[claudeDefaultFallbackBeta]:
				baseBetas = withoutClaudeBeta(baseBetas, claudeServerSideFallbackBeta)
				appendBeta(claudeDefaultFallbackBeta)
			case fallbacks.Exists():
				appendBeta(claudeServerSideFallbackBeta)
			}
		}
		mode := strings.ToLower(strings.TrimSpace(gjson.GetBytes(body, "thinking.type").String()))
		if mode == "disabled" || mode == "between_tools" {
			baseBetas = withoutClaudeBeta(baseBetas, claudeThinkingDisplayUpdatesBeta)
		}
		if isAnthropicBase && gjson.GetBytes(body, "thinking.block_binding").IsObject() {
			appendBeta(claudeThinkingBindingBeta)
		}
		if helps.IsClaudeSubagentRequest(incomingHeaders, body) &&
			!helps.ClaudeSubagentRequests1h(incomingHeaders, body) {
			baseBetas = withoutClaudeBeta(baseBetas, claudeExtendedCacheTTLBeta)
		}
		if !requestProbeOrHelper && !countTokens && helps.ClaudePayloadHas1hTTL(body) {
			baseBetas = withClaudeExtendedCacheTTLBeta(baseBetas)
		}
		if isClaudeHaikuModel(gjson.GetBytes(body, "model").String()) &&
			!gjson.GetBytes(body, "fallbacks").Exists() && !helperProfile {
			baseBetas = withoutClaudeBeta(baseBetas, claudeServerSideFallbackBeta)
		}
		if strings.TrimSpace(baseBetas) == "" {
			r.Header.Del("Anthropic-Beta")
			return
		}
		r.Header.Set("Anthropic-Beta", baseBetas)
	}
	applyBetaHeader()

	if preserveCallerFingerprint {
		defaultAccept := "application/json"
		defaultAcceptEncoding := "gzip, deflate, br, zstd"
		if stream && !isAnthropicBase {
			defaultAccept = "text/event-stream"
			defaultAcceptEncoding = "identity"
		}
		copyClaudeCallerFingerprintHeaders(r.Header, incomingHeaders)
		if !stabilizeDeviceProfile {
			helps.ApplyClaudeLegacyPlatformHeaders(r, incomingHeaders)
		}
		misc.EnsureHeader(
			r.Header,
			incomingHeaders,
			"Anthropic-Version",
			"2023-06-01",
		)
		misc.EnsureHeader(r.Header, incomingHeaders, "Accept", defaultAccept)
		misc.EnsureHeader(
			r.Header,
			incomingHeaders,
			"Accept-Encoding",
			defaultAcceptEncoding,
		)
		misc.EnsureHeader(
			r.Header,
			incomingHeaders,
			"User-Agent",
			"CLIProxyAPI/"+buildinfo.Version,
		)
		applyBetaHeader()
		var attrs map[string]string
		if auth != nil {
			attrs = auth.Attributes
		}
		util.ApplyCustomHeadersFromAttrs(r, attrs, incomingHeaders)
		restoreCallerTransport := func() {
			resetHeader := func(name, fallback string) {
				if value := strings.TrimSpace(
					helps.HeaderValueCaseInsensitive(incomingHeaders, name),
				); value != "" {
					r.Header.Set(name, value)
					return
				}
				r.Header.Set(name, fallback)
			}
			resetHeader("Accept", defaultAccept)
			resetHeader("Accept-Encoding", defaultAcceptEncoding)
		}
		if isAnthropicBase {
			applyBetaHeader()
			restoreCallerTransport()
		} else if stream {
			restoreCallerTransport()
		}
		enforceDeepSeekAnthropicHeaders(r, apiKey)
		return nil
	}

	identityHeader := func(name, fallback string) {
		if confirmedClaudeCode {
			misc.EnsureHeader(r.Header, incomingHeaders, name, fallback)
			return
		}
		r.Header.Set(name, fallback)
	}
	if !isDeepSeekAnthropicRequest(r) {
		identityHeader("Anthropic-Version", "2023-06-01")
	}
	identityHeader("Anthropic-Dangerous-Direct-Browser-Access", "true")
	identityHeader("X-App", "cli")
	identityHeader("X-Stainless-Retry-Count", "0")
	identityHeader("X-Stainless-Runtime", "node")
	identityHeader("X-Stainless-Lang", "js")
	if confirmedClaudeCode &&
		helps.HeaderValueCaseInsensitive(incomingHeaders, "X-Stainless-Async") == "async" {
		r.Header.Set("X-Stainless-Async", "async")
	}
	if !countTokens {
		identityHeader("X-Stainless-Timeout", hdrDefault(hd.Timeout, "600"))
	} else if confirmedClaudeCode {
		if incomingTimeout := helps.HeaderValueCaseInsensitive(
			incomingHeaders,
			"X-Stainless-Timeout",
		); incomingTimeout != "" {
			r.Header.Set("X-Stainless-Timeout", incomingTimeout)
		}
	}

	sessionID := ""
	for _, candidate := range sessionIDs {
		if candidate = strings.TrimSpace(candidate); candidate != "" {
			sessionID = candidate
			break
		}
	}
	if sessionID != "" {
		r.Header.Set("X-Claude-Code-Session-Id", sessionID)
	} else {
		var errSessionID error
		sessionID, errSessionID = helps.CachedSessionIDRequired(r.Context(), apiKey)
		if errSessionID != nil {
			return errSessionID
		}
		identityHeader("X-Claude-Code-Session-Id", sessionID)
	}
	for _, header := range []string{
		"X-Claude-Code-Agent-Id",
		"X-Claude-Code-Parent-Agent-Id",
		"X-Claude-Remote-Container-Id",
		"X-Claude-Remote-Session-Id",
		"X-Client-App",
		"X-Anthropic-Additional-Protection",
	} {
		if value := helps.HeaderValueCaseInsensitive(incomingHeaders, header); value != "" {
			r.Header.Set(header, value)
		}
	}
	if confirmedClaudeCode {
		for _, header := range []string{
			"X-Claude-Code-Request-Class",
			"X-Claude-Code-Prompt-Id",
			"X-Claude-Code-Sandy-Plover",
			"X-Claude-Code-Agent-Type",
			"X-Claude-Code-Prev-Tool-Durations",
			"X-Claude-Code-Compaction",
			"X-Claude-Code-Context-Compacted",
		} {
			if value := helps.HeaderValueCaseInsensitive(incomingHeaders, header); value != "" {
				r.Header.Set(header, value)
			}
		}
	}
	if isAnthropicBase && !countTokens && !helperProfile && !wirePolicy.ExplicitNever &&
		!helps.IsClaudeProbeOrHelperRequest(body) {
		if !helps.IsClaudeSubagentRequest(incomingHeaders, body) && r.Header.Get("X-Claude-Code-Request-Class") == "" {
			r.Header.Set("X-Claude-Code-Request-Class", "main")
		}
		_, promptID := helps.ExtractClaudeBillingTags(body)
		if promptID != "" {
			r.Header.Set("X-Claude-Code-Prompt-Id", promptID)
		} else if r.Header.Get("X-Claude-Code-Prompt-Id") == "" {
			r.Header.Set("X-Claude-Code-Prompt-Id", uuid.NewString())
		}
		if r.Header.Get("X-Claude-Code-Sandy-Plover") == "" {
			r.Header.Set("X-Claude-Code-Sandy-Plover", "[]")
		}
	}
	if isAnthropicBase ||
		(helperProfile &&
			helps.HeaderValueCaseInsensitive(
				incomingHeaders,
				"x-client-request-id",
			) != "") {
		identityHeader("x-client-request-id", uuid.NewString())
	}
	r.Header.Set("Connection", "keep-alive")

	applyTransportNegotiation := func() {
		if helperProfile {
			identityHeader("Accept", "application/json")
			identityHeader("Accept-Encoding", "gzip, deflate, br, zstd")
			return
		}
		if stream && !isAnthropicBase {
			r.Header.Set("Accept", "text/event-stream")
			r.Header.Set("Accept-Encoding", "identity")
			return
		}
		r.Header.Set("Accept", "application/json")
		r.Header.Set("Accept-Encoding", "gzip, deflate, br, zstd")
	}
	applyTransportNegotiation()
	if stabilizeDeviceProfile {
		if confirmedClaudeCode {
			helps.ApplyClaudeDeviceProfileHeaders(r, deviceProfile)
		} else {
			helps.ApplyClaudeDefaultDeviceProfileHeaders(r, cfg)
		}
	} else {
		helps.ApplyClaudeLegacyDeviceHeaders(r, incomingHeaders, cfg, confirmedClaudeCode)
	}
	var attrs map[string]string
	if auth != nil {
		attrs = auth.Attributes
	}
	util.ApplyCustomHeadersFromAttrs(r, attrs, incomingHeaders)
	enforceDeepSeekAnthropicHeaders(r, apiKey)
	if isAnthropicBase {
		applyBetaHeader()
		applyTransportNegotiation()
	} else if stream {
		applyTransportNegotiation()
	}
	return nil
}

func claudeCreds(a *cliproxyauth.Auth) (apiKey, baseURL string) {
	if a == nil {
		return "", ""
	}
	if a.Attributes != nil {
		apiKey = a.Attributes["api_key"]
		baseURL = a.Attributes["base_url"]
	}
	if apiKey == "" {
		apiKey = claudeauth.ReadMetadataString(&a.Metadata, "access_token")
	}
	return
}

func rebuildMidSystemMessagesToTopLevel(payload []byte) []byte {
	messages := gjson.GetBytes(payload, "messages")
	if !messages.IsArray() {
		return payload
	}

	var movedSystemParts []string
	keptMessages := make([]string, 0, int(messages.Get("#").Int()))
	messages.ForEach(
		func(_, message gjson.Result) bool {
			if strings.EqualFold(strings.TrimSpace(message.Get("role").String()), "system") {
				movedSystemParts = append(movedSystemParts, claudeSystemTextParts(message.Get("content"))...)
				return true
			}
			keptMessages = append(keptMessages, message.Raw)
			return true
		},
	)
	if len(movedSystemParts) == 0 {
		return payload
	}

	systemParts := claudeSystemTextParts(gjson.GetBytes(payload, "system"))
	systemParts = append(systemParts, movedSystemParts...)
	if len(systemParts) > 0 {
		if updated, errSetSystem := sjson.SetRawBytes(
			payload, "system", rawJSONArray(systemParts),
		); errSetSystem == nil {
			payload = updated
		}
	}
	updated, errSetMessages := sjson.SetRawBytes(payload, "messages", rawJSONArray(keptMessages))
	if errSetMessages == nil {
		payload = updated
	}
	return payload
}

func claudeSystemTextParts(content gjson.Result) []string {
	if !content.Exists() {
		return nil
	}
	if content.Type == gjson.String {
		text := content.String()
		if strings.TrimSpace(text) == "" {
			return nil
		}
		block := []byte(`{"type":"text","text":""}`)
		block, _ = sjson.SetBytes(block, "text", text)
		return []string{string(block)}
	}
	if !content.IsArray() {
		return nil
	}

	var parts []string
	content.ForEach(
		func(_, item gjson.Result) bool {
			if item.Type == gjson.String {
				text := item.String()
				if strings.TrimSpace(text) != "" {
					block := []byte(`{"type":"text","text":""}`)
					block, _ = sjson.SetBytes(block, "text", text)
					parts = append(parts, string(block))
				}
				return true
			}
			if item.IsObject() && item.Get("type").String() == "text" &&
				strings.TrimSpace(item.Get("text").String()) != "" {
				parts = append(parts, item.Raw)
			}
			return true
		},
	)
	return parts
}

func rawJSONArray(items []string) []byte {
	if len(items) == 0 {
		return []byte("[]")
	}
	var builder strings.Builder
	builder.WriteByte('[')
	for i, item := range items {
		if i > 0 {
			builder.WriteByte(',')
		}
		builder.WriteString(item)
	}
	builder.WriteByte(']')
	return []byte(builder.String())
}

func isClaudeOAuthToken(apiKey string) bool {
	return strings.Contains(apiKey, "sk-ant-oat")
}

func applyClaudeToolPrefix(body []byte, prefix string) []byte {
	if prefix == "" {
		return body
	}

	// Collect built-in tool names (those with a non-empty "type" field) so we can
	// skip them consistently in both tools and message history.
	builtinTools := map[string]bool{}
	for _, name := range []string{"web_search", "code_execution", "text_editor", "computer"} {
		builtinTools[name] = true
	}

	if tools := gjson.GetBytes(body, "tools"); tools.Exists() && tools.IsArray() {
		tools.ForEach(
			func(index, tool gjson.Result) bool {
				// Skip built-in tools (web_search, code_execution, etc.) which have
				// a "type" field and require their name to remain unchanged.
				if tool.Get("type").Exists() && tool.Get("type").String() != "" {
					if n := tool.Get("name").String(); n != "" {
						builtinTools[n] = true
					}
					return true
				}
				name := tool.Get("name").String()
				if name == "" || strings.HasPrefix(name, prefix) {
					return true
				}
				path := fmt.Sprintf("tools.%d.name", index.Int())
				body, _ = sjson.SetBytes(body, path, prefix+name)
				return true
			},
		)
	}

	if gjson.GetBytes(body, "tool_choice.type").String() == "tool" {
		name := gjson.GetBytes(body, "tool_choice.name").String()
		if name != "" && !strings.HasPrefix(name, prefix) && !builtinTools[name] {
			body, _ = sjson.SetBytes(body, "tool_choice.name", prefix+name)
		}
	}

	if messages := gjson.GetBytes(body, "messages"); messages.Exists() && messages.IsArray() {
		messages.ForEach(
			func(msgIndex, msg gjson.Result) bool {
				content := msg.Get("content")
				if !content.Exists() || !content.IsArray() {
					return true
				}
				content.ForEach(
					func(contentIndex, part gjson.Result) bool {
						partType := part.Get("type").String()
						switch partType {
						case "tool_use":
							name := part.Get("name").String()
							if name == "" || strings.HasPrefix(name, prefix) || builtinTools[name] {
								return true
							}
							path := fmt.Sprintf("messages.%d.content.%d.name", msgIndex.Int(), contentIndex.Int())
							body, _ = sjson.SetBytes(body, path, prefix+name)
						case "tool_reference":
							toolName := part.Get("tool_name").String()
							if toolName == "" || strings.HasPrefix(toolName, prefix) || builtinTools[toolName] {
								return true
							}
							path := fmt.Sprintf("messages.%d.content.%d.tool_name", msgIndex.Int(), contentIndex.Int())
							body, _ = sjson.SetBytes(body, path, prefix+toolName)
						case "tool_result":
							// Handle nested tool_reference blocks inside tool_result.content[]
							nestedContent := part.Get("content")
							if nestedContent.Exists() && nestedContent.IsArray() {
								nestedContent.ForEach(
									func(nestedIndex, nestedPart gjson.Result) bool {
										if nestedPart.Get("type").String() == "tool_reference" {
											nestedToolName := nestedPart.Get("tool_name").String()
											if nestedToolName != "" && !strings.HasPrefix(
												nestedToolName, prefix,
											) && !builtinTools[nestedToolName] {
												nestedPath := fmt.Sprintf(
													"messages.%d.content.%d.content.%d.tool_name", msgIndex.Int(),
													contentIndex.Int(), nestedIndex.Int(),
												)
												body, _ = sjson.SetBytes(body, nestedPath, prefix+nestedToolName)
											}
										}
										return true
									},
								)
							}
						}
						return true
					},
				)
				return true
			},
		)
	}

	return body
}

func stripClaudeToolPrefixFromResponse(body []byte, prefix string) []byte {
	if prefix == "" {
		return body
	}
	content := gjson.GetBytes(body, "content")
	if !content.Exists() || !content.IsArray() {
		return body
	}
	content.ForEach(
		func(index, part gjson.Result) bool {
			partType := part.Get("type").String()
			switch partType {
			case "tool_use":
				name := part.Get("name").String()
				if !strings.HasPrefix(name, prefix) {
					return true
				}
				path := fmt.Sprintf("content.%d.name", index.Int())
				body, _ = sjson.SetBytes(body, path, strings.TrimPrefix(name, prefix))
			case "tool_reference":
				toolName := part.Get("tool_name").String()
				if !strings.HasPrefix(toolName, prefix) {
					return true
				}
				path := fmt.Sprintf("content.%d.tool_name", index.Int())
				body, _ = sjson.SetBytes(body, path, strings.TrimPrefix(toolName, prefix))
			case "tool_result":
				// Handle nested tool_reference blocks inside tool_result.content[]
				nestedContent := part.Get("content")
				if nestedContent.Exists() && nestedContent.IsArray() {
					nestedContent.ForEach(
						func(nestedIndex, nestedPart gjson.Result) bool {
							if nestedPart.Get("type").String() == "tool_reference" {
								nestedToolName := nestedPart.Get("tool_name").String()
								if strings.HasPrefix(nestedToolName, prefix) {
									nestedPath := fmt.Sprintf(
										"content.%d.content.%d.tool_name", index.Int(), nestedIndex.Int(),
									)
									body, _ = sjson.SetBytes(
										body, nestedPath, strings.TrimPrefix(nestedToolName, prefix),
									)
								}
							}
							return true
						},
					)
				}
			}
			return true
		},
	)
	return body
}

func stripClaudeToolPrefixFromStreamLine(line []byte, prefix string) []byte {
	if prefix == "" {
		return line
	}
	payload := jsonPayload(line)
	if len(payload) == 0 || !gjson.ValidBytes(payload) {
		return line
	}
	contentBlock := gjson.GetBytes(payload, "content_block")
	if !contentBlock.Exists() {
		return line
	}

	blockType := contentBlock.Get("type").String()
	var updated []byte
	var err error

	switch blockType {
	case "tool_use":
		name := contentBlock.Get("name").String()
		if !strings.HasPrefix(name, prefix) {
			return line
		}
		updated, err = sjson.SetBytes(payload, "content_block.name", strings.TrimPrefix(name, prefix))
		if err != nil {
			return line
		}
	case "tool_reference":
		toolName := contentBlock.Get("tool_name").String()
		if !strings.HasPrefix(toolName, prefix) {
			return line
		}
		updated, err = sjson.SetBytes(payload, "content_block.tool_name", strings.TrimPrefix(toolName, prefix))
		if err != nil {
			return line
		}
	default:
		return line
	}

	trimmed := bytes.TrimSpace(line)
	if bytes.HasPrefix(trimmed, []byte("data:")) {
		return append([]byte("data: "), updated...)
	}
	return updated
}

// getCloakConfigFromAuth extracts cloak configuration from auth attributes and metadata.
func getCloakConfigFromAuth(auth *cliproxyauth.Auth) (string, bool, []string, bool) {
	if auth == nil {
		return "", false, nil, false
	}
	lookup := func(key string) string {
		if auth.Attributes != nil {
			if value := strings.TrimSpace(auth.Attributes[key]); value != "" {
				return value
			}
		}
		return strings.TrimSpace(claudeauth.ReadMetadataString(&auth.Metadata, key))
	}
	cloakMode := lookup("cloak_mode")
	strictMode := strings.EqualFold(lookup("cloak_strict_mode"), "true")
	var sensitiveWords []string
	if words := lookup("cloak_sensitive_words"); words != "" {
		sensitiveWords = strings.Split(words, ",")
		for index := range sensitiveWords {
			sensitiveWords[index] = strings.TrimSpace(sensitiveWords[index])
		}
	}
	cacheUserID := strings.EqualFold(lookup("cloak_cache_user_id"), "true")
	return cloakMode, strictMode, sensitiveWords, cacheUserID
}

// resolveClaudeKeyCloakConfig finds the matching ClaudeKey config and returns its CloakConfig.
func resolveClaudeKeyCloakConfig(cfg *config.Config, auth *cliproxyauth.Auth) *config.CloakConfig {
	entry := resolveClaudeKeyConfig(cfg, auth)
	if entry == nil {
		return nil
	}
	return entry.Cloak
}

// applyCloaking applies the shared Claude wire policy and reports whether cloaking ran.
func applyCloaking(
	ctx context.Context,
	cfg *config.Config,
	auth *cliproxyauth.Auth,
	payload []byte,
	model string,
	apiKey string,
	confirmedClaudeCode bool,
	explicitCacheMode ...bool,
) ([]byte, bool, error) {
	policy, settings := resolveClaudeWirePolicy(cfg, auth, apiKey, confirmedClaudeCode)
	if !policy.Cloak {
		return payload, false, nil
	}
	if !settings.strictMode {
		if errSystem := validateClaudeCallerSystemBlocks(gjson.GetBytes(payload, "system")); errSystem != nil {
			return nil, false, errSystem
		}
	}

	fingerprint := resolveClaudeFingerprintPolicy(cfg, auth, apiKey)
	_, baseURL := claudeCreds(auth)
	cchSigning := claudeCCHSigningEnabled(apiKey, fingerprint.ProfileClaudeCodeCLI, baseURL)
	// The request that created the thread already supplied these instructions upstream.
	if !cliproxyauth.IsClaudeThreadContinuation(ctx) {
		payload = checkClaudeSystemInstructionsWithSigningModeAt(
			payload,
			settings.strictMode,
			cchSigning,
			helps.DefaultClaudeVersion(cfg),
			"cli",
			getClaudeWorkloadFromContext(ctx),
			claudeCodeCurrentTime(cfg, auth),
			isExplicitPromptCacheMode(payload) || (len(explicitCacheMode) > 0 && explicitCacheMode[0]),
			!policy.OAuth,
		)
	}
	if !helps.IsClaudeProbeOrHelperRequest(payload) {
		payload = applyClaudeCloakThinkingDisplay(payload, false)
	}
	if !fingerprint.ProfileClaudeCodeCLI {
		if strings.HasPrefix(model, "gpt-") {
			settings.cacheUserID = false
		}
		var errFakeUserID error
		payload, errFakeUserID = injectClaudeFakeUserID(ctx, payload, apiKey, settings.cacheUserID)
		if errFakeUserID != nil {
			return nil, false, errFakeUserID
		}
	}
	if len(settings.sensitiveWords) > 0 {
		matcher := buildSensitiveWordMatcher(settings.sensitiveWords)
		payload = obfuscateSensitiveWords(payload, matcher)
	}
	return payload, true, nil
}

// ensureCacheControl injects the default breakpoints used by the native request builder:
// the last system block and the last cacheable message. Tools are only marked when
// no cacheable system prompt exists, so translated requests still cover a large tools
// prefix without adding the redundant tools marker that native Claude Code omits.
// Each section injects independently and enforceCacheControlLimit applies the API cap.
func ensureCacheControl(payload []byte, systemOwned bool) []byte {
	payload, messageCached := materializeClaudeRootCacheControl(payload, systemOwned)
	if !claudePayloadHasCacheableSystem(payload) {
		payload = injectToolsCacheControl(payload)
	}
	if !systemOwned {
		payload = injectSystemCacheControl(payload)
	}
	if !messageCached {
		payload = injectMessagesCacheControl(payload)
	}
	return payload
}

func claudePayloadHasCacheableSystem(payload []byte) bool {
	system := gjson.GetBytes(payload, "system")
	switch {
	case !system.Exists():
		return false
	case system.IsArray():
		return claudeSystemCacheableIndex(system) >= 0
	case system.Type == gjson.String:
		return strings.TrimSpace(system.String()) != ""
	default:
		return false
	}
}

func isExplicitPromptCacheMode(payloads ...[]byte) bool {
	for _, payload := range payloads {
		if strings.EqualFold(
			strings.TrimSpace(gjson.GetBytes(payload, "prompt_cache_options.mode").String()), "explicit",
		) {
			return true
		}
	}
	return false
}

func stripPromptCacheOptions(payload []byte) ([]byte, error) {
	if !gjson.GetBytes(payload, "prompt_cache_options").Exists() {
		return payload, nil
	}
	return sjson.DeleteBytes(payload, "prompt_cache_options")
}

func shouldEnsureCacheControl(payload []byte, cloaked, confirmedClaudeCode bool) bool {
	return !confirmedClaudeCode && (cloaked || countCacheControls(payload) == 0)
}

func countCacheControls(payload []byte) int {
	count := 0
	forEachClaudeCacheControlBlock(
		payload, func(_ string, block gjson.Result) {
			if claudeCacheMarker(block) {
				count++
			}
		},
	)
	return count
}

func claudeCacheMarker(block gjson.Result) bool {
	return block.Get("cache_control.type").Str == "ephemeral"
}

func claudeSystemCacheableIndex(system gjson.Result) int {
	for i, block := range slices.Backward(system.Array()) {
		if claudeCacheableSystemBlock(block) {
			return i
		}
	}
	return -1
}

func claudeCacheableSystemBlock(block gjson.Result) bool {
	kind := block.Get("type").Str
	return (kind == "text" || kind == "") && strings.TrimSpace(block.Get("text").Str) != ""
}

func claudeCacheableTool(tool gjson.Result) bool {
	return tool.IsObject() && !tool.Get("defer_loading").Bool()
}

func materializeClaudeRootCacheControl(payload []byte, systemOwned bool) ([]byte, bool) {
	root := gjson.GetBytes(payload, "cache_control")
	if root.Get("type").Str != "ephemeral" {
		return payload, false
	}
	path, block := claudeRollingCacheTarget(payload)
	inMessages := path != ""
	if path == "" && !systemOwned {
		system := gjson.GetBytes(payload, "system")
		if system.Type == gjson.String && strings.TrimSpace(system.Str) != "" {
			path, block = "system", system
		} else if system.IsArray() {
			if index := claudeSystemCacheableIndex(system); index >= 0 {
				path = fmt.Sprintf("system.%d", index)
				block = system.Get(strconv.Itoa(index))
			}
		}
	}
	if path == "" {
		tools := gjson.GetBytes(payload, "tools").Array()
		for i, tool := range slices.Backward(tools) {
			if claudeCacheableTool(tool) {
				path, block = fmt.Sprintf("tools.%d", i), tool
				break
			}
		}
	}
	if path == "" {
		return payload, false
	}
	updated := payload
	if existing := block.Get("cache_control"); !existing.Exists() || existing.Type == gjson.Null {
		updated = setClaudeCacheControlAt(payload, path, block, root.Raw)
		if bytes.Equal(payload, updated) {
			return payload, false
		}
	} else if existing.Raw != root.Raw {
		return payload, inMessages
	}
	withoutRoot, err := sjson.DeleteBytes(updated, "cache_control")
	if err != nil {
		log.Warnf("failed to remove Claude root cache_control: %v", err)
		return payload, false
	}
	return withoutRoot, inMessages
}

const claudeCacheControlTTL1h = "1h"

func claudeCloakCacheTTL(cfg *config.Config, auth *cliproxyauth.Auth) string {
	value := ""
	if key := resolveClaudeKeyCloakConfig(cfg, auth); key != nil {
		value = key.CacheTTL
	}
	if auth != nil && strings.TrimSpace(value) == "" {
		value = auth.Attributes["cloak_cache_ttl"]
		if strings.TrimSpace(value) == "" {
			value = claudeauth.ReadMetadataString(&auth.Metadata, "cloak_cache_ttl")
		}
		if strings.TrimSpace(value) == "" {
			if raw, found := util.ReadClaudeMetadataValue(&auth.Metadata, "credential_options"); found {
				if options, ok := raw.(map[string]any); ok {
					if cloak, ok := options["cloak"].(map[string]any); ok {
						value, _ = cloak["cache-ttl"].(string)
					}
				}
			}
		}
	}
	value = strings.ToLower(strings.TrimSpace(value))
	if value != "" && value != "5m" && value != "1h" {
		log.Warn("Claude credential cloak_cache_ttl must be empty, 5m, or 1h; using the configured default")
		value = ""
	}
	if value == "" && cfg != nil {
		value = strings.ToLower(strings.TrimSpace(cfg.Claude.CloakCacheTTL))
	}
	if value == "" {
		return claudeCacheControlTTL1h
	}
	return value
}

func claudeCacheMarkerIdentity(block gjson.Result) string {
	var object map[string]any
	if json.Unmarshal([]byte(block.Raw), &object) != nil {
		return ""
	}
	delete(object, "cache_control")
	if text, ok := object["text"].(string); ok {
		text = strings.TrimPrefix(text, "<system-reminder>\n")
		text = strings.TrimSuffix(text, "</system-reminder>")
		object["text"] = strings.TrimSpace(text)
	}
	encoded, err := json.Marshal(object)
	if err != nil {
		return ""
	}
	return string(encoded)
}

func upgradeClaudeCacheControlTTL(payload []byte, ttl string, callerPayloads ...[]byte) []byte {
	if ttl == "" || len(payload) == 0 || !gjson.ValidBytes(payload) {
		return payload
	}
	explicit := make(map[string]bool)
	has5m, has1h := false, false
	for _, caller := range callerPayloads {
		record := func(_ string, block gjson.Result) {
			if !claudeCacheMarker(block) {
				return
			}
			explicit[claudeCacheMarkerIdentity(block)] = true
			if block.Get("cache_control.ttl").String() == "1h" {
				has1h = true
			} else {
				has5m = true
			}
		}
		forEachClaudeCacheControlBlock(caller, record)
		if root := gjson.GetBytes(caller, "cache_control"); root.Get("type").Str == "ephemeral" {
			has1h = has1h || root.Get("ttl").Str == "1h"
			has5m = has5m || root.Get("ttl").Str != "1h"
		}
	}
	if has5m && !has1h {
		ttl = "5m"
	}
	type marker struct {
		path   string
		block  gjson.Result
		caller bool
	}
	var markers []marker
	last1h := -1
	forEachClaudeCacheControlBlock(
		payload, func(path string, block gjson.Result) {
			if !claudeCacheMarker(block) {
				return
			}
			caller := explicit[claudeCacheMarkerIdentity(block)] || block.Get("cache_control.ttl").Exists()
			markers = append(markers, marker{path: path, block: block, caller: caller})
			if block.Get("cache_control.ttl").Str == "1h" {
				last1h = len(markers) - 1
			}
		},
	)
	seen5m := false
	for index, item := range markers {
		if item.caller {
			seen5m = seen5m || item.block.Get("cache_control.ttl").Str != "1h"
			continue
		}
		value := ttl
		if index < last1h {
			value = "1h"
		} else if seen5m {
			value = "5m"
		}
		if value == "5m" {
			continue
		}
		var cacheControl strings.Builder
		cacheControl.WriteString(`{"type":"ephemeral","ttl":`)
		cacheControl.WriteString(marshalClaudeJSONString(value))
		item.block.Get("cache_control").ForEach(
			func(key, field gjson.Result) bool {
				if key.Str != "type" && key.Str != "ttl" {
					cacheControl.WriteByte(',')
					cacheControl.WriteString(marshalClaudeJSONString(key.Str))
					cacheControl.WriteByte(':')
					cacheControl.WriteString(field.Raw)
				}
				return true
			},
		)
		cacheControl.WriteByte('}')
		updated, err := sjson.SetRawBytes(payload, item.path+".cache_control", []byte(cacheControl.String()))
		if err != nil {
			log.Warnf("set Claude cache TTL: %v", err)
			return payload
		}
		payload = updated
	}
	return payload
}

func forEachClaudeCacheControlBlock(payload []byte, visit func(path string, block gjson.Result)) {
	if tools := gjson.GetBytes(payload, "tools"); tools.IsArray() {
		tools.ForEach(
			func(index, item gjson.Result) bool {
				if claudeCacheableTool(item) {
					visit(fmt.Sprintf("tools.%d", int(index.Int())), item)
				}
				return true
			},
		)
	}
	if system := gjson.GetBytes(payload, "system"); system.IsArray() {
		system.ForEach(
			func(index, item gjson.Result) bool {
				if claudeCacheableSystemBlock(item) {
					visit(fmt.Sprintf("system.%d", int(index.Int())), item)
				}
				return true
			},
		)
	}
	if messages := gjson.GetBytes(payload, "messages"); messages.IsArray() {
		messages.ForEach(
			func(messageIndex, message gjson.Result) bool {
				content := message.Get("content")
				if !content.IsArray() {
					return true
				}
				content.ForEach(
					func(itemIndex, item gjson.Result) bool {
						if !claudeCacheableMessageBlock(item) {
							return true
						}
						visit(
							fmt.Sprintf("messages.%d.content.%d", int(messageIndex.Int()), int(itemIndex.Int())),
							item,
						)
						return true
					},
				)
				return true
			},
		)
	}
}

// A global breakpoint cannot follow a private breakpoint in the same cache prefix.
func normalizeClaudeCacheScope(body []byte) ([]byte, error) {
	if !bytes.Contains(body, []byte(`"global"`)) {
		return body, nil
	}
	private := false
	var err error
	visit := func(path string, block gjson.Result) {
		if err != nil || !claudeCacheMarker(block) {
			return
		}
		if block.Get("cache_control.scope").Str != "global" {
			private = true
		} else if private {
			if path != "" {
				path += "."
			}
			body, err = sjson.DeleteBytes(body, path+"cache_control.scope")
		}
	}
	forEachClaudeCacheControlBlock(body, visit)
	visit("", gjson.ParseBytes(body))
	return body, err
}

// normalizeCacheControlTTL promotes generated markers before a caller's one-hour marker.
func normalizeCacheControlTTL(payload []byte, callerPayloads ...[]byte) []byte {
	return upgradeClaudeCacheControlTTL(payload, "5m", callerPayloads...)
}

// enforceCacheControlLimit removes excess cache_control blocks from a payload
// so the total does not exceed the Anthropic API limit (currently 4).
//
// Anthropic evaluates cache breakpoints in order: tools → system → messages.
// The most valuable breakpoints are:
//  1. Last tool         — caches ALL tool definitions
//  2. Last system block — caches ALL system content
//  3. Recent messages   — cache conversation context
//
// Removal priority (strip lowest-value first):
//
//	Phase 1: system blocks earliest-first, preserving the last one.
//	Phase 2: tool blocks earliest-first, preserving the last one.
//	Phase 3: message content blocks earliest-first.
//	Phase 4: remaining system blocks (last system).
//	Phase 5: remaining tool blocks (last tool).
func enforceCacheControlLimit(payload []byte, maxBlocks int) []byte {
	if len(payload) == 0 || !gjson.ValidBytes(payload) {
		return payload
	}

	thread := gjson.GetBytes(payload, "thread")
	if thread.Exists() && thread.Type != gjson.Null && maxBlocks > 0 {
		maxBlocks--
	}

	if claudeCacheMarker(gjson.ParseBytes(payload)) && maxBlocks > 0 {
		maxBlocks--
	}
	total := countCacheControls(payload)
	if total <= maxBlocks {
		return payload
	}

	excess := total - maxBlocks

	system := gjson.GetBytes(payload, "system")
	if system.IsArray() {
		lastIdx := -1
		system.ForEach(
			func(idx, item gjson.Result) bool {
				if claudeCacheableSystemBlock(item) && claudeCacheMarker(item) {
					lastIdx = int(idx.Int())
				}
				return true
			},
		)
		if lastIdx >= 0 {
			system.ForEach(
				func(idx, item gjson.Result) bool {
					if excess <= 0 {
						return false
					}
					i := int(idx.Int())
					if i == lastIdx || !(claudeCacheableSystemBlock(item) && claudeCacheMarker(item)) {
						return true
					}
					updated, errDel := sjson.DeleteBytes(payload, fmt.Sprintf("system.%d.cache_control", i))
					if errDel != nil {
						return true
					}
					payload = updated
					excess--
					return true
				},
			)
		}
	}
	if excess <= 0 {
		return payload
	}

	tools := gjson.GetBytes(payload, "tools")
	if tools.IsArray() {
		lastIdx := -1
		tools.ForEach(
			func(idx, item gjson.Result) bool {
				if claudeCacheableTool(item) && claudeCacheMarker(item) {
					lastIdx = int(idx.Int())
				}
				return true
			},
		)
		if lastIdx >= 0 {
			tools.ForEach(
				func(idx, item gjson.Result) bool {
					if excess <= 0 {
						return false
					}
					i := int(idx.Int())
					if i == lastIdx || !(claudeCacheableTool(item) && claudeCacheMarker(item)) {
						return true
					}
					updated, errDel := sjson.DeleteBytes(payload, fmt.Sprintf("tools.%d.cache_control", i))
					if errDel != nil {
						return true
					}
					payload = updated
					excess--
					return true
				},
			)
		}
	}
	if excess <= 0 {
		return payload
	}

	messages := gjson.GetBytes(payload, "messages")
	if messages.IsArray() {
		messages.ForEach(
			func(msgIdx, msg gjson.Result) bool {
				if excess <= 0 {
					return false
				}
				content := msg.Get("content")
				if !content.IsArray() {
					return true
				}
				content.ForEach(
					func(itemIdx, item gjson.Result) bool {
						if excess <= 0 {
							return false
						}
						if !(claudeCacheableMessageBlock(item) && claudeCacheMarker(item)) {
							return true
						}
						path := fmt.Sprintf(
							"messages.%d.content.%d.cache_control", int(msgIdx.Int()), int(itemIdx.Int()),
						)
						updated, errDel := sjson.DeleteBytes(payload, path)
						if errDel != nil {
							return true
						}
						payload = updated
						excess--
						return true
					},
				)
				return true
			},
		)
	}
	if excess <= 0 {
		return payload
	}

	system = gjson.GetBytes(payload, "system")
	if system.IsArray() {
		system.ForEach(
			func(idx, item gjson.Result) bool {
				if excess <= 0 {
					return false
				}
				if !(claudeCacheableSystemBlock(item) && claudeCacheMarker(item)) {
					return true
				}
				updated, errDel := sjson.DeleteBytes(payload, fmt.Sprintf("system.%d.cache_control", int(idx.Int())))
				if errDel != nil {
					return true
				}
				payload = updated
				excess--
				return true
			},
		)
	}
	if excess <= 0 {
		return payload
	}

	tools = gjson.GetBytes(payload, "tools")
	if tools.IsArray() {
		tools.ForEach(
			func(idx, item gjson.Result) bool {
				if excess <= 0 {
					return false
				}
				if !(claudeCacheableTool(item) && claudeCacheMarker(item)) {
					return true
				}
				updated, errDel := sjson.DeleteBytes(payload, fmt.Sprintf("tools.%d.cache_control", int(idx.Int())))
				if errDel != nil {
					return true
				}
				payload = updated
				excess--
				return true
			},
		)
	}

	return payload
}

// injectMessagesCacheControl adds cache_control to the message selected by the
// native rolling-breakpoint rules. User turns are eligible. Assistant turns are
// eligible unless their final array block is thinking-like. Internal system turns
// are skipped, except for the native final-system string special case.
func injectMessagesCacheControl(payload []byte) []byte {
	path, content := claudeRollingCacheTarget(payload)
	messagePath, _, _ := strings.Cut(path, ".content")
	if path == "" || messageContentHasCacheControl(gjson.GetBytes(payload, messagePath+".content")) {
		return payload
	}
	return setClaudeCacheControlAt(payload, path, content, `{"type":"ephemeral"}`)
}

func claudeRollingCacheTarget(payload []byte) (string, gjson.Result) {
	messages := gjson.GetBytes(payload, "messages").Array()
	for index, message := range slices.Backward(messages) {
		content := message.Get("content")
		role := message.Get("role").Str
		if role != "user" && role != "assistant" {
			continue
		}
		contentPath := fmt.Sprintf("messages.%d.content", index)
		var target string
		var block gjson.Result
		switch {
		case content.Type == gjson.String && strings.TrimSpace(content.Str) != "":
			target, block = contentPath, content
		case content.IsArray():
			for i, item := range slices.Backward(content.Array()) {
				kind := item.Get("type").Str
				if role == "assistant" && (kind == "thinking" || kind == "redacted_thinking") {
					break
				}
				if claudeCacheableMessageBlock(item) {
					target, block = fmt.Sprintf("%s.%d", contentPath, i), item
					break
				}
			}
		}
		if target != "" {
			last := messages[len(messages)-1]
			trailing := last.Get("content")
			if last.Get("role").Str == "system" && trailing.Type == gjson.String &&
				strings.TrimSpace(trailing.Str) != "" {
				return fmt.Sprintf("messages.%d.content", len(messages)-1), trailing
			}
			return target, block
		}
	}
	return "", gjson.Result{}
}

func claudeCacheableMessageBlock(block gjson.Result) bool {
	if !block.IsObject() {
		return false
	}
	switch block.Get("type").Str {
	case "thinking", "redacted_thinking":
		return false
	case "text":
		return strings.TrimSpace(block.Get("text").Str) != ""
	default:
		return true
	}
}

func setClaudeCacheControlAt(payload []byte, path string, block gjson.Result, raw string) []byte {
	var updated []byte
	var err error
	if block.Type == gjson.String {
		content := "[" + (claudeForwardedSystemBlock{cacheControl: raw}).textBlock(block.Str, nil) + "]"
		updated, err = sjson.SetRawBytes(payload, path, []byte(content))
	} else {
		updated, err = sjson.SetRawBytes(payload, path+".cache_control", []byte(raw))
	}
	if err != nil {
		log.Warnf("failed to place Claude cache_control: %v", err)
		return payload
	}
	return updated
}

func messageContentHasCacheControl(content gjson.Result) bool {
	if !content.IsArray() {
		return false
	}
	found := false
	content.ForEach(
		func(_, item gjson.Result) bool {
			if claudeCacheableMessageBlock(item) && claudeCacheMarker(item) {
				found = true
				return false
			}
			return true
		},
	)
	return found
}

// injectToolsCacheControl adds cache_control to the last non-deferred tool in the tools array.
// Deferred tools cannot use prompt caching, so trailing deferred tools are skipped.
// This only adds cache_control if NO tool in the array already has it.
func injectToolsCacheControl(payload []byte) []byte {
	tools := gjson.GetBytes(payload, "tools")
	if !tools.Exists() || !tools.IsArray() {
		return payload
	}

	// Check if ANY tool already has cache_control and find the last eligible tool.
	hasCacheControlInTools := false
	lastEligibleToolIndex := -1
	tools.ForEach(
		func(index, tool gjson.Result) bool {
			if !claudeCacheableTool(tool) {
				return true
			}
			if claudeCacheMarker(tool) {
				hasCacheControlInTools = true
				return false
			}
			lastEligibleToolIndex = int(index.Int())
			return true
		},
	)
	if hasCacheControlInTools || lastEligibleToolIndex < 0 {
		return payload
	}

	lastToolPath := fmt.Sprintf("tools.%d.cache_control", lastEligibleToolIndex)
	result, err := sjson.SetBytes(payload, lastToolPath, map[string]string{"type": "ephemeral"})
	if err != nil {
		log.Warnf("failed to inject cache_control into tools array: %v", err)
		return payload
	}

	return result
}

// injectSystemCacheControl adds cache_control to the last element in the system prompt.
// Converts string system prompts to array format if needed.
// This only adds cache_control if NO system element already has it.
func injectSystemCacheControl(payload []byte) []byte {
	system := gjson.GetBytes(payload, "system")
	if !system.Exists() {
		return payload
	}

	if system.IsArray() {
		lastIndex := claudeSystemCacheableIndex(system)
		if lastIndex < 0 {
			return payload
		}

		// Check if ANY system element already has cache_control
		hasCacheControlInSystem := false
		system.ForEach(
			func(_, item gjson.Result) bool {
				if claudeCacheableSystemBlock(item) && claudeCacheMarker(item) {
					hasCacheControlInSystem = true
					return false
				}
				return true
			},
		)
		if hasCacheControlInSystem {
			return payload
		}

		// Add cache_control to the last system element
		lastSystemPath := fmt.Sprintf("system.%d.cache_control", lastIndex)
		result, err := sjson.SetBytes(payload, lastSystemPath, map[string]string{"type": "ephemeral"})
		if err != nil {
			log.Warnf("failed to inject cache_control into system array: %v", err)
			return payload
		}
		payload = result
	} else if system.Type == gjson.String && strings.TrimSpace(system.Str) != "" {
		if strings.TrimSpace(system.String()) == "" {
			return payload
		}
		newSystem := "[" + buildClaudeTextBlock(
			system.String(),
			map[string]string{"type": "ephemeral"},
		) + "]"
		result, err := sjson.SetRawBytes(payload, "system", []byte(newSystem))
		if err != nil {
			log.Warnf("failed to inject cache_control into system string: %v", err)
			return payload
		}
		payload = result
	}

	return payload
}

func sanitizeClaudeWebSearchDomains(body []byte) ([]byte, error) {
	tools := gjson.GetBytes(body, "tools")
	if !tools.IsArray() {
		return body, nil
	}
	for index, tool := range tools.Array() {
		if !strings.HasPrefix(tool.Get("type").String(), "web_search_") {
			continue
		}
		for _, field := range []string{"allowed_domains", "blocked_domains"} {
			value := tool.Get(field)
			if !value.IsArray() || len(value.Array()) != 0 {
				continue
			}
			var err error
			body, err = sjson.DeleteBytes(body, fmt.Sprintf("tools.%d.%s", index, field))
			if err != nil {
				return nil, fmt.Errorf("normalize Claude web search domains: %w", err)
			}
		}
	}
	return body, nil
}
