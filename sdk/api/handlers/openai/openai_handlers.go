// Package openai provides HTTP handlers for constant.OpenAI API endpoints.
// This package implements the constant.OpenAI-compatible API interface, including model listing
// and chat completion functionality. It supports both streaming and non-streaming responses,
// and manages a pool of clients to interact with backend services.
// The handlers translate constant.OpenAI API requests to the appropriate backend format and
// convert responses back to constant.OpenAI-compatible format.
//
//goland:noinspection GrazieInspection
package openai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	codexmodels "github.com/Pyrokine/CLIProxyAPI/v6/internal/client/codex/models"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/constant"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	_ "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/openai/openai/responses"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/api/handlers"
	coreexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// APIHandler contains the handlers for constant.OpenAI API endpoints.
// It holds a pool of clients to interact with the backend service.
type APIHandler struct {
	*handlers.BaseAPIHandler
	videoAuthBindings *videoAuthBindingStore
}

type openAIChatStreamLifecycle struct {
	seenChoices     map[int]struct{}
	finishedChoices map[int]struct{}
	err             error
}

func newOpenAIChatStreamLifecycle() *openAIChatStreamLifecycle {
	return &openAIChatStreamLifecycle{
		seenChoices:     make(map[int]struct{}),
		finishedChoices: make(map[int]struct{}),
	}
}

func (l *openAIChatStreamLifecycle) observe(chunk []byte) error {
	if l == nil || l.err != nil || len(chunk) == 0 {
		if l == nil {
			return nil
		}
		return l.err
	}
	if !json.Valid(chunk) {
		l.err = fmt.Errorf("OpenAI Chat stream contains invalid JSON")
		return l.err
	}
	choices := gjson.GetBytes(chunk, "choices")
	if !choices.IsArray() {
		return nil
	}
	choices.ForEach(
		func(_, choice gjson.Result) bool {
			index := int(choice.Get("index").Int())
			l.seenChoices[index] = struct{}{}
			finishReason := choice.Get("finish_reason")
			if finishReason.Exists() && finishReason.Type != gjson.Null &&
				strings.TrimSpace(finishReason.String()) != "" {
				if _, exists := l.finishedChoices[index]; exists {
					l.err = fmt.Errorf(
						"OpenAI Chat stream emitted duplicate finish_reason for choice %d",
						index,
					)
					return false
				}
				l.finishedChoices[index] = struct{}{}
				return true
			}
			if _, exists := l.finishedChoices[index]; exists {
				l.err = fmt.Errorf("OpenAI Chat stream emitted data after finish_reason for choice %d", index)
				return false
			}
			return true
		},
	)
	return l.err
}

func (l *openAIChatStreamLifecycle) finalize() error {
	if l == nil {
		return nil
	}
	if l.err != nil {
		return l.err
	}
	if len(l.seenChoices) == 0 {
		l.err = fmt.Errorf("OpenAI Chat stream ended before a non-empty finish_reason")
		return l.err
	}
	missingChoice := 0
	missingChoiceFound := false
	for index := range l.seenChoices {
		if _, finished := l.finishedChoices[index]; finished {
			continue
		}
		if !missingChoiceFound || index < missingChoice {
			missingChoice = index
			missingChoiceFound = true
		}
	}
	if missingChoiceFound {
		l.err = fmt.Errorf("OpenAI Chat stream ended before finish_reason for choice %d", missingChoice)
	}
	return l.err
}

// NewAPIHandler creates a new constant.OpenAI API handlers instance.
// It takes an BaseAPIHandler instance as input and returns an APIHandler.
//
// Parameters:
//   - apiHandlers: The base API handlers instance
//
// Returns:
//   - *APIHandler: A new constant.OpenAI API handlers instance
func NewAPIHandler(apiHandlers *handlers.BaseAPIHandler) *APIHandler {
	return &APIHandler{
		BaseAPIHandler:    apiHandlers,
		videoAuthBindings: newVideoAuthBindingStore(),
	}
}

// HandlerType returns the identifier for this handler implementation.
func (h *APIHandler) HandlerType() string {
	return constant.OpenAI
}

// Models returns the constant.OpenAI-compatible model metadata supported by this handler.
func (h *APIHandler) Models() []map[string]any {
	// Get dynamic models from the global registry
	modelRegistry := registry.GetGlobalRegistry()
	return modelRegistry.GetAvailableModels("openai")
}

// OpenAIModels handles the /v1/models endpoint.
// It returns a list of available AI models with their capabilities
// and specifications in constant.OpenAI-compatible format.
func (h *APIHandler) OpenAIModels(c *gin.Context) {
	models := h.FilterModelsForCurrentAPIKey(c, h.Models())
	if _, ok := c.Request.URL.Query()["client_version"]; ok {
		cfg := h.ConfigSnapshot()
		optimizeMultiAgentV2 := cfg != nil && cfg.CodexOptimizeMultiAgentV2
		payload := codexClientModelsResponseWithCPACapabilities(
			models,
			registry.GetGlobalRegistry().GetModelProviders,
			registry.GetGlobalRegistry().GetResponsesWebSearchCapability,
			optimizeMultiAgentV2,
			c.Query("client_version"),
			func(model string) bool {
				return cfg != nil && cfg.Client.Codex.EnableApplyPatch && h.SupportsApplyPatchModel(model)
			},
		)
		if h.AuthManager != nil {
			codexmodels.ApplyNativeToolSearch(
				payload, func(model string) *bool {
					if slices.Contains(registry.GetGlobalRegistry().GetModelProviders(model), "claude") {
						return new(h.AuthManager.SupportsNativeToolSearchForModel(model))
					}
					return nil
				},
			)
		}
		body, err := codexmodels.MarshalCompact(payload)
		if err != nil {
			c.JSON(
				http.StatusInternalServerError, handlers.ErrorResponse{
					Error: handlers.ErrorDetail{
						Message: "Failed to encode model catalog",
						Type:    "server_error",
					},
				},
			)
			return
		}
		h.WriteModelListResponseBody(c, h.HandlerType(), body)
		return
	}
	h.WriteModelListResponse(
		c, h.HandlerType(), gin.H{
			"object": "list",
			"data":   models,
		},
	)
}

// ChatCompletions handles the /v1/chat/completions endpoint.
// It determines whether the request is for a streaming or non-streaming response
// and calls the appropriate handler based on the model provider.
//
// Parameters:
//   - c: The Gin context containing the HTTP request and response
func (h *APIHandler) ChatCompletions(c *gin.Context) {
	rawJSON, err := handlers.ReadRequestBody(c)
	if err != nil {
		c.JSON(
			handlers.RequestBodyErrorStatus(err), handlers.ErrorResponse{
				Error: handlers.ErrorDetail{
					Message: fmt.Sprintf("Invalid request: %v", err),
					Type:    "invalid_request_error",
				},
			},
		)
		return
	}

	// Check if the client requested a streaming response.
	streamResult := gjson.GetBytes(rawJSON, "stream")
	stream := streamResult.Type == gjson.True

	// Some clients send constant.OpenAI Responses-format payloads to /v1/chat/completions.
	// Convert them to Chat Completions so downstream translators preserve tool metadata.
	if shouldTreatAsResponsesFormat(rawJSON) {
		modelName := gjson.GetBytes(rawJSON, "model").String()
		rawJSON, err = sdktranslator.TranslateRequestChecked(
			c.Request.Context(),
			sdktranslator.FormatOpenAIResponse,
			sdktranslator.FormatOpenAI,
			modelName,
			rawJSON,
			stream,
		)
		if err != nil {
			c.JSON(
				http.StatusBadRequest, handlers.ErrorResponse{
					Error: handlers.ErrorDetail{
						Message: err.Error(),
						Type:    "invalid_request_error",
					},
				},
			)
			return
		}
		stream = gjson.GetBytes(rawJSON, "stream").Bool()
	}

	if stream {
		h.handleStreamingResponse(c, rawJSON, h.GetAlt(c), nil)
	} else {
		h.handleNonStreamingResponse(c, rawJSON)
	}

}

// shouldTreatAsResponsesFormat detects constant.OpenAI Responses-style payloads that are
// accidentally sent to the Chat Completions endpoint.
func shouldTreatAsResponsesFormat(rawJSON []byte) bool {
	if gjson.GetBytes(rawJSON, "messages").Exists() {
		return false
	}
	if gjson.GetBytes(rawJSON, "input").Exists() {
		return true
	}
	if gjson.GetBytes(rawJSON, "instructions").Exists() {
		return true
	}
	return false
}

// Completions handles the /v1/completions endpoint.
// It determines whether the request is for a streaming or non-streaming response
// and calls the appropriate handler based on the model provider.
// This endpoint follows the constant.OpenAI completions API specification.
//
// Parameters:
//   - c: The Gin context containing the HTTP request and response
func (h *APIHandler) Completions(c *gin.Context) {
	rawJSON, err := handlers.ReadRequestBody(c)
	if err != nil {
		c.JSON(
			handlers.RequestBodyErrorStatus(err), handlers.ErrorResponse{
				Error: handlers.ErrorDetail{
					Message: fmt.Sprintf("Invalid request: %v", err),
					Type:    "invalid_request_error",
				},
			},
		)
		return
	}

	// Check if the client requested a streaming response.
	streamResult := gjson.GetBytes(rawJSON, "stream")
	if streamResult.Type == gjson.True {
		h.handleCompletionsStreamingResponse(c, rawJSON)
	} else {
		h.handleCompletionsNonStreamingResponse(c, rawJSON)
	}

}

// convertCompletionsRequestToChatCompletions converts constant.OpenAI completions API request to chat completions
// format.
// This allows the completions endpoint to use the existing chat completions infrastructure.
//
// Parameters:
//   - rawJSON: The raw JSON bytes of the completions request
//
// Returns:
//   - []byte: The converted chat completions request
func convertCompletionsRequestToChatCompletions(rawJSON []byte) []byte {
	root := gjson.ParseBytes(rawJSON)

	// Extract prompt from completions request
	prompt := root.Get("prompt").String()
	if prompt == "" {
		prompt = "Complete this:"
	}

	// Create chat completions structure
	out := `{"model":"","messages":[{"role":"user","content":""}]}`

	// Set model
	if model := root.Get("model"); model.Exists() {
		out, _ = sjson.Set(out, "model", model.String())
	}

	// Set the prompt as user message content
	out, _ = sjson.Set(out, "messages.0.content", prompt)

	// Copy other parameters from completions to chat completions
	if maxTokens := root.Get("max_tokens"); maxTokens.Exists() {
		out, _ = sjson.Set(out, "max_tokens", maxTokens.Int())
	}

	if temperature := root.Get("temperature"); temperature.Exists() {
		out, _ = sjson.Set(out, "temperature", temperature.Float())
	}

	if topP := root.Get("top_p"); topP.Exists() {
		out, _ = sjson.Set(out, "top_p", topP.Float())
	}

	if frequencyPenalty := root.Get("frequency_penalty"); frequencyPenalty.Exists() {
		out, _ = sjson.Set(out, "frequency_penalty", frequencyPenalty.Float())
	}

	if presencePenalty := root.Get("presence_penalty"); presencePenalty.Exists() {
		out, _ = sjson.Set(out, "presence_penalty", presencePenalty.Float())
	}

	if stop := root.Get("stop"); stop.Exists() {
		out, _ = sjson.SetRaw(out, "stop", stop.Raw)
	}

	if stream := root.Get("stream"); stream.Exists() {
		out, _ = sjson.Set(out, "stream", stream.Bool())
	}

	if logprobs := root.Get("logprobs"); logprobs.Exists() {
		out, _ = sjson.Set(out, "logprobs", logprobs.Bool())
	}

	if topLogprobs := root.Get("top_logprobs"); topLogprobs.Exists() {
		out, _ = sjson.Set(out, "top_logprobs", topLogprobs.Int())
	}

	if echo := root.Get("echo"); echo.Exists() {
		out, _ = sjson.Set(out, "echo", echo.Bool())
	}

	return []byte(out)
}

// copyCompletionsBaseFields copies id, created, and model from a parsed chat completions
// response into a text_completion template string.
func copyCompletionsBaseFields(out string, root gjson.Result) string {
	if id := root.Get("id"); id.Exists() {
		out, _ = sjson.Set(out, "id", id.String())
	}
	if created := root.Get("created"); created.Exists() {
		out, _ = sjson.Set(out, "created", created.Int())
	}
	if model := root.Get("model"); model.Exists() {
		out, _ = sjson.Set(out, "model", model.String())
	}
	return out
}

// convertChatCompletionsResponseToCompletions converts chat completions API response back to completions format.
// This ensures the completions endpoint returns data in the expected format.
//
// Parameters:
//   - rawJSON: The raw JSON bytes of the chat completions response
//
// Returns:
//   - []byte: The converted completions response
func convertChatCompletionsResponseToCompletions(rawJSON []byte) []byte {
	root := gjson.ParseBytes(rawJSON)

	// Base completions response structure
	out := `{"id":"","object":"text_completion","created":0,"model":"","choices":[]}`
	out = copyCompletionsBaseFields(out, root)

	if usage := root.Get("usage"); usage.Exists() {
		out, _ = sjson.SetRaw(out, "usage", usage.Raw)
	}

	// Convert choices from chat completions to completions format
	var choices []any
	if chatChoices := root.Get("choices"); chatChoices.Exists() && chatChoices.IsArray() {
		chatChoices.ForEach(
			func(_, choice gjson.Result) bool {
				completionsChoice := map[string]any{
					"index": choice.Get("index").Int(),
				}

				// Extract text content from message.content
				if message := choice.Get("message"); message.Exists() {
					if content := message.Get("content"); content.Exists() {
						completionsChoice["text"] = content.String()
					}
				} else if delta := choice.Get("delta"); delta.Exists() {
					// For streaming responses, use delta.content
					if content := delta.Get("content"); content.Exists() {
						completionsChoice["text"] = content.String()
					}
				}

				// Copy finish_reason
				if finishReason := choice.Get("finish_reason"); finishReason.Exists() {
					completionsChoice["finish_reason"] = finishReason.String()
				}

				// Copy logprobs if present
				if logprobs := choice.Get("logprobs"); logprobs.Exists() {
					completionsChoice["logprobs"] = logprobs.Value()
				}

				choices = append(choices, completionsChoice)
				return true
			},
		)
	}

	if len(choices) > 0 {
		choicesJSON, _ := json.Marshal(choices)
		out, _ = sjson.SetRaw(out, "choices", string(choicesJSON))
	}

	return []byte(out)
}

// convertChatCompletionsStreamChunkToCompletions converts a streaming chat completions chunk to completions format.
// This handles the real-time conversion of streaming response chunks and filters out empty text responses.
//
// Parameters:
//   - chunkData: The raw JSON bytes of a single chat completions stream chunk
//
// Returns:
//   - []byte: The converted completions stream chunk, or nil if you should be filtered out
func convertChatCompletionsStreamChunkToCompletions(chunkData []byte) []byte {
	root := gjson.ParseBytes(chunkData)

	// Check if this chunk has any meaningful content
	hasContent := false
	hasUsage := root.Get("usage").Exists()
	if chatChoices := root.Get("choices"); chatChoices.Exists() && chatChoices.IsArray() {
		chatChoices.ForEach(
			func(_, choice gjson.Result) bool {
				// Check if delta has content or finish_reason
				if delta := choice.Get("delta"); delta.Exists() {
					if content := delta.Get("content"); content.Exists() && content.String() != "" {
						hasContent = true
						return false // Break out of forEach
					}
				}
				// Also check for finish_reason to ensure we don't skip final chunks
				if finishReason := choice.Get("finish_reason"); finishReason.Exists() &&
					finishReason.String() != "" &&
					finishReason.String() != "null" {
					hasContent = true
					return false // Break out of forEach
				}
				return true
			},
		)
	}

	// If no meaningful content and no usage, return nil to indicate this chunk should be skipped
	if !hasContent && !hasUsage {
		return nil
	}

	// Base completions stream response structure
	out := `{"id":"","object":"text_completion","created":0,"model":"","choices":[]}`
	out = copyCompletionsBaseFields(out, root)

	// Convert choices from chat completions delta to completions format
	var choices []any
	if chatChoices := root.Get("choices"); chatChoices.Exists() && chatChoices.IsArray() {
		chatChoices.ForEach(
			func(_, choice gjson.Result) bool {
				completionsChoice := map[string]any{
					"index": choice.Get("index").Int(),
				}

				// Extract text content from delta.content
				if delta := choice.Get("delta"); delta.Exists() {
					if content := delta.Get("content"); content.Exists() && content.String() != "" {
						completionsChoice["text"] = content.String()
					} else {
						completionsChoice["text"] = ""
					}
				} else {
					completionsChoice["text"] = ""
				}

				// Copy finish_reason
				if finishReason := choice.Get("finish_reason"); finishReason.Exists() &&
					finishReason.String() != "null" {
					completionsChoice["finish_reason"] = finishReason.String()
				}

				// Copy logprobs if present
				if logprobs := choice.Get("logprobs"); logprobs.Exists() {
					completionsChoice["logprobs"] = logprobs.Value()
				}

				choices = append(choices, completionsChoice)
				return true
			},
		)
	}

	if len(choices) > 0 {
		choicesJSON, _ := json.Marshal(choices)
		out, _ = sjson.SetRaw(out, "choices", string(choicesJSON))
	}

	// Copy usage if present
	if usage := root.Get("usage"); usage.Exists() {
		out, _ = sjson.SetRaw(out, "usage", usage.Raw)
	}

	return []byte(out)
}

// handleNonStreamingResponse handles non-streaming chat completion responses
// for constant.Gemini models. It selects a client from the pool, sends the request, and
// aggregates the response before sending it back to the client in constant.OpenAI format.
//
// Parameters:
//   - c: The Gin context containing the HTTP request and response
//   - rawJSON: The raw JSON bytes of the constant.OpenAI-compatible request
func (h *APIHandler) handleNonStreamingResponse(c *gin.Context, rawJSON []byte) {
	c.Header("Content-Type", "application/json")

	modelName := gjson.GetBytes(rawJSON, "model").String()
	cliCtx, cliCancel := h.GetContextWithCancel(h, c, context.Background())
	stopKeepAlive := h.StartNonStreamingKeepAlive(c, cliCtx)
	resp, upstreamHeaders, errMsg := h.ExecuteWithAuthManager(
		cliCtx,
		h.HandlerType(),
		modelName,
		rawJSON,
		h.GetAlt(c),
	)
	stopKeepAlive()
	if errMsg != nil {
		h.WriteErrorResponse(c, sanitizeOpenAIUpstreamError(errMsg))
		cliCancel(errMsg.Error)
		return
	}
	handlers.WriteUpstreamHeaders(c.Writer.Header(), upstreamHeaders)
	_, _ = c.Writer.Write(resp)
	cliCancel()
}

// handleStreamingResponse handles streaming responses for constant.Gemini models.
// It establishes a streaming connection with the backend service and forwards
// the response chunks to the client in real-time using Server-Sent Events.
//
// Parameters:
//   - c: The Gin context containing the HTTP request and response
//   - rawJSON: The raw JSON bytes of the constant.OpenAI-compatible request
func (h *APIHandler) handleStreamingResponse(
	c *gin.Context,
	rawJSON []byte,
	alt string,
	transform func([]byte) []byte,
) {
	flusher, ok := c.Writer.(http.Flusher)
	if !ok {
		c.JSON(
			http.StatusInternalServerError, handlers.ErrorResponse{
				Error: handlers.ErrorDetail{
					Message: "Streaming not supported",
					Type:    "server_error",
				},
			},
		)
		return
	}

	modelName := gjson.GetBytes(rawJSON, "model").String()
	cliCtx, cliCancel := h.GetContextWithCancel(h, c, context.Background())
	cliCtx, cancelWait := context.WithCancelCause(cliCtx)
	defer cancelWait(nil)
	stopKeepAlive := h.startStreamWaitKeepAlive(c, cliCtx, flusher, cancelWait)
	defer func() { _ = stopKeepAlive() }()
	dataChan, upstreamHeaders, errChan := h.ExecuteStreamChunksWithAuthManager(
		cliCtx, h.HandlerType(), modelName, rawJSON, alt,
	)

	chunk, errMsg, errInitial := receiveInitialResponsesStreamChunk(cliCtx, dataChan, errChan, nil, nil)
	if err := stopKeepAlive(); err != nil {
		cliCancel(err)
		return
	}
	if cliCtx.Err() != nil {
		cliCancel(context.Cause(cliCtx))
		return
	}
	if errMsg != nil {
		if errWrite := h.writeInitialStreamError(c, flusher, errMsg); errWrite != nil {
			cliCancel(errWrite)
		} else {
			cliCancel(errMsg.Error)
		}
		return
	}
	handlers.SetSSEHeaders(c)
	handlers.WriteUpstreamHeaders(c.Writer.Header(), upstreamHeaders)
	if errInitial != nil {
		h.handleStreamResult(c, flusher, func(err error) { cliCancel(err) }, dataChan, errChan, transform)
		return
	}
	h.handleStreamResult(c, flusher, func(err error) { cliCancel(err) }, dataChan, errChan, transform, chunk)
}

// handleCompletionsNonStreamingResponse handles non-streaming completions responses.
// It converts completions request to chat completions format, sends to backend,
// then converts the response back to completions format before sending to client.
//
// Parameters:
//   - c: The Gin context containing the HTTP request and response
//   - rawJSON: The raw JSON bytes of the constant.OpenAI-compatible completions request
func (h *APIHandler) handleCompletionsNonStreamingResponse(c *gin.Context, rawJSON []byte) {
	c.Header("Content-Type", "application/json")

	// Convert completions request to chat completions format
	chatCompletionsJSON := convertCompletionsRequestToChatCompletions(rawJSON)

	modelName := gjson.GetBytes(chatCompletionsJSON, "model").String()
	cliCtx, cliCancel := h.GetContextWithCancel(h, c, context.Background())
	stopKeepAlive := h.StartNonStreamingKeepAlive(c, cliCtx)
	resp, upstreamHeaders, errMsg := h.ExecuteWithAuthManager(
		cliCtx, h.HandlerType(), modelName, chatCompletionsJSON, "",
	)
	stopKeepAlive()
	if errMsg != nil {
		h.WriteErrorResponse(c, sanitizeOpenAIUpstreamError(errMsg))
		cliCancel(errMsg.Error)
		return
	}
	handlers.WriteUpstreamHeaders(c.Writer.Header(), upstreamHeaders)
	completionsResp := convertChatCompletionsResponseToCompletions(resp)
	_, _ = c.Writer.Write(completionsResp)
	cliCancel()
}

// handleCompletionsStreamingResponse handles streaming completions responses.
// It converts completions request to chat completions format, streams from backend,
// then converts each response chunk back to completions format before sending to client.
//
// Parameters:
//   - c: The Gin context containing the HTTP request and response
//   - rawJSON: The raw JSON bytes of the constant.OpenAI-compatible completions request
func (h *APIHandler) handleCompletionsStreamingResponse(c *gin.Context, rawJSON []byte) {
	chatCompletionsJSON := convertCompletionsRequestToChatCompletions(rawJSON)
	h.handleStreamingResponse(c, chatCompletionsJSON, "", convertChatCompletionsStreamChunkToCompletions)
}

func (h *APIHandler) handleStreamResult(
	c *gin.Context,
	flusher http.Flusher,
	cancel func(error),
	data <-chan coreexecutor.StreamChunk,
	errs <-chan *handlers.ErrorMessage,
	transform func([]byte) []byte,
	initial ...coreexecutor.StreamChunk,
) {
	lifecycle := newOpenAIChatStreamLifecycle()
	var streamFailure error
	writeTerminalError := func(errMsg *handlers.ErrorMessage) error {
		errMsg = sanitizeOpenAIUpstreamError(errMsg)
		if errMsg == nil {
			return nil
		}
		status := http.StatusInternalServerError
		if errMsg.StatusCode > 0 {
			status = errMsg.StatusCode
		}
		errText := http.StatusText(status)
		if errMsg.Error != nil && errMsg.Error.Error() != "" {
			errText = errMsg.Error.Error()
		}
		body := handlers.BuildErrorResponseBodyWithError(status, errText, errMsg.Error)
		return handlers.WriteStreamBytes(
			c.Writer, []byte("data: "), body, []byte("\n\n"),
		)
	}
	h.ForwardStreamChunks(
		c, flusher, func(err error) {
			if streamFailure != nil && !errors.Is(err, streamFailure) {
				err = errors.Join(streamFailure, err)
			}
			cancel(err)
		}, data, errs, handlers.StreamChunkForwardOptions{
			RequireTerminal:  true,
			ProtocolTerminal: func() bool { return streamFailure != nil },
			WriteChunk: func(chunk []byte) error {
				root := gjson.ParseBytes(chunk)
				event := root.Get("type").String()
				if (event == "error" || (event == "" && root.Get("error").IsObject())) && json.Valid(chunk) {
					status := responsesPayloadErrorStatus(chunk, http.StatusBadGateway)
					streamFailure = errors.New(string(chunk))
					handlers.MarkStreamRequestFailure(c, streamFailure)
					if !c.Writer.Written() {
						c.Status(status)
					}
					return writeTerminalError(&handlers.ErrorMessage{StatusCode: status, Error: streamFailure})
				}
				if err := lifecycle.observe(chunk); err != nil {
					return err
				}
				if transform != nil {
					chunk = transform(chunk)
				}
				if len(chunk) == 0 {
					return nil
				}
				return handlers.WriteStreamBytes(
					c.Writer, []byte("data: "), chunk, []byte("\n\n"),
				)
			},
			WriteTerminalError: writeTerminalError,
			WriteDone: func() error {
				if streamFailure != nil {
					return streamFailure
				}
				if err := lifecycle.finalize(); err != nil {
					return errors.Join(
						err, writeTerminalError(
							&handlers.ErrorMessage{
								StatusCode: http.StatusBadGateway,
								Error:      err,
							},
						),
					)
				}
				return handlers.WriteStreamBytes(c.Writer, []byte("data: [DONE]\n\n"))
			},
		},
		initial...,
	)
}
