package openai

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	runtimeexecutor "github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/api/handlers"
	"github.com/gin-gonic/gin"
)

// MetaAudioTranscribe preserves Meta's file transcription request and response formats.
func (h *APIHandler) MetaAudioTranscribe(c *gin.Context) {
	if h == nil || h.BaseAPIHandler == nil {
		c.JSON(
			http.StatusInternalServerError, handlers.ErrorResponse{
				Error: handlers.ErrorDetail{
					Message: "Transcription handler is unavailable", Type: "server_error",
				},
			},
		)
		return
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, runtimeexecutor.MetaAudioMaxRequestBytes)
	body, err := handlers.ReadRequestBody(c)
	if err != nil {
		h.WriteErrorResponse(c, &handlers.ErrorMessage{StatusCode: handlers.RequestBodyErrorStatus(err), Error: err})
		return
	}
	model, err := runtimeexecutor.MetaAudioRequestModel(body, c.GetHeader("Content-Type"))
	if err != nil {
		h.WriteErrorResponse(c, &handlers.ErrorMessage{StatusCode: http.StatusBadRequest, Error: err})
		return
	}
	accept := strings.TrimSpace(c.GetHeader("Accept"))
	switch accept {
	case "", "*/*", "application/json":
		accept = "application/json"
	case "text/plain", "text/event-stream":
	default:
		h.WriteErrorResponse(
			c, &handlers.ErrorMessage{
				StatusCode: http.StatusNotAcceptable,
				Error:      fmt.Errorf("request Accept must be application/json, text/plain, or text/event-stream"),
			},
		)
		return
	}
	ctx, cancel := h.GetContextWithCancel(h, c, context.Background())
	ctx, deferredUsage := withDeferredImageUsage(ctx)
	var finalErr error
	defer func() {
		deferredUsage.Complete(ctx, finalErr)
		cancel(finalErr)
	}()
	request := handlers.ProtocolExecutionRequest{
		EntryProtocol: "meta-audio", Model: model, Body: body, Headers: c.Request.Header.Clone(),
		Query: c.Request.URL.Query(), Path: "/v1/asr/transcribe", ForcedProvider: "meta",
		Stream: accept == "text/event-stream",
	}
	request.Headers.Set("Accept", accept)
	if !request.Stream {
		response, errMsg := h.ExecuteProtocolWithAuthManager(ctx, request)
		if errMsg != nil {
			finalErr = errMsg.Error
			h.WriteErrorResponse(c, sanitizeOpenAIUpstreamError(errMsg))
			return
		}
		handlers.WriteUpstreamHeaders(c.Writer.Header(), response.Headers)
		c.Header("Content-Type", accept)
		_, finalErr = c.Writer.Write(response.Body)
		return
	}
	chunks, headers, errs := h.ExecuteProtocolStreamChunksWithAuthManager(ctx, request)
	setStreamHeaders := func() {
		if !c.Writer.Written() {
			handlers.SetSSEHeaders(c)
			handlers.WriteUpstreamHeaders(c.Writer.Header(), headers)
		}
	}
	h.ForwardStreamChunks(
		c, c.Writer, func(err error) { finalErr = err }, chunks, errs, handlers.StreamChunkForwardOptions{
			KeepAliveInterval: new(time.Duration),
			RequireTerminal:   true,
			WriteChunk: func(payload []byte) error {
				setStreamHeaders()
				return handlers.WriteStreamBytes(c.Writer, payload)
			},
			WriteTerminalError: func(errMsg *handlers.ErrorMessage) error {
				if !c.Writer.Written() {
					return h.WriteErrorResponseWithError(c, sanitizeOpenAIUpstreamError(errMsg))
				}
				return writeResponsesStreamError(
					c, &handlers.ErrorMessage{StatusCode: errMsg.StatusCode, Error: errMsg.Error},
				)
			},
			WriteDone: func() error {
				setStreamHeaders()
				return nil
			},
		},
	)
}
