// Package gemini provides HTTP handlers for constant.Gemini API endpoints.
// This package implements handlers for managing constant.Gemini model operations including
// model listing, content generation, streaming content generation, and token counting.
// It serves as a proxy layer between clients and the constant.Gemini backend service,
// handling request translation, client management, and response processing.
//
//goland:noinspection GrazieInspection
package gemini

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"strings"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/constant"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/api/handlers"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	coreexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	"github.com/gin-gonic/gin"
)

// APIHandler contains the handlers for constant.Gemini API endpoints.
// It holds a pool of clients to interact with the backend service.
type APIHandler struct {
	*handlers.BaseAPIHandler
}

// NewAPIHandler creates a new constant.Gemini API handlers instance.
// It takes an BaseAPIHandler instance as input and returns a APIHandler.
func NewAPIHandler(apiHandlers *handlers.BaseAPIHandler) *APIHandler {
	return &APIHandler{
		BaseAPIHandler: apiHandlers,
	}
}

// HandlerType returns the identifier for this handler implementation.
func (h *APIHandler) HandlerType() string {
	return constant.Gemini
}

// Models returns the constant.Gemini-compatible model metadata supported by this handler.
func (h *APIHandler) Models() []map[string]any {
	// Get dynamic models from the global registry
	modelRegistry := registry.GetGlobalRegistry()
	return modelRegistry.GetAvailableModels("gemini")
}

// GeminiModels handles the constant.Gemini models listing endpoint.
// It returns a JSON response containing available constant.Gemini models and their specifications.
func (h *APIHandler) GeminiModels(c *gin.Context) {
	rawModels := h.FilterModelsForCurrentAPIKey(c, h.Models())
	normalizedModels := make([]map[string]any, 0, len(rawModels))
	defaultMethods := []string{"generateContent"}
	for _, model := range rawModels {
		normalizedModel := make(map[string]any, len(model))
		maps.Copy(normalizedModel, model)
		if name, ok := normalizedModel["name"].(string); ok && name != "" {
			if !strings.HasPrefix(name, "models/") {
				normalizedModel["name"] = "models/" + name
			}
			if displayName, _ := normalizedModel["displayName"].(string); displayName == "" {
				normalizedModel["displayName"] = name
			}
			if description, _ := normalizedModel["description"].(string); description == "" {
				normalizedModel["description"] = name
			}
		}
		if _, ok := normalizedModel["supportedGenerationMethods"]; !ok {
			normalizedModel["supportedGenerationMethods"] = defaultMethods
		}
		normalizedModels = append(normalizedModels, normalizedModel)
	}
	h.WriteModelListResponse(
		c, h.HandlerType(), gin.H{
			"models": normalizedModels,
		},
	)
}

// GeminiGetHandler handles GET requests for specific constant.Gemini model information.
// It returns detailed information about a specific constant.Gemini model based on the action parameter.
func (h *APIHandler) GeminiGetHandler(c *gin.Context) {
	var request struct {
		Action string `uri:"action" binding:"required"`
	}
	if err := c.ShouldBindUri(&request); err != nil {
		c.JSON(
			http.StatusBadRequest, handlers.ErrorResponse{
				Error: handlers.ErrorDetail{
					Message: fmt.Sprintf("Invalid request: %v", err),
					Type:    "invalid_request_error",
				},
			},
		)
		return
	}
	action := strings.TrimPrefix(request.Action, "/")

	// Get dynamic models from the global registry and find the matching one
	availableModels := h.FilterModelsForCurrentAPIKey(c, h.Models())
	var targetModel map[string]any

	for _, model := range availableModels {
		name, _ := model["name"].(string)
		// Match name with or without 'models/' prefix
		if name == action || name == "models/"+action {
			targetModel = model
			break
		}
	}

	if targetModel != nil {
		// Ensure the name has 'models/' prefix in the output if it's a constant.Gemini model
		if name, ok := targetModel["name"].(string); ok && name != "" && !strings.HasPrefix(name, "models/") {
			targetModel["name"] = "models/" + name
		}
		c.JSON(http.StatusOK, targetModel)
		return
	}

	c.JSON(
		http.StatusNotFound, handlers.ErrorResponse{
			Error: handlers.ErrorDetail{
				Message: "Not Found",
				Type:    "not_found",
			},
		},
	)
}

// GeminiHandler handles POST requests for constant.Gemini API operations.
// It routes requests to appropriate handlers based on the action parameter (model:method format).
func (h *APIHandler) GeminiHandler(c *gin.Context) {
	var request struct {
		Action string `uri:"action" binding:"required"`
	}
	if err := c.ShouldBindUri(&request); err != nil {
		c.JSON(
			http.StatusBadRequest, handlers.ErrorResponse{
				Error: handlers.ErrorDetail{
					Message: fmt.Sprintf("Invalid request: %v", err),
					Type:    "invalid_request_error",
				},
			},
		)
		return
	}
	action := strings.TrimPrefix(request.Action, "/")
	var execute func(*gin.Context, string, []byte)
	if colon := strings.LastIndexByte(action, ':'); colon > 0 {
		switch action[colon+1:] {
		case "generateContent":
			execute = h.handleGenerateContent
		case "streamGenerateContent":
			execute = h.handleStreamGenerateContent
		case "countTokens":
			execute = h.handleCountTokens
		}
		if execute != nil {
			rawJSON, err := handlers.ReadRequestBody(c)
			if err != nil {
				h.WriteErrorResponse(
					c,
					&handlers.ErrorMessage{StatusCode: handlers.RequestBodyErrorStatus(err), Error: err},
				)
				return
			}
			execute(c, action[:colon], rawJSON)
			return
		}
	}
	c.JSON(
		http.StatusNotFound, handlers.ErrorResponse{
			Error: handlers.ErrorDetail{
				Message: fmt.Sprintf("%s not found.", c.Request.URL.Path), Type: "invalid_request_error",
			},
		},
	)
}

// handleStreamGenerateContent handles streaming content generation requests for constant.Gemini models.
// This function establishes a Server-Sent Events connection and streams the generated content
// back to the client in real-time. It supports both SSE format and direct streaming based
// on the 'alt' query parameter.
//
// Parameters:
//   - c: The Gin context for the request
//   - modelName: The name of the constant.Gemini model to use for content generation
//   - rawJSON: The raw JSON request body containing generation parameters
func (h *APIHandler) handleStreamGenerateContent(c *gin.Context, modelName string, rawJSON []byte) {
	alt := h.GetAlt(c)

	// Get the http.Flusher interface to manually flush the response.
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

	cliCtx, cliCancel := h.GetContextWithCancel(h, c, context.Background())
	var (
		dataChan        <-chan coreexecutor.StreamChunk
		upstreamHeaders http.Header
		errChan         <-chan *handlers.ErrorMessage
		keepAlive       <-chan time.Time
		stopKeepAlive   func()
	)
	if interval := handlers.StreamingKeepAliveInterval(h.ConfigSnapshot()); alt == "" && interval > 0 {
		ticker := time.NewTicker(interval)
		keepAlive, stopKeepAlive = ticker.C, ticker.Stop
		defer stopKeepAlive()
	}
	writeKeepAlive := func() bool {
		handlers.SetSSEHeaders(c)
		if err := handlers.DeliverStreamResponse(
			c.Writer, flusher, func() error {
				return handlers.WriteStreamBytes(c.Writer, []byte("\n\n"))
			},
		); err != nil {
			handlers.MarkStreamRequestFailure(c, err)
			cliCancel(err)
			return false
		}
		return true
	}
	if keepAlive == nil {
		dataChan, upstreamHeaders, errChan = h.ExecuteStreamChunksWithAuthManager(
			cliCtx, h.HandlerType(), modelName, rawJSON, alt,
		)
	} else {
		type streamSetup struct {
			data    <-chan coreexecutor.StreamChunk
			headers http.Header
			errs    <-chan *handlers.ErrorMessage
		}
		started := make(chan streamSetup, 1)
		go func() {
			data, headers, errs := h.ExecuteStreamChunksWithAuthManager(
				cliCtx, h.HandlerType(), modelName, rawJSON, alt,
			)
			started <- streamSetup{data: data, headers: headers, errs: errs}
		}()
	setup:
		for {
			select {
			case <-c.Request.Context().Done():
				cliCancel(context.Cause(c.Request.Context()))
				return
			case result := <-started:
				dataChan, upstreamHeaders, errChan = result.data, result.headers, result.errs
				break setup
			case <-keepAlive:
				select {
				case result := <-started:
					dataChan, upstreamHeaders, errChan = result.data, result.headers, result.errs
					break setup
				default:
				}
				if !writeKeepAlive() {
					return
				}
			}
		}
	}

	// 首块到达前保留错误通道，等待两个通道分别结束
	for dataChan != nil || errChan != nil {
		select {
		case <-c.Request.Context().Done():
			cliCancel(context.Cause(c.Request.Context()))
			return
		case <-keepAlive:
			if !writeKeepAlive() {
				return
			}
		case errMsg, ok := <-errChan:
			if !ok {
				// Err channel closed cleanly; wait for data channel.
				errChan = nil
				continue
			}
			if errMsg == nil {
				continue
			}
			var errWrite error
			if c.Writer.Written() {
				handlers.MarkStreamRequestFailure(c, errMsg.Error)
				errWrite = handlers.DeliverTerminalStreamResponse(
					c.Writer, flusher, func() error {
						return writeGeminiStreamError(c, alt, errMsg)
					},
				)
				handlers.AcknowledgeStreamError(errMsg, errWrite)
			} else {
				errWrite = h.WriteAcknowledgedStreamError(c, flusher, errMsg)
			}
			cliCancel(errors.Join(errMsg.Error, errWrite))
			return
		case chunk, ok := <-dataChan:
			if !ok {
				dataChan = nil
				continue
			}

			if stopKeepAlive != nil {
				stopKeepAlive()
			}
			if alt == "" {
				handlers.SetSSEHeaders(c)
			}
			handlers.WriteUpstreamHeaders(c.Writer.Header(), upstreamHeaders)

			h.forwardGeminiStream(
				c, flusher, alt, func(err error) { cliCancel(err) }, dataChan, errChan, chunk,
			)
			return
		}
	}

	if alt == "" {
		handlers.SetSSEHeaders(c)
	}
	handlers.WriteUpstreamHeaders(c.Writer.Header(), upstreamHeaders)
	cliCancel(handlers.DeliverStreamResponse(c.Writer, flusher, func() error { return nil }))
}

// handleCountTokens handles token counting requests for constant.Gemini models.
// This function counts the number of tokens in the provided content without
// generating a response. It's useful for quota management and content validation.
//
// Parameters:
//   - c: The Gin context for the request
//   - modelName: The name of the constant.Gemini model to use for token counting
//   - rawJSON: The raw JSON request body containing the content to count
func (h *APIHandler) handleCountTokens(c *gin.Context, modelName string, rawJSON []byte) {
	c.Header("Content-Type", "application/json")
	alt := h.GetAlt(c)
	cliCtx, cliCancel := h.GetContextWithCancel(h, c, context.Background())
	resp, upstreamHeaders, errMsg := h.ExecuteCountWithAuthManager(cliCtx, h.HandlerType(), modelName, rawJSON, alt)
	if errMsg != nil {
		h.WriteErrorResponse(c, errMsg)
		cliCancel(errMsg.Error)
		return
	}
	handlers.WriteUpstreamHeaders(c.Writer.Header(), upstreamHeaders)
	_, _ = c.Writer.Write(resp)
	cliCancel()
}

// handleGenerateContent handles non-streaming content generation requests for constant.Gemini models.
// This function processes the request synchronously and returns the complete generated
// response in a single API call. It supports various generation parameters and
// response formats.
//
// Parameters:
//   - c: The Gin context for the request
//   - modelName: The name of the constant.Gemini model to use for content generation
//   - rawJSON: The raw JSON request body containing generation parameters and content
func (h *APIHandler) handleGenerateContent(c *gin.Context, modelName string, rawJSON []byte) {
	c.Header("Content-Type", "application/json")
	alt := h.GetAlt(c)
	cliCtx, cliCancel := h.GetContextWithCancel(h, c, context.Background())
	stopKeepAlive := h.StartNonStreamingKeepAlive(c, cliCtx)
	resp, upstreamHeaders, errMsg := h.ExecuteWithAuthManager(cliCtx, h.HandlerType(), modelName, rawJSON, alt)
	stopKeepAlive()
	if errMsg != nil {
		h.WriteErrorResponse(c, errMsg)
		cliCancel(errMsg.Error)
		return
	}
	handlers.WriteUpstreamHeaders(c.Writer.Header(), upstreamHeaders)
	_, _ = c.Writer.Write(resp)
	cliCancel()
}

func (h *APIHandler) forwardGeminiStream(
	c *gin.Context,
	flusher http.Flusher,
	alt string,
	cancel func(error),
	data <-chan coreexecutor.StreamChunk,
	errs <-chan *handlers.ErrorMessage,
	initial ...coreexecutor.StreamChunk,
) {
	forwardStream(
		h.BaseAPIHandler, c, flusher, alt, cancel, data, errs, func(chunk []byte) error {
			if alt == "" {
				return handlers.WriteStreamBytes(c.Writer, []byte("data: "), chunk, []byte("\n\n"))
			}
			return handlers.WriteStreamBytes(c.Writer, chunk)
		},
		initial...,
	)
}

// forwardStream is the shared streaming implementation for constant.Gemini-family handlers.
// The caller provides a writeChunk callback to handle protocol-specific chunk formatting.
func forwardStream(
	h *handlers.BaseAPIHandler,
	c *gin.Context,
	flusher http.Flusher,
	alt string,
	cancel func(error),
	data <-chan coreexecutor.StreamChunk,
	errs <-chan *handlers.ErrorMessage,
	writeChunk func([]byte) error,
	initial ...coreexecutor.StreamChunk,
) {
	var keepAliveInterval *time.Duration
	if alt != "" {
		keepAliveInterval = new(time.Duration(0))
	}

	h.ForwardStreamChunks(
		c, flusher, cancel, data, errs, handlers.StreamChunkForwardOptions{
			KeepAliveInterval: keepAliveInterval,
			WriteChunk:        writeChunk,
			WriteKeepAlive: func() handlers.KeepAliveWriteResult {
				// The Google Go SDK ignores empty frames and rejects SSE comments.
				err := handlers.WriteStreamBytes(c.Writer, []byte("\n\n"))
				return handlers.KeepAliveWriteResult{Written: err == nil, Bytes: 2, Err: err}
			},
			WriteTerminalError: func(errMsg *handlers.ErrorMessage) error {
				return writeGeminiStreamError(c, alt, errMsg)
			},
		},
		initial...,
	)
}
func writeGeminiStreamError(c *gin.Context, alt string, errMsg *handlers.ErrorMessage) error {
	if errMsg == nil {
		return nil
	}
	var errText string
	if errMsg.Error != nil {
		errText = errMsg.Error.Error()
	}
	status := errMsg.StatusCode
	if status <= 0 {
		status = http.StatusInternalServerError
	}
	body := handlers.BuildErrorResponseBodyWithError(status, errText, errMsg.Error)
	if alt != "" {
		return handlers.WriteStreamBytes(c.Writer, body)
	}
	// Preserve the proxy's structured credential remediation signal.
	if coreauth.IsTerminalAuthError(errMsg.Error) {
		return handlers.WriteStreamBytes(c.Writer, []byte("event: error\ndata: "), body, []byte("\n\n"))
	}
	var envelope struct {
		Error struct {
			Code    int               `json:"code"`
			Message string            `json:"message"`
			Status  string            `json:"status"`
			Details []json.RawMessage `json:"details,omitempty"`
		} `json:"error"`
	}
	// A Google response can carry either one error object or a list of errors.
	if err := json.Unmarshal(body, &envelope); err != nil {
		var list []struct {
			Error json.RawMessage `json:"error"`
		}
		if json.Unmarshal(body, &list) == nil && len(list) > 0 {
			_ = json.Unmarshal(list[0].Error, &envelope.Error)
		}
	}
	if envelope.Error.Code == 0 {
		envelope.Error.Code = status
	}
	if envelope.Error.Message == "" {
		envelope.Error.Message = http.StatusText(status)
	}
	if envelope.Error.Status == "" {
		envelope.Error.Status = geminiRPCStatus(envelope.Error.Code)
	}
	payload, err := json.Marshal(envelope)
	if err != nil {
		return err
	}
	return handlers.WriteStreamBytes(c.Writer, payload, []byte("\n\n"))
}

func geminiRPCStatus(status int) string {
	switch status {
	case http.StatusBadRequest, http.StatusUnprocessableEntity:
		return "INVALID_ARGUMENT"
	case http.StatusUnauthorized:
		return "UNAUTHENTICATED"
	case http.StatusForbidden:
		return "PERMISSION_DENIED"
	case http.StatusNotFound:
		return "NOT_FOUND"
	case http.StatusRequestTimeout, http.StatusGatewayTimeout:
		return "DEADLINE_EXCEEDED"
	case http.StatusConflict:
		return "ABORTED"
	case http.StatusTooManyRequests:
		return "RESOURCE_EXHAUSTED"
	case 499:
		return "CANCELLED"
	case http.StatusNotImplemented:
		return "UNIMPLEMENTED"
	case http.StatusBadGateway, http.StatusServiceUnavailable:
		return "UNAVAILABLE"
	}
	if status >= http.StatusInternalServerError {
		return "INTERNAL"
	}
	if status >= http.StatusBadRequest {
		return "INVALID_ARGUMENT"
	}
	return "UNKNOWN"
}
