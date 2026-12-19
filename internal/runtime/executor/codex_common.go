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

	codexauth "github.com/Pyrokine/CLIProxyAPI/v6/internal/auth/codex"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor/helps"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/thinking"
	translatorcommon "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/common"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	cliproxysession "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/session"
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

	body, err = helps.ApplyThinkingWithSourcePayload(
		body, req.Payload, originalPayloadSource, model, from.String(), to.String(), executorID, req,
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
	input := helps.SanitizeCodexInputItemIDs(p.Body, native)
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
		"max_output_tokens",
	)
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
	} else if opts.Alt != "responses/compact" && !touched["tools"] && (compaction == nil || !compaction.summary) {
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
