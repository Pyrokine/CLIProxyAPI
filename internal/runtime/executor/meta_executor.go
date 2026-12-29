package executor

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	metaauth "github.com/Pyrokine/CLIProxyAPI/v6/internal/auth/meta"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor/helps"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/thinking"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	coreusage "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/usage"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
	"github.com/tiktoken-go/tokenizer"
	"golang.org/x/sync/singleflight"
)

const metaUserAgent = "muse-build/1.3.0 (interactive; macos-aarch64; build ac7280f2aca67769d1455a8847bb502b617d50f6)"

var metaMintGroup singleflight.Group

var (
	_ cliproxyauth.ProviderExecutor    = (*MetaExecutor)(nil)
	_ cliproxyauth.RequestAuthPreparer = (*MetaExecutor)(nil)
)

// MetaExecutor executes requests against the Muse Responses endpoint.
type MetaExecutor struct {
	cfg *config.Config
}

func NewMetaExecutor(cfg *config.Config) *MetaExecutor {
	return &MetaExecutor{cfg: cfg}
}

func (e *MetaExecutor) Identifier() string {
	return "meta"
}

func (e *MetaExecutor) PrepareRequest(req *http.Request, auth *cliproxyauth.Auth) error {
	if req == nil {
		return fmt.Errorf("meta executor: request is nil")
	}
	_, key := metaCredentials(auth)
	if key == "" {
		return statusErr{code: http.StatusUnauthorized, msg: "meta executor: missing API key"}
	}
	util.ApplyCredentialHeader(req, "Authorization", "Bearer "+key)
	req.Header.Set("User-Agent", metaUserAgent)
	req.Header.Set("X-Client-Id", "tbh:tui")
	if auth != nil {
		util.ApplyCustomHeadersFromAttrs(req, auth.Attributes)
	}
	return nil
}

func (e *MetaExecutor) HttpRequest(ctx context.Context, auth *cliproxyauth.Auth, req *http.Request) (
	*http.Response,
	error,
) {
	if req == nil {
		return nil, fmt.Errorf("meta executor: request is nil")
	}
	if ctx == nil {
		ctx = req.Context()
	}
	preparedAuth, err := e.ensureAuth(ctx, auth)
	if err != nil {
		return nil, err
	}
	httpReq := req.WithContext(ctx)
	if err = e.PrepareRequest(httpReq, preparedAuth); err != nil {
		return nil, err
	}
	return e.httpClient(ctx, preparedAuth, "relay").Do(httpReq)
}

func metaAPIKeyOnly(auth *cliproxyauth.Auth) bool {
	if auth == nil || auth.AuthKind() != cliproxyauth.AuthKindAPIKey {
		return false
	}
	kind, _ := auth.Metadata[cliproxyauth.AttributeAuthKind].(string)
	return auth.AuthSourceKind() == cliproxyauth.AuthSourceConfig || strings.TrimSpace(kind) != "" ||
		strings.TrimSpace(auth.Attributes[cliproxyauth.AttributeAuthKind]) != ""
}

func (e *MetaExecutor) ShouldPrepareRequestAuth(auth *cliproxyauth.Auth) bool {
	if auth == nil || metaAPIKeyOnly(auth) {
		return false
	}
	_, key := metaCredentials(auth)
	return key == "" && metaDCAToken(auth) != ""
}

func (e *MetaExecutor) PrepareRequestAuth(
	ctx context.Context,
	auth *cliproxyauth.Auth,
) (*cliproxyauth.Auth, error) {
	if !e.ShouldPrepareRequestAuth(auth) {
		return auth, nil
	}
	return e.Refresh(ctx, auth)
}

func (e *MetaExecutor) Refresh(ctx context.Context, auth *cliproxyauth.Auth) (*cliproxyauth.Auth, error) {
	if metaAPIKeyOnly(auth) {
		return e.ensureAuth(ctx, auth)
	}
	if refreshed, handled, err := refreshAuthViaHome(ctx, e.cfg, auth); handled {
		return refreshed, err
	}
	if auth == nil {
		return nil, statusErr{code: http.StatusUnauthorized, msg: "meta executor: missing auth"}
	}
	dcaToken := metaDCAToken(auth)
	if dcaToken == "" {
		if _, key := metaCredentials(auth); key != "" {
			return auth, nil
		}
		return nil, statusErr{code: http.StatusUnauthorized, msg: "meta executor: missing API key or DCA token"}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	mintedValue, err, _ := metaMintGroup.Do(
		dcaToken, func() (any, error) {
			return metaauth.NewMetaAuthWithProxyURL(e.cfg, auth.ProxyURL).MintAPIKey(ctx, dcaToken)
		},
	)
	if err != nil {
		return nil, fmt.Errorf("meta executor: API key mint failed: %w", err)
	}
	minted, ok := mintedValue.(*metaauth.MintedKeyResponse)
	if !ok || minted == nil || !usableMetaAPIKey(minted.APIKey) {
		return nil, fmt.Errorf("meta executor: API key mint returned an invalid key")
	}
	updated := auth.Clone()
	baseURL, _ := metaCredentials(updated)
	if value := strings.TrimSpace(minted.BaseURL); value != "" {
		baseURL = value
	}
	if updated.Attributes == nil {
		updated.Attributes = make(map[string]string)
	}
	updated.Attributes["api_key"] = minted.APIKey
	updated.Attributes["access_token"] = minted.APIKey
	updated.Attributes["base_url"] = baseURL
	if updated.Metadata == nil {
		updated.Metadata = make(map[string]any)
	}
	updated.Metadata["type"] = "meta"
	updated.Metadata["api_key"] = minted.APIKey
	updated.Metadata["access_token"] = minted.APIKey
	updated.Metadata["dca_token"] = dcaToken
	updated.Metadata["base_url"] = baseURL
	updated.Metadata["subs_tier_name"] = minted.SubsTierName
	updated.Metadata["subs_tier_id"] = minted.SubsTierID
	updated.Metadata["is_subs_active"] = minted.IsSubsActive
	updated.Metadata["has_payment_method"] = minted.HasPaymentMethod
	delete(updated.Metadata, "expired")
	if minted.UserEmail != "" {
		updated.Metadata["email"] = minted.UserEmail
	}
	if minted.UserFullName != "" {
		updated.Metadata["name"] = minted.UserFullName
	}
	refreshedAt := time.Now()
	updated.Metadata["last_refresh"] = refreshedAt.UTC().Format(time.RFC3339)
	if storage, ok := auth.Storage.(*metaauth.MetaTokenStorage); ok && storage != nil {
		copyStorage := *storage
		copyStorage.APIKey = minted.APIKey
		copyStorage.AccessToken = minted.APIKey
		copyStorage.DCAToken = dcaToken
		copyStorage.BaseURL = baseURL
		copyStorage.Expired = ""
		copyStorage.LastRefresh = refreshedAt.UTC().Format(time.RFC3339)
		if minted.UserEmail != "" {
			copyStorage.Email = minted.UserEmail
		}
		if minted.UserFullName != "" {
			copyStorage.Name = minted.UserFullName
		}
		copyStorage.Metadata = updated.Metadata
		updated.Storage = &copyStorage
	}
	updated.LastRefreshedAt = refreshedAt
	return updated, nil
}

func (e *MetaExecutor) ensureAuth(ctx context.Context, auth *cliproxyauth.Auth) (*cliproxyauth.Auth, error) {
	if auth == nil {
		return nil, statusErr{code: http.StatusUnauthorized, msg: "meta executor: missing auth"}
	}
	_, key := metaCredentials(auth)
	if key == "" && e.ShouldPrepareRequestAuth(auth) {
		refreshed, err := e.Refresh(ctx, auth)
		if err != nil {
			return nil, err
		}
		auth = refreshed
		_, key = metaCredentials(auth)
	}
	if key == "" {
		return nil, statusErr{
			code: http.StatusUnauthorized,
			msg:  "meta executor: Meta OAuth requires a minted API key; config requires an API key",
		}
	}
	return auth, nil
}

func usableMetaAPIKey(key string) bool {
	key = strings.TrimSpace(key)
	return key != "" && !strings.HasPrefix(strings.ToLower(key), "dca:")
}

func metaDCAToken(auth *cliproxyauth.Auth) string {
	if auth == nil {
		return ""
	}
	if auth.Attributes != nil {
		if token := strings.TrimSpace(auth.Attributes["dca_token"]); token != "" {
			return token
		}
		if token := strings.TrimSpace(auth.Attributes["access_token"]); strings.HasPrefix(token, "dca:") {
			return token
		}
	}
	if auth.Metadata != nil {
		if token, ok := auth.Metadata["dca_token"].(string); ok && strings.TrimSpace(token) != "" {
			return strings.TrimSpace(token)
		}
		if token, ok := auth.Metadata["access_token"].(string); ok && strings.HasPrefix(
			strings.TrimSpace(token), "dca:",
		) {
			return strings.TrimSpace(token)
		}
	}
	if storage, ok := auth.Storage.(*metaauth.MetaTokenStorage); ok && storage != nil {
		if storage.DCAToken != "" {
			return storage.DCAToken
		}
		if strings.HasPrefix(storage.AccessToken, "dca:") {
			return storage.AccessToken
		}
	}
	return ""
}

func metaCredentials(auth *cliproxyauth.Auth) (baseURL, key string) {
	baseURL = metaauth.DefaultAPIBaseURL
	if auth == nil {
		return baseURL, ""
	}
	dcaToken := metaDCAToken(auth)
	apiKeyOnly := metaAPIKeyOnly(auth)
	usableKey := func(value string) bool {
		return usableMetaAPIKey(value) && strings.TrimSpace(value) != dcaToken
	}
	if auth.Attributes != nil {
		if value := strings.TrimSpace(auth.Attributes["base_url"]); value != "" {
			baseURL = value
		}
		if value := strings.TrimSpace(auth.Attributes["api_key"]); usableKey(value) {
			key = value
		} else if value := strings.TrimSpace(auth.Attributes["access_token"]); !apiKeyOnly &&
			usableKey(value) {
			key = value
		}
	}
	if auth.Metadata != nil {
		if baseURL == metaauth.DefaultAPIBaseURL {
			if value, ok := auth.Metadata["base_url"].(string); ok && strings.TrimSpace(value) != "" {
				baseURL = strings.TrimSpace(value)
			} else if value, ok := auth.Metadata["api_base_url"].(string); ok && strings.TrimSpace(value) != "" {
				baseURL = strings.TrimSpace(value)
			}
		}
		if key == "" {
			if value, ok := auth.Metadata["api_key"].(string); ok && usableKey(value) {
				key = strings.TrimSpace(value)
			} else if value, ok := auth.Metadata["access_token"].(string); ok &&
				!apiKeyOnly &&
				usableKey(value) {
				key = strings.TrimSpace(value)
			}
		}
	}
	if storage, ok := auth.Storage.(*metaauth.MetaTokenStorage); ok && storage != nil {
		if baseURL == metaauth.DefaultAPIBaseURL && storage.BaseURL != "" {
			baseURL = strings.TrimSpace(storage.BaseURL)
		}
		if key == "" {
			if usableKey(storage.APIKey) {
				key = strings.TrimSpace(storage.APIKey)
			} else if !apiKeyOnly && usableKey(storage.AccessToken) {
				key = strings.TrimSpace(storage.AccessToken)
			}
		}
	}
	return baseURL, key
}

type metaPreparedRequest struct {
	baseModel       string
	from            sdktranslator.Format
	responseFormat  sdktranslator.Format
	to              sdktranslator.Format
	originalPayload []byte
	body            []byte
}

func (e *MetaExecutor) prepareResponsesRequest(
	ctx context.Context,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
	stream bool,
) (*metaPreparedRequest, error) {
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	from := opts.SourceFormat
	to := sdktranslator.FromString("codex")
	originalSource := req.Payload
	if len(opts.OriginalRequest) > 0 {
		originalSource = opts.OriginalRequest
	}
	isCompat := helps.APIKeyModelIsCompat(req)
	originalPayload := bytes.Clone(originalSource)
	originalTranslated, body, err := helps.TranslateRequestPairWithAPIKeyModelCompatibilityChecked(
		ctx,
		opts.Headers,
		e.cfg,
		from,
		to,
		baseModel,
		originalPayload,
		bytes.Clone(req.Payload),
		stream,
		isCompat,
	)
	if err != nil {
		return nil, err
	}
	body, err = helps.ApplyThinkingWithSourcePayload(
		body, req.Payload, originalSource, req.Model, from.String(), to.String(), e.Identifier(), req,
	)
	if err != nil {
		return nil, err
	}
	originalTranslated, err = metaPromptCacheRetention(originalTranslated, originalPayload)
	if err != nil {
		return nil, err
	}
	body, err = metaPromptCacheRetention(body, req.Payload)
	if err != nil {
		return nil, err
	}
	body = helps.SetStringIfDifferent(body, "model", baseModel)
	body = helps.SetBoolIfDifferent(body, "stream", stream)
	body, toolRules := applyPayloadConfigWithRequestTracked(
		e.cfg, baseModel, e.Identifier(), from.String(), "", body, originalTranslated,
		payloadRequestedModel(opts, req.Model), payloadRequestPath(opts), opts.Headers, e.Identifier(), "tools",
	)
	if effectiveModel := strings.TrimSpace(gjson.GetBytes(body, "model").String()); effectiveModel != "" {
		baseModel = effectiveModel
	}
	body = helps.SetStringIfDifferent(body, "model", baseModel)
	body = helps.SetBoolIfDifferent(body, "stream", stream)
	for _, field := range []string{"generate", "stream_options", "client_metadata"} {
		body, err = sjson.DeleteBytes(body, field)
		if err != nil {
			return nil, fmt.Errorf("meta executor: remove unsupported field %s: %w", field, err)
		}
	}
	if baseModel == "muse-image-2.0" {
		return nil, statusErr{
			code: http.StatusBadRequest,
			msg:  "muse-image-2.0 is only supported on /v1/images/generations and /v1/images/edits",
		}
	}
	if baseModel != "muse-image-1.0" {
		body, _ = sjson.DeleteBytes(body, "safety_identifier")
	}
	body = normalizeCodexInstructions(body)
	body = sanitizeOpenAIResponsesReasoningEncryptedContentKeepForeign(ctx, e.Identifier(), body)
	body, err = sanitizeMetaWebSearchTools(body)
	if err != nil {
		return nil, err
	}
	if from == sdktranslator.FormatOpenAIResponse {
		body, err = metaFilterResponseIncludes(body)
		if err != nil {
			return nil, err
		}
	}
	if !toolRules["tools"] {
		switch baseModel {
		case "muse-wonder-1.0", "muse-wonder-full-1.0", "muse-wonder-full-1.0-contributor":
			body, err = metaNormalizeMuseTool(body)
			if err != nil {
				return nil, err
			}
		}
	}
	body, err = inlineMetaToolSchemas(body, gjson.GetBytes(body, "tools"), "tools")
	if err != nil {
		return nil, err
	}
	if baseModel == "muse-ember-1.0" || baseModel == "muse-ember-1.1" {
		body, err = metaNormalizeInlineAudio(body)
		if err != nil {
			return nil, err
		}
	}
	return &metaPreparedRequest{
		baseModel:       baseModel,
		from:            from,
		responseFormat:  cliproxyexecutor.ResponseFormatOrSource(opts),
		to:              to,
		originalPayload: originalPayload,
		body:            body,
	}, nil
}

func metaPromptCacheRetention(body, source []byte) ([]byte, error) {
	if retention := gjson.GetBytes(source, "prompt_cache_retention"); retention.Type == gjson.String {
		if value := strings.TrimSpace(retention.String()); value != "" {
			return sjson.SetBytes(body, "prompt_cache_retention", value)
		}
	}
	return sjson.DeleteBytes(body, "prompt_cache_retention")
}

func metaFilterResponseIncludes(body []byte) ([]byte, error) {
	includes := gjson.GetBytes(body, "include")
	if !includes.IsArray() {
		return body, nil
	}
	items := includes.Array()
	kept := make([]string, 0, len(items))
	for _, item := range items {
		switch item.String() {
		case "output.encrypted_content", "web_search_call.results":
		default:
			kept = append(kept, item.Raw)
		}
	}
	if len(kept) == len(items) {
		return body, nil
	}
	return sjson.SetRawBytes(body, "include", []byte("["+strings.Join(kept, ",")+"]"))
}

func metaNormalizeMuseTool(body []byte) ([]byte, error) {
	tools := gjson.GetBytes(body, "tools").Array()
	for _, tool := range tools {
		if tool.Get("type").String() == "namespace" && tool.Get("name").String() == "muse" {
			return body, nil
		}
	}
	for i, tool := range tools {
		if tool.Get("type").String() != "function" || tool.Get("namespace").String() != "muse" ||
			tool.Get("name").String() != "submit_reminder_decision" {
			continue
		}
		function, err := sjson.Delete(tool.Raw, "namespace")
		if err != nil {
			return nil, err
		}
		return sjson.SetRawBytes(
			body, fmt.Sprintf("tools.%d", i),
			[]byte(`{"type":"namespace","name":"muse","tools":[`+function+`]}`),
		)
	}
	return body, nil
}

func inlineMetaToolSchemas(body []byte, tools gjson.Result, path string) ([]byte, error) {
	if !tools.IsArray() || !strings.Contains(tools.Raw, `"$ref"`) {
		return body, nil
	}
	for i, tool := range tools.Array() {
		var err error
		switch tool.Get("type").Str {
		case "namespace":
			body, err = inlineMetaToolSchemas(body, tool.Get("tools"), fmt.Sprintf("%s.%d.tools", path, i))
		case "function":
			params := tool.Get("parameters")
			if !params.IsObject() || !strings.Contains(params.Raw, `"$ref"`) || metaSchemaScoped(params, true) {
				continue
			}
			raw := inlineKimiLocalRefs(params.Raw)
			if !strings.Contains(raw, `"$ref"`) {
				for _, field := range []string{"$defs", "definitions"} {
					raw, err = sjson.Delete(raw, field)
					if err != nil {
						return nil, err
					}
				}
			}
			body, err = sjson.SetRawBytes(body, fmt.Sprintf("%s.%d.parameters", path, i), []byte(raw))
		}
		if err != nil {
			return nil, fmt.Errorf("meta executor: expand tool schema %s.%d: %w", path, i, err)
		}
	}
	return body, nil
}

// Moving a schema across a resource boundary changes the meaning of its references.
func metaSchemaScoped(schema gjson.Result, root bool) bool {
	var scoped bool
	schema.ForEach(
		func(k, v gjson.Result) bool {
			switch k.Str {
			case "$anchor", "$dynamicAnchor", "$recursiveAnchor", "$dynamicRef", "$recursiveRef":
				scoped = true
			case "$id":
				scoped = !root && v.Type == gjson.String
			case "$ref":
				scoped = !strings.HasPrefix(v.Str, "#/")
			}
			if !scoped && (v.IsArray() || v.IsObject()) {
				scoped = metaSchemaScoped(v, false)
			}
			return !scoped
		},
	)
	return scoped
}

func sanitizeMetaWebSearchTools(body []byte) ([]byte, error) {
	tools := gjson.GetBytes(body, "tools")
	if !tools.IsArray() {
		return body, nil
	}
	for index, tool := range tools.Array() {
		if tool.Get("type").String() == "web_search" && tool.Get("search_content_types").Exists() {
			var err error
			body, err = sjson.DeleteBytes(body, fmt.Sprintf("tools.%d.search_content_types", index))
			if err != nil {
				return nil, fmt.Errorf("meta executor: sanitize web search tool: %w", err)
			}
		}
		if tool.Get("type").String() == "namespace" {
			for subIndex, nestedTool := range tool.Get("tools").Array() {
				if nestedTool.Get("type").String() == "web_search" &&
					nestedTool.Get("search_content_types").Exists() {
					var err error
					body, err = sjson.DeleteBytes(
						body, fmt.Sprintf("tools.%d.tools.%d.search_content_types", index, subIndex),
					)
					if err != nil {
						return nil, fmt.Errorf("meta executor: sanitize namespace web search tool: %w", err)
					}
				}
			}
		}
	}
	return body, nil
}

func (e *MetaExecutor) request(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	prepared *metaPreparedRequest,
	opts cliproxyexecutor.Options,
	reporter *usageReporter,
) (*http.Response, error) {
	baseURL, key := metaCredentials(auth)
	url := strings.TrimSuffix(baseURL, "/") + "/responses"
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(prepared.body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	httpReq.Header.Set("Cache-Control", "no-cache")
	if err = e.PrepareRequest(httpReq, auth); err != nil {
		return nil, err
	}
	if opts.Headers != nil && auth != nil {
		util.ApplyCustomHeadersFromAttrs(httpReq, auth.Attributes, opts.Headers)
	}
	util.ApplyCredentialHeader(httpReq, "Authorization", "Bearer "+key)
	recordUpstreamRequest(ctx, e.cfg, url, httpReq.Header.Clone(), prepared.body, e.Identifier(), auth)
	httpClient := reporter.trackHTTPClient(e.httpClient(ctx, auth, "responses"))
	return httpClient.Do(httpReq)
}

func (e *MetaExecutor) prepareMetaResponsesExecution(
	ctx context.Context, auth *cliproxyauth.Auth, req *cliproxyexecutor.Request, opts *cliproxyexecutor.Options,
) (*metaPreparedRequest, *openAICompatCompaction, error) {
	compaction, err := prepareMetaCompaction(ctx, auth, req, opts)
	if err != nil {
		return nil, nil, err
	}
	prepared, err := e.prepareResponsesRequest(ctx, *req, *opts, true)
	if err != nil {
		return nil, nil, err
	}
	if prepared.body, err = compaction.finalizeRequest(prepared.body, true); err != nil {
		return nil, nil, err
	}
	if err = bindFinalModelContext(req, auth, *opts, prepared.baseModel); err != nil {
		return nil, nil, err
	}
	return prepared, compaction, nil
}

func (e *MetaExecutor) Execute(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
) (resp cliproxyexecutor.Response, err error) {
	if opts.Alt == "responses/compact" {
		return resp, statusErr{
			code: http.StatusNotImplemented, msg: "meta executor: response compaction is unsupported",
		}
	}
	auth, err = e.ensureAuth(ctx, auth)
	if err != nil {
		return resp, err
	}
	if opts.SourceFormat.String() == "openai-image" {
		return NewOpenAICompatExecutor(e.Identifier(), e.cfg).Execute(ctx, metaImageExecutorAuth(auth), req, opts)
	}
	if opts.SourceFormat.String() == metaAudioFormat {
		return e.executeAudio(ctx, auth, req, opts)
	}
	prepared, compaction, err := e.prepareMetaResponsesExecution(ctx, auth, &req, &opts)
	if err != nil {
		return resp, err
	}
	if compaction != nil && compaction.summary {
		for _, field := range []string{"response_format", "text.format"} {
			if prepared.body, err = sjson.DeleteBytes(prepared.body, field); err != nil {
				return resp, err
			}
		}
	}
	reporter := newUsageReporter(ctx, e, prepared.baseModel, auth)
	ctx = reporter.withContext(ctx)
	var observedUsage streamUsageBuffer
	defer func() {
		if err != nil {
			reporter.publishFailureWithDetail(ctx, observedUsage.detail, err)
		}
	}()
	reporter.setTranslatedReasoningEffort(prepared.body, prepared.to.String())
	httpResp, err := e.request(ctx, auth, prepared, opts, reporter)
	if err != nil {
		recordAPIResponseError(ctx, e.cfg, err, httpResp)
		return resp, err
	}
	defer func() {
		if errClose := httpResp.Body.Close(); errClose != nil {
			log.Errorf("meta executor: close response body: %v", errClose)
		}
	}()
	recordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone(), httpResp)
	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		return resp, e.readHTTPError(ctx, httpResp)
	}
	scanner := bufio.NewScanner(io.LimitReader(httpResp.Body, maxXAIResponseBodyBytes+1))
	scanner.Split(scanSSEFrame)
	scanner.Buffer(nil, maxXAIResponseBodyBytes+1)
	var data []byte
	for scanner.Scan() {
		frame := scanner.Bytes()
		payload, hasData, valid := sseDataPayload(frame)
		if !hasData && gjson.ValidBytes(frame) {
			payload = bytes.TrimSpace(frame)
			valid = true
		}
		if metaSubscriptionEvent(frame, payload) {
			continue
		}
		data = append(data, frame...)
		if len(data) > maxXAIResponseBodyBytes {
			return resp, markResponseStarted(
				fmt.Errorf(
					"meta executor: response body exceeds %d bytes", maxXAIResponseBodyBytes,
				),
			)
		}
		if !valid {
			break
		}
		root := gjson.ParseBytes(payload)
		if root.Get("type").String() == "response.completed" || root.Get("type").String() == "response.incomplete" ||
			root.Get("object").String() == "response" || root.Get("output").Exists() ||
			metaEventError(payload, httpResp.Header) != nil {
			break
		}
	}
	appendAPIResponseChunk(ctx, e.cfg, data)
	completed, errCompleted := metaCompletedEvent(data, httpResp.Header, reporter, &observedUsage)
	if errCompleted != nil {
		if errRead := markResponseStarted(scanner.Err()); errRead != nil {
			recordAPIResponseError(ctx, e.cfg, errRead)
			return resp, errRead
		}
		recordAPIResponseError(ctx, e.cfg, errCompleted)
		return resp, errCompleted
	}
	if compaction != nil && compaction.summary {
		response := gjson.GetBytes(completed, "response")
		if gjson.GetBytes(completed, "type").String() != "response.completed" {
			return resp, acceptedRequestError{
				responseStartedError{
					cause: statusErr{
						code: http.StatusBadGateway, msg: "meta compaction summary did not complete",
					},
				},
			}
		}
		payload, errBuild := compaction.buildResponsesSummary([]byte(response.Raw))
		if errBuild != nil {
			return resp, openAICompatResponseFailure(errBuild, cliproxyexecutor.ExecutionOutcomeFailed)
		}
		if errContext := scannerOrContextError(ctx, nil); errContext != nil {
			return resp, errContext
		}
		reporter.publish(ctx, observedUsage.detail)
		return cliproxyexecutor.Response{Payload: payload, Headers: httpResp.Header.Clone()}, nil
	}
	var param any
	payload := sdktranslator.TranslateNonStream(
		ctx,
		prepared.to,
		prepared.responseFormat,
		req.Model,
		prepared.originalPayload,
		prepared.body,
		completed,
		&param,
	)
	if errTranslate := sdktranslator.ResponseTranslationError(&param); errTranslate != nil {
		return resp, markResponseStarted(statusErr{code: http.StatusBadGateway, msg: errTranslate.Error()})
	}
	if len(payload) == 0 {
		return resp, markResponseStarted(fmt.Errorf("meta executor: response translation produced no content"))
	}
	if errContext := scannerOrContextError(ctx, nil); errContext != nil {
		return resp, errContext
	}
	reporter.publish(ctx, observedUsage.detail)
	return cliproxyexecutor.Response{Payload: payload, Headers: httpResp.Header.Clone()}, nil
}

func metaCompletedEvent(
	data []byte,
	headers http.Header,
	reporter *usageReporter,
	observedUsage *streamUsageBuffer,
) ([]byte, error) {
	outputItems := make(map[int64][]byte)
	var fallback [][]byte
	for len(data) > 0 {
		if trimmed := bytes.TrimSpace(data); len(trimmed) > 0 && trimmed[0] == '{' {
			break
		}
		frameLen := sseFrameLen(data)
		if frameLen == 0 {
			break
		}
		frame := data[:frameLen]
		data = data[frameLen:]
		payload, hasData, valid := sseDataPayload(frame)
		if !hasData {
			continue
		}
		if !valid {
			return nil, markResponseStarted(fmt.Errorf("meta executor: malformed stream event"))
		}
		if bytes.Equal(payload, []byte("[DONE]")) {
			continue
		}
		reporter.observeResponseModel(payload)
		if detail, ok := parseCodexUsage(payload); ok {
			observedUsage.observe(
				detail, openAIStyleUsageTokenFieldsExist(gjson.GetBytes(payload, "response.usage")),
				detail.ResponseServiceTier != "",
			)
		}
		if err := metaEventError(payload, headers); err != nil {
			return nil, err
		}
		switch gjson.GetBytes(payload, "type").String() {
		case "response.output_item.done":
			xaiCollectOutputItemDone(payload, outputItems, &fallback)
		case "response.completed", "response.incomplete", "response.done":
			return patchCodexCompletedOutput(normalizeResponsesDone(payload), outputItems, fallback), nil
		}
	}
	if len(bytes.TrimSpace(data)) > 0 && bytes.HasPrefix(bytes.TrimSpace(data), []byte("{")) {
		payload := bytes.TrimSpace(data)
		reporter.observeResponseModel(payload)
		if gjson.ValidBytes(payload) {
			if openAIStyleUsageTokenFieldsExist(gjson.GetBytes(payload, "usage")) {
				detail := parseOpenAIUsage(payload)
				observedUsage.observe(detail, true, detail.ResponseServiceTier != "")
			} else if detail, ok := parseCodexUsage(payload); ok {
				observedUsage.observe(
					detail, openAIStyleUsageTokenFieldsExist(gjson.GetBytes(payload, "response.usage")),
					detail.ResponseServiceTier != "",
				)
			}
			if err := metaEventError(payload, headers); err != nil {
				return nil, err
			}
			switch gjson.GetBytes(payload, "type").String() {
			case "response.completed", "response.incomplete", "response.done":
				return patchCodexCompletedOutput(normalizeResponsesDone(payload), outputItems, fallback), nil
			}
			if gjson.GetBytes(payload, "object").String() == "response" ||
				gjson.GetBytes(payload, "output").Exists() {
				var event []byte
				switch gjson.GetBytes(payload, "status").String() {
				case "", "completed":
					event = []byte(`{"type":"response.completed"}`)
				case "incomplete":
					event = []byte(`{"type":"response.incomplete"}`)
				default:
					return nil, metaIncompleteStream()
				}
				wrapped, err := sjson.SetRawBytes(event, "response", payload)
				if err != nil {
					return nil, fmt.Errorf("meta executor: wrap response: %w", err)
				}
				return patchCodexCompletedOutput(wrapped, outputItems, fallback), nil
			}
		}
	}
	return nil, metaIncompleteStream()
}

func metaSubscriptionEvent(frame, payload []byte) bool {
	const private = "response.subscription_usage"
	for line := range bytes.SplitSeq(frame, []byte("\n")) {
		if value, found := bytes.CutPrefix(
			bytes.TrimSpace(line), []byte("event:"),
		); found && string(bytes.TrimSpace(value)) == private {
			return true
		}
	}
	event := gjson.GetBytes(payload, "type").String()
	return event == private || event == "" && gjson.GetBytes(payload, "subscription").IsObject()
}

func metaIncompleteStream() error {
	return codexIncompleteStreamError{
		code: http.StatusBadGateway, msg: "meta executor: stream ended without a completed response",
	}
}

func (e *MetaExecutor) ExecuteStream(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
) (_ *cliproxyexecutor.StreamResult, err error) {
	if opts.Alt == "responses/compact" {
		return nil, statusErr{
			code: http.StatusNotImplemented,
			msg:  "meta executor: response compaction is unsupported",
		}
	}
	if openAICompatCompactionTrigger(req, opts) {
		result, err := e.Execute(ctx, auth, req, opts)
		if err != nil {
			return nil, err
		}
		return streamResponsesCompaction(result)
	}
	auth, err = e.ensureAuth(ctx, auth)
	if err != nil {
		return nil, err
	}
	if opts.SourceFormat.String() == "openai-image" {
		return NewOpenAICompatExecutor(e.Identifier(), e.cfg).ExecuteStream(ctx, metaImageExecutorAuth(auth), req, opts)
	}
	if opts.SourceFormat.String() == metaAudioFormat {
		return e.executeAudioStream(ctx, auth, req, opts)
	}
	prepared, _, err := e.prepareMetaResponsesExecution(ctx, auth, &req, &opts)
	if err != nil {
		return nil, err
	}
	reporter := newUsageReporter(ctx, e, prepared.baseModel, auth)
	ctx = reporter.withContext(ctx)
	reporter.markStream()
	defer reporter.trackFailure(ctx, &err)
	reporter.setTranslatedReasoningEffort(prepared.body, prepared.to.String())
	httpResp, err := e.request(ctx, auth, prepared, opts, reporter)
	if err != nil {
		recordAPIResponseError(ctx, e.cfg, err, httpResp)
		return nil, err
	}
	recordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone(), httpResp)
	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		upstreamErr := e.readHTTPError(ctx, httpResp)
		if closeErr := httpResp.Body.Close(); closeErr != nil {
			log.Errorf("meta executor: close response body: %v", closeErr)
		}
		return nil, upstreamErr
	}
	chunks := make(chan cliproxyexecutor.StreamChunk)
	ack := cliproxyexecutor.StreamDeliveryAcknowledgement(ctx)
	legacy := !ack && coreusage.StreamDeliveryTracked(ctx)
	release := func() {}
	if legacy {
		release = coreusage.SupportStreamDelivery(ctx)
	}
	go func() {
		defer release()
		var observedUsage streamUsageBuffer
		finish := func(deliveryErr error) {
			if deliveryErr != nil {
				reporter.publishFailureWithDetail(ctx, observedUsage.detail, deliveryErr)
				return
			}
			reporter.publish(context.WithoutCancel(ctx), observedUsage.detail)
		}
		delivered := false
		defer func() {
			close(chunks)
			if delivered && legacy {
				deliveryErr, _ := coreusage.WaitStreamDelivery(ctx)
				finish(deliveryErr)
			}
		}()
		defer func() {
			if closeErr := httpResp.Body.Close(); closeErr != nil {
				log.Errorf("meta executor: close response body: %v", closeErr)
			}
		}()
		scanner := bufio.NewScanner(httpResp.Body)
		scanner.Buffer(nil, 52_428_800)
		scanner.Split(scanSSEFrame)
		var param any
		outputItems := make(map[int64][]byte)
		var fallback [][]byte
		var messages *helps.ResponsesTerminalMessages
		translatedMessages := prepared.responseFormat == sdktranslator.FormatOpenAI
		// Chat already reads terminal message parts in output order.
		switch prepared.responseFormat {
		case sdktranslator.FormatClaude, sdktranslator.FormatGemini, sdktranslator.FormatInteractions:
			translatedMessages = true
			fallthrough
		case sdktranslator.FormatOpenAIResponse, sdktranslator.FormatCodex:
			messages = &helps.ResponsesTerminalMessages{}
		}
		emitFrame := func(frame []byte) bool {
			if ctx.Err() != nil {
				reporter.publishFailureWithDetail(ctx, observedUsage.detail, ctx.Err())
				return false
			}
			translated := sdktranslator.TranslateStream(
				ctx, prepared.to, prepared.responseFormat, req.Model, prepared.originalPayload, prepared.body, frame,
				&param,
			)
			if errTranslate := sdktranslator.ResponseTranslationError(&param); errTranslate != nil {
				sendMetaStreamError(
					ctx, chunks, reporter, e.cfg, &observedUsage,
					statusErr{code: http.StatusBadGateway, msg: errTranslate.Error()},
				)
				return false
			}
			if !sendStreamPayloads(ctx, chunks, translated) {
				reporter.publishFailureWithDetail(ctx, observedUsage.detail, ctx.Err())
				return false
			}
			return true
		}
		for scanner.Scan() {
			frame := bytes.Clone(scanner.Bytes())
			payload, hasData, valid := sseDataPayload(frame)
			if metaSubscriptionEvent(frame, payload) {
				continue
			}
			appendAPIResponseChunk(ctx, e.cfg, frame)
			if !isCompleteSSEFrame(frame) {
				streamErr := scannerOrContextError(ctx, scanner)
				if streamErr == nil {
					streamErr = metaIncompleteStream()
				}
				sendMetaStreamError(ctx, chunks, reporter, e.cfg, &observedUsage, streamErr)
				return
			}
			terminal := false
			if hasData {
				if !valid {
					sendMetaStreamError(
						ctx, chunks, reporter, e.cfg, &observedUsage,
						fmt.Errorf("meta executor: malformed stream event"),
					)
					return
				}
				if !bytes.Equal(payload, []byte("[DONE]")) {
					observeResponseTokenEvent(ctx, payload)
					reporter.observeResponseModel(payload)
					if detail, ok := parseCodexUsage(payload); ok {
						observedUsage.observe(
							detail, openAIStyleUsageTokenFieldsExist(gjson.GetBytes(payload, "response.usage")),
							detail.ResponseServiceTier != "",
						)
					}
					if eventErr := metaEventError(payload, httpResp.Header); eventErr != nil {
						sendMetaStreamError(ctx, chunks, reporter, e.cfg, &observedUsage, eventErr)
						return
					}
					event := gjson.ParseBytes(payload)
					switch event.Get("type").String() {
					case "response.output_item.done":
						xaiCollectOutputItemDone(payload, outputItems, &fallback)
					case "response.completed", "response.incomplete", "response.done":
						terminal = true
						if event.Get("type").String() == "response.done" {
							normalized := normalizeResponsesDone(payload)
							event = gjson.ParseBytes(normalized)
							if prepared.responseFormat != sdktranslator.FormatOpenAIResponse {
								payload = normalized
							}
						}
						if messages != nil {
							extra, terminalPayload, errSynthesize := messages.MissingFrames(event, payload)
							if errSynthesize != nil {
								sendMetaStreamError(ctx, chunks, reporter, e.cfg, &observedUsage, errSynthesize)
								return
							}
							for _, data := range extra {
								if !emitFrame(encodeSSEDataFrame(data)) {
									return
								}
							}
							payload = terminalPayload
						}
						payload = patchCodexCompletedOutput(payload, outputItems, fallback)
					}
					if !terminal && messages != nil {
						messages.Observe(event)
					}
					if terminal || translatedMessages && (!bytes.HasPrefix(
						frame, dataTag,
					) || bytes.IndexByte(bytes.TrimSpace(frame), '\n') >= 0) {
						frame = encodeSSEDataFrame(payload)
					}
				}
			}
			if !emitFrame(frame) {
				return
			}
			if terminal {
				switch {
				case ack:
					end := cliproxyexecutor.StreamChunk{Terminal: true, Acknowledge: finish}
					if !sendStreamChunk(ctx, chunks, end) {
						finish(ctx.Err())
					}
				case legacy:
					delivered = true
				default:
					finish(nil)
				}
				return
			}
		}
		streamErr := scannerOrContextError(ctx, scanner)
		if streamErr == nil {
			streamErr = metaIncompleteStream()
		}
		sendMetaStreamError(ctx, chunks, reporter, e.cfg, &observedUsage, streamErr)
	}()
	return &cliproxyexecutor.StreamResult{Headers: httpResp.Header.Clone(), Chunks: chunks}, nil
}

func sendMetaStreamError(
	ctx context.Context,
	chunks chan<- cliproxyexecutor.StreamChunk,
	reporter *usageReporter,
	cfg *config.Config,
	observedUsage *streamUsageBuffer,
	err error,
) {
	err = markResponseStarted(err)
	recordAPIResponseError(ctx, cfg, err)
	reporter.publishFailureWithDetail(ctx, observedUsage.detail, err)
	_ = sendStreamChunk(ctx, chunks, cliproxyexecutor.StreamChunk{Err: err})
}

func (e *MetaExecutor) CountTokens(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
) (cliproxyexecutor.Response, error) {
	auth, err := e.ensureAuth(ctx, auth)
	if err != nil {
		return cliproxyexecutor.Response{}, err
	}
	compaction, err := prepareMetaCompaction(ctx, auth, &req, &opts)
	if err != nil {
		return cliproxyexecutor.Response{}, err
	}
	prepared, err := e.prepareResponsesRequest(ctx, req, opts, false)
	if err != nil {
		return cliproxyexecutor.Response{}, err
	}
	if prepared.body, err = compaction.finalizeRequest(prepared.body, false); err != nil {
		return cliproxyexecutor.Response{}, err
	}
	if err = bindFinalModelContext(&req, auth, opts, prepared.baseModel); err != nil {
		return cliproxyexecutor.Response{}, err
	}
	enc, err := tokenizer.Get(tokenizer.O200kBase)
	if err != nil {
		return cliproxyexecutor.Response{}, fmt.Errorf("meta executor: token codec: %w", err)
	}
	count, err := countCodexInputTokens(enc, prepared.body)
	if err != nil {
		return cliproxyexecutor.Response{}, fmt.Errorf("meta executor: count input: %w", err)
	}
	usageJSON := fmt.Sprintf(
		`{"response":{"usage":{"input_tokens":%d,"output_tokens":0,"total_tokens":%d}}}`, count, count,
	)
	out := sdktranslator.TranslateTokenCount(
		ctx,
		prepared.to,
		prepared.responseFormat,
		count,
		[]byte(usageJSON),
	)
	return cliproxyexecutor.Response{Payload: out}, nil
}

func (e *MetaExecutor) readHTTPError(ctx context.Context, response *http.Response) error {
	body, errRead := readXAIResponseBody(response.Body, maxXAIResponseBodyBytes)
	appendAPIResponseChunk(ctx, e.cfg, body)
	upstreamErr := metaResponseError(response.StatusCode, body, response.Header)
	if errRead != nil {
		recordAPIResponseError(ctx, e.cfg, errRead)
		message := upstreamErr.Error()
		return responseStartedError{cause: errors.Join(upstreamErr, errRead), body: &message}
	}
	return upstreamErr
}

func metaResponseError(status int, body []byte, headers http.Header) error {
	err := newUpstreamStatusErrMessage(status, fmt.Sprintf("meta upstream returned HTTP %d", status), headers)
	if err.retryAfter == nil && (status == http.StatusTooManyRequests || status == http.StatusNotFound) {
		if reset := gjson.GetBytes(body, "error.resets_at").Int(); reset > 0 {
			if delay := time.Until(time.Unix(reset, 0)); delay > 0 {
				err.retryAfter = &delay
			}
		}
		if status == http.StatusNotFound && err.retryAfter == nil {
			delay := 5 * time.Minute
			err.retryAfter = &delay
		}
	}
	if status == http.StatusTooManyRequests {
		message := strings.ToLower(gjson.GetBytes(body, "error.message").String())
		code := strings.ToLower(gjson.GetBytes(body, "error.code").String())
		if strings.Contains(message, "subscription quota") || strings.Contains(
			message, "quota exhausted",
		) || (strings.Contains(code, "quota") && gjson.GetBytes(body, "error.resets_at").Exists()) {
			return metaQuotaError{statusErr: err}
		}
	}
	return err
}

type metaQuotaError struct {
	statusErr
}

//goland:noinspection GoUnnecessarilyExportedIdentifiers
func (e metaQuotaError) IsCredentialScoped() bool {
	return true
}

func (e metaQuotaError) ExecutionDisposition() cliproxyexecutor.ExecutionDisposition {
	disposition := e.statusErr.ExecutionDisposition()
	disposition.EffectScope = cliproxyexecutor.StateEffectScopeCredential
	return disposition
}

//goland:noinspection GoUnnecessarilyExportedIdentifiers
func (e metaQuotaError) Unwrap() error {
	return e.statusErr
}

func metaEventError(payload []byte, headers http.Header) error {
	root := gjson.ParseBytes(payload)
	eventType := root.Get("type").String()
	if eventType != "error" && eventType != "response.error" && eventType != "response.failed" &&
		root.Get("status").String() != "failed" && root.Get("response.status").String() != "failed" {
		return nil
	}
	errNode := root.Get("error")
	if !errNode.Exists() || errNode.Type == gjson.Null {
		errNode = root.Get("response.error")
		if errNode.Exists() && errNode.Type != gjson.Null {
			payload, _ = sjson.SetRawBytes(payload, "error", []byte(errNode.Raw))
		}
	}
	status := codexEventFailureStatus(root, errNode)
	return markResponseStarted(metaResponseError(status, payload, headers))
}
