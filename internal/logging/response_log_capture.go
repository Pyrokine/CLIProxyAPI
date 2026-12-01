package logging

import (
	"bytes"
	"context"
	"fmt"
	"sync"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/interfaces"
)

const (
	maxDeferredResponseAttempts = 16
	maxDeferredResponseHeaders  = 16 << 10
	maxDeferredResponseBody     = 64 << 10
	maxDeferredResponseTotal    = 512 << 10
)

type responseLogCaptureKey struct{}
type responseLogAttemptKey struct{}

type responseLogAttempt struct {
	owner    *ResponseLogCapture
	index    int
	sequence int
}

type deferredHTTPResponse struct {
	index          int
	status         int
	headers        string
	body           []byte
	headersOmitted bool
	bodyOmitted    bool
}

// ResponseLogCapture holds evidence for one request without retaining a pooled Gin context.
type ResponseLogCapture struct {
	mu        sync.Mutex
	deferred  bool
	sealed    bool
	lastIndex int
	bytes     int
	unbound   responseLogAttempt
	snapshot  ResponseLogSnapshot
}

// ResponseLogSnapshot is the finalized evidence owned by the response writer.
type ResponseLogSnapshot struct {
	responses   []deferredHTTPResponse
	omitted     bool
	Diagnostics []*interfaces.ErrorMessage
}

// StartResponseLogCapture installs request-owned diagnostics and optional error-only upstream capture.
func StartResponseLogCapture(ctx context.Context, deferred bool) context.Context {
	return (&ResponseLogCapture{deferred: deferred}).WithContext(ctx)
}

func (c *ResponseLogCapture) WithContext(ctx context.Context) context.Context {
	if c == nil {
		return ctx
	}
	return context.WithValue(ctx, responseLogCaptureKey{}, c)
}

func ResponseLogCaptureFromContext(ctx context.Context) *ResponseLogCapture {
	if ctx == nil {
		return nil
	}
	capture, _ := ctx.Value(responseLogCaptureKey{}).(*ResponseLogCapture)
	return capture
}

// WithResponseLogAttempt keeps a canceled stream's late bytes in its original attempt.
func WithResponseLogAttempt(ctx context.Context) context.Context {
	if capture := ResponseLogCaptureFromContext(ctx); capture != nil && capture.deferred {
		return context.WithValue(ctx, responseLogAttemptKey{}, &responseLogAttempt{owner: capture})
	}
	return ctx
}

func (c *ResponseLogCapture) attempt(ctx context.Context) *responseLogAttempt {
	if slot, ok := ctx.Value(responseLogAttemptKey{}).(*responseLogAttempt); ok && slot.owner == c {
		return slot
	}
	return &c.unbound
}

func (c *ResponseLogCapture) BeginDeferredAttempt(ctx context.Context, requestIndex int) {
	if c == nil || !c.deferred {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.sealed {
		slot := c.attempt(ctx)
		slot.index, slot.sequence = requestIndex, 0
		c.lastIndex = max(requestIndex, c.lastIndex)
	}
}

func (c *ResponseLogCapture) RecordDeferredResponse(ctx context.Context, status int, headers string) {
	if c == nil || !c.deferred || status < 100 || status > 599 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sealed {
		return
	}
	slot := c.attempt(ctx)
	if slot.sequence != 0 {
		return
	}
	if len(c.snapshot.responses) == maxDeferredResponseAttempts {
		c.snapshot.omitted = true
		return
	}
	if slot.index == 0 {
		c.lastIndex++
		slot.index = c.lastIndex
	}
	response := deferredHTTPResponse{index: slot.index, status: status}
	if len(headers) > min(maxDeferredResponseHeaders, maxDeferredResponseTotal-c.bytes) {
		response.headersOmitted = true
	} else {
		response.headers = headers
		c.bytes += len(headers)
	}
	c.snapshot.responses = append(c.snapshot.responses, response)
	slot.sequence = len(c.snapshot.responses)
}

func (c *ResponseLogCapture) AppendDeferredResponse(ctx context.Context, chunk []byte) {
	if c == nil || !c.deferred || len(chunk) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sealed {
		return
	}
	slot := c.attempt(ctx)
	if slot.sequence == 0 {
		return
	}
	response := &c.snapshot.responses[slot.sequence-1]
	if response.bodyOmitted {
		return
	}
	separator := ""
	if len(response.body) > 0 {
		separator = "\n\n"
	}
	added := len(chunk) + len(separator)
	if added > min(maxDeferredResponseBody-len(response.body), maxDeferredResponseTotal-c.bytes) {
		c.bytes -= len(response.body)
		response.body = nil
		response.bodyOmitted = true
		return
	}
	response.body = append(response.body, separator...)
	response.body = append(response.body, chunk...)
	c.bytes += added
}

func (c *ResponseLogCapture) RecordDiagnostic(err error) {
	if c == nil {
		return
	}
	diagnostic := NewResponseDiagnostic(err)
	if diagnostic == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.sealed && len(c.snapshot.Diagnostics) <= maxResponseLogErrors {
		c.snapshot.Diagnostics = append(c.snapshot.Diagnostics, diagnostic)
	}
}

func (c *ResponseLogCapture) HasDiagnostics() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.snapshot.Diagnostics) != 0
}

// Seal transfers the evidence and prevents late writers from retaining another request's data.
func (c *ResponseLogCapture) Seal() ResponseLogSnapshot {
	if c == nil {
		return ResponseLogSnapshot{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sealed = true
	snapshot := c.snapshot
	c.snapshot = ResponseLogSnapshot{}
	return snapshot
}

func (s ResponseLogSnapshot) HasDeferredResponses() bool {
	return len(s.responses) != 0
}

func (s ResponseLogSnapshot) DeferredResponses() []byte {
	var out bytes.Buffer
	for _, response := range s.responses {
		out.WriteString(fmt.Sprintf("=== API RESPONSE %d ===\nStatus: %d\nHeaders:\n", response.index, response.status))
		if response.headersOmitted {
			out.WriteString("[response headers omitted: exceeds capture limit]\n")
		} else {
			out.WriteString(response.headers)
		}
		out.WriteString("\nBody:\n")
		switch {
		case response.bodyOmitted:
			out.WriteString("[upstream response body omitted: exceeds capture limit]")
		case len(response.body) != 0:
			out.Write(response.body)
		default:
			out.WriteString("<empty>")
		}
		out.WriteString("\n\n")
	}
	if s.omitted {
		out.WriteString("[additional upstream responses omitted]\n")
	}
	return out.Bytes()
}
