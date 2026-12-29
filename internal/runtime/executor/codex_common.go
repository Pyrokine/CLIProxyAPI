package executor

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"

	codexauth "github.com/Pyrokine/CLIProxyAPI/v6/internal/auth/codex"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/home"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor/helps"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/thinking"
	translatorcommon "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/common"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	cliproxysession "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/session"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/usage"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/google/uuid"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const codexDefaultBaseURL = "https://chatgpt.com/backend-api/codex"

const codexConfiguredPromptCacheMetadataKey = "cliproxy.codex.configured_prompt_cache"

// codexResolveBase extracts the base model name, API key and base URL from auth
// and the raw model string. If no base URL is configured, it falls back to the
// default ChatGPT Codex endpoint.
func codexResolveBase(auth *cliproxyauth.Auth, model string) (baseModel, apiKey, baseURL string) {
	baseModel = thinking.ParseSuffix(model).ModelName
	apiKey, baseURL = codexCreds(auth)
	if baseURL == "" {
		baseURL = codexDefaultBaseURL
	}
	return
}

func shouldUseImplicitCodexConversationCache(from sdktranslator.Format, model string) bool {
	return sourceFormatEqual(from, sdktranslator.FormatClaude) && codexPromptCacheModelName(model) != ""
}

func codexPromptCacheFromClaudeRequest(
	ctx context.Context,
	model string,
	payload []byte,
	headers http.Header,
) (codexCache, bool) {
	modelName := codexPromptCacheModelName(model)
	if modelName == "" {
		return codexCache{}, false
	}
	executionScope, ok := helps.ClaudeCodeExecutionScope(ctx, payload, headers)
	if !ok {
		executionScope = codexPromptCacheClaudeScope(payload)
		if executionScope == "" {
			return codexCache{}, false
		}
		executionScope += ":agent:" + helps.ExtractClaudeCodeAgentID(ctx, headers)
	}
	identity := strings.Join(
		[]string{"cli-proxy-api:codex:claude-code", modelName, executionScope},
		"\x00",
	)
	return codexCache{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte(identity)).String()}, true
}

func codexPromptCacheFromOpenAIAPIKey(ctx context.Context) (codexCache, bool) {
	apiKey := strings.TrimSpace(apiKeyFromContext(ctx))
	if apiKey == "" {
		return codexCache{}, false
	}
	return codexCache{
		ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("cli-proxy-api:codex:prompt-cache:"+apiKey)).String(),
	}, true
}

// A shared clock needs both owners; prompt caches can still use the known part of the scope.
func codexCacheOwner(
	ctx context.Context, auth *cliproxyauth.Auth, model string, metadata map[string]any,
) (string, bool) {
	caller := metadataString(metadata, cliproxyexecutor.CallerScopeMetadataKey)
	if caller == "" {
		caller = cliproxysession.CallerScope(usage.APIKeyIdentityFromContext(ctx))
	}
	if caller == "" {
		caller = cliproxysession.CallerScope(apiKeyFromContext(ctx))
	}
	var account, id string
	if auth != nil {
		id = auth.ID
		account, _ = auth.Metadata["account_id"].(string)
	}
	if id == "" && account == "" && caller == "" {
		return "", false
	}
	service, _ := home.ClientScopeFromContext(ctx)
	key := fmt.Sprintf("%q:%q:%q:%q:%q", service.ID, caller, id, account, codexPromptCacheModelName(model))
	return home.HashKeyPart(key), caller != "" && (id != "" || account != "")
}

func codexHeaderSession(ctx context.Context, metadata map[string]any, headers http.Header) string {
	id := metadataString(metadata, cliproxyexecutor.CanonicalSessionIDMetadataKey)
	if util.HasExplicitSessionID(ctx) {
		id = util.SessionIDFromContext(ctx)
	} else if id == "" {
		if session := cliproxysession.ExplicitHeaderValue(headers, "X-Session-Id"); session != "" {
			return "header:" + session
		}
		if affinity := cliproxysession.ExplicitHeaderValue(headers, "X-Session-Affinity"); affinity != "" {
			return "affinity:" + affinity
		}
	}
	if strings.HasPrefix(id, "header:") || strings.HasPrefix(id, "affinity:") {
		return id
	}
	return ""
}

func codexPersistentSession(ctx context.Context, req cliproxyexecutor.Request, headers http.Header) string {
	if util.HasExplicitSessionID(ctx) && util.SessionIDFromContext(ctx) == "" {
		return ""
	}
	var session string
	for name, values := range headers {
		if !strings.EqualFold(name, "Session-Id") && !strings.EqualFold(name, "Session_id") &&
			!strings.EqualFold(name, "X-Session-Id") {
			continue
		}
		for _, value := range values {
			id := cliproxysession.NormalizeExplicitID(value)
			if id == "" || (session != "" && session != id) {
				return ""
			}
			session = id
		}
	}
	if id := codexHeaderSession(ctx, req.Metadata, headers); id != "" {
		if value, generic := strings.CutPrefix(id, "header:"); generic {
			return "session:" + value
		}
		return id
	}
	if session != "" {
		return "session:" + session
	}
	if id := metadataString(req.Metadata, cliproxyexecutor.ExecutionSessionMetadataKey); id != "" {
		return "execution:" + id
	}
	return codexReasoningReplaySessionKeyFromPayload(req.Payload)
}

func codexPromptCacheClaudeScope(payload []byte) string {
	if sessionID := helps.ExtractClaudeCodeSessionID(context.Background(), payload, nil); sessionID != "" {
		return "claude-session:" + sessionID
	}
	userID := cliproxysession.NormalizeExplicitID(gjson.GetBytes(payload, "metadata.user_id").String())
	if userID == "" {
		return ""
	}
	return "claude-user:" + userID
}

func codexPromptCacheModelName(model string) string {
	modelName := strings.TrimSpace(strings.ToLower(thinking.ParseSuffix(model).ModelName))
	if modelName != "" {
		return modelName
	}
	return strings.TrimSpace(strings.ToLower(model))
}

// codexResponsesBodyResult holds the outputs of codexResponsesBody.
type codexResponsesBodyResult struct {
	auth                   *cliproxyauth.Auth
	persistent             *helps.CodexPersistentTurn
	Body                   []byte
	OriginalPayload        []byte
	baseModel              string
	requestedModel         string
	from                   sdktranslator.Format
	originalTranslated     []byte
	OptimizedMultiAgentV2  bool
	MultiAgentV2Conflict   bool
	Native                 bool
	streaming              bool
	converted              bool
	imageGenerationEnabled bool
}

// codexResponsesBody translates and prepares the request body for a Codex /responses call.
//
// It resolves the original payload source, translates the request into Codex format,
// applies thinking parameters, payload configuration rules, sets the model field, and
// cleans up fields that the Codex /responses endpoint does not accept.
func codexResponsesBody(
	ctx context.Context,
	cfg *config.Config,
	auth *cliproxyauth.Auth,
	baseModel string,
	model string,
	executorID string,
	from sdktranslator.Format,
	opts cliproxyexecutor.Options,
	req cliproxyexecutor.Request,
	streaming bool,
	deferPayloadRules bool,
) (codexResponsesBodyResult, error) {
	to := sdktranslator.FromString("codex")
	isCompat := helps.APIKeyModelIsCompat(req)
	nativeRequest := helps.IsNativeCodexRequest(req.Payload, opts)

	originalPayloadSource := req.Payload
	if len(opts.OriginalRequest) > 0 {
		originalPayloadSource = opts.OriginalRequest
	}
	reasoningSummaryDelivery := gjson.GetBytes(req.Payload, "stream_options.reasoning_summary_delivery")
	if !reasoningSummaryDelivery.Exists() {
		reasoningSummaryDelivery = gjson.GetBytes(originalPayloadSource, "stream_options.reasoning_summary_delivery")
	}
	originalPayload := originalPayloadSource
	originalTranslated, body, err := helps.TranslateRequestPairWithAPIKeyModelCompatibilityChecked(
		ctx, opts.Headers, cfg, from, to, baseModel, originalPayload, req.Payload, streaming, isCompat, &req,
	)
	if err != nil {
		return codexResponsesBodyResult{}, err
	}
	if sourceFormatEqual(from, sdktranslator.FormatOpenAIResponse) {
		_, _, upstream := codexResolveBase(auth, req.Model)
		upstream = strings.TrimRight(upstream, "/")
		platform := codexSIWCSelected(ctx) || upstream == codexauth.SIWCResource
		if platform || upstream == codexDefaultBaseURL {
			body, err = applyCodexResponseIncludes(body, req.Payload, platform)
			if err != nil {
				return codexResponsesBodyResult{}, err
			}
			originalTranslated, err = applyCodexResponseIncludes(originalTranslated, originalPayload, platform)
			if err != nil {
				return codexResponsesBodyResult{}, err
			}
		}
	}

	req.Model, opts.SourceFormat = model, from
	body, persistent, err := applyCodexRequestThinking(
		ctx,
		auth,
		req,
		opts,
		body,
		originalPayloadSource,
		to,
		executorID,
	)
	if err != nil {
		return codexResponsesBodyResult{}, err
	}

	requestedModel := payloadRequestedModel(opts, model)
	body, _ = sjson.SetBytes(body, "model", baseModel)
	body, _ = sjson.SetBytes(body, "stream", true)
	body, err = preserveCodexPreviousResponseID(body, req.Payload)
	if err != nil {
		return codexResponsesBodyResult{}, err
	}
	body = normalizeCodexInstructions(body, nativeRequest)
	if streaming && reasoningSummaryDelivery.Exists() {
		body, _ = sjson.SetBytes(body, "stream_options.reasoning_summary_delivery", reasoningSummaryDelivery.Value())
	}
	prepared := codexResponsesBodyResult{
		auth:                   auth,
		persistent:             persistent,
		Body:                   body,
		OriginalPayload:        originalPayload,
		Native:                 nativeRequest,
		baseModel:              baseModel,
		requestedModel:         requestedModel,
		from:                   from,
		streaming:              streaming,
		originalTranslated:     bytes.Clone(originalTranslated),
		imageGenerationEnabled: !isCodexFreePlanAuth(auth) && !codexSIWCSelected(ctx),
	}
	if !deferPayloadRules {
		if err := prepared.finalize(ctx, cfg, req, opts, executorID); err != nil {
			return codexResponsesBodyResult{}, err
		}
	}
	return prepared, nil
}

func codexPersistentRequestError(message string) error {
	return statusErr{
		code: http.StatusBadRequest, msg: message, requestScoped: true,
		dispatchPhase: cliproxyexecutor.DispatchPhaseNotSent,
	}
}

func applyCodexRequestThinking(
	ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options,
	body, original []byte, to sdktranslator.Format, executorID string,
) ([]byte, *helps.CodexPersistentTurn, error) {
	source := req.Payload
	var turn *helps.CodexPersistentTurn
	if opts.SourceFormat == sdktranslator.FormatOpenAIResponse && auth.AuthKind() == cliproxyauth.AuthKindOAuth &&
		strings.EqualFold(auth.Provider, "codex") && !codexSIWCSelected(ctx) &&
		strings.TrimRight(auth.Attributes["base_url"], "/") != codexauth.SIWCResource {
		state := codexCompactionFromContext(ctx)
		compact := opts.Alt == "responses/compact" || (state != nil && state.summary)
		normalized, persistent, err := helps.PrepareCodexPersistent(body, req, auth, compact)
		if err != nil {
			return nil, nil, codexPersistentRequestError(err.Error())
		}
		if !bytes.Equal(normalized, body) {
			// The effective effort must include the translated configuration_update timeline.
			body, source = normalized, normalized
		}
		turn = persistent
	}
	body, err := helps.ApplyThinkingWithSourcePayload(
		body, source, original, req.Model, opts.SourceFormat.String(), to.String(), executorID, req,
	)
	if err != nil || turn == nil || gjson.GetBytes(body, "generate").Type == gjson.False {
		return body, nil, err
	}
	if strings.TrimSpace(gjson.GetBytes(req.Payload, "previous_response_id").Str) != "" ||
		strings.TrimSpace(gjson.GetBytes(body, "previous_response_id").Str) != "" {
		if !opts.CountTokens && cliproxyexecutor.DownstreamWebsocket(ctx) {
			return nil, nil, cliproxyexecutor.NewUpstreamWebsocketReplayRequiredError()
		}
		return nil, nil, codexPersistentRequestError(
			"persistent reasoning requires full input without previous_response_id",
		)
	}
	if !util.GetGJSONBytesNoCopy(body, "input").IsArray() {
		return nil, nil, codexPersistentRequestError("persistent reasoning requires full conversation input")
	}
	return body, turn, nil
}

func applyCodexResponseIncludes(body, source []byte, platform bool) ([]byte, error) {
	requested := gjson.GetBytes(source, "include")
	if !requested.IsArray() {
		return body, nil
	}
	includes := []string{"reasoning.encrypted_content"}
	for _, value := range requested.Array() {
		if value.Type != gjson.String {
			continue
		}
		name := value.String()
		switch name {
		case "web_search_call.action.sources", "web_search_call.results", "output.encrypted_content":
		case "file_search_call.results", "message.input_image.image_url", "computer_call_output.output.image_url",
			"code_interpreter_call.outputs", "message.output_text.logprobs":
			if !platform {
				continue
			}
		default:
			continue
		}
		if !slices.Contains(includes, name) {
			includes = append(includes, name)
		}
	}
	return sjson.SetBytes(body, "include", includes)
}

func preserveCodexPreviousResponseID(body []byte, requestPayload []byte) ([]byte, error) {
	previousID := strings.TrimSpace(gjson.GetBytes(requestPayload, "previous_response_id").String())
	if previousID == "" {
		updated, errDelete := sjson.DeleteBytes(body, "previous_response_id")
		if errDelete != nil {
			return nil, fmt.Errorf("codex executor: remove previous_response_id: %w", errDelete)
		}
		return updated, nil
	}
	updated, errSet := sjson.SetBytes(body, "previous_response_id", previousID)
	if errSet != nil {
		return nil, fmt.Errorf("codex executor: preserve previous_response_id: %w", errSet)
	}
	if got := strings.TrimSpace(gjson.GetBytes(updated, "previous_response_id").String()); got != previousID {
		return nil, fmt.Errorf("codex executor: previous_response_id was not preserved")
	}
	return updated, nil
}

func codexPayloadFinalizer(
	ctx context.Context,
	cfg *config.Config,
	prepared *codexResponsesBodyResult,
	req *cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
	executorID string,
) func([]byte) ([]byte, error) {
	opts.Headers = opts.Headers.Clone()
	req.Metadata = maps.Clone(req.Metadata)
	if req.Metadata == nil {
		req.Metadata = make(map[string]any)
	}
	return func(body []byte) ([]byte, error) {
		prepared.Body = body
		if err := prepared.finalize(ctx, cfg, *req, opts, executorID); err != nil {
			return nil, err
		}
		if budget := gjson.GetBytes(prepared.Body, "max_output_tokens"); opts.Alt != "responses/compact" &&
			!codexSIWCSelected(ctx) && budget.Type == gjson.Number {
			tokens := budget.Float()
			if tokens >= 1 && tokens < 16 && tokens == math.Trunc(tokens) {
				_, _, upstream := codexResolveBase(prepared.auth, req.Model)
				if strings.TrimRight(upstream, "/") == codexDefaultBaseURL {
					return nil, statusErr{
						code: http.StatusBadRequest, msg: "Codex responses require max_output_tokens of at least 16",
						requestScoped: true, dispatchPhase: cliproxyexecutor.DispatchPhaseNotSent,
					}
				}
			}
		}
		return prepared.Body, nil
	}
}

func (p *codexResponsesBodyResult) finalize(
	ctx context.Context,
	cfg *config.Config,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
	executorID string,
) error {
	to := sdktranslator.FormatCodex
	requestPath := payloadRequestPath(opts)
	if opts.Alt == "responses/compact" {
		to = sdktranslator.FormatOpenAIResponse
		requestPath = "/v1/responses/compact"
	}
	_, _, endpoint := codexResolveBase(p.auth, req.Model)
	native := codexNativeResponsesRoute(ctx, p.auth, endpoint) && !helps.APIKeyModelIsCompat(req) &&
		(sourceFormatEqual(p.from, sdktranslator.FormatCodex) || sourceFormatEqual(
			p.from, sdktranslator.FormatOpenAIResponse,
		))
	cfg = codexImageConfig(cfg, p.auth)
	for _, key := range []string{
		cliproxyexecutor.CallerScopeMetadataKey, cliproxyexecutor.CanonicalSessionIDMetadataKey,
		cliproxyexecutor.ExecutionSessionMetadataKey,
	} {
		if value := metadataString(opts.Metadata, key); value != "" {
			if req.Metadata == nil {
				req.Metadata = make(map[string]any)
			}
			req.Metadata[key] = value
		}
	}
	input := helps.SanitizeCodexInputItemIDs(p.Body, native)
	if p.persistent != nil {
		owner, scoped := codexCacheOwner(ctx, p.auth, p.baseModel, req.Metadata)
		if !scoped {
			owner = ""
		}
		session := codexPersistentSession(ctx, req, opts.Headers)
		var err error
		input, err = p.persistent.Apply(ctx, input, owner, session, opts.CountTokens, time.Now())
		if err != nil {
			return fmt.Errorf("prepare Codex persistent turn: %w", err)
		}
	}
	if cfg != nil && shouldStripImageGeneration(cfg.DisableImageGeneration, requestPath) {
		input = stripCodexNestedImageTools(input)
	}
	if !cliproxyexecutor.DownstreamWebsocket(ctx) && opts.Alt != "responses/compact" {
		input, _ = sjson.DeleteBytes(input, "generate")
	}
	if p.converted {
		// A fresh HTTP upgrade has no previous WebSocket turn to continue.
		input, _ = sjson.DeleteBytes(input, "previous_response_id")
		if !p.streaming {
			input, _ = sjson.DeleteBytes(input, "stream_options")
		}
	}
	body, touched := applyPayloadConfigWithRequestTracked(
		cfg, p.baseModel, to.String(), p.from.String(), "", input,
		p.originalTranslated,
		p.requestedModel, requestPath, opts.Headers, executorID, "tools", "prompt_cache_key", "reasoning.effort",
		"max_output_tokens", "input",
	)
	if p.persistent != nil && !strings.EqualFold(gjson.GetBytes(body, "model").Str, p.baseModel) {
		return codexPersistentRequestError("persistent reasoning requires the selected Codex model after payload rules")
	}
	policy := translatorcommon.CodexCommentaryFromContext(ctx)
	if policy.CanReplay() && gjson.GetBytes(body, "model").Str != p.baseModel &&
		gjson.GetBytes(p.Body, `input.#(phase=="commentary")`).Exists() {
		// Rebuild from the visible history when payload rules change the selected model.
		ctx = translatorcommon.WithCodexCommentary(ctx, policy.Visible)
		prepared, err := codexResponsesBody(
			ctx, cfg, p.auth, p.baseModel, req.Model, executorID, p.from, opts, req, p.streaming, true,
		)
		if err != nil {
			return err
		}
		prepared.converted = p.converted
		*p = prepared
		return p.finalize(ctx, cfg, req, opts, executorID)
	}
	normalizeAudio := !codexSIWCSelected(ctx) && strings.TrimRight(endpoint, "/") != codexauth.SIWCResource &&
		(p.auth.AuthKind() == cliproxyauth.AuthKindOAuth || strings.TrimRight(endpoint, "/") == codexDefaultBaseURL)
	body, err := normalizeCodexMediaInput(body, normalizeAudio)
	if err != nil {
		return err
	}
	if err := bindFinalModelContext(&req, p.auth, opts, gjson.GetBytes(body, "model").String()); err != nil {
		return err
	}
	if info, ok := cliproxyauth.ResolvedModelInfo(req); ok && thinking.HasContext1MTag(p.requestedModel) &&
		!cliproxyauth.ModelSupportsContext1M(info) {
		log.WithFields(
			log.Fields{
				"requested_model": p.requestedModel, "model": info.ID, "context_length": info.ContextLength,
			},
		).Warn("Codex accepts [1m] as a client context hint; the advertised upstream context limit still applies")
	}
	if req.Metadata != nil {
		req.Metadata[codexConfiguredPromptCacheMetadataKey] = touched["prompt_cache_key"]
	}
	compaction := codexCompactionFromContext(ctx)
	if compaction != nil {
		if compaction.claude != nil && touched["input"] {
			return openAICompatCompactionRequestError("GPT native history conflicts with input overrides")
		}
		var err error
		body, err = compaction.finalize(body)
		if err != nil {
			return err
		}
	}
	if codexSIWCSelected(ctx) {
		if hasCodexImageCreationTool(body) {
			return statusErr{code: http.StatusBadRequest, msg: "SIWC responses cannot use the outer Codex image grant"}
		}
		body = prepareCodexSIWCBody(body, req.Model, opts, touched["reasoning.effort"])
	} else if opts.Alt != "responses/compact" && !touched["tools"] && !compaction.generating() {
		model := gjson.GetBytes(body, "model").Str
		lite := false
		if codexNativeResponsesRoute(ctx, p.auth, endpoint) {
			lite = isCodexResponsesLiteRequest(body, codexNativeFeatureHeaders(ctx, p.auth, model, opts.Headers))
			var err error
			body, err = reconcileCodexWebSearchHistory(body, lite)
			if err != nil {
				return fmt.Errorf("reconcile Codex Web Search history: %w", err)
			}
			lite = lite || codexRequestHasHostedImageReasoning(body, req.Model) && codexModelUsesResponsesLite(model)
		}
		if p.imageGenerationEnabled && !lite &&
			(cfg == nil || cfg.DisableImageGeneration == config.DisableImageGenerationOff) {
			body = ensureImageGenerationTool(body, model, nil, opts.Headers)
		}
	}
	body = translatorcommon.NormalizeCodexStreamOptions(body)
	body = sanitizeOpenAIResponsesReasoningEncryptedContent(ctx, "codex", body, helps.APIKeyModelIsCompat(req))
	if opts.Alt == "responses/compact" {
		body, _ = sjson.DeleteBytes(body, "stream")
	} else {
		body, _ = sjson.SetBytes(body, "stream", true)
		body, _ = sjson.DeleteBytes(body, "prompt_cache_retention")
		body, _ = sjson.DeleteBytes(body, "safety_identifier")
		if !p.converted {
			body, err = preserveCodexPreviousResponseID(body, req.Payload)
			if err != nil {
				return err
			}
		}
	}
	_, _, upstream := codexResolveBase(p.auth, req.Model)
	codexSchemaLimits := opts.Alt != "responses/compact" && !codexSIWCSelected(ctx) && strings.TrimRight(
		upstream, "/",
	) == codexDefaultBaseURL
	if codexSchemaLimits && sourceFormatEqual(p.from, sdktranslator.FormatClaude) && !touched["max_output_tokens"] {
		budget := gjson.GetBytes(body, "max_output_tokens")
		if tokens := budget.Float(); budget.Type == gjson.Number &&
			tokens >= 1 && tokens < 16 && tokens == math.Trunc(tokens) {
			// Claude permits smaller probes; explicit payload rules retain their final budget.
			var err error
			body, err = sjson.SetBytes(body, "max_output_tokens", 16)
			if err != nil {
				return fmt.Errorf("codex executor: adapt Claude output budget: %w", err)
			}
		}
	}
	body = helps.NormalizeCodexToolSchemas(body, codexSchemaLimits)
	body = normalizeCodexParallelToolCalls(body, opts.Headers)
	conflict := helps.HasCodexMultiAgentV2NamespaceConflict(body)
	body, optimized := helps.OptimizeCodexMultiAgentV2Request(
		ctx, opts.Headers, body, cfg, helps.APIKeyModelIsCompat(req),
	)
	if err := validateCodexResponsesToolNames(body, sourceFormatEqual(p.from, sdktranslator.FormatClaude)); err != nil {
		return statusErr{code: http.StatusBadRequest, msg: "codex executor: " + err.Error()}
	}
	p.Body = body
	p.OptimizedMultiAgentV2 = optimized
	p.MultiAgentV2Conflict = conflict
	return nil
}
