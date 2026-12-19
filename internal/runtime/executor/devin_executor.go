package executor

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	devinauth "github.com/Pyrokine/CLIProxyAPI/v6/internal/auth/devin"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/clienterror"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor/helps"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/signature"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/thinking"
	translatorcommon "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/common"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/google/uuid"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const maxDevinErrorBodySize = 1 << 20

// DevinExecutor executes requests against Devin's Connect-RPC chat backend.
type DevinExecutor struct {
	cfg *config.Config

	matcherMu     sync.RWMutex
	lastWordsKey  string
	cachedMatcher *helps.SensitiveWordMatcher
}

type devinPreparedRequest struct {
	body      []byte
	httpReq   *http.Request
	reporter  *usageReporter
	reasoning translatorcommon.DevinResponsesReasoning
}

// NewDevinExecutor creates a Devin executor.
func NewDevinExecutor(cfg *config.Config) *DevinExecutor {
	return &DevinExecutor{cfg: cfg}
}

// Identifier returns the executor identifier.
func (e *DevinExecutor) Identifier() string { return "devin" }

// RequestToFormat reports the intermediate request format consumed by Devin.
func (e *DevinExecutor) RequestToFormat(
	_ cliproxyexecutor.Request,
	_ cliproxyexecutor.Options,
) sdktranslator.Format {
	return sdktranslator.FormatInteractions
}

// PrepareRequest applies Devin authentication and Connect-RPC headers.
func (e *DevinExecutor) PrepareRequest(req *http.Request, auth *cliproxyauth.Auth) error {
	if req == nil {
		return nil
	}
	token, _, _ := devinAuthCredentials(auth)
	basic := ""
	if token != "" {
		basic = "Basic " + token + "-" + token
	}
	util.ApplyCredentialHeader(req, "Authorization", basic)
	req.Header.Set("Content-Type", "application/connect+proto")
	req.Header.Set("Connect-Protocol-Version", "1")
	req.Header.Set("Accept", "*/*")
	if !isDevinUnaryRequest(req) && req.Header.Get("Sentry-Trace") == "" {
		req.Header.Set("Sentry-Trace", helps.GenerateDevinSentryTrace())
	}
	req.Header["User-Agent"] = []string{""}
	if auth != nil {
		util.ApplyCustomHeadersFromAttrs(req, auth.Attributes)
	}
	return nil
}

func isDevinUnaryRequest(req *http.Request) bool {
	if req == nil || req.URL == nil {
		return false
	}
	path := req.URL.Path
	return strings.Contains(path, "GetUserStatus") ||
		strings.Contains(path, "GetCliModelConfigs") ||
		strings.Contains(path, "SeatManagementService")
}

// HttpRequest applies Devin credentials to an arbitrary request and executes it.
func (e *DevinExecutor) HttpRequest(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	req *http.Request,
) (*http.Response, error) {
	if req == nil {
		return nil, errors.New("devin executor: request is nil")
	}
	if ctx == nil {
		ctx = req.Context()
	}
	httpReq := req.WithContext(ctx)
	if err := e.PrepareRequest(httpReq, auth); err != nil {
		return nil, err
	}
	return newDevinHTTPClient(ctx, e.cfg, auth, 0).Do(httpReq)
}

// Execute performs a non-streaming Devin request.
func (e *DevinExecutor) Execute(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
) (resp cliproxyexecutor.Response, err error) {
	opts.OriginalRequest = originalRequestPayload(req, opts)
	prepared, compaction, err := e.prepareDevinExecution(ctx, auth, &req, &opts, false)
	if err != nil {
		return resp, err
	}
	ctx = prepared.reporter.withContext(ctx)
	defer prepared.reporter.trackFailure(ctx, &err)

	httpResp, err := e.sendDevinRequest(ctx, auth, prepared)
	if err != nil {
		return resp, err
	}
	defer func() {
		if closeErr := httpResp.Body.Close(); closeErr != nil {
			log.Errorf("devin executor: close response body error: %v", closeErr)
		}
	}()

	recordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone(), httpResp)
	if httpResp.StatusCode < http.StatusOK || httpResp.StatusCode >= http.StatusMultipleChoices {
		body, _ := io.ReadAll(io.LimitReader(httpResp.Body, maxDevinErrorBodySize))
		appendAPIResponseChunk(ctx, e.cfg, body)
		err = devinQuotaScopedError(
			classifyDevinRequestRejection(newUpstreamStatusErr(httpResp.StatusCode, body, httpResp.Header), body),
			auth,
			time.Now(),
			false,
			e.cfg != nil && e.cfg.Devin.ModelLevelCooling,
		)
		return resp, err
	}

	responseFormat := devinResponseFormat(opts)
	interaction, summary, observedUsage, consumeErr := consumeDevinFrames(
		httpResp.Body,
		req.Model,
		opts.OriginalRequest,
		prepared.reasoning.Validate,
	)
	if len(summary) > 0 {
		appendAPIResponseChunk(ctx, e.cfg, summary)
	}
	if observedUsage != nil {
		prepared.reporter.setResponseModel(observedUsage.ModelName)
	}
	if consumeErr == nil && responseFormat != sdktranslator.FormatInteractions {
		for index, step := range gjson.GetBytes(interaction, "steps").Array() {
			if !step.Get("is_custom_tool_call").Bool() {
				continue
			}
			arguments, errBridge := devinCustomToolArguments(
				step.Get("name").String(), step.Get("arguments").String(), opts,
			)
			if errBridge != nil {
				consumeErr = devinProtocolError(errBridge.Error())
				break
			}
			interaction, consumeErr = sjson.SetRawBytes(
				interaction, fmt.Sprintf("steps.%d.arguments", index), []byte(arguments),
			)
			if consumeErr != nil {
				break
			}
		}
	}
	if consumeErr != nil {
		consumeErr = devinQuotaScopedError(
			consumeErr, auth, time.Now(), true, e.cfg != nil && e.cfg.Devin.ModelLevelCooling,
		)
		recordAPIResponseError(ctx, e.cfg, consumeErr)
		prepared.reporter.publishFailureWithDetail(ctx, devinUsageDetail(observedUsage), consumeErr)
		return resp, consumeErr
	}

	observedDetail := devinUsageWithCacheWrites(parseInteractionsUsage(interaction))
	observedDetail.CacheReadReported = observedUsage != nil && observedUsage.CachedTokensPresent
	cacheWriteReported := observedUsage != nil && observedUsage.CacheWriteTokensPresent
	observedDetail.CacheWriteReported = &cacheWriteReported
	var parameter any
	translated := sdktranslator.TranslateNonStream(
		translatorcommon.WithDevinResponsesReasoning(ctx, prepared.reasoning),
		sdktranslator.FormatInteractions,
		responseFormat,
		req.Model,
		opts.OriginalRequest,
		prepared.body,
		interaction,
		&parameter,
	)
	errTranslate := sdktranslator.ResponseTranslationError(&parameter)
	if errTranslate == nil && compaction != nil && compaction.summary {
		if errTranslate = ctx.Err(); errTranslate == nil {
			translated, errTranslate = buildDevinCompactionResponse(translated, compaction.scope)
		}
	}
	if errTranslate != nil || len(translated) == 0 {
		if errTranslate == nil {
			errTranslate = markResponseStarted(
				statusErr{
					code: http.StatusBadGateway, msg: "upstream response translation returned an empty payload",
				},
			)
		}
		recordAPIResponseError(ctx, e.cfg, errTranslate)
		prepared.reporter.publishFailureWithDetail(
			ctx, observedDetail, errTranslate,
		)
		return resp, errTranslate
	}
	prepared.reporter.publish(ctx, observedDetail)
	return cliproxyexecutor.Response{
		Payload: translated,
		Headers: httpResp.Header.Clone(),
	}, nil
}

// ExecuteStream performs a streaming Devin request.
func (e *DevinExecutor) ExecuteStream(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
) (_ *cliproxyexecutor.StreamResult, err error) {
	opts.OriginalRequest = originalRequestPayload(req, opts)
	if devinCompactionRequested(req, opts) {
		result, err := e.Execute(ctx, auth, req, opts)
		if err != nil {
			return nil, err
		}
		if err = ctx.Err(); err != nil {
			return nil, err
		}
		return streamResponsesCompaction(result)
	}
	prepared, _, err := e.prepareDevinExecution(ctx, auth, &req, &opts, true)
	if err != nil {
		return nil, err
	}
	ctx = prepared.reporter.withContext(ctx)
	defer prepared.reporter.trackFailure(ctx, &err)

	httpResp, err := e.sendDevinRequest(ctx, auth, prepared)
	if err != nil {
		return nil, err
	}
	recordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone(), httpResp)
	if httpResp.StatusCode < http.StatusOK || httpResp.StatusCode >= http.StatusMultipleChoices {
		body, _ := io.ReadAll(io.LimitReader(httpResp.Body, maxDevinErrorBodySize))
		if closeErr := httpResp.Body.Close(); closeErr != nil {
			log.Errorf("devin executor: close error response body error: %v", closeErr)
		}
		appendAPIResponseChunk(ctx, e.cfg, body)
		return nil, devinQuotaScopedError(
			classifyDevinRequestRejection(newUpstreamStatusErr(httpResp.StatusCode, body, httpResp.Header), body),
			auth,
			time.Now(),
			false,
			e.cfg != nil && e.cfg.Devin.ModelLevelCooling,
		)
	}

	out := make(chan cliproxyexecutor.StreamChunk)
	streamCtx, cancelStream := context.WithCancel(translatorcommon.WithDevinResponsesReasoning(ctx, prepared.reasoning))
	go func() {
		select {
		case <-streamCtx.Done():
			_ = httpResp.Body.Close()
		case <-ctx.Done():
			_ = httpResp.Body.Close()
		}
	}()
	go func() {
		defer close(out)
		defer cancelStream()
		defer func() {
			if closeErr := httpResp.Body.Close(); closeErr != nil {
				log.Errorf("devin executor: close stream body error: %v", closeErr)
			}
		}()
		e.streamDevinFrames(
			auth, streamCtx,
			httpResp.Body,
			req,
			opts,
			prepared.body,
			prepared.reporter,
			out,
		)
	}()

	return &cliproxyexecutor.StreamResult{
		Headers: httpResp.Header.Clone(),
		Chunks:  out,
	}, nil
}

func (e *DevinExecutor) prepareDevinExecution(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	req *cliproxyexecutor.Request,
	opts *cliproxyexecutor.Options,
	stream bool,
) (*devinPreparedRequest, *devinCompaction, error) {
	compaction, err := prepareDevinCompaction(ctx, auth, req, opts)
	if err != nil {
		return nil, nil, err
	}
	prepared, err := e.prepareDevinRequest(ctx, auth, *req, *opts, stream, compaction)
	return prepared, compaction, err
}

func (e *DevinExecutor) sendDevinRequest(
	ctx context.Context, auth *cliproxyauth.Auth, prepared *devinPreparedRequest,
) (*http.Response, error) {
	httpClient := prepared.reporter.trackHTTPClient(newDevinHTTPClient(ctx, e.cfg, auth, 0))
	httpResp, err := httpClient.Do(prepared.httpReq)
	if err != nil {
		recordAPIResponseError(ctx, e.cfg, err, httpResp)
	}
	return httpResp, err
}

func (e *DevinExecutor) prepareDevinRequest(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
	stream bool,
	compaction *devinCompaction,
) (*devinPreparedRequest, error) {
	token, baseURL, deviceSeed := devinAuthCredentials(auth)
	if token == "" {
		return nil, statusErr{
			code:          http.StatusUnauthorized,
			msg:           "devin credentials missing: api_key or session_token required",
			dispatchPhase: cliproxyexecutor.DispatchPhaseNotSent,
		}
	}

	from := opts.SourceFormat
	if from == "" {
		from = sdktranslator.FormatInteractions
	}
	originalSource := opts.OriginalRequest
	if len(originalSource) == 0 {
		originalSource = req.Payload
	}
	var replayType func(string) string
	scope := devinResponsesReasoningScope(ctx, auth, req, opts, token, baseURL)
	translateCtx := ctx
	if from == sdktranslator.FormatOpenAIResponse {
		replayType = scope.replayType
		translateCtx = translatorcommon.WithDevinResponsesReasoning(
			ctx, translatorcommon.DevinResponsesReasoning{ReplayType: replayType},
		)
	}
	body, err := translateDevinRequest(translateCtx, from, req.Model, req.Payload, stream)
	if err != nil {
		return nil, err
	}
	originalTranslated, _ := translateDevinRequest(translateCtx, from, req.Model, originalSource, stream)
	body = applyPayloadConfigWithRequest(
		e.cfg,
		thinking.ParseSuffix(req.Model).ModelName,
		sdktranslator.FormatInteractions.String(),
		from.String(),
		"",
		body,
		originalTranslated,
		payloadRequestedModel(opts, req.Model),
		payloadRequestPath(opts),
		opts.Headers,
		e.Identifier(),
	)
	if len(body) == 0 || !gjson.ValidBytes(body) {
		return nil, devinRequestError(errors.New("translated Devin request is not valid JSON"))
	}
	generation := firstExistingDevinResult(
		gjson.GetBytes(body, "generation_config"), gjson.GetBytes(body, "generationConfig"),
	)
	for _, field := range []string{
		"presence_penalty", "frequency_penalty", "stop_sequences", "presencePenalty", "frequencyPenalty",
		"stopSequences",
	} {
		if generation.Get(field).Exists() {
			return nil, devinRequestError(fmt.Errorf("devin does not support generation_config.%s", field))
		}
	}
	topP := firstExistingDevinResult(generation.Get("top_p"), generation.Get("topP"))
	if topP.Exists() && (topP.Type != gjson.Number || topP.Float() < 0 || topP.Float() > 1) {
		return nil, devinRequestError(
			errors.New("devin generation_config.top_p must be a number between 0 and 1"),
		)
	}

	parsed := parseDevinInteractionsPayload(body, opts.OriginalRequest, replayType)
	turns := gjson.GetBytes(body, "input")
	roleField, userRole := "type", "user_input"
	if !turns.IsArray() {
		turns = gjson.GetBytes(body, "messages")
		roleField, userRole = "role", "user"
	}
	promptIndex := 0
	dropEmptyPrompts := make([]bool, len(parsed.prompts))
	for _, turn := range turns.Array() {
		if !strings.EqualFold(strings.TrimSpace(turn.Get(roleField).String()), userRole) {
			continue
		}
		for parsed.prompts[promptIndex].Source != 1 {
			promptIndex++
		}
		prompt := parsed.prompts[promptIndex]
		promptIndex++
		if strings.TrimSpace(prompt.Content) != "" || len(prompt.Images) > 0 {
			continue
		}
		unsupported := false
		for _, part := range turn.Get("content").Array() {
			switch strings.ToLower(strings.TrimSpace(part.Get("type").String())) {
			case "", "text", "input_text", "output_text":
			default:
				unsupported = true
			}
		}
		if !unsupported {
			continue
		}
		sameTurnSendable := false
		for neighbor := promptIndex - 2; neighbor >= 0 && parsed.prompts[neighbor].Source != 2; neighbor-- {
			other := parsed.prompts[neighbor]
			if other.Source != 1 || strings.TrimSpace(other.Content) != "" || len(other.Images) > 0 {
				sameTurnSendable = true
				break
			}
		}
		for neighbor := promptIndex; !sameTurnSendable &&
			neighbor <
				len(parsed.prompts) &&
			parsed.prompts[neighbor].Source !=
				2; neighbor++ {
			other := parsed.prompts[neighbor]
			if other.Source != 1 || strings.TrimSpace(other.Content) != "" || len(other.Images) > 0 {
				sameTurnSendable = true
			}
		}
		if !sameTurnSendable {
			return nil, devinRequestError(
				fmt.Errorf(
					"devin user turn %d has no sendable text or inline image", promptIndex,
				),
			)
		}
		dropEmptyPrompts[promptIndex-1] = true
	}
	keptPrompts := parsed.prompts[:0]
	for index, prompt := range parsed.prompts {
		if !dropEmptyPrompts[index] {
			keptPrompts = append(keptPrompts, prompt)
		}
	}
	parsed.prompts = keptPrompts
	parsed.sessionID, parsed.cascadeID = resolveDevinSessionAndCascadeIDs(
		ctx,
		auth,
		parsed.sessionID,
		parsed.cascadeID,
		req.Metadata,
		opts.Metadata,
	)
	// Devin encodes effort in the UID, including explicit none and binary thinking variants.
	chatModelUID, modelInfo, err := helps.ResolveDevinChatModel(
		req.Model,
		parsed.thinkingLevel,
		parsed.budgetTokens,
	)
	if err != nil {
		return nil, devinRequestError(err)
	}
	if modelInfo != nil {
		limit := modelInfo.MaxCompletionTokens
		if limit <= 0 {
			limit = modelInfo.OutputTokenLimit
		}
		if limit > 0 && (parsed.maxTokens <= 0 || parsed.maxTokens > limit) {
			parsed.maxTokens = limit
		}
	}

	if replayType != nil {
		parsed.prompts = scope.filterPrompts(parsed.prompts, chatModelUID)
	}
	helps.RestoreDevinToolCallIDs(parsed.prompts)
	var pendingToolIDs []string
	for index := range parsed.prompts {
		prompt := &parsed.prompts[index]
		for _, call := range prompt.ToolCalls {
			pendingToolIDs = append(pendingToolIDs, call.ID)
		}
		if prompt.Source != 4 {
			continue
		}
		matched := -1
		for pendingIndex, id := range pendingToolIDs {
			if prompt.ToolCallID == "" || prompt.ToolCallID == id {
				matched = pendingIndex
				break
			}
		}
		if matched < 0 {
			prompt.Source = 1
			prompt.ToolCallID = ""
			continue
		}
		prompt.ToolCallID = pendingToolIDs[matched]
		pendingToolIDs = append(pendingToolIDs[:matched], pendingToolIDs[matched+1:]...)
	}
	matcher := e.sensitiveWordMatcher()
	protoBody := helps.BuildDevinGetChatMessageRequest(
		token,
		deviceSeed,
		chatModelUID,
		parsed.systemPrompt,
		parsed.prompts,
		parsed.tools,
		parsed.temperature,
		parsed.maxTokens,
		parsed.sessionID,
		parsed.cascadeID,
		matcher,
	)
	sameReasoningTarget := false
	protoBody, nativeLog, err := helps.FinalizeDevinPayload(
		protoBody, func(native []byte) ([]byte, error) {
			if topP.Exists() {
				var errTopP error
				native, errTopP = sjson.SetBytes(native, "completion_config.top_p", topP.Float())
				if errTopP != nil {
					return nil, errTopP
				}
			}
			original, errDefaults := helps.DevinPayloadDefaultsSource(
				native,
				originalTranslated,
				originalSource,
			)
			if errDefaults != nil {
				return nil, errDefaults
			}
			configured := applyPayloadConfigWithRequest(
				e.cfg, thinking.ParseSuffix(req.Model).ModelName, "devin", from.String(), "", native, original,
				payloadRequestedModel(opts, req.Model), payloadRequestPath(opts), opts.Headers, e.Identifier(),
			)
			finalUID := gjson.GetBytes(configured, "model").String()
			sameReasoningTarget = finalUID == chatModelUID && gjson.GetBytes(
				configured, "cascade_id",
			).String() == parsed.cascadeID
			if replayType != nil {
				var err error
				configured, err = filterFinalDevinResponsesReasoning(native, configured, sameReasoningTarget)
				if err != nil {
					return nil, err
				}
			}
			if compaction != nil {
				if finalUID != chatModelUID {
					return nil, errors.New("compaction model changed after payload rules")
				}
				if compaction.summary {
					return sjson.DeleteBytes(configured, "tools")
				}
			}
			if thinking.HasContext1MTag(payloadRequestedModel(opts, req.Model)) && finalUID != chatModelUID {
				finalModel := ""
				if finalUID != "" {
					finalModel = "devin/" + strings.TrimPrefix(finalUID, "devin/")
					if _, info, err := helps.ResolveDevinChatModel(
						finalUID, parsed.thinkingLevel, parsed.budgetTokens,
					); err == nil && info != nil {
						finalModel = info.ID
					}
				}
				if err := bindFinalModelContext(&req, auth, opts, finalModel); err != nil {
					return nil, err
				}
			}
			return configured, nil
		},
	)
	if err != nil {
		return nil, devinRequestError(err)
	}
	framedBody := helps.WrapConnectEnvelope(protoBody)
	endpoint := strings.TrimRight(baseURL, "/") + helps.DevinChatPath
	httpReq, err := http.NewRequestWithContext(
		ctx,
		http.MethodPost,
		endpoint,
		bytes.NewReader(framedBody),
	)
	if err != nil {
		return nil, err
	}
	if err = e.PrepareRequest(httpReq, auth); err != nil {
		return nil, err
	}

	logBody := devinRequestLogBody(
		body,
		helps.SanitizeDevinSystemPrompt(parsed.systemPrompt, matcher),
	)
	if len(nativeLog) > 0 {
		logBody = nativeLog
		if replayType != nil {
			for index, prompt := range gjson.GetBytes(nativeLog, "prompts").Array() {
				if prompt.Get("signature").Exists() {
					logBody, _ = sjson.DeleteBytes(logBody, fmt.Sprintf("prompts.%d.signature", index))
				}
			}
		}
	}
	reporter := newUsageReporter(ctx, e, thinking.ParseSuffix(req.Model).ModelName, auth)
	if stream {
		reporter.markStream()
	}
	ctx = reporter.withContext(ctx)
	reporter.setTranslatedReasoningEffort(body, sdktranslator.FormatInteractions.String())
	reporter.setUpstreamModel(gjson.GetBytes(nativeLog, "model").String())
	httpReq = httpReq.WithContext(ctx)
	recordUpstreamRequest(
		ctx,
		e.cfg,
		endpoint,
		httpReq.Header.Clone(),
		logBody,
		e.Identifier(),
		auth,
	)

	var reasoning translatorcommon.DevinResponsesReasoning
	if devinResponseFormat(opts) == sdktranslator.FormatOpenAIResponse {
		var provider signature.Provider
		if modelInfo != nil && sameReasoningTarget && strings.EqualFold(auth.Provider, e.Identifier()) {
			provider = signature.ProviderFromModelName(modelInfo.ID)
		}
		reasoning = scope.responsePolicy(ctx, chatModelUID, provider, compaction == nil || !compaction.summary)
	}
	return &devinPreparedRequest{
		body:      body,
		httpReq:   httpReq,
		reporter:  reporter,
		reasoning: reasoning,
	}, nil
}

func translateDevinRequest(
	ctx context.Context,
	from sdktranslator.Format,
	model string,
	payload []byte,
	stream bool,
) ([]byte, error) {
	if from == sdktranslator.FormatInteractions {
		return bytes.Clone(payload), nil
	}
	body, err := sdktranslator.TranslateRequestChecked(
		ctx,
		from,
		sdktranslator.FormatInteractions,
		model,
		bytes.Clone(payload),
		stream,
	)
	if err != nil {
		return nil, err
	}
	if from == sdktranslator.FormatCodex || from == sdktranslator.FormatOpenAIResponse {
		if effort := thinking.ExtractReasoningEffort(payload, from.String(), ""); effort != "" {
			body, err = sjson.SetBytes(body, "generation_config.thinking_level", effort)
			if err != nil {
				return nil, err
			}
		}
	}
	choice := gjson.GetBytes(body, "generation_config.tool_choice")
	for _, path := range []string{"name", "function.name", "custom.name"} {
		if translatorcommon.IsDevinCodexAppAutomationUpdate(
			choice.Get("namespace").String(), choice.Get(path).String(),
		) {
			body, err = sjson.DeleteBytes(body, "generation_config.tool_choice")
			if err != nil {
				return nil, err
			}
			break
		}
	}
	return body, nil
}

func devinRequestLogBody(payload []byte, sanitizedSystemPrompt string) []byte {
	logged := bytes.Clone(payload)
	for _, path := range []string{"system_instruction", "systemInstruction"} {
		if !gjson.GetBytes(logged, path).Exists() {
			continue
		}
		if sanitizedSystemPrompt == "" {
			logged, _ = sjson.DeleteBytes(logged, path)
		} else {
			logged, _ = sjson.SetBytes(logged, path, sanitizedSystemPrompt)
		}
	}
	if tools := gjson.GetBytes(logged, "tools"); tools.Exists() {
		filtered := []byte(`[]`)
		for _, tool := range parseDevinTools(tools) {
			if tool.Name == "" || translatorcommon.IsDevinCodexAppAutomationUpdate("", tool.Name) {
				continue
			}
			description := strings.ReplaceAll(
				tool.Description, "Takes a task_id parameter identifying the task",
				"Takes a taskId parameter identifying the task",
			)
			description = translatorcommon.SanitizeDevinToolDescription(tool.Name, description)
			item := []byte(`{"name":""}`)
			item, _ = sjson.SetBytes(item, "name", tool.Name)
			if description != "" {
				item, _ = sjson.SetBytes(item, "description", description)
			}
			if len(tool.Parameters) > 0 && gjson.ValidBytes(tool.Parameters) {
				item, _ = sjson.SetRawBytes(item, "parameters", tool.Parameters)
			}
			filtered, _ = sjson.SetRawBytes(filtered, "-1", item)
		}
		logged, _ = sjson.SetRawBytes(logged, "tools", filtered)
	}
	return logged
}

func devinRequestError(err error) error {
	if err == nil {
		return nil
	}
	return statusErr{
		code:          http.StatusBadRequest,
		msg:           err.Error(),
		requestScoped: true,
		dispatchPhase: cliproxyexecutor.DispatchPhaseNotSent,
	}
}

func devinResponseFormat(opts cliproxyexecutor.Options) sdktranslator.Format {
	format := cliproxyexecutor.ResponseFormatOrSource(opts)
	if format == "" {
		return sdktranslator.FormatInteractions
	}
	return format
}

// CountTokens returns a local estimate because Devin has no token-count endpoint.
func (e *DevinExecutor) CountTokens(
	ctx context.Context,
	_ *cliproxyauth.Auth,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
) (cliproxyexecutor.Response, error) {
	count := int64((len(req.Payload) + 3) / 4)
	metadata := map[string]any{
		"estimated": true,
		"method":    "utf8_bytes_div_4",
	}
	targetFormat := cliproxyexecutor.ResponseFormatOrSource(opts)
	var payload []byte
	if targetFormat == "" || targetFormat == sdktranslator.FormatInteractions {
		payload = []byte(fmt.Sprintf(`{"total_tokens":%d,"input_tokens":%d}`, count, count))
	} else {
		payload = sdktranslator.TranslateTokenCount(
			ctx,
			sdktranslator.FormatOpenAI,
			targetFormat,
			count,
			buildOpenAIUsageJSON(count),
		)
	}
	payload, err := sjson.SetBytes(payload, "estimated", true)
	if err != nil {
		return cliproxyexecutor.Response{}, fmt.Errorf("mark Devin token estimate: %w", err)
	}
	return cliproxyexecutor.Response{Payload: payload, Metadata: metadata}, nil
}

// Refresh updates Devin account and quota observations without invoking reset APIs.
func (e *DevinExecutor) Refresh(
	ctx context.Context,
	auth *cliproxyauth.Auth,
) (*cliproxyauth.Auth, error) {
	if refreshed, handled, err := refreshAuthViaHome(ctx, e.cfg, auth); handled {
		return refreshed, err
	}
	if auth == nil {
		return nil, errors.New("devin executor: auth is nil")
	}
	token, baseURL, deviceSeed := devinAuthCredentials(auth)
	if token == "" {
		return auth, nil
	}

	client := newDevinHTTPClient(ctx, e.cfg, auth, 30*time.Second)
	service := devinauth.NewDevinAuthService(client)
	service.SetServerBaseURL(baseURL)
	status, err := service.FetchUserStatus(ctx, token, deviceSeed)
	if err != nil {
		return auth, err
	}

	updated := auth.Clone()
	if updated.Metadata == nil {
		updated.Metadata = make(map[string]any)
	}
	if updated.Attributes == nil {
		updated.Attributes = make(map[string]string)
	}
	now := time.Now().UTC()
	applyDevinIdentityStatus(updated, status)
	applyDevinQuotaStatus(updated, status, now)
	updated.LastRefreshedAt = now
	return updated, nil
}

func applyDevinIdentityStatus(auth *cliproxyauth.Auth, status *devinauth.DevinUserStatus) {
	if auth == nil || status == nil {
		return
	}
	fields := []struct {
		key   string
		value string
	}{
		{key: "email", value: status.Email},
		{key: "user_name", value: status.UserName},
		{key: "user_id", value: status.UserID},
		{key: "team_id", value: status.TeamID},
		{key: "org_id", value: status.OrgID},
		{key: "org_name", value: status.OrgName},
		{key: "plan", value: status.Plan},
	}
	for _, field := range fields {
		if strings.TrimSpace(field.value) == "" {
			continue
		}
		auth.Metadata[field.key] = field.value
		auth.Attributes[field.key] = field.value
	}
}

func applyDevinQuotaStatus(
	auth *cliproxyauth.Auth,
	status *devinauth.DevinUserStatus,
	observedAt time.Time,
) {
	if auth == nil || status == nil {
		return
	}
	for _, key := range []string{
		"daily_quota_present",
		"daily_quota_remaining_percent",
		"daily_quota_reset_at",
		"weekly_quota_present",
		"weekly_quota_remaining_percent",
		"weekly_quota_reset_at",
		"plan_start",
		"plan_end",
		"quota_observed_at",
	} {
		delete(auth.Metadata, key)
	}
	devinauth.ApplyQuotaStatus(&auth.Quota, status, observedAt)
}

type devinQuotaError struct {
	statusErr
	accepted    bool
	effectScope cliproxyexecutor.StateEffectScope
}

func (e devinQuotaError) Unwrap() error { return e.statusErr }

func (e devinQuotaError) IsDevinQuotaExhausted() bool { return true }

func (e devinQuotaError) ExecutionDisposition() cliproxyexecutor.ExecutionDisposition {
	disposition := e.statusErr.ExecutionDisposition()
	disposition.EffectScope = e.effectScope
	if disposition.EffectScope == "" {
		disposition.EffectScope = cliproxyexecutor.StateEffectScopeCredential
	}
	if e.accepted {
		disposition.Outcome = cliproxyexecutor.ExecutionOutcomeUnknown
		disposition.RetryDirective = cliproxyexecutor.RetryDirectiveNoRetry
	}
	return disposition
}

func classifyDevinRequestRejection(err statusErr, body []byte) statusErr {
	if err.StatusCode() == http.StatusForbidden {
		const prefix = "devin upstream error (permission_denied)"
		var msg string
		if gjson.ValidBytes(body) {
			root := gjson.ParseBytes(body)
			if nested := root.Get("error"); nested.IsObject() {
				root = nested
			}
			if strings.EqualFold(strings.TrimSpace(root.Get("code").Str), "permission_denied") {
				msg = strings.TrimSpace(root.Get("message").Str)
			}
		} else if code, text, ok := strings.Cut(strings.TrimSpace(string(body)), ":"); ok &&
			(strings.EqualFold(code, "permission_denied") || strings.EqualFold(code, prefix)) {
			msg = strings.TrimSpace(text)
		}
		if strings.Contains(strings.ToLower(msg), "blocked by our content policy") {
			err.msg = prefix + ": " + msg
			if !clienterror.IsUnauthorizedClient(err.code, err, "") {
				err.msg = prefix + ": Your request was blocked by our content policy."
			}
			return err.asRequestRejection()
		}
	}
	if clienterror.IsDevinRequestPermissionDenied(err.StatusCode(), body) ||
		clienterror.IsContentPolicyError(statusErr{msg: string(body)}) {
		return err.asRequestRejection()
	}
	return err
}

func devinQuotaScopedError(
	cause error,
	auth *cliproxyauth.Auth,
	now time.Time,
	accepted bool,
	modelLevelCooling ...bool,
) error {
	var upstream statusErr
	if !errors.As(cause, &upstream) || upstream.IsRequestScoped() || upstream.code != http.StatusTooManyRequests {
		return cause
	}
	message := upstream.msg
	if gjson.Valid(message) {
		message = firstNonEmptyDevinValue(
			gjson.Get(message, "error.message").String(),
			gjson.Get(message, "message").String(),
			gjson.Get(message, "error").String(),
		)
	}
	message = strings.ToLower(message)
	if !strings.Contains(message, "exhausted") {
		return cause
	}
	var field string
	switch {
	case strings.Contains(message, "weekly usage quota"):
		field = "weekly_quota_reset_at"
	case strings.Contains(message, "daily usage quota"):
		field = "daily_quota_reset_at"
	default:
		return cause
	}
	const maxDevinQuotaDelay = 8 * 24 * time.Hour
	if upstream.retryAfter != nil && *upstream.retryAfter > maxDevinQuotaDelay {
		upstream.retryAfter = nil
	}
	if upstream.retryAfter == nil && auth != nil {
		if reset, err := time.Parse(time.RFC3339, strings.TrimSpace(auth.Quota.Signals[field])); err == nil {
			if delay := reset.Sub(now); delay > 0 && delay <= maxDevinQuotaDelay {
				upstream.retryAfter = &delay
			}
		}
	}
	scope := cliproxyexecutor.StateEffectScopeCredential
	if len(modelLevelCooling) > 0 && modelLevelCooling[0] {
		scope = cliproxyexecutor.StateEffectScopeExactModel
	}
	return devinQuotaError{statusErr: upstream, accepted: accepted, effectScope: scope}
}

func (e *DevinExecutor) sensitiveWordMatcher() *helps.SensitiveWordMatcher {
	if e == nil || e.cfg == nil || len(e.cfg.Devin.SensitiveWords) == 0 {
		return nil
	}
	words := e.cfg.Devin.SensitiveWords
	key := strings.Join(words, "\x00")
	e.matcherMu.RLock()
	if e.lastWordsKey == key {
		matcher := e.cachedMatcher
		e.matcherMu.RUnlock()
		return matcher
	}
	e.matcherMu.RUnlock()

	e.matcherMu.Lock()
	defer e.matcherMu.Unlock()
	if e.lastWordsKey != key {
		e.lastWordsKey = key
		e.cachedMatcher = helps.BuildSensitiveWordMatcher(words)
	}
	return e.cachedMatcher
}

func devinAuthCredentials(auth *cliproxyauth.Auth) (token, baseURL, deviceSeed string) {
	return devinauth.CredentialsFromAuth(auth)
}

func resolveDevinSessionAndCascadeIDs(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	requestSession string,
	requestCascade string,
	metadataSets ...map[string]any,
) (string, string) {
	canonicalSession := helps.ProviderSessionUUID("devin", metadataSets...)
	rawSession := canonicalSession
	if rawSession == "" {
		rawSession = strings.TrimSpace(requestSession)
	}
	if rawSession == "" {
		rawSession = util.SessionIDFromContext(ctx)
	}
	if rawSession == "" {
		rawSession = uuid.NewString()
	}

	authScope := devinAuthScope(auth)
	sessionID := normalizeDevinUUID(rawSession)
	if authScope != "" {
		sessionID = scopedDevinUUID("session", authScope, sessionID)
	}
	if canonicalSession != "" || strings.TrimSpace(requestCascade) == "" || requestCascade == requestSession {
		return sessionID, sessionID
	}
	cascadeID := normalizeDevinUUID(requestCascade)
	if authScope != "" {
		cascadeID = scopedDevinUUID("cascade", authScope, cascadeID)
	}
	return sessionID, cascadeID
}

func normalizeDevinUUID(value string) string {
	value = strings.TrimSpace(value)
	if parsed, err := uuid.Parse(value); err == nil {
		return parsed.String()
	}
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte(value)).String()
}

func scopedDevinUUID(kind, authScope, sessionID string) string {
	seed := strings.Join([]string{"cli-proxy-api", "devin", kind, authScope, sessionID}, "\x00")
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte(seed)).String()
}

func devinAuthScope(auth *cliproxyauth.Auth) string {
	if auth == nil {
		return ""
	}
	if value := firstNonEmptyDevinValue(auth.Index, auth.ID, auth.FileName); value != "" {
		return value
	}
	token, _, _ := devinAuthCredentials(auth)
	if token == "" {
		return ""
	}
	digest := sha256.Sum256([]byte(token))
	return fmt.Sprintf("token:%x", digest[:16])
}
