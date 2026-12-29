package executor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/auth/copilot"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/thinking"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/common"
	copilottranslator "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/copilot"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
)

const copilotModelPrefix = "copilot/"

type CopilotExecutor struct {
	cfg    *config.Config
	replay copilotReplayCache
}

func NewCopilotExecutor(cfg *config.Config) *CopilotExecutor { return &CopilotExecutor{cfg: cfg} }

func (*CopilotExecutor) Identifier() string { return copilot.Provider }

func (*CopilotExecutor) ShouldRefresh(now time.Time, a *cliproxyauth.Auth) bool {
	if _, _, ok := copilotGrant(a); !ok {
		return false
	}
	_, _, valid := copilotInference(a, now.Add(5*time.Minute))
	return !valid
}

func (e *CopilotExecutor) Refresh(ctx context.Context, a *cliproxyauth.Auth) (*cliproxyauth.Auth, error) {
	id, grant, ok := copilotGrant(a)
	if !ok {
		return nil, copilot.HTTPError{Code: http.StatusUnauthorized}
	}
	client := newProxyAwareHTTPClient(ctx, e.cfg, a, 30*time.Second)
	account, err := copilot.GetAccount(ctx, client, grant)
	if err != nil {
		return nil, err
	}
	if account.ID != id {
		return nil, copilot.HTTPError{Code: http.StatusUnauthorized}
	}
	credential, err := copilot.Exchange(ctx, client, grant)
	if err != nil {
		return nil, err
	}
	updated := a.Clone()
	updated.Metadata["access_token"] = credential.AccessToken
	updated.Metadata["base_url"] = credential.BaseURL
	updated.Metadata["expired"] = credential.ExpiresAt.Format(time.RFC3339)
	updated.Metadata["last_refresh"] = time.Now().UTC().Format(time.RFC3339)
	return updated, nil
}

// HttpRequest rejects arbitrary credential forwarding; inference has its own typed request path.
func (*CopilotExecutor) HttpRequest(context.Context, *cliproxyauth.Auth, *http.Request) (*http.Response, error) {
	return nil, copilotRequestError(http.StatusMethodNotAllowed, "copilot: use the selected model's inference endpoint")
}

func (e *CopilotExecutor) RequestToFormatForAuth(
	a *cliproxyauth.Auth,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
) translator.Format {
	if info := e.routeModel(a, req, opts); info != nil {
		return copilotFormat(info.CopilotRoute.Endpoint)
	}
	return ""
}

func copilotFormat(endpoint string) translator.Format {
	switch endpoint {
	case copilot.ChatEndpoint:
		return translator.FormatOpenAI
	case copilot.MessagesEndpoint:
		return translator.FormatClaude
	case copilot.ResponsesEndpoint:
		return translator.FormatOpenAIResponse
	default:
		return ""
	}
}

func (e *CopilotExecutor) routeModel(
	a *cliproxyauth.Auth,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
) *registry.ModelInfo {
	model := strings.TrimPrefix(thinking.ParseSuffix(req.Model).ModelName, copilotModelPrefix)
	if a == nil || a.ID == "" || model == "" {
		return nil
	}
	if selection, home := opts.ExecutionLifecycle.(*cliproxyauth.HomeDispatchSelection); home {
		if !selection.Active() || !strings.EqualFold(selection.Provider, copilot.Provider) {
			return nil
		}
		selectedAuth := selection.CloneAuth()
		if selectedAuth == nil || selectedAuth.ID != a.ID || !strings.EqualFold(selectedAuth.Provider, a.Provider) ||
			cliproxyauth.AccessTokenSHA256(selectedAuth) != cliproxyauth.AccessTokenSHA256(a) {
			return nil
		}
		selectedBase, _ := selectedAuth.Metadata["base_url"].(string)
		base, _ := a.Metadata["base_url"].(string)
		if selectedBase != base {
			return nil
		}
		if reported := selectedAuth.Attributes["home_upstream_model"]; reported != "" &&
			strings.TrimPrefix(thinking.ParseSuffix(reported).ModelName, copilotModelPrefix) != model {
			return nil
		}
		preset := registry.CopilotModelPreset(model)
		if preset == nil {
			return nil
		}
		if info, ok := cliproxyauth.ResolvedModelInfo(req); ok && strings.TrimPrefix(
			info.ID, copilotModelPrefix,
		) == model {
			selected := *info
			selected.ID, selected.CopilotRoute = model, preset.CopilotRoute
			return &selected
		}
		return preset
	}
	if e.cfg != nil && e.cfg.Home.Enabled {
		return nil
	}
	binding := copilotCatalogBinding(a)
	if binding == [32]byte{} {
		return nil
	}
	reg := registry.GetGlobalRegistry()
	requested := strings.TrimSpace(req.Model)
	literal := strings.TrimPrefix(requested, copilotModelPrefix)
	model = strings.TrimSpace(thinking.ParseSuffix(literal).ModelName)
	info := reg.GetCopilotModelForClient(a.ID, requested)
	if info == nil && literal != requested {
		info = reg.GetCopilotModelForClient(a.ID, literal)
	}
	if info == nil && literal != model && !reg.HasCopilotModel(requested) && !reg.HasCopilotModel(literal) {
		info = reg.GetCopilotModelForClient(a.ID, model)
	}
	if info == nil || info.CopilotRoute.Binding != binding || !time.Now().Before(info.CopilotRoute.ExpiresAt) {
		return nil
	}
	if selected, bound := cliproxyauth.ResolvedModelInfo(req); bound &&
		(selected.CopilotRoute == nil || *selected.CopilotRoute != *info.CopilotRoute) {
		return nil
	}
	return info
}

func copilotRequestError(code int, message string) statusErr {
	return statusErr{
		code: code, msg: message, requestScoped: true, dispatchPhase: cliproxyexecutor.DispatchPhaseNotSent,
	}
}

type copilotPrepared struct {
	route      *registry.CopilotRoute
	upstream   translator.Format
	downstream translator.Format
	responses  *translator.Registry
	original   []byte
	body       []byte
	replayBody []byte
	grok       *copilotGrok
	replayKey  [32]byte
	started    time.Time
}

func (e *CopilotExecutor) prepare(
	ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options, stream, countOnly bool,
) (copilotPrepared, error) {
	if _, _, ok := copilotInference(auth, time.Now()); !ok {
		return copilotPrepared{}, statusErr{
			code: http.StatusUnauthorized, msg: "copilot: inference credential is unavailable",
			dispatchPhase: cliproxyexecutor.DispatchPhaseNotSent,
		}
	}
	info := e.routeModel(auth, req, opts)
	if info == nil || copilotFormat(info.CopilotRoute.Endpoint) == "" {
		return copilotPrepared{}, statusErr{
			code: http.StatusNotFound, msg: "copilot: model route is unavailable for this account",
			dispatchPhase: cliproxyexecutor.DispatchPhaseNotSent,
		}
	}
	route := info.CopilotRoute
	from, to := opts.SourceFormat, copilotFormat(route.Endpoint)
	if from == "" {
		from = req.Format
	}
	if from == "" {
		from = to
	}
	downstream := opts.ResponseFormat
	if downstream == "" {
		downstream = from
	}
	from, downstream = copilotResponsesWireFormat(from), copilotResponsesWireFormat(downstream)
	requestRegistry := copilottranslator.RegistryFor(from, to)
	responseRegistry := copilottranslator.RegistryFor(downstream, to)
	hasResponse := responseRegistry.HasNonStreamResponseTransformer
	if stream {
		hasResponse = responseRegistry.HasStreamResponseTransformer
	}
	if opts.Alt == "responses/compact" || from != to && !requestRegistry.HasRequestTransformer(from, to) ||
		!countOnly && downstream != to && !hasResponse(downstream, to) {
		return copilotPrepared{}, copilotRequestError(
			http.StatusBadRequest, "copilot: model does not support the requested protocol",
		)
	}
	if !copilotJSONObject(req.Payload) {
		return copilotPrepared{}, copilotRequestError(http.StatusBadRequest, "copilot: invalid JSON request")
	}
	if to != translator.FormatOpenAIResponse && (gjson.GetBytes(req.Payload, "previous_response_id").String() != "" ||
		from == translator.FormatOpenAIResponse && slices.ContainsFunc(
			gjson.GetBytes(req.Payload, "input").Array(), copilotItemReference,
		)) {
		return copilotPrepared{}, copilotRequestError(
			http.StatusBadRequest, "copilot: this route requires the full conversation history",
		)
	}
	if err := validateCopilotToolMedia(req.Payload, from, info); err != nil {
		return copilotPrepared{}, err
	}
	original := originalRequestPayload(req, opts)
	translate := func(body []byte) translator.RequestEnvelope {
		return requestRegistry.TranslateRequestEnvelope(
			ctx, from, to, translator.RequestEnvelope{
				Format: from, Model: route.ModelID, ModelInfo: info, Body: bytes.Clone(body), Stream: stream,
			},
		)
	}
	working := translate(req.Payload)
	if working.Err != nil {
		return copilotPrepared{}, working.Err
	}
	if !copilotJSONObject(working.Body) {
		return copilotPrepared{}, copilotRequestError(http.StatusBadRequest, "copilot: request could not be translated")
	}
	originalTranslated := bytes.Clone(working.Body)
	if !bytes.Equal(original, req.Payload) {
		originalTranslated = translate(original).Body
	}
	requested := strings.TrimSpace(req.Model)
	thinkingModel := thinking.ParseSuffix(route.ModelID).ModelName
	explicitSuffix := false
	if requested != info.ID && strings.TrimPrefix(requested, copilotModelPrefix) != route.ModelID {
		thinkingModel += thinkingModelSuffix(requested)
		explicitSuffix = thinking.ParseSuffix(requested).HasSuffix
	}
	body, err := seedCopilotThinking(info, from, to, req.Payload, working.Body, stream, explicitSuffix)
	if err != nil {
		return copilotPrepared{}, err
	}
	body, err = thinking.ApplyThinkingWithModelInfoAndSummary(
		body, req.Payload, thinkingModel,
		from.String(), to.String(), copilot.Provider, info, thinking.ExtractSummaryConfig(body, to.String()),
		working.ConfigurationUpdatesChanged,
	)
	if err != nil {
		return copilotPrepared{}, err
	}
	body, err = normalizeCopilotPayload(route, from, to, req.Payload, body, stream)
	if err != nil {
		return copilotPrepared{}, err
	}
	if err = validateCopilotToolMedia(body, to, info); err != nil {
		return copilotPrepared{}, err
	}
	if to == translator.FormatOpenAI {
		body, err = relayCopilotChatToolImages(body)
		if err != nil {
			return copilotPrepared{}, err
		}
	}
	beforePrivate := bytes.Clone(body)
	body, err = stripCopilotPrivate(body, to)
	if err != nil {
		return copilotPrepared{}, err
	}
	conversationField := copilotConversationField(to)
	body, touched := applyPayloadConfigWithRequestTracked(
		e.cfg, route.ModelID, to.String(), from.String(), "", body,
		originalTranslated, payloadRequestedModel(opts, req.Model), payloadRequestPath(opts), opts.Headers,
		copilot.Provider, conversationField, "system", "instructions",
	)
	if err = validateCopilotPayload(body, info, stream, countOnly); err != nil {
		return copilotPrepared{}, err
	}
	if touched[conversationField] {
		if err = validateCopilotToolMedia(body, to, info); err != nil {
			return copilotPrepared{}, err
		}
	}
	clean, err := stripCopilotPrivate(body, to)
	if err != nil || !bytes.Equal(clean, body) {
		return copilotPrepared{}, copilotRequestError(
			http.StatusBadRequest, "copilot: payload contains a private continuation without proof",
		)
	}
	if err = bindFinalModelContext(&req, auth, opts, route.ModelID); err != nil {
		return copilotPrepared{}, err
	}
	p := copilotPrepared{
		route: route, upstream: to, downstream: downstream, responses: responseRegistry,
		original: original, body: body, started: time.Now(),
	}
	p.replayKey = copilotReplayKey(ctx, auth, p, from, req, opts)
	turn := e.replay.load(p.replayKey)
	if err = copilotValidateContinuation(body, to, turn); err != nil {
		return copilotPrepared{}, err
	}
	if !countOnly && !touched[conversationField] && !touched["system"] && !touched["instructions"] {
		p.body, err = restoreCopilotReplay(body, to, turn)
		if err != nil {
			return copilotPrepared{}, err
		}
	}
	if route.Grok {
		if !countOnly && !touched[conversationField] && !touched["system"] && !touched["instructions"] {
			p.body, err = copilotGrokReasoning(p.body, beforePrivate, turn)
			if err != nil {
				return copilotPrepared{}, err
			}
		}
		p.replayBody = bytes.Clone(p.body)
		p.body, p.grok, err = prepareCopilotGrok(p.body)
		if err != nil {
			return copilotPrepared{}, err
		}
	}
	return p, nil
}

func (p copilotPrepared) conversationBody() []byte {
	if p.replayBody != nil {
		return p.replayBody
	}
	return p.body
}

func copilotJSONObject(body []byte) bool {
	return json.Valid(body) && gjson.ParseBytes(body).IsObject()
}

func copilotResponsesWireFormat(format translator.Format) translator.Format {
	if format == translator.FormatCodex {
		return translator.FormatOpenAIResponse
	}
	return format
}

func thinkingModelSuffix(model string) string {
	return strings.TrimPrefix(model, thinking.ParseSuffix(model).ModelName)
}

func (e *CopilotExecutor) send(
	ctx context.Context, auth *cliproxyauth.Auth, opts cliproxyexecutor.Options,
	p copilotPrepared, reporter *usageReporter, stream bool,
) (*http.Response, error) {
	base, token, ok := copilotInference(auth, time.Now())
	if !ok {
		return nil, statusErr{
			code: http.StatusUnauthorized, msg: "copilot: inference credential is unavailable",
			dispatchPhase: cliproxyexecutor.DispatchPhaseNotSent,
		}
	}
	if !p.route.ExpiresAt.IsZero() && !time.Now().Before(p.route.ExpiresAt) {
		return nil, statusErr{
			code: http.StatusNotFound, msg: "copilot: model route expired",
			dispatchPhase: cliproxyexecutor.DispatchPhaseNotSent,
		}
	}
	ctx = cliproxyexecutor.WithRequestProxyURL(ctx, opts.ProxyURL)
	wire, err := copilot.NewInferenceRequest(ctx, base, p.route.Endpoint, token, p.body, stream)
	if err != nil {
		return nil, err
	}
	if p.route.AdaptiveBinding && gjson.GetBytes(p.body, "thinking.type").String() == "adaptive" &&
		gjson.GetBytes(p.body, "thinking.block_binding").IsObject() {
		wire.Header.Set("Anthropic-Beta", claudeThinkingBindingBeta+",mid-conversation-output-config-2026-07-01")
	}
	reporter.setUpstreamModel(p.route.ModelID)
	reporter.setTranslatedReasoningEffort(p.body, p.upstream.String())
	recordUpstreamRequest(ctx, e.cfg, wire.URL.String(), wire.Header.Clone(), p.body, e.Identifier(), auth)
	cliproxyauth.NotifyAccessTokenFingerprint(ctx, auth)
	client := reporter.trackHTTPClient(newProxyAwareHTTPClient(ctx, e.cfg, auth, 0))
	resp, err := copilot.Do(client, wire)
	if err != nil {
		recordAPIResponseError(ctx, e.cfg, err, resp)
		return nil, err
	}
	recordAPIResponseMetadata(ctx, e.cfg, resp.StatusCode, resp.Header.Clone(), resp)
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return resp, nil
	}
	defer closeCopilotResponseBody(ctx, resp.Body)
	body, errRead := e.readCopilotResponse(ctx, resp.Body, token)
	upstream := newUpstreamStatusErr(resp.StatusCode, body, resp.Header)
	if errRead != nil {
		return nil, responseStartedError{cause: errors.Join(upstream, errRead), body: &upstream.msg}
	}
	return nil, upstream
}

func closeCopilotResponseBody(ctx context.Context, body io.Closer) {
	if err := body.Close(); err != nil {
		logWithRequestID(ctx).Warnf("copilot executor: close response body failed (%T)", err)
	}
}

func (e *CopilotExecutor) readCopilotResponse(ctx context.Context, r io.Reader, token string) ([]byte, error) {
	const limit = 50 << 20
	body, err := io.ReadAll(io.LimitReader(r, limit+1))
	if len(body) > limit {
		body = body[:limit]
		err = errors.Join(
			err, statusErr{code: http.StatusBadGateway, msg: "copilot: upstream response exceeds the size limit"},
		)
	}
	if token != "" {
		body = bytes.ReplaceAll(body, []byte(token), []byte("[redacted]"))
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

func (e *CopilotExecutor) CountTokens(
	ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
) (cliproxyexecutor.Response, error) {
	p, err := e.prepare(ctx, auth, req, opts, false, true)
	if err != nil {
		return cliproxyexecutor.Response{}, err
	}
	var count int64
	if p.upstream == translator.FormatClaude {
		count, err = countClaudeInputTokens(p.body)
	} else {
		enc, errTokenizer := tokenizerForModel(p.route.ModelID)
		if errTokenizer != nil {
			return cliproxyexecutor.Response{}, errTokenizer
		}
		if p.upstream == translator.FormatOpenAIResponse {
			count, err = countCodexInputTokens(enc, p.body)
		} else {
			count, err = countOpenAIChatTokens(enc, p.body)
		}
	}
	if err != nil {
		return cliproxyexecutor.Response{}, err
	}
	var body []byte
	switch p.downstream {
	case translator.FormatGemini:
		body = common.GeminiTokenCountJSON(count)
	case translator.FormatClaude, translator.FormatOpenAIResponse:
		body = common.ClaudeInputTokensJSON(count)
	default:
		body = buildOpenAIUsageJSON(count)
	}
	headers := http.Header{"X-Cpa-Token-Count": {"estimated"}, "Content-Length": {strconv.Itoa(len(body))}}
	return cliproxyexecutor.Response{Payload: body, Headers: headers}, nil
}
