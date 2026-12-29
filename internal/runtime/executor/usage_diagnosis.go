package executor

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor/helps"
	translatorcommon "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/common"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/usage"
	"github.com/tidwall/gjson"
)

// The HTTP request log and the WebSocket timeline may both describe one handshake.
func (r *usageReporter) beginTransport(rawURL string) {
	endpoint := util.SanitizeUpstreamURL(rawURL)
	transport := "http"
	if strings.HasPrefix(endpoint, "wss:") || strings.HasPrefix(endpoint, "ws:") {
		transport = "websocket"
	}
	if !r.attempt.StartedAt.IsZero() {
		if transport == "websocket" && r.attempt.UpstreamURL == endpoint && r.attempt.HeadersMs == nil &&
			r.attempt.Category == "" {
			return
		}
		r.previous.AppendAttempt(r.attemptSnapshot())
	}
	r.attempt = usage.RequestAttempt{Transport: transport, StartedAt: time.Now(), UpstreamURL: endpoint}
}

func (r *usageReporter) observeResponseStatus(status int, headers http.Header, transport string) {
	if r == nil {
		return
	}
	now := time.Now()
	r.modelMu.Lock()
	defer r.modelMu.Unlock()
	if r.attempt.StartedAt.IsZero() {
		r.attempt.StartedAt = r.requestedAt
	}
	if r.attempt.HeadersMs == nil && !r.attempt.StartedAt.IsZero() {
		r.attempt.HeadersMs = new(max(0, now.Sub(r.attempt.StartedAt).Milliseconds()))
	}
	r.attempt.Transport = transport
	if status >= 100 && status <= 599 {
		r.attempt.StatusCode = status
	}
	if status >= 400 && status <= 599 {
		r.attempt.Category = usage.FailureCategory(nil, status)
		r.attempt.Stage = "response"
		r.attempt.Outcome = "failed"
		r.attempt.SetRetryAfter(cliproxyauth.ResponseRetryAfter(headers, now), now)
	}
}

func (r *usageReporter) observeTransportError(err error, stage string) {
	if r == nil || err == nil {
		return
	}
	r.modelMu.Lock()
	defer r.modelMu.Unlock()
	a := &r.attempt
	a.Outcome = "failed"
	a.Category = usage.FailureCategory(err, a.StatusCode)
	switch {
	case a.StatusCode >= 400:
		a.Stage = "response"
	case stage == "read":
		a.Stage = "stream"
		if a.Category == "unknown" {
			a.Category = "read_error"
		}
	case stage == "dial" || stage == "send" || a.HeadersMs == nil && a.FirstOutputMs == nil &&
		a.Transport == "http":
		a.Stage = "connect"
		if a.Category == "unknown" || a.Category == "missing_terminal" || a.Category == "read_error" {
			a.Category = "connection"
		}
	case r.stream && a.StatusCode < 400:
		a.Stage = "stream"
	default:
		a.Stage = "response"
	}
}

func (r *usageReporter) attemptSnapshot() usage.RequestAttempt {
	a := r.attempt
	a.Provider = r.provider
	a.Model = r.upstreamModel
	if a.Model == "" {
		a.Model = r.model
	}
	a.ResponseURL, a.ResponseURLSource = r.responseURL, r.responseURLSource
	if a.Transport == "websocket" {
		// A WebSocket message has no HTTP method, even if the request log also uses an HTTP template.
		a.Method = ""
	}
	if a.StartedAt.IsZero() {
		a.StartedAt = r.requestedAt
	}
	if !a.StartedAt.IsZero() {
		a.DurationMs = new(max(0, time.Since(a.StartedAt).Milliseconds()))
	}
	return a
}

func (r *usageReporter) recordTransportRetry(ctx context.Context) {
	r.modelMu.RLock()
	attempt := r.attemptSnapshot()
	r.modelMu.RUnlock()
	usage.RequestTrackerFromContext(ctx).AddAttempt(attempt)
}

func (r *usageReporter) requestDiagnosis(record *usage.Record) *usage.RequestDiagnosis {
	d := r.previous
	a := r.attemptSnapshot()
	if record.Failed {
		a.Outcome = "failed"
		failure := record.Fail
		if a.StatusCode == 0 && failure.StatusCode >= 400 && failure.StatusCode <= 599 &&
			failure.Category != "canceled" && failure.Category != "timeout" &&
			failure.Category != "missing_terminal" && failure.Category != "read_error" {
			a.StatusCode = failure.StatusCode
		}
		if a.Category == "" || a.Category == "unknown" ||
			failure.Category == "missing_terminal" && a.Stage != "connect" ||
			failure.Category == "canceled" || failure.Category == "timeout" {
			a.Category = failure.Category
		}
		if a.Category == "" {
			a.Category = usage.FailureCategory(nil, a.StatusCode)
		}
		if a.Stage == "" {
			switch {
			case a.Transport == "":
				a.Stage = "prepare"
			case a.HeadersMs == nil && a.FirstOutputMs == nil && a.Transport == "http":
				a.Stage = "connect"
			case record.Stream:
				a.Stage = "stream"
			default:
				a.Stage = "response"
			}
		}
		if a.Category == "missing_terminal" && a.Stage == "response" && !record.Stream {
			a.Category = "read_error"
		}
		if a.RetryAfterMs == nil {
			a.SetRetryAfter(failure.RetryAfter, time.Now())
		}
		d.FailureSummary = a.FailureSummary
	} else {
		a.Outcome = "completed"
		if a.Transport == "http" || a.Transport == "websocket_relay" {
			d.StatusCode = a.StatusCode
		}
	}
	d.AppendAttempt(a)
	return &d
}

// Terminal markers, role frames and transport errors are not model output.
func (r *usageReporter) observeOutput(root gjson.Result) {
	a := &r.attempt
	if a.FirstOutputMs == nil && hasModelOutput(root) {
		if a.StartedAt.IsZero() {
			a.StartedAt = r.requestedAt
		}
		if !a.StartedAt.IsZero() {
			a.FirstOutputMs = new(max(0, time.Since(a.StartedAt).Milliseconds()))
		}
	}
	if r.stream && a.FirstOutputMs != nil && a.GenerationMs == nil &&
		(r.billingComplete || root.Get("event_type").Str == "interaction.completed") {
		a.GenerationMs = new(max(0, time.Since(a.StartedAt).Milliseconds()-*a.FirstOutputMs))
	}
}

func hasModelOutput(root gjson.Result) bool {
	kind := root.Get("type").String()
	switch root.Get("event_type").Str {
	case "error", "interaction.failed", "response.failed", "interaction.cancelled", "interaction.canceled":
		return false
	}
	if kind == "error" || kind == "response.failed" || kind == "interaction.failed" ||
		root.Get("error").Type != gjson.Null || root.Get("response.error").Type != gjson.Null ||
		root.Get("interaction.error").Type != gjson.Null || root.Get("interaction.status").Str == "failed" ||
		root.Get("status").String() == "failed" || root.Get("response.status").String() == "failed" {
		return false
	}
	if kind != "response.completed" && kind != "response.done" && kind != "response.incomplete" &&
		isResponsesTokenEvent(root) {
		return true
	}
	for _, path := range []string{"response.output", "output"} {
		if slices.ContainsFunc(root.Get(path).Array(), helps.ResponsesOutputItemHasToken) {
			return true
		}
	}
	for _, choice := range root.Get("choices").Array() {
		if choice.Get("text").Str != "" {
			return true
		}
		for _, node := range []gjson.Result{choice.Get("delta"), choice.Get("message")} {
			for _, part := range node.Get("content").Array() {
				if part.Get("text").Str != "" || part.Get("refusal").Str != "" {
					return true
				}
			}
			for _, key := range []string{"content", "reasoning_content", "reasoning", "refusal"} {
				if v := node.Get(key); v.Type == gjson.String && v.String() != "" {
					return true
				}
			}
			for _, tool := range node.Get("tool_calls").Array() {
				if tool.Get("function.arguments").String() != "" || tool.Get("function.name").String() != "" ||
					tool.Get("custom.input").String() != "" {
					return true
				}
			}
		}
	}
	switch root.Get("event_type").Str {
	case "step.start", "step.delta", "step.stop":
		return translatorcommon.InteractionsTokenEvent(root)
	}
	if kind == "content.delta" {
		return root.Get("delta.text").String() != "" || root.Get("delta.data").String() != ""
	}
	switch kind {
	case "message_delta", "message_stop":
		return false
	case "content_block_delta":
		return root.Get("delta.text").String() != "" || root.Get("delta.thinking").String() != "" ||
			root.Get("delta.partial_json").String() != ""
	}
	return isClaudeTokenEvent(root) || geminiOutputOrFinish(root, false)
}
