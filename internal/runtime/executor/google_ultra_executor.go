package executor

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/auth/googleultra"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/cache"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/constant"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor/helps"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/thinking"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/gemini/interactions"
	sdkAuth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/auth"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	exec "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const (
	googleUltraInteractionsURL = glEndpoint + "/v1beta/interactions:createPerUserQuota"
	googleUltraUsageURL        = glEndpoint + "/v1alpha:getUsagePerUserQuota"
)

var _ coreauth.ProviderExecutor = (*GoogleUltraExecutor)(nil)

type GoogleUltraExecutor struct {
	cfg        *config.Config
	allowances *cache.BoundedLRU[[32]byte, *googleUltraAllowance]
	thoughts   *cache.BoundedLRU[[32]byte, *googleUltraThoughts]
}

func NewGoogleUltraExecutor(cfg *config.Config) *GoogleUltraExecutor {
	return &GoogleUltraExecutor{
		cfg:        cfg,
		allowances: cache.NewBoundedLRU[[32]byte, *googleUltraAllowance](512, nil),
		thoughts:   cache.NewBoundedLRU[[32]byte, *googleUltraThoughts](512, nil),
	}
}

func (*GoogleUltraExecutor) Identifier() string       { return constant.GoogleUltra }
func (*GoogleUltraExecutor) SupportsApplyPatch() bool { return false }
func (*GoogleUltraExecutor) RequestToFormat(exec.Request, exec.Options) translator.Format {
	return translator.FormatInteractions
}

func (*GoogleUltraExecutor) CountTokens(
	context.Context, *coreauth.Auth, exec.Request, exec.Options,
) (exec.Response, error) {
	return exec.Response{}, statusErr{
		code: http.StatusNotImplemented, msg: "google-ultra: countTokens unavailable",
		requestScoped: true, dispatchPhase: exec.DispatchPhaseNotSent,
	}
}

func (e *GoogleUltraExecutor) checkCredential(auth *coreauth.Auth) error {
	if e == nil || !googleultra.ExecutionConfigured(e.cfg) {
		return statusErr{
			code: http.StatusServiceUnavailable, msg: googleultra.ErrNotConfigured.Error(),
			requestScoped: true, dispatchPhase: exec.DispatchPhaseNotSent,
		}
	}
	if auth == nil || auth.Provider != constant.GoogleUltra || auth.Disabled ||
		auth.Status == coreauth.StatusDisabled ||
		auth.AuthKind() == coreauth.AuthKindAPIKey || coreauth.IsPluginVirtualAuth(auth) ||
		auth.Attributes[sdkAuth.AttributePluginOwned] == "true" {
		return statusErr{
			code: http.StatusUnauthorized, msg: "google-ultra: OAuth credential unavailable",
			dispatchPhase: exec.DispatchPhaseNotSent,
		}
	}
	return nil
}

func (e *GoogleUltraExecutor) ShouldRefresh(now time.Time, auth *coreauth.Auth) bool {
	return e.checkCredential(auth) == nil && !e.cfg.Home.Enabled && !auth.HasValidAccessToken(now.Add(time.Minute))
}

func (e *GoogleUltraExecutor) Refresh(ctx context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
	if err := e.checkCredential(auth); err != nil {
		return nil, err
	}
	if refreshed, handled, err := refreshAuthViaHome(ctx, e.cfg, auth); handled {
		return refreshed, err
	}
	client := newProxyAwareHTTPClient(ctx, e.cfg, auth, googleultra.TokenTimeout)
	return sdkAuth.RefreshGoogleUltra(ctx, e.cfg, auth, client)
}

func (e *GoogleUltraExecutor) PrepareRequest(req *http.Request, auth *coreauth.Auth) error {
	if err := e.checkCredential(auth); err != nil {
		return err
	}
	if req == nil || req.URL == nil || req.Host != "" && req.Host != req.URL.Host {
		return errors.New("google-ultra: invalid request origin")
	}
	inference := req.Method == http.MethodPost && req.URL.String() == googleUltraInteractionsURL
	if !inference && (req.Method != http.MethodGet || req.URL.String() != googleUltraUsageURL) {
		return errors.New("google-ultra: unsupported per-user quota request")
	}
	token, _ := auth.Metadata["access_token"].(string)
	if strings.TrimSpace(token) == "" || !auth.HasValidAccessToken(time.Now()) {
		return statusErr{
			code: http.StatusUnauthorized, msg: "google-ultra: missing or expired access token",
			dispatchPhase: exec.DispatchPhaseNotSent,
		}
	}
	stream := inference && req.Header.Get("Accept") == "text/event-stream"
	req.Header = make(http.Header)
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(token))
	version := strings.TrimSpace(e.cfg.GoogleUltra.ClientVersion)
	req.Header.Set("User-Agent", version)
	req.Header.Set("Accept", "application/json")
	if inference {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Goog-Api-Client", version)
		req.Header.Set("Api-Revision", geminiInteractionsAPIRevision)
	}
	if stream {
		req.Header.Set("Accept", "text/event-stream")
	}
	return nil
}

func (e *GoogleUltraExecutor) HttpRequest(
	ctx context.Context, auth *coreauth.Auth, req *http.Request,
) (*http.Response, error) {
	if req == nil {
		return nil, errors.New("google-ultra: missing request")
	}
	if ctx == nil {
		ctx = req.Context()
	}
	req = req.Clone(ctx)
	if err := e.PrepareRequest(req, auth); err != nil {
		return nil, err
	}
	return newOriginBoundHTTPClient(ctx, e.cfg, auth).Do(req)
}

type googleUltraCall struct {
	executor *GoogleUltraExecutor
	auth     *coreauth.Auth
	req      exec.Request
	opts     exec.Options
	body     []byte
	response *http.Response
	reporter *usageReporter
	replay   *googleUltraReplay
}

func (e *GoogleUltraExecutor) start(
	ctx context.Context, auth *coreauth.Auth, req exec.Request, opts exec.Options, stream bool,
) (_ *googleUltraCall, err error) {
	if err := e.checkCredential(auth); err != nil {
		return nil, err
	}
	if opts.Alt == "responses/compact" {
		return nil, statusErr{
			code: http.StatusNotImplemented, msg: "google-ultra: compact unavailable",
			requestScoped: true, dispatchPhase: exec.DispatchPhaseNotSent,
		}
	}
	if opts.SourceFormat == "" {
		opts.SourceFormat = translator.FormatInteractions
	}
	if len(opts.OriginalRequest) == 0 {
		opts.OriginalRequest = req.Payload
	}
	model := thinking.ParseSuffix(req.Model).ModelName
	reporter := newUsageReporter(ctx, e, model, auth)
	if stream {
		reporter.markStream()
	}
	ctx = reporter.withContext(ctx)
	defer reporter.trackFailure(ctx, &err)
	original, body, err := translateGeminiInteractionsRequestPair(
		ctx, e.cfg, model, req.Payload, opts, stream, helps.APIKeyModelIsCompat(req),
	)
	if err != nil {
		return nil, err
	}
	body = helps.SetStringIfDifferent(body, "model", model)
	body, err = helps.ApplyThinkingWithSourcePayload(
		body, req.Payload, opts.OriginalRequest, req.Model, opts.SourceFormat.String(),
		constant.Interactions, constant.GoogleUltra, req,
	)
	if err != nil {
		return nil, err
	}
	body, err = interactions.ApplyNativeRequestFormat(sanitizeGeminiInteractionsUnsupportedInputIDs(body))
	if err != nil {
		return nil, err
	}
	replay := e.newReplay(ctx, auth, model, req, opts)
	before := body
	body, err = replay.restore(body)
	if err != nil {
		return nil, err
	}
	restored := !bytes.Equal(before, body)
	body, rules := applyPayloadConfigWithRequestTracked(
		e.cfg, model, constant.Interactions, opts.SourceFormat.String(), "", body, original,
		payloadRequestedModel(opts, req.Model), payloadRequestPath(opts), opts.Headers, constant.GoogleUltra,
		"previous_interaction_id",
	)
	finalModel := gjson.GetBytes(body, "model").Str
	if err := bindFinalModelContext(&req, auth, opts, finalModel); err != nil {
		return nil, err
	}
	if finalModel != model || rules["previous_interaction_id"] {
		replay = nil
		if restored {
			return nil, statusErr{
				code: 400, msg: "google-ultra: payload changed the signed interaction scope",
				requestScoped: true, dispatchPhase: exec.DispatchPhaseNotSent,
			}
		}
	}
	body, err = sjson.DeleteBytes(body, "service_tier")
	if err != nil {
		return nil, err
	}
	body = helps.SetBoolIfDifferent(body, "store", false)
	body = helps.SetBoolIfDifferent(body, "stream", stream)
	reporter.setTranslatedReasoningEffort(body, constant.Interactions)
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, googleUltraInteractionsURL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	if stream {
		request.Header.Set("Accept", "text/event-stream")
	}
	if err := e.PrepareRequest(request, auth); err != nil {
		return nil, err
	}
	headers := request.Header.Clone()
	headers.Del("Authorization")
	recordUpstreamRequest(ctx, e.cfg, googleUltraInteractionsURL, headers, body, constant.GoogleUltra, auth)
	resp, err := newOriginBoundHTTPClient(ctx, e.cfg, auth).Do(request)
	if err != nil {
		recordAPIResponseError(ctx, e.cfg, err, resp)
		return nil, err
	}
	recordAPIResponseMetadata(ctx, e.cfg, resp.StatusCode, resp.Header.Clone(), resp)
	call := &googleUltraCall{
		executor: e, auth: auth, req: req, opts: opts, body: body, response: resp, reporter: reporter, replay: replay,
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		defer closeHTTPResponseBody(resp, "google-ultra: close error response body")
		data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		appendAPIResponseChunk(ctx, e.cfg, data)
		if err != nil {
			return nil, markResponseStarted(err)
		}
		return nil, call.upstreamError(ctx, resp.StatusCode, data)
	}
	return call, nil
}

func (e *GoogleUltraExecutor) Execute(
	ctx context.Context, auth *coreauth.Auth, req exec.Request, opts exec.Options,
) (resp exec.Response, err error) {
	call, err := e.start(ctx, auth, req, opts, false)
	if err != nil {
		return resp, err
	}
	defer closeHTTPResponseBody(call.response, "google-ultra: close interaction response body")
	ctx = call.reporter.withContext(ctx)
	defer call.reporter.trackFailure(ctx, &err)
	payload, err := call.readInteraction(ctx)
	if err != nil {
		recordAPIResponseError(ctx, e.cfg, err)
		return resp, err
	}
	observeResponseTokenEvent(ctx, payload)
	call.reporter.observeResponseModel(payload)
	var param any
	out := translator.TranslateNonStream(
		ctx, translator.FormatInteractions, exec.ResponseFormatOrSource(call.opts),
		req.Model, call.opts.OriginalRequest, call.body, payload, &param,
	)
	detail := parseInteractionsUsage(payload)
	if err = geminiResponseError(&param, payload, out); err == nil {
		err = ctx.Err()
	}
	if err != nil {
		recordAPIResponseError(ctx, e.cfg, err)
		call.reporter.publishFailureWithDetail(ctx, detail, err)
		return resp, err
	}
	call.replay.remember(gjson.ParseBytes(payload))
	call.reporter.publish(ctx, detail)
	return exec.Response{Payload: out, Headers: call.response.Header.Clone()}, nil
}

func (e *GoogleUltraExecutor) ExecuteStream(
	ctx context.Context, auth *coreauth.Auth, req exec.Request, opts exec.Options,
) (*exec.StreamResult, error) {
	call, err := e.start(ctx, auth, req, opts, true)
	if err != nil {
		return nil, err
	}
	chunks := make(chan exec.StreamChunk)
	go call.stream(call.reporter.withContext(ctx), chunks)
	return &exec.StreamResult{Headers: call.response.Header.Clone(), Chunks: chunks}, nil
}
