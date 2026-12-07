package wsrelay

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	"github.com/google/uuid"
)

const maxNonStreamResponseBodyBytes = 64 << 20 // 64 MiB

// HTTPRequest represents a proxied HTTP request delivered to WebSocket clients.
type HTTPRequest struct {
	Method  string
	URL     string
	Headers http.Header
	Body    []byte
}

// HTTPResponse captures the response relayed back from WebSocket clients.
//
//goland:noinspection GoUnnecessarilyExportedIdentifiers
type HTTPResponse struct {
	// FinalURL is supplied by the bridge from the HTTP response URL, never the request URL.
	FinalURL string
	Status   int
	Headers  http.Header
	Body     []byte
	// StreamBody retains chunks received before a separate terminal response body.
	StreamBody []byte
}

// StreamEvent represents a streaming response event from clients.
type StreamEvent struct {
	// FinalURL is supplied by the bridge from the HTTP response URL, never the request URL.
	FinalURL string
	Type     string
	Payload  []byte
	Status   int
	Headers  http.Header
	Err      error
}

// NonStream executes a non-streaming HTTP request using the WebSocket provider.
func (m *Manager) NonStream(ctx context.Context, provider string, req *HTTPRequest) (*HTTPResponse, error) {
	if req == nil {
		return nil, fmt.Errorf("wsrelay: request is nil")
	}
	msg := message{ID: uuid.NewString(), Type: messageTypeHTTPReq, Payload: encodeRequest(req)}
	pending, err := m.send(ctx, provider, msg)
	if err != nil {
		return nil, err
	}
	var (
		streamMode bool
		streamResp *HTTPResponse
		streamBody bytes.Buffer
	)
	partial := func() *HTTPResponse {
		if streamBody.Len() == 0 {
			return nil
		}
		streamResp.Body = streamBody.Bytes()
		return streamResp
	}
	for {
		msg, errReceive := pending.receive()
		if errReceive != nil {
			if errors.Is(errReceive, errClosed) {
				errReceive = fmt.Errorf("wsrelay: connection closed during response: %w", errReceive)
			}
			return partial(), errReceive
		}
		switch msg.Type {
		case MessageTypeHTTPResp:
			resp := decodeResponse(msg.Payload)
			if len(resp.Body) > maxNonStreamResponseBodyBytes-streamBody.Len() {
				return partial(), nonStreamResponseTooLargeError()
			}
			if streamResp != nil && resp.FinalURL == "" {
				resp.FinalURL = streamResp.FinalURL
			}
			if streamBody.Len() > 0 {
				if len(resp.Body) == 0 {
					resp.Body = streamBody.Bytes()
				} else {
					resp.StreamBody = streamBody.Bytes()
				}
			}
			if err := ctx.Err(); err != nil {
				return resp, err
			}
			return resp, nil
		case MessageTypeError:
			return partial(), errors.Join(decodeError(msg.Payload), ctx.Err())
		case MessageTypeStreamStart, MessageTypeStreamChunk:
			if msg.Type == MessageTypeStreamStart {
				streamMode = true
				streamResp = decodeResponse(msg.Payload)
				if streamResp.Headers == nil {
					streamResp.Headers = make(http.Header)
				}
				streamBody.Reset()
				continue
			}
			if !streamMode {
				streamMode = true
				streamResp = &HTTPResponse{Status: http.StatusOK, Headers: make(http.Header)}
			}
			if errWrite := writeNonStreamChunk(&streamBody, decodeChunk(msg.Payload)); errWrite != nil {
				return partial(), errWrite
			}
		case MessageTypeStreamEnd:
			if !streamMode {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				return &HTTPResponse{Status: http.StatusOK, Headers: make(http.Header)}, nil
			}
			if streamResp == nil {
				streamResp = &HTTPResponse{Status: http.StatusOK, Headers: make(http.Header)}
			} else if streamResp.Headers == nil {
				streamResp.Headers = make(http.Header)
			}
			streamResp.Body = streamBody.Bytes()
			if err := ctx.Err(); err != nil {
				return partial(), err
			}
			return streamResp, nil
		default:
		}
	}
}

func writeNonStreamChunk(body *bytes.Buffer, chunk []byte) error {
	return writeChunkWithLimit(body, chunk, maxNonStreamResponseBodyBytes)
}

func writeChunkWithLimit(body *bytes.Buffer, chunk []byte, maxBytes int) error {
	if len(chunk) == 0 {
		return nil
	}
	if maxBytes < 0 || len(chunk) > maxBytes || body.Len() > maxBytes-len(chunk) {
		return nonStreamResponseTooLargeError()
	}
	_, _ = body.Write(chunk)
	return nil
}

func nonStreamResponseTooLargeError() error {
	return fmt.Errorf("wsrelay: non-stream response exceeds %d bytes", maxNonStreamResponseBodyBytes)
}

// Stream executes a streaming HTTP request and returns channel with stream events.
func (m *Manager) Stream(ctx context.Context, provider string, req *HTTPRequest) (<-chan StreamEvent, error) {
	if req == nil {
		return nil, fmt.Errorf("wsrelay: request is nil")
	}
	msg := message{ID: uuid.NewString(), Type: messageTypeHTTPReq, Payload: encodeRequest(req)}
	pending, err := m.send(ctx, provider, msg)
	if err != nil {
		return nil, err
	}
	return streamPendingEvents(ctx, pending), nil
}

func streamPendingEvents(ctx context.Context, pending *pendingRequest) <-chan StreamEvent {
	out := make(chan StreamEvent, 1)
	go func() {
		defer close(out)
		var response *HTTPResponse
		finishCanceled := func(current StreamEvent) {
			partial := StreamEvent{Type: MessageTypeError, Err: ctx.Err()}
			if response != nil {
				partial.Status, partial.Headers, partial.FinalURL = response.Status, response.Headers, response.FinalURL
			}
			var body bytes.Buffer
			observe := func(event StreamEvent) {
				if event.Status > 0 {
					partial.Status, partial.Headers = event.Status, event.Headers
				}
				if event.FinalURL != "" {
					partial.FinalURL = event.FinalURL
				}
				if err := writeNonStreamChunk(&body, event.Payload); err != nil {
					partial.Err = errors.Join(partial.Err, err)
				}
				if event.Err != nil && !errors.Is(partial.Err, event.Err) {
					partial.Err = errors.Join(event.Err, partial.Err)
				}
			}
			select {
			case buffered := <-out:
				observe(buffered)
			default:
			}
			observe(current)
			for range pendingMessageBuffer {
				select {
				case msg := <-pending.ch:
					switch msg.Type {
					case MessageTypeStreamStart:
						resp := decodeResponse(msg.Payload)
						observe(StreamEvent{Status: resp.Status, Headers: resp.Headers, FinalURL: resp.FinalURL})
					case MessageTypeStreamChunk:
						observe(StreamEvent{Payload: decodeChunk(msg.Payload)})
					}
				default:
				}
			}
			select {
			case msg := <-pending.terminal:
				if msg.Type == MessageTypeError {
					partial.Err = errors.Join(decodeError(msg.Payload), partial.Err)
				} else if msg.Type == MessageTypeHTTPResp {
					resp := decodeResponse(msg.Payload)
					observe(
						StreamEvent{
							Payload: resp.Body, Status: resp.Status, Headers: resp.Headers, FinalURL: resp.FinalURL,
						},
					)
				}
			default:
			}
			select {
			case err := <-pending.failed:
				partial.Err = errors.Join(err, partial.Err)
			default:
			}
			partial.Payload = body.Bytes()
			out <- partial
		}
		send := func(ev StreamEvent) bool {
			if ctx == nil {
				out <- ev
				return true
			}
			if ctx.Err() != nil {
				finishCanceled(ev)
				return false
			}
			select {
			case <-ctx.Done():
				finishCanceled(ev)
				return false
			case out <- ev:
				return true
			}
		}
		for {
			msg, errReceive := pending.receive()
			if errReceive != nil {
				streamErr := errReceive
				if errors.Is(errReceive, errClosed) {
					streamErr = fmt.Errorf("wsrelay: stream closed: %w", errReceive)
				}
				_ = send(StreamEvent{Type: MessageTypeError, Err: streamErr})
				return
			}
			switch msg.Type {
			case MessageTypeStreamStart:
				resp := decodeResponse(msg.Payload)
				response = resp
				if okSend := send(
					StreamEvent{
						Type: MessageTypeStreamStart, Status: resp.Status, Headers: resp.Headers,
						FinalURL: resp.FinalURL,
					},
				); !okSend {
					return
				}
			case MessageTypeStreamChunk:
				chunk := decodeChunk(msg.Payload)
				if okSend := send(StreamEvent{Type: MessageTypeStreamChunk, Payload: chunk}); !okSend {
					return
				}
			case MessageTypeStreamEnd:
				_ = send(StreamEvent{Type: MessageTypeStreamEnd})
				return
			case MessageTypeError:
				_ = send(StreamEvent{Type: MessageTypeError, Err: decodeError(msg.Payload)})
				return
			case MessageTypeHTTPResp:
				resp := decodeResponse(msg.Payload)
				_ = send(
					StreamEvent{
						Type: MessageTypeHTTPResp, Status: resp.Status, Headers: resp.Headers, Payload: resp.Body,
						FinalURL: resp.FinalURL,
					},
				)
				return
			default:
			}
		}
	}()
	return out
}

func encodeRequest(req *HTTPRequest) map[string]any {
	headers := make(map[string]any, len(req.Headers))
	for key, values := range req.Headers {
		copyValues := make([]string, len(values))
		copy(copyValues, values)
		headers[key] = copyValues
	}
	return map[string]any{
		"method":  req.Method,
		"url":     req.URL,
		"headers": headers,
		"body":    string(req.Body),
		"sent_at": time.Now().UTC().Format(time.RFC3339Nano),
	}
}

func decodeResponse(payload map[string]any) *HTTPResponse {
	if payload == nil {
		return &HTTPResponse{Status: http.StatusBadGateway, Headers: make(http.Header)}
	}
	resp := &HTTPResponse{Status: http.StatusOK, Headers: make(http.Header)}
	if endpoint, ok := payload["final_url"].(string); ok {
		resp.FinalURL = util.SanitizeUpstreamURL(endpoint)
	}
	if status, ok := payload["status"].(float64); ok {
		resp.Status = int(status)
	}
	if headers, ok := payload["headers"].(map[string]any); ok {
		for key, raw := range headers {
			switch v := raw.(type) {
			case []any:
				for _, item := range v {
					if str, ok := item.(string); ok {
						resp.Headers.Add(key, str)
					}
				}
			case []string:
				for _, str := range v {
					resp.Headers.Add(key, str)
				}
			case string:
				resp.Headers.Set(key, v)
			}
		}
	}
	if body, ok := payload["body"].(string); ok {
		resp.Body = []byte(body)
	}
	return resp
}

func decodeChunk(payload map[string]any) []byte {
	if payload == nil {
		return nil
	}
	if data, ok := payload["data"].(string); ok {
		return []byte(data)
	}
	return nil
}

func decodeError(payload map[string]any) error {
	if payload == nil {
		return errors.New("wsrelay: unknown error")
	}
	message, _ := payload["error"].(string)
	status := 0
	if v, ok := payload["status"].(float64); ok {
		status = int(v)
	}
	if message == "" {
		message = "wsrelay: upstream error"
	}
	return fmt.Errorf("%s (status=%d)", message, status)
}
