// Package clienterror classifies upstream failures caused by the client request.
package clienterror

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/tidwall/gjson"
)

var requestFaultCodes = map[string]struct{}{
	"context_length_exceeded":     {},
	"message_too_big":             {},
	"string_above_max_length":     {},
	"invalid_prompt":              {},
	"invalid_value":               {},
	"unsupported_value":           {},
	"invalid_request_error":       {},
	"previous_response_not_found": {},
}

var requestFaultTypes = map[string]struct{}{
	"invalid_request":       {},
	"invalid_request_error": {},
	"bad_request_error":     {},
	"invalid_prompt":        {},
}

// StatusClientClosedRequest 是客户端在代理完成前中止请求时使用的 nginx 风格状态码。
const StatusClientClosedRequest = 499

// HTTPStatusFromError 从错误中提取 HTTP 状态，未知时返回 0。
func HTTPStatusFromError(err error) int {
	if err == nil {
		return 0
	}
	type statusCoder interface {
		StatusCode() int
	}
	var statusErr statusCoder
	if errors.As(err, &statusErr) && statusErr != nil {
		if status := statusErr.StatusCode(); status > 0 {
			return status
		}
	}
	var limitErr *http.MaxBytesError
	if errors.As(err, &limitErr) && limitErr != nil {
		return http.StatusRequestEntityTooLarge
	}
	if errors.Is(err, context.Canceled) {
		return StatusClientClosedRequest
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return http.StatusGatewayTimeout
	}
	return 0
}

// HTTPStatusFromErrorOr 在错误没有已知状态时返回 fallback。
func HTTPStatusFromErrorOr(err error, fallback int) int {
	if status := HTTPStatusFromError(err); status > 0 {
		return status
	}
	return fallback
}

// ResponseBodyFromError 提取明确标记为直接返回的正文，空正文仍返回 true
func ResponseBodyFromError(err error) ([]byte, bool) {
	var response interface {
		DirectResponse() bool
		ResponseBody() []byte
	}
	if !errors.As(err, &response) || !response.DirectResponse() {
		return nil, false
	}
	return response.ResponseBody(), true
}

// IsRequestFault reports whether an upstream failure is caused by the request
// and therefore must not rotate or penalize credentials.
func IsRequestFault(status int, err error) bool {
	if status <= 0 {
		status = HTTPStatusFromError(err)
	}
	body := structuredErrorBody(err)
	if hasContentPolicyCode(body) {
		return true
	}
	// Generic payment and rate-limit errors retain their credential scope.
	if status == http.StatusPaymentRequired || status == http.StatusTooManyRequests {
		return false
	}
	if status == http.StatusUnauthorized && hasAuthenticationErrorBody(body) {
		return false
	}
	if IsClaudeThreadNotFound(status, err) || IsUnauthorizedClient(status, err, "") {
		return true
	}
	// Model-not-found describes the selected credential's model capability.
	if hasModelNotFoundErrorBody(err, body) {
		return false
	}
	if hasRequestFaultBody(body) || err != nil && IsItemNotPersisted(err.Error()) {
		return true
	}
	switch status {
	case http.StatusBadRequest,
		http.StatusMethodNotAllowed,
		http.StatusConflict,
		http.StatusRequestEntityTooLarge,
		http.StatusUnprocessableEntity:
		return true
	default:
		return false
	}
}

// IsUnauthorizedClient distinguishes a rejected client or prompt from exhausted account quota.
func IsUnauthorizedClient(status int, err error, text string) bool {
	if status <= 0 {
		status = HTTPStatusFromError(err)
	}
	if status != http.StatusForbidden {
		return false
	}
	var response interface{ ResponseBody() []byte }
	if errors.As(err, &response) {
		if body := response.ResponseBody(); len(body) > 0 {
			return unauthorizedClientText(string(body))
		}
	}
	for ; err != nil; err = errors.Unwrap(err) {
		if unauthorizedClientText(err.Error()) {
			return true
		}
	}
	return unauthorizedClientText(text)
}

func unauthorizedClientText(text string) bool {
	text = strings.TrimSpace(text)
	if rest, ok := strings.CutPrefix(text, "responses stream terminated after "); ok {
		if _, reason, found := strings.Cut(rest, ": "); found {
			text = strings.TrimSpace(reason)
		}
	}
	if strings.EqualFold(text, "error code: 1010") {
		return true
	}
	const refusal = "your request was blocked by our content policy."
	if payload := parseErrorObject(text); payload.Exists() {
		detail := payload.Get("error")
		if !detail.Exists() && payload.Get("type").Str == "response.failed" {
			detail = payload.Get("response.error")
		}
		return errorField(detail, "code") == "permission_denied" &&
			strings.HasPrefix(errorField(detail, "message"), refusal)
	}
	return strings.HasPrefix(strings.ToLower(text), "devin upstream error (permission_denied): "+refusal)
}

// IsItemNotPersisted reports an upstream item reference that cannot be resolved with store=false.
func IsItemNotPersisted(message string) bool {
	lower := strings.ToLower(message)
	return strings.Contains(lower, "item with id") &&
		strings.Contains(lower, "not found") &&
		strings.Contains(lower, "items are not persisted when `store` is set to false")
}

// IsClaudeThreadNotFound reports a stale Claude previous_message_id rather than a credential failure.
func IsClaudeThreadNotFound(status int, err error) bool {
	if status != http.StatusNotFound || err == nil {
		return false
	}
	body := strings.TrimSpace(err.Error())
	var response interface{ ResponseBody() []byte }
	if errors.As(err, &response) && response != nil && len(response.ResponseBody()) > 0 {
		body = strings.TrimSpace(string(response.ResponseBody()))
	}
	if body == "" {
		return false
	}
	if json.Valid([]byte(body)) {
		return strings.EqualFold(strings.TrimSpace(gjson.Get(body, "error.type").String()), "not_found_error") &&
			strings.Contains(strings.ToLower(gjson.Get(body, "error.message").String()), "thread state") &&
			strings.Contains(strings.ToLower(gjson.Get(body, "error.message").String()), "previous_message_id")
	}
	lower := strings.ToLower(body)
	return strings.Contains(lower, "thread state") && strings.Contains(lower, "previous_message_id")
}

// IsContentPolicyError reports a recognized policy code in an upstream error.
// Text from messages, completions, or diagnostics is not a policy signal.
func IsContentPolicyError(err error) bool {
	return hasContentPolicyCode(structuredErrorBody(err))
}

// IsDevinRequestPermissionDenied distinguishes a refused request from a Devin
// account permission error. Call it with the original HTTP error or Connect trailer body.
func IsDevinRequestPermissionDenied(status int, body []byte) bool {
	if status != http.StatusForbidden {
		return false
	}
	payload := parseErrorObject(string(body))
	if errorField(payload, "error.code") != "permission_denied" {
		return false
	}
	message := errorField(payload, "error.message")
	return strings.HasPrefix(message, "unable to process request due to an mcp configuration issue.") ||
		strings.HasPrefix(message, "your request was blocked by our content policy.")
}

// IsAnthropicCreditBalanceTooLow reports a depleted API credit balance in an
// Anthropic HTTP error response. Other 400 responses remain request errors.
func IsAnthropicCreditBalanceTooLow(status int, body []byte) bool {
	if status != http.StatusBadRequest {
		return false
	}
	payload := parseErrorObject(string(body))
	return errorField(payload, "error.type") == "invalid_request_error" &&
		strings.HasPrefix(
			errorField(payload, "error.message"), "your credit balance is too low to access the anthropic api.",
		)
}

var errorCodePaths = [...]string{"error.code", "code", "response.error.code", "body.error.code"}
var errorTypePaths = [...]string{"error.type", "type", "response.error.type", "body.error.type"}

func structuredErrorBody(err error) gjson.Result {
	var response interface{ ResponseBody() []byte }
	if errors.As(err, &response) && response != nil {
		if body := response.ResponseBody(); len(body) > 0 {
			return parseErrorObject(string(body))
		}
	}
	for ; err != nil; err = errors.Unwrap(err) {
		if body := parseErrorObject(err.Error()); body.Exists() {
			return body
		}
	}
	return gjson.Result{}
}

func parseErrorObject(raw string) gjson.Result {
	body := strings.TrimSpace(raw)
	if strings.HasPrefix(body, "{") && gjson.Valid(body) {
		return gjson.Parse(body)
	}
	return gjson.Result{}
}

func errorField(body gjson.Result, path string) string {
	value := body.Get(path)
	if value.Type == gjson.String {
		return strings.ToLower(strings.TrimSpace(value.Str))
	}
	return ""
}

func hasContentPolicyCode(body gjson.Result) bool {
	kind := errorField(body, "type")
	if kind == "message" || kind == "message_delta" ||
		(strings.HasPrefix(kind, "response.") && kind != "response.failed" && kind != "response.error") {
		return false
	}
	for _, path := range errorCodePaths {
		switch errorField(body, path) {
		case "cyber_policy", "cyber_policy_violation", "bio_policy", "misalignment_policy_violation",
			"content_policy_violation", "image_content_policy_violation":
			return true
		}
	}
	return false
}

func hasModelNotFoundErrorBody(err error, body gjson.Result) bool {
	if !body.Exists() && err != nil {
		if code, _, found := strings.Cut(strings.ToLower(strings.TrimSpace(err.Error())), ":"); found &&
			(code == "model_not_found" || code == "model_not_found_error") {
			return true
		}
	}
	for _, path := range errorCodePaths {
		if code := errorField(body, path); code == "model_not_found" || code == "model_not_found_error" {
			return true
		}
	}
	return false
}

func hasAuthenticationErrorBody(body gjson.Result) bool {
	for _, path := range errorTypePaths {
		if errorField(body, path) == "authentication_error" {
			return true
		}
	}
	return false
}

func hasRequestFaultBody(body gjson.Result) bool {
	for _, path := range errorCodePaths {
		if _, ok := requestFaultCodes[errorField(body, path)]; ok {
			return true
		}
	}
	for _, path := range errorTypePaths {
		if _, ok := requestFaultTypes[errorField(body, path)]; ok {
			return true
		}
	}
	return false
}
