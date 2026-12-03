// Package gemini provides HTTP handlers for constant.Gemini CLI API functionality.
// This package implements handlers that process CLI-specific requests for constant.Gemini API operations,
// including content generation and streaming content generation endpoints.
// The handlers restrict access to localhost only and manage communication with the backend service.
//
//goland:noinspection GrazieInspection
package gemini

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/access"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/constant"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/logging"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/api/handlers"
	coreexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	"github.com/gin-gonic/gin"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
)

// CLIAPIHandler contains the handlers for constant.Gemini CLI API endpoints.
// It holds a pool of clients to interact with the backend service.
type CLIAPIHandler struct {
	*handlers.BaseAPIHandler
}

// NewCLIAPIHandler creates a new constant.Gemini CLI API handlers instance.
// It takes an BaseAPIHandler instance as input and returns a CLIAPIHandler.
func NewCLIAPIHandler(apiHandlers *handlers.BaseAPIHandler) *CLIAPIHandler {
	return &CLIAPIHandler{
		BaseAPIHandler: apiHandlers,
	}
}

// HandlerType returns the type of this handler.
func (h *CLIAPIHandler) HandlerType() string {
	return constant.GeminiCLI
}

// Models returns a list of models supported by this handler.
func (h *CLIAPIHandler) Models() []map[string]any {
	return make([]map[string]any, 0)
}

func isGeminiCLILocalRequest(req *http.Request) bool {
	if req == nil {
		return false
	}
	client, resolved := access.ClientAddressFromContext(req.Context())
	if !resolved {
		client = access.ResolveClientAddress(req, nil)
	}
	if !client.DirectLoopback {
		return false
	}

	host := req.Host
	if parsedHost, _, errSplitHost := net.SplitHostPort(host); errSplitHost == nil {
		host = parsedHost
	}
	if host == "localhost" {
		return true
	}
	hostIP := net.ParseIP(host)
	return hostIP != nil && hostIP.IsLoopback()
}

// CLIHandler handles CLI-specific requests for constant.Gemini API operations.
// It restricts access to localhost only and routes requests to appropriate internal handlers.
func (h *CLIAPIHandler) CLIHandler(c *gin.Context) {
	if h == nil || h.BaseAPIHandler == nil {
		c.JSON(
			http.StatusForbidden, handlers.ErrorResponse{
				Error: handlers.ErrorDetail{
					Message: "Gemini CLI endpoint is disabled",
					Type:    "forbidden",
				},
			},
		)
		return
	}
	cfg := h.BaseAPIHandler.ConfigSnapshot()
	if cfg == nil || !cfg.EnableGeminiCLIEndpoint {
		c.JSON(
			http.StatusForbidden, handlers.ErrorResponse{
				Error: handlers.ErrorDetail{
					Message: "Gemini CLI endpoint is disabled",
					Type:    "forbidden",
				},
			},
		)
		return
	}

	if !isGeminiCLILocalRequest(c.Request) {
		c.JSON(
			http.StatusForbidden, handlers.ErrorResponse{
				Error: handlers.ErrorDetail{
					Message: "CLI reply only allow local access",
					Type:    "forbidden",
				},
			},
		)
		return
	}

	rawJSON, err := handlers.ReadRequestBody(c)
	if err != nil {
		h.WriteErrorResponse(c, &handlers.ErrorMessage{StatusCode: handlers.RequestBodyErrorStatus(err), Error: err})
		return
	}
	requestRawURI := c.Request.URL.Path

	if requestRawURI == "/v1internal:generateContent" {
		h.handleInternalGenerateContent(c, rawJSON)
	} else if requestRawURI == "/v1internal:streamGenerateContent" {
		h.handleInternalStreamGenerateContent(c, rawJSON)
	} else {
		reqBody := bytes.NewBuffer(rawJSON)
		req, err := http.NewRequestWithContext(
			c.Request.Context(), http.MethodPost,
			fmt.Sprintf("https://cloudcode-pa.googleapis.com%s", c.Request.URL.RequestURI()), reqBody,
		)
		if err != nil {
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
		maps.Copy(req.Header, c.Request.Header)

		httpClient := util.SetProxy(cfg, &http.Client{})

		resp, err := httpClient.Do(req)
		if err != nil {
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

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			defer func() {
				if err = resp.Body.Close(); err != nil {
					log.Printf("warn: failed to close response body: %v", err)
				}
			}()
			bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 50<<20))

			c.JSON(
				http.StatusBadRequest, handlers.ErrorResponse{
					Error: handlers.ErrorDetail{
						Message: string(bodyBytes),
						Type:    "invalid_request_error",
					},
				},
			)
			return
		}

		defer func() {
			_ = resp.Body.Close()
		}()

		output, err := io.ReadAll(io.LimitReader(resp.Body, 50<<20))
		if err != nil {
			if c.Request.Context().Err() == nil {
				log.WithError(err).Warn("failed to read Gemini CLI upstream response")
				h.WriteErrorResponse(
					c, &handlers.ErrorMessage{
						StatusCode: http.StatusBadGateway,
						Error:      fmt.Errorf("failed to read Gemini CLI upstream response"),
					},
				)
			}
			return
		}
		for key, value := range resp.Header {
			c.Header(key, value[0])
		}
		if h.BaseAPIHandler != nil && cfg.RequestLog {
			c.Set("API_RESPONSE_TIMESTAMP", time.Now())
			if timelineValue, ok := c.Get(logging.RequestTimelineGinKey); ok {
				if timeline, okTimeline := timelineValue.(*logging.RequestTimeline); okTimeline && timeline != nil {
					timeline.AddOnce("upstream.response.done", "")
				}
			}
			buffer := logging.NewBoundedLogBuffer()
			buffer.Append(output)
			c.Set("API_RESPONSE", buffer)
		}
		_, _ = c.Writer.Write(output)
	}
}

// handleInternalStreamGenerateContent handles streaming content generation requests.
// It sets up a server-sent event stream and forwards the request to the backend client.
// The function continuously proxies response chunks from the backend to the client.
func (h *CLIAPIHandler) handleInternalStreamGenerateContent(c *gin.Context, rawJSON []byte) {
	alt := h.GetAlt(c)

	if alt == "" {
		handlers.SetSSEHeaders(c)
	}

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

	modelResult := gjson.GetBytes(rawJSON, "model")
	modelName := modelResult.String()

	cliCtx, cliCancel := h.GetContextWithCancel(h, c, context.Background())
	dataChan, upstreamHeaders, errChan := h.ExecuteStreamChunksWithAuthManager(
		cliCtx, h.HandlerType(), modelName, rawJSON, "",
	)
	handlers.WriteUpstreamHeaders(c.Writer.Header(), upstreamHeaders)
	h.forwardCLIStream(c, flusher, "", func(err error) { cliCancel(err) }, dataChan, errChan)
}

// handleInternalGenerateContent handles non-streaming content generation requests.
// It sends a request to the backend client and proxies the entire response back to the client at once.
func (h *CLIAPIHandler) handleInternalGenerateContent(c *gin.Context, rawJSON []byte) {
	c.Header("Content-Type", "application/json")
	modelResult := gjson.GetBytes(rawJSON, "model")
	modelName := modelResult.String()

	cliCtx, cliCancel := h.GetContextWithCancel(h, c, context.Background())
	resp, upstreamHeaders, errMsg := h.ExecuteWithAuthManager(cliCtx, h.HandlerType(), modelName, rawJSON, "")
	if errMsg != nil {
		h.WriteErrorResponse(c, errMsg)
		cliCancel(errMsg.Error)
		return
	}
	handlers.WriteUpstreamHeaders(c.Writer.Header(), upstreamHeaders)
	_, _ = c.Writer.Write(resp)
	cliCancel()
}

func (h *CLIAPIHandler) forwardCLIStream(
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
				if bytes.Equal(chunk, []byte("data: [DONE]")) || bytes.Equal(chunk, []byte("[DONE]")) {
					return nil
				}

				if !bytes.HasPrefix(chunk, []byte("data:")) {
					return handlers.WriteStreamBytes(c.Writer, []byte("data: "), chunk, []byte("\n\n"))
				}
				return handlers.WriteStreamBytes(c.Writer, chunk, []byte("\n\n"))
			}
			return handlers.WriteStreamBytes(c.Writer, chunk)
		},
		initial...,
	)
}
