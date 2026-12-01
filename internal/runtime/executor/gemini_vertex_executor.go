// Package executor provides runtime execution capabilities for various AI service providers.
// This file implements the Vertex AI Gemini executor that talks to Google Vertex AI
// endpoints using service account credentials or API keys.
package executor

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	vertexauth "github.com/Pyrokine/CLIProxyAPI/v6/internal/auth/vertex"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor/helps"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/signature"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/thinking"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
)

const (
	// vertexAPIVersion aligns with current public Vertex Generative AI API.
	vertexAPIVersion = "v1"
)

// isImagenModel checks if the model name is an Imagen image generation model.
// Imagen models use the :predict action instead of :generateContent.
func isImagenModel(model string) bool {
	for _, prefix := range []string{"publishers/google/models/", "models/", "google/"} {
		if id, ok := strings.CutPrefix(model, prefix); ok {
			model = id
			break
		}
	}
	info := registry.LookupStaticModelInfoByChannel(model, "vertex")
	return info != nil && slices.Contains(info.SupportedGenerationMethods, "predict")
}

// getVertexAction returns the appropriate action for the given model.
// Imagen models use "predict", while Gemini models use "generateContent".
func getVertexAction(model string, isStream bool) string {
	if isImagenModel(model) {
		return "predict"
	}
	if isStream {
		return "streamGenerateContent"
	}
	return "generateContent"
}

func vertexAPIKeyModelsURL(baseURL, model, action string) (string, error) {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		base = "https://aiplatform.googleapis.com"
	}
	endpoint, err := url.Parse(base)
	if err != nil || endpoint.Host == "" || (endpoint.Scheme != "https" && endpoint.Scheme != "http") ||
		endpoint.User != nil || endpoint.RawQuery != "" || endpoint.Fragment != "" {
		return "", fmt.Errorf("vertex executor: invalid API base URL")
	}
	publisher := "google"
	if resources := strings.Split(
		model, "/",
	); len(resources) == 4 && resources[0] == "publishers" && resources[2] == "models" {
		publisher, model = resources[1], resources[3]
	}
	if model == "" || publisher == "" || strings.ContainsAny(
		model+publisher, "/%?#:",
	) || model == "." || model == ".." || publisher == "." || publisher == ".." {
		return "", fmt.Errorf("vertex executor: invalid model resource")
	}
	path := strings.TrimRight(endpoint.Path, "/")
	parts := strings.Split(path, "/")
	if len(parts) >= 3 && parts[len(parts)-3] == "publishers" && parts[len(parts)-1] == "models" {
		if publisher != "google" && parts[len(parts)-2] != publisher {
			return "", fmt.Errorf("vertex executor: model resource publisher does not match base URL")
		}
	} else {
		switch parts[len(parts)-1] {
		case "v1", "v1beta", "v1beta1", "v1alpha1":
		default:
			path += "/" + vertexAPIVersion
		}
		path += "/publishers/" + publisher + "/models"
	}
	endpoint.Path = path + "/" + model + ":" + action
	endpoint.RawPath = ""
	return endpoint.String(), nil
}

func isGeminiStreamTerminalChunk(chunk []byte) bool {
	for line := range bytes.SplitSeq(chunk, []byte("\n")) {
		trimmed := bytes.TrimSpace(line)
		if bytes.Equal(trimmed, []byte("data: [DONE]")) || bytes.Equal(trimmed, []byte("[DONE]")) {
			return true
		}
		payload := jsonPayload(line)
		if len(payload) == 0 {
			continue
		}
		switch gjson.GetBytes(payload, "type").String() {
		case "response.completed", "response.incomplete", "response.done", "message_stop":
			return true
		}
		for _, path := range []string{
			"choices.0.finish_reason", "response.choices.0.finish_reason",
			"candidates.0.finishReason", "response.candidates.0.finishReason",
		} {
			if reason := gjson.GetBytes(payload, path); reason.Exists() && strings.TrimSpace(reason.String()) != "" {
				return true
			}
		}
	}
	return false
}

// convertImagenToGeminiResponse converts Imagen API response to Gemini format
// so it can be processed by the standard translation pipeline.
// This ensures Imagen models return responses in the same format as gemini-3-pro-image-preview.
func convertImagenToGeminiResponse(data []byte, model string) []byte {
	predictions := gjson.GetBytes(data, "predictions")
	if !predictions.Exists() || !predictions.IsArray() {
		return data
	}

	// Build Gemini-compatible response with inlineData
	parts := make([]map[string]any, 0)
	for _, pred := range predictions.Array() {
		imageData := pred.Get("bytesBase64Encoded").String()
		mimeType := pred.Get("mimeType").String()
		if mimeType == "" {
			mimeType = "image/png"
		}
		if imageData != "" {
			parts = append(
				parts, map[string]any{
					"inlineData": map[string]any{
						"mimeType": mimeType,
						"data":     imageData,
					},
				},
			)
		}
	}

	// Generate unique response ID using timestamp
	responseId := fmt.Sprintf("imagen-%d", time.Now().UnixNano())

	response := map[string]any{
		"candidates": []map[string]any{
			{
				"content": map[string]any{
					"parts": parts,
					"role":  "model",
				},
				"finishReason": "STOP",
			},
		},
		"responseId":   responseId,
		"modelVersion": model,
		// Imagen API doesn't return token counts, set to 0 for tracking purposes
		"usageMetadata": map[string]any{
			"promptTokenCount":     0,
			"candidatesTokenCount": 0,
			"totalTokenCount":      0,
		},
	}

	result, err := json.Marshal(response)
	if err != nil {
		return data
	}
	return result
}

// convertToImagenRequest converts a Gemini-style request to Imagen API format.
// Imagen API uses a different structure: instances[].prompt instead of contents[].
func convertToImagenRequest(payload []byte) ([]byte, error) {
	// Extract prompt from Gemini-style contents
	prompt := ""

	// Try to get prompt from contents[0].parts[0].text
	contentsText := gjson.GetBytes(payload, "contents.0.parts.0.text")
	if contentsText.Exists() {
		prompt = contentsText.String()
	}

	// If no contents, try messages format (OpenAI-compatible)
	if prompt == "" {
		messagesText := gjson.GetBytes(payload, "messages.#.content")
		if messagesText.Exists() && messagesText.IsArray() {
			for _, msg := range messagesText.Array() {
				if msg.String() != "" {
					prompt = msg.String()
					break
				}
			}
		}
	}

	// If still no prompt, try direct prompt field
	if prompt == "" {
		directPrompt := gjson.GetBytes(payload, "prompt")
		if directPrompt.Exists() {
			prompt = directPrompt.String()
		}
	}

	if prompt == "" {
		return nil, fmt.Errorf("imagen: no prompt found in request")
	}

	// Build Imagen API request
	imagenReq := map[string]any{
		"instances": []map[string]any{
			{
				"prompt": prompt,
			},
		},
		"parameters": map[string]any{
			"sampleCount": 1,
		},
	}

	// Extract optional parameters
	for _, field := range []string{
		"aspectRatio", "aspect_ratio", "generationConfig.imageConfig.aspectRatio",
		"generation_config.image_config.aspect_ratio",
	} {
		if ratio := gjson.GetBytes(payload, field); ratio.Type == gjson.String && ratio.Str != "" {
			imagenReq["parameters"].(map[string]any)["aspectRatio"] = ratio.Str
			break
		}
	}
	for _, field := range []string{
		"sampleCount", "sample_count", "n", "generationConfig.candidateCount", "generation_config.candidate_count",
	} {
		if count := gjson.GetBytes(
			payload, field,
		); count.Type == gjson.Number && count.Int() > 0 && count.Float() == float64(count.Int()) {
			imagenReq["parameters"].(map[string]any)["sampleCount"] = count.Int()
			break
		}
	}
	if negativePrompt := gjson.GetBytes(payload, "negativePrompt"); negativePrompt.Exists() {
		imagenReq["instances"].([]map[string]any)[0]["negativePrompt"] = negativePrompt.String()
	}

	return json.Marshal(imagenReq)
}

func convertVertexImagenOutput(data []byte, model string) ([]byte, error) {
	if !json.Valid(data) || !gjson.GetBytes(data, "predictions").IsArray() {
		return nil, geminiAbnormalOutputError("invalid Imagen prediction response")
	}
	converted := convertImagenToGeminiResponse(data, model)
	if visible, _ := inspectGeminiOutput(converted); !visible {
		return nil, geminiAbnormalOutputError("no Imagen prediction")
	}
	if observed := gjson.GetBytes(data, "usageMetadata"); observed.IsObject() {
		return sjson.SetRawBytes(converted, "usageMetadata", []byte(observed.Raw))
	}
	return converted, nil
}

// GeminiVertexExecutor sends requests to Vertex AI Gemini endpoints using service account credentials.
type GeminiVertexExecutor struct {
	cfg *config.Config
}

// vertexGeminiBody holds the translated payload and format metadata produced by prepareVertexGeminiBody.
type vertexGeminiBody struct {
	responseFormat, to sdktranslator.Format
	body               []byte
}

// NewGeminiVertexExecutor creates a new Vertex AI Gemini executor instance.
//
// Parameters:
//   - cfg: The application configuration
//
// Returns:
//   - *GeminiVertexExecutor: A new Vertex AI Gemini executor instance
func NewGeminiVertexExecutor(cfg *config.Config) *GeminiVertexExecutor {
	return &GeminiVertexExecutor{cfg: cfg}
}

// Identifier returns the executor identifier.
func (e *GeminiVertexExecutor) Identifier() string { return "vertex" }

func isNativeVertexInteractionsAuth(auth *cliproxyauth.Auth) bool {
	if auth == nil {
		return false
	}
	if flag := strings.TrimSpace(auth.Attributes["interactions"]); strings.EqualFold(flag, "true") || flag == "1" {
		return true
	}
	for _, name := range []string{"interactions", "native_interactions"} {
		if flag, ok := auth.Metadata[name].(bool); ok && flag {
			return true
		}
	}
	return false
}

func (*GeminiVertexExecutor) RequestToFormatForAuth(
	auth *cliproxyauth.Auth,
	_ cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
) sdktranslator.Format {
	if !opts.CountTokens && opts.Alt != "responses/compact" && opts.SourceFormat == sdktranslator.FormatInteractions &&
		isNativeVertexInteractionsAuth(auth) {
		return sdktranslator.FormatInteractions
	}
	return ""
}

// prepareVertexGeminiBody translates and configures the request payload for Vertex AI Gemini endpoints.
// This is the shared translation logic used by all execute* and executeStream* methods.
func (e *GeminiVertexExecutor) prepareVertexGeminiBody(
	ctx context.Context,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
	baseModel string,
	isStream bool,
) (*vertexGeminiBody, error) {
	action, _ := req.Metadata["action"].(string)
	if isImagenModel(baseModel) && action != "countTokens" {
		body, err := convertToImagenRequest(req.Payload)
		if err != nil {
			return nil, err
		}
		original := body
		if len(opts.OriginalRequest) > 0 && !bytes.Equal(req.Payload, opts.OriginalRequest) {
			original, err = convertToImagenRequest(opts.OriginalRequest)
			if err != nil {
				return nil, err
			}
		}
		body = applyPayloadConfigWithRequest(
			e.cfg, baseModel, sdktranslator.FormatGemini.String(), opts.SourceFormat.String(),
			"", body, original, payloadRequestedModel(opts, req.Model), payloadRequestPath(opts), opts.Headers,
			e.Identifier(),
		)
		return &vertexGeminiBody{
			responseFormat: cliproxyexecutor.ResponseFormatOrSource(opts), to: sdktranslator.FormatGemini, body: body,
		}, nil
	}
	from := opts.SourceFormat
	to := sdktranslator.FromString("gemini")

	originalPayloadSource := req.Payload
	if len(opts.OriginalRequest) > 0 {
		originalPayloadSource = opts.OriginalRequest
	}
	originalPayload := originalPayloadSource
	originalTranslated, body, err := helps.TranslateRequestPairWithAPIKeyModelCompatibilityChecked(
		ctx, opts.Headers, e.cfg, from, to, baseModel, originalPayload, req.Payload, isStream,
		helps.APIKeyModelIsCompat(req), &req,
	)
	if err != nil {
		return nil, err
	}
	body, err = helps.ApplyThinkingWithSourcePayload(
		body, req.Payload, originalPayloadSource, req.Model, from.String(), to.String(), e.Identifier(), req,
	)
	if err != nil {
		return nil, err
	}

	body = fixGeminiImageAspectRatio(baseModel, body)
	requestedModel := payloadRequestedModel(opts, req.Model)
	body = helps.SetStringIfDifferent(body, "model", baseModel)
	body = signature.SanitizeGeminiRequestThoughtSignatures(body, "contents")
	body = helps.EnsureGeminiLeadingUserContent(body, "contents")
	isCountTokens := false
	if req.Metadata != nil {
		action, _ := req.Metadata["action"].(string)
		isCountTokens = action == "countTokens"
	}
	if isCountTokens {
		body, _ = sjson.DeleteBytes(body, "tools")
		body, _ = sjson.DeleteBytes(body, "generationConfig")
		body, _ = sjson.DeleteBytes(body, "safetySettings")
	} else {
		body = helps.DropGeminiTrailingThoughtOnlyContent(body, "contents")
		body = helps.EnsureGeminiTrailingUserContent(body, "contents")
	}
	body, _ = sjson.DeleteBytes(body, "session_id")
	body = applyPayloadConfigWithRequest(
		e.cfg, baseModel, to.String(), from.String(), "", body,
		originalTranslated, requestedModel, payloadRequestPath(opts), opts.Headers, e.Identifier(),
	)
	body = stripVertexOpenAIResponsesToolCallIDs(body, from.String())

	return &vertexGeminiBody{responseFormat: cliproxyexecutor.ResponseFormatOrSource(opts), to: to, body: body}, nil
}

// PrepareRequest injects Vertex credentials into the outgoing HTTP request.
func (e *GeminiVertexExecutor) PrepareRequest(req *http.Request, auth *cliproxyauth.Auth) error {
	if req == nil {
		return nil
	}
	apiKey, _ := vertexAPICreds(auth)
	if strings.TrimSpace(apiKey) != "" {
		util.ApplyCredentialHeader(req, "X-Goog-Api-Key", apiKey)
		return nil
	}
	_, _, saJSON, errCreds := vertexCreds(auth)
	if errCreds != nil {
		return errCreds
	}
	token, errToken := vertexAccessToken(req.Context(), e.cfg, auth, saJSON)
	if errToken != nil {
		return errToken
	}
	if strings.TrimSpace(token) == "" {
		return statusErr{code: http.StatusUnauthorized, msg: "missing access token"}
	}
	util.ApplyCredentialHeader(req, "Authorization", "Bearer "+token)
	return nil
}

// HttpRequest injects Vertex credentials into the request and executes it.
func (e *GeminiVertexExecutor) HttpRequest(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	req *http.Request,
) (*http.Response, error) {
	if req == nil {
		return nil, fmt.Errorf("vertex executor: request is nil")
	}
	if ctx == nil {
		ctx = req.Context()
	}
	httpReq := req.WithContext(ctx)
	if err := e.PrepareRequest(httpReq, auth); err != nil {
		return nil, err
	}
	httpClient := newProxyAwareHTTPClient(ctx, e.cfg, auth, 0)
	return httpClient.Do(httpReq)
}

// Execute performs a non-streaming request to the Vertex AI API.
func (e *GeminiVertexExecutor) Execute(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
) (resp cliproxyexecutor.Response, err error) {
	opts.OriginalRequest = originalRequestPayload(req, opts)
	if opts.Alt == "responses/compact" {
		return resp, statusErr{code: http.StatusNotImplemented, msg: "/responses/compact not supported"}
	}
	if opts.SourceFormat == sdktranslator.FormatInteractions && isNativeVertexInteractionsAuth(auth) {
		return (&GeminiExecutor{cfg: e.cfg, identifier: e.Identifier()}).executeInteractions(ctx, auth, req, opts)
	}
	model, openAPI, errRoute := VertexModelRoute(e.cfg, auth, req, opts)
	if errRoute != nil {
		reporter := newUsageReporter(ctx, e, thinking.ParseSuffix(req.Model).ModelName, auth)
		reporter.trackFailure(ctx, &errRoute)
		return resp, errRoute
	}
	if openAPI {
		selected, errAuth := e.vertexOpenAPIAuth(ctx, auth)
		if errAuth != nil {
			reporter := newUsageReporter(ctx, e, thinking.ParseSuffix(req.Model).ModelName, auth)
			reporter.trackFailure(ctx, &errAuth)
			return resp, errAuth
		}
		req.Model = model
		return NewOpenAICompatExecutor(e.Identifier(), e.cfg).Execute(ctx, selected, req, opts)
	}
	req.Model = model
	return e.executeGemini(ctx, auth, req, opts)
}

// ExecuteStream performs a streaming request to the Vertex AI API.
func (e *GeminiVertexExecutor) ExecuteStream(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
) (*cliproxyexecutor.StreamResult, error) {
	opts.OriginalRequest = originalRequestPayload(req, opts)
	if opts.Alt == "responses/compact" {
		return nil, statusErr{code: http.StatusNotImplemented, msg: "/responses/compact not supported"}
	}
	if opts.SourceFormat == sdktranslator.FormatInteractions && isNativeVertexInteractionsAuth(auth) {
		return (&GeminiExecutor{cfg: e.cfg, identifier: e.Identifier()}).executeInteractionsStream(ctx, auth, req, opts)
	}
	model, openAPI, errRoute := VertexModelRoute(e.cfg, auth, req, opts)
	if errRoute != nil {
		reporter := newUsageReporter(ctx, e, thinking.ParseSuffix(req.Model).ModelName, auth)
		reporter.trackFailure(ctx, &errRoute)
		return nil, errRoute
	}
	if openAPI {
		selected, errAuth := e.vertexOpenAPIAuth(ctx, auth)
		if errAuth != nil {
			reporter := newUsageReporter(ctx, e, thinking.ParseSuffix(req.Model).ModelName, auth)
			reporter.trackFailure(ctx, &errAuth)
			return nil, errAuth
		}
		req.Model = model
		return NewOpenAICompatExecutor(e.Identifier(), e.cfg).ExecuteStream(ctx, selected, req, opts)
	}
	req.Model = model
	// Try API key authentication first
	apiKey, baseURL := vertexAPICreds(auth)

	// If no API key found, fall back to service account authentication
	if apiKey == "" {
		projectID, location, saJSON, errCreds := vertexCreds(auth)
		if errCreds != nil {
			return nil, errCreds
		}
		return e.executeStreamWithServiceAccount(ctx, auth, req, opts, projectID, location, saJSON)
	}

	// Use API key authentication
	return e.executeStreamWithAPIKey(ctx, auth, req, opts, apiKey, baseURL)
}

// CountTokens counts tokens for the given request using the Vertex AI API.
func (e *GeminiVertexExecutor) CountTokens(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
) (cliproxyexecutor.Response, error) {
	model, openAPI, errRoute := VertexModelRoute(e.cfg, auth, req, opts)
	if errRoute != nil {
		return cliproxyexecutor.Response{}, errRoute
	}
	req.Model = model
	if openAPI {
		return NewOpenAICompatExecutor(e.Identifier(), e.cfg).CountTokens(ctx, auth, req, opts)
	}
	countMetadata := make(map[string]any, len(req.Metadata)+1)
	maps.Copy(countMetadata, req.Metadata)
	countMetadata["action"] = "countTokens"
	req.Metadata = countMetadata

	// Try API key authentication first
	apiKey, baseURL := vertexAPICreds(auth)

	// If no API key found, fall back to service account authentication
	if apiKey == "" {
		projectID, location, saJSON, errCreds := vertexCreds(auth)
		if errCreds != nil {
			return cliproxyexecutor.Response{}, errCreds
		}
		return e.countTokensWithServiceAccount(ctx, auth, req, opts, projectID, location, saJSON)
	}

	// Use API key authentication
	return e.countTokensWithAPIKey(ctx, auth, req, opts, apiKey, baseURL)
}

// Refresh refreshes the authentication credentials (no-op for Vertex).
func (e *GeminiVertexExecutor) Refresh(ctx context.Context, auth *cliproxyauth.Auth) (*cliproxyauth.Auth, error) {
	if refreshed, handled, err := refreshAuthViaHome(ctx, e.cfg, auth); handled {
		return refreshed, err
	}
	return auth, nil
}

func (e *GeminiVertexExecutor) executeGemini(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
) (resp cliproxyexecutor.Response, err error) {
	apiKey, baseURL := vertexAPICreds(auth)
	var projectID, location string
	var saJSON []byte
	if apiKey == "" {
		projectID, location, saJSON, err = vertexCreds(auth)
		if err != nil {
			return resp, err
		}
	}

	baseModel := thinking.ParseSuffix(req.Model).ModelName

	reporter := newUsageReporter(ctx, e, baseModel, auth)
	ctx = reporter.withContext(ctx)
	defer reporter.trackFailure(ctx, &err)

	prepared, errPrep := e.prepareVertexGeminiBody(ctx, req, opts, baseModel, false)
	if errPrep != nil {
		return resp, errPrep
	}
	body, from, to := prepared.body, prepared.responseFormat, prepared.to

	action := getVertexAction(baseModel, false)
	if override, _ := req.Metadata["action"].(string); override == "countTokens" {
		action = "countTokens"
	}
	var endpoint string
	if apiKey != "" {
		endpoint, err = vertexAPIKeyModelsURL(baseURL, baseModel, action)
		if err != nil {
			return resp, statusErr{code: http.StatusBadRequest, msg: err.Error(), requestScoped: true}
		}
	} else {
		endpoint = fmt.Sprintf(
			"%s/%s/projects/%s/locations/%s/publishers/google/models/%s:%s",
			vertexBaseURL(location), vertexAPIVersion, projectID, location, baseModel, action,
		)
	}
	if action != "countTokens" {
		endpoint += geminiAltQuery(opts.Alt, false)
	}
	reporter.setTranslatedReasoningEffort(body, to.String())

	httpReq, errNewReq := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if errNewReq != nil {
		return resp, errNewReq
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		util.ApplyCredentialHeader(httpReq, "X-Goog-Api-Key", apiKey)
	} else if token, errTok := vertexAccessToken(ctx, e.cfg, auth, saJSON); errTok == nil && token != "" {
		util.ApplyCredentialHeader(httpReq, "Authorization", "Bearer "+token)
	} else if errTok != nil {
		log.Errorf("vertex executor: access token error: %v", errTok)
		return resp, statusErr{code: http.StatusInternalServerError, msg: "internal server error"}
	}
	applyGeminiHeaders(httpReq, auth, opts.Headers)

	recordUpstreamRequest(ctx, e.cfg, endpoint, httpReq.Header.Clone(), body, e.Identifier(), auth)

	httpClient := newProxyAwareHTTPClient(ctx, e.cfg, auth, 0)
	httpResp, errDo := httpClient.Do(httpReq)
	if errDo != nil {
		recordAPIResponseError(ctx, e.cfg, errDo, httpResp)
		return resp, errDo
	}
	defer func() {
		if errClose := httpResp.Body.Close(); errClose != nil {
			log.Errorf("vertex executor: close response body error: %v", errClose)
		}
	}()
	recordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone(), httpResp)
	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		return resp, readGeminiHTTPError(ctx, e.cfg, httpResp)
	}
	data, errRead := io.ReadAll(io.LimitReader(httpResp.Body, 50<<20))
	if errRead != nil {
		errRead = markResponseStarted(errRead)
		recordAPIResponseError(ctx, e.cfg, errRead)
		return resp, errRead
	}
	appendAPIResponseChunk(ctx, e.cfg, data)
	observeResponseTokenEvent(ctx, data)
	reporter.observeResponseModel(data)

	if action == "predict" {
		if err = geminiAcceptedResponseError(data, httpResp.Header); err != nil {
			recordAPIResponseError(ctx, e.cfg, err)
			reporter.publishFailureWithDetail(ctx, parseGeminiUsage(data), err)
			return resp, err
		}
		data, err = convertVertexImagenOutput(data, baseModel)
		if err != nil {
			recordAPIResponseError(ctx, e.cfg, err)
			return resp, err
		}
	}

	// Standard Gemini translation (works for both Gemini and converted Imagen responses)
	if errOutput := checkGeminiAbnormalOutput(data); errOutput != nil {
		recordAPIResponseError(ctx, e.cfg, errOutput)
		reporter.publishFailureWithDetail(ctx, parseGeminiUsage(data), errOutput)
		return resp, errOutput
	}
	var param any
	out := sdktranslator.TranslateNonStream(ctx, to, from, req.Model, opts.OriginalRequest, body, data, &param)
	if errTranslate := geminiResponseError(&param, out); errTranslate != nil {
		recordAPIResponseError(ctx, e.cfg, errTranslate)
		reporter.publishFailureWithDetail(ctx, parseGeminiUsage(data), errTranslate)
		return resp, errTranslate
	}
	reporter.publish(ctx, parseGeminiUsage(data))
	resp = cliproxyexecutor.Response{Payload: out, Headers: httpResp.Header.Clone()}
	return resp, nil
}

// executeStreamWithServiceAccount handles streaming authentication using service account credentials.
func (e *GeminiVertexExecutor) executeStreamWithServiceAccount(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
	projectID, location string,
	saJSON []byte,
) (_ *cliproxyexecutor.StreamResult, err error) {
	baseModel := thinking.ParseSuffix(req.Model).ModelName

	reporter := newUsageReporter(ctx, e, baseModel, auth)
	ctx = reporter.withContext(ctx)
	defer reporter.trackFailure(ctx, &err)

	prepared, errPrep := e.prepareVertexGeminiBody(ctx, req, opts, baseModel, true)
	if errPrep != nil {
		return nil, errPrep
	}
	from := prepared.responseFormat
	to := prepared.to
	body := prepared.body

	action := getVertexAction(baseModel, true)
	baseURL := vertexBaseURL(location)
	endpoint := fmt.Sprintf(
		"%s/%s/projects/%s/locations/%s/publishers/google/models/%s:%s", baseURL, vertexAPIVersion, projectID, location,
		baseModel, action,
	)
	// Imagen models don't support streaming, skip SSE params
	if !isImagenModel(baseModel) {
		endpoint += geminiAltQuery(opts.Alt, true)
	}
	reporter.setTranslatedReasoningEffort(body, to.String())

	httpReq, errNewReq := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if errNewReq != nil {
		return nil, errNewReq
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if token, errTok := vertexAccessToken(ctx, e.cfg, auth, saJSON); errTok == nil && token != "" {
		util.ApplyCredentialHeader(httpReq, "Authorization", "Bearer "+token)
	} else if errTok != nil {
		log.Errorf("vertex executor: access token error: %v", errTok)
		return nil, statusErr{code: 500, msg: "internal server error"}
	}
	applyGeminiHeaders(httpReq, auth, opts.Headers)

	recordUpstreamRequest(ctx, e.cfg, endpoint, httpReq.Header.Clone(), body, e.Identifier(), auth)

	return handleGeminiStreamResponse(
		ctx,
		e.cfg,
		e.Identifier(),
		newProxyAwareHTTPClient(ctx, e.cfg, auth, 0),
		httpReq,
		to,
		from,
		req,
		opts,
		body,
		reporter,
	)
}
func (e *GeminiVertexExecutor) executeStreamWithAPIKey(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
	apiKey, baseURL string,
) (_ *cliproxyexecutor.StreamResult, err error) {
	baseModel := thinking.ParseSuffix(req.Model).ModelName

	reporter := newUsageReporter(ctx, e, baseModel, auth)
	ctx = reporter.withContext(ctx)
	defer reporter.trackFailure(ctx, &err)

	prepared, errPrep := e.prepareVertexGeminiBody(ctx, req, opts, baseModel, true)
	if errPrep != nil {
		return nil, errPrep
	}
	from := prepared.responseFormat
	to := prepared.to
	body := prepared.body

	action := getVertexAction(baseModel, true)
	endpoint, errRoute := vertexAPIKeyModelsURL(baseURL, baseModel, action)
	if errRoute != nil {
		return nil, statusErr{code: http.StatusBadRequest, msg: errRoute.Error(), requestScoped: true}
	}
	// Imagen models don't support streaming, skip SSE params
	if !isImagenModel(baseModel) {
		endpoint += geminiAltQuery(opts.Alt, true)
	}
	reporter.setTranslatedReasoningEffort(body, to.String())

	httpReq, errNewReq := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if errNewReq != nil {
		return nil, errNewReq
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		util.ApplyCredentialHeader(httpReq, "X-Goog-Api-Key", apiKey)
	}
	applyGeminiHeaders(httpReq, auth, opts.Headers)

	recordUpstreamRequest(ctx, e.cfg, endpoint, httpReq.Header.Clone(), body, e.Identifier(), auth)

	return handleGeminiStreamResponse(
		ctx,
		e.cfg,
		e.Identifier(),
		newProxyAwareHTTPClient(ctx, e.cfg, auth, 0),
		httpReq,
		to,
		from,
		req,
		opts,
		body,
		reporter,
	)
}

// countTokensWithServiceAccount counts tokens using service account credentials.
func (e *GeminiVertexExecutor) countTokensWithServiceAccount(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
	projectID, location string,
	saJSON []byte,
) (cliproxyexecutor.Response, error) {
	baseModel := thinking.ParseSuffix(req.Model).ModelName

	prepared, err := e.prepareVertexGeminiBody(ctx, req, opts, baseModel, false)
	if err != nil {
		return cliproxyexecutor.Response{}, err
	}
	from, to := prepared.responseFormat, prepared.to
	translatedReq := prepared.body
	respCtx := util.WithAlt(ctx, opts.Alt)

	baseURL := vertexBaseURL(location)
	endpoint := fmt.Sprintf(
		"%s/%s/projects/%s/locations/%s/publishers/google/models/%s:%s", baseURL, vertexAPIVersion, projectID, location,
		baseModel, "countTokens",
	)

	httpReq, errNewReq := http.NewRequestWithContext(respCtx, http.MethodPost, endpoint, bytes.NewReader(translatedReq))
	if errNewReq != nil {
		return cliproxyexecutor.Response{}, errNewReq
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if token, errTok := vertexAccessToken(ctx, e.cfg, auth, saJSON); errTok == nil && token != "" {
		util.ApplyCredentialHeader(httpReq, "Authorization", "Bearer "+token)
	} else if errTok != nil {
		log.Errorf("vertex executor: access token error: %v", errTok)
		return cliproxyexecutor.Response{}, statusErr{code: 500, msg: "internal server error"}
	}
	applyGeminiHeaders(httpReq, auth, opts.Headers)

	recordUpstreamRequest(ctx, e.cfg, endpoint, httpReq.Header.Clone(), translatedReq, e.Identifier(), auth)

	httpClient := newProxyAwareHTTPClient(ctx, e.cfg, auth, 0)
	httpResp, errDo := httpClient.Do(httpReq)
	if errDo != nil {
		recordAPIResponseError(ctx, e.cfg, errDo, httpResp)
		return cliproxyexecutor.Response{}, errDo
	}
	defer func() {
		if errClose := httpResp.Body.Close(); errClose != nil {
			log.Errorf("vertex executor: close response body error: %v", errClose)
		}
	}()
	recordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone(), httpResp)
	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		return cliproxyexecutor.Response{}, readGeminiHTTPError(ctx, e.cfg, httpResp)
	}
	data, errRead := io.ReadAll(io.LimitReader(httpResp.Body, 50<<20))
	if errRead != nil {
		errRead = markResponseStarted(errRead)
		recordAPIResponseError(ctx, e.cfg, errRead)
		return cliproxyexecutor.Response{}, errRead
	}
	appendAPIResponseChunk(ctx, e.cfg, data)
	count, errCount := checkedGeminiTokenCount(ctx, e.cfg, data, httpResp.Header)
	if errCount != nil {
		return cliproxyexecutor.Response{}, errCount
	}
	out := sdktranslator.TranslateTokenCount(ctx, to, from, count, data)
	return cliproxyexecutor.Response{Payload: out, Headers: httpResp.Header.Clone()}, nil
}

// countTokensWithAPIKey handles token counting using API key credentials.
func (e *GeminiVertexExecutor) countTokensWithAPIKey(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
	apiKey, baseURL string,
) (cliproxyexecutor.Response, error) {
	baseModel := thinking.ParseSuffix(req.Model).ModelName

	prepared, err := e.prepareVertexGeminiBody(ctx, req, opts, baseModel, false)
	if err != nil {
		return cliproxyexecutor.Response{}, err
	}
	from, to := prepared.responseFormat, prepared.to
	translatedReq := prepared.body
	respCtx := util.WithAlt(ctx, opts.Alt)

	endpoint, errRoute := vertexAPIKeyModelsURL(baseURL, baseModel, "countTokens")
	if errRoute != nil {
		return cliproxyexecutor.Response{}, statusErr{
			code: http.StatusBadRequest, msg: errRoute.Error(), requestScoped: true,
		}
	}

	httpReq, errNewReq := http.NewRequestWithContext(respCtx, http.MethodPost, endpoint, bytes.NewReader(translatedReq))
	if errNewReq != nil {
		return cliproxyexecutor.Response{}, errNewReq
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		util.ApplyCredentialHeader(httpReq, "X-Goog-Api-Key", apiKey)
	}
	applyGeminiHeaders(httpReq, auth, opts.Headers)

	recordUpstreamRequest(ctx, e.cfg, endpoint, httpReq.Header.Clone(), translatedReq, e.Identifier(), auth)

	httpClient := newProxyAwareHTTPClient(ctx, e.cfg, auth, 0)
	httpResp, errDo := httpClient.Do(httpReq)
	if errDo != nil {
		recordAPIResponseError(ctx, e.cfg, errDo, httpResp)
		return cliproxyexecutor.Response{}, errDo
	}
	defer func() {
		if errClose := httpResp.Body.Close(); errClose != nil {
			log.Errorf("vertex executor: close response body error: %v", errClose)
		}
	}()
	recordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone(), httpResp)
	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		return cliproxyexecutor.Response{}, readGeminiHTTPError(ctx, e.cfg, httpResp)
	}
	data, errRead := io.ReadAll(io.LimitReader(httpResp.Body, 50<<20))
	if errRead != nil {
		errRead = markResponseStarted(errRead)
		recordAPIResponseError(ctx, e.cfg, errRead)
		return cliproxyexecutor.Response{}, errRead
	}
	appendAPIResponseChunk(ctx, e.cfg, data)
	count, errCount := checkedGeminiTokenCount(ctx, e.cfg, data, httpResp.Header)
	if errCount != nil {
		return cliproxyexecutor.Response{}, errCount
	}
	out := sdktranslator.TranslateTokenCount(ctx, to, from, count, data)
	return cliproxyexecutor.Response{Payload: out, Headers: httpResp.Header.Clone()}, nil
}

// vertexCreds extracts project, location and raw service account JSON from auth metadata.
func vertexCreds(a *cliproxyauth.Auth) (projectID, location string, serviceAccountJSON []byte, err error) {
	if a == nil || a.Metadata == nil {
		return "", "", nil, fmt.Errorf("vertex executor: missing auth metadata")
	}
	if v, ok := a.Metadata["project_id"].(string); ok {
		projectID = strings.TrimSpace(v)
	}
	if projectID == "" {
		// Some service accounts may use "project"; still prefer standard field
		if v, ok := a.Metadata["project"].(string); ok {
			projectID = strings.TrimSpace(v)
		}
	}
	if projectID == "" {
		return "", "", nil, fmt.Errorf("vertex executor: missing project_id in credentials")
	}
	location, ok := a.Metadata["location"].(string)
	if !ok && a.Metadata["location"] != nil {
		return "", "", nil, fmt.Errorf("vertex executor: location must be a string")
	}
	location, err = vertexauth.NormalizeLocation(location)
	if err != nil {
		return "", "", nil, fmt.Errorf("vertex executor: %w", err)
	}
	var sa map[string]any
	if raw, ok := a.Metadata["service_account"].(map[string]any); ok {
		sa = raw
	}
	if sa == nil {
		return "", "", nil, fmt.Errorf("vertex executor: missing service_account in credentials")
	}
	normalized, errNorm := vertexauth.NormalizeServiceAccountMap(sa)
	if errNorm != nil {
		return "", "", nil, fmt.Errorf("vertex executor: %w", errNorm)
	}
	saJSON, errMarshal := json.Marshal(normalized)
	if errMarshal != nil {
		return "", "", nil, fmt.Errorf("vertex executor: marshal service_account failed: %w", errMarshal)
	}
	return projectID, location, saJSON, nil
}

// vertexAPICreds extracts API key and base URL from auth attributes following the claudeCreds pattern.
func vertexAPICreds(a *cliproxyauth.Auth) (apiKey, baseURL string) {
	if a == nil {
		return "", ""
	}
	if a.Attributes != nil {
		apiKey = a.Attributes["api_key"]
		baseURL = a.Attributes["base_url"]
	}
	if apiKey == "" && a.Metadata != nil {
		if v, ok := a.Metadata["access_token"].(string); ok {
			apiKey = v
		}
	}
	return
}

func vertexBaseURL(location string) string {
	switch location {
	case "global":
		return "https://aiplatform.googleapis.com"
	case "us", "eu":
		return "https://aiplatform." + location + ".rep.googleapis.com"
	default:
		return "https://" + location + "-aiplatform.googleapis.com"
	}
}

func vertexAccessToken(ctx context.Context, cfg *config.Config, auth *cliproxyauth.Auth, saJSON []byte) (
	string,
	error,
) {
	credentials, errCreds := google.JWTConfigFromJSON(saJSON, "https://www.googleapis.com/auth/cloud-platform")
	if errCreds != nil {
		return "", fmt.Errorf("vertex executor: parse service account json failed: %w", errCreds)
	}
	if err := vertexauth.ValidateServiceAccountTokenURL(credentials.TokenURL); err != nil {
		return "", fmt.Errorf("vertex executor: %w", err)
	}
	credentials.Audience = credentials.TokenURL

	ctx = cliproxyexecutor.WithoutRequestProxyURL(ctx)
	httpClient := newProxyAwareHTTPClient(ctx, cfg, auth, 0)
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	ctx = context.WithValue(ctx, oauth2.HTTPClient, httpClient)
	tok, errTok := credentials.TokenSource(ctx).Token()
	if errTok != nil {
		return "", fmt.Errorf("vertex executor: get access token failed: %w", errTok)
	}
	return tok.AccessToken, nil
}
