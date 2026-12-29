package executor

import (
	"bytes"
	"context"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/logging"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor/helps"
	translatorcommon "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/common"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	"github.com/gin-gonic/gin"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
)

const (
	apiAttemptsKey                      = "API_UPSTREAM_ATTEMPTS"
	apiRequestKey                       = "API_REQUEST"
	apiResponseKey                      = "API_RESPONSE"
	apiWebsocketTimelineKey             = "API_WEBSOCKET_TIMELINE"
	deferredAPIRequestBytesKey          = "DEFERRED_API_REQUEST_BYTES"
	apiRequestSourceFailedKey           = "API_REQUEST_SOURCE_FAILED"
	apiResponseSourceFailedKey          = "API_RESPONSE_SOURCE_FAILED"
	apiWebsocketTimelineSourceFailedKey = "API_WEBSOCKET_TIMELINE_SOURCE_FAILED"
	maxDeferredAPIRequestBodyBytes      = (8 << 20) - 1024
)

// upstreamRequestLog captures the outbound upstream request details for logging.
type upstreamRequestLog struct {
	URL       string
	Method    string
	Headers   http.Header
	Body      []byte
	Provider  string
	AuthID    string
	AuthLabel string
	AuthType  string
	AuthValue string
}

type upstreamAttempt struct {
	index                int
	responseSource       *logging.FileBodySource
	responseIntroWritten bool
	statusWritten        bool
	headersWritten       bool
	bodyStarted          bool
	bodyHasContent       bool
	errorWritten         bool
	trailingNewlines     int
}

// recordUpstreamRequest records an upstream API request with auth info extracted from the given auth.
// This is a convenience wrapper that combines auth info extraction with recordAPIRequest,
// eliminating the repeated auth variable extraction pattern across all executors.
func recordUpstreamRequest(
	ctx context.Context,
	cfg *config.Config,
	url string,
	headers http.Header,
	body []byte,
	provider string,
	auth *cliproxyauth.Auth,
) {
	RecordAPIRequest(ctx, cfg, url, http.MethodPost, headers, body, provider, auth)
}

// RecordAPIRequest stores outbound upstream request metadata in Gin context for request logging.
func RecordAPIRequest(
	ctx context.Context,
	cfg *config.Config,
	url string,
	method string,
	headers http.Header,
	body []byte,
	provider string,
	auth *cliproxyauth.Auth,
) {
	var authID, authLabel, authType, authValue string
	if auth != nil {
		authID = auth.ID
		authLabel = auth.Label
		authType, authValue = auth.AccountInfo()
	}
	recordAPIRequest(
		ctx, cfg, upstreamRequestLog{
			URL:       url,
			Method:    method,
			Headers:   headers,
			Body:      body,
			Provider:  provider,
			AuthID:    authID,
			AuthLabel: authLabel,
			AuthType:  authType,
			AuthValue: authValue,
		},
	)
}

// RecordAPIWebsocketRequest stores an outbound upstream WebSocket request in the API timeline.
func RecordAPIWebsocketRequest(
	ctx context.Context,
	cfg *config.Config,
	url string,
	method string,
	headers http.Header,
	body []byte,
	provider string,
	auth *cliproxyauth.Auth,
) {
	var authID, authLabel, authType, authValue string
	if auth != nil {
		authID = auth.ID
		authLabel = auth.Label
		authType, authValue = auth.AccountInfo()
	}
	recordAPIWebsocketRequest(
		ctx, cfg, upstreamRequestLog{
			URL:       url,
			Method:    method,
			Headers:   headers,
			Body:      body,
			Provider:  provider,
			AuthID:    authID,
			AuthLabel: authLabel,
			AuthType:  authType,
			AuthValue: authValue,
		},
	)
}

// RecordAPIWebsocketHandshake stores upstream WebSocket handshake metadata.
func RecordAPIWebsocketHandshake(
	ctx context.Context,
	cfg *config.Config,
	status int,
	headers http.Header,
	responses ...*http.Response,
) {
	recordAPIWebsocketHandshake(ctx, cfg, status, headers, responses...)
}

// AppendAPIWebsocketResponse 记录上游 WebSocket 响应正文
func AppendAPIWebsocketResponse(ctx context.Context, cfg *config.Config, payload []byte) {
	appendAPIWebsocketResponse(ctx, cfg, payload)
}

// RecordAPIWebsocketError stores an upstream WebSocket lifecycle error.
func RecordAPIWebsocketError(ctx context.Context, cfg *config.Config, stage string, err error) {
	recordAPIWebsocketError(ctx, cfg, stage, err)
}

// RecordAPIResponseMetadata captures upstream response status/header information for request logging.
func RecordAPIResponseMetadata(
	ctx context.Context,
	cfg *config.Config,
	status int,
	headers http.Header,
	responses ...*http.Response,
) {
	recordAPIResponseMetadata(ctx, cfg, status, headers, responses...)
}

// RecordAPIResponseError adds an upstream response error entry for request logging.
func RecordAPIResponseError(ctx context.Context, cfg *config.Config, err error, responses ...*http.Response) {
	recordAPIResponseError(ctx, cfg, err, responses...)
}

// AppendAPIResponseChunk appends an upstream response body chunk for request logging.
func AppendAPIResponseChunk(ctx context.Context, cfg *config.Config, chunk []byte) {
	appendAPIResponseChunk(ctx, cfg, chunk)
}

// recordAPIRequest stores the upstream request metadata in Gin context for request logging.
func requestLogCaptureEnabled(cfg *config.Config) bool {
	return cfg != nil && cfg.RequestLog && !cfg.CommercialMode
}

func recordAPIRequest(ctx context.Context, cfg *config.Config, info upstreamRequestLog) {
	usageReporterFromContext(ctx).observeUpstreamRequest(info)
	info.URL = util.SanitizeUpstreamURL(info.URL)
	if cfg == nil || cfg.CommercialMode {
		return
	}
	ginCtx := ginContextFrom(ctx)
	if ginCtx == nil {
		return
	}
	if !cfg.RequestLog {
		index := deferAPIRequest(ginCtx, info)
		logging.ResponseLogCaptureFromContext(ctx).BeginDeferredAttempt(ctx, index)
		return
	}

	attempts := getAttempts(ginCtx)
	index := len(attempts) + 1
	addRequestTimelineEvent(ginCtx, "upstream.request.start", upstreamRequestTimelineDetail(index, info))

	builder := newAPIRequestLogBuilder(index, info, time.Now())
	if len(info.Body) > 0 {
		builder.Write(info.Body)
	} else {
		builder.WriteString("<empty>")
	}
	builder.WriteString("\n\n")

	requestData := []byte(builder.String())
	if source, ok := apiRequestSource(ginCtx); ok &&
		!fileBodySourceFailed(ginCtx, apiRequestSourceFailedKey) {
		if errWrite := source.AppendBytes(requestData); errWrite == nil {
			requestData = nil
		} else {
			log.WithError(errWrite).Warn("failed to append api request log part")
			moveFileBodySourceToFallback(
				ginCtx,
				logging.APIRequestSourceContextKey,
				apiRequestSourceFailedKey,
				source,
				requestLogFallbackBuffer(ginCtx, apiRequestKey),
			)
		}
	}
	if len(requestData) > 0 {
		requestLogFallbackBuffer(ginCtx, apiRequestKey).Append(requestData)
	}

	attempt := &upstreamAttempt{
		index:          index,
		responseSource: apiResponseSourceOrNil(ginCtx),
	}
	attempts = append(attempts, attempt)
	ginCtx.Set(apiAttemptsKey, attempts)
}

func deferAPIRequest(ginCtx *gin.Context, info upstreamRequestLog) int {
	var requests []logging.DeferredAPIRequest
	if value, exists := ginCtx.Get(logging.DeferredAPIRequestContextKey); exists {
		requests, _ = value.([]logging.DeferredAPIRequest)
	}
	index := len(requests) + 1
	capturedInfo := info
	capturedInfo.Headers = info.Headers.Clone()
	capturedAt := time.Now()
	capturedBytes, _ := ginCtx.Get(deferredAPIRequestBytesKey)
	bytesUsed, _ := capturedBytes.(int)
	remaining := max(maxDeferredAPIRequestBodyBytes-bytesUsed, 0)
	captureLength := min(len(info.Body), remaining)
	capturedInfo.Body = bytes.Clone(info.Body[:captureLength])
	bodyEmpty := len(info.Body) == 0
	bodyTruncated := captureLength < len(info.Body)
	ginCtx.Set(deferredAPIRequestBytesKey, bytesUsed+captureLength)
	addRequestTimelineEvent(ginCtx, "upstream.request.start", upstreamRequestTimelineDetail(index, capturedInfo))
	requests = append(
		requests, func() []byte {
			builder := newAPIRequestLogBuilder(index, capturedInfo, capturedAt)
			if bodyEmpty {
				builder.WriteString("<empty>")
			} else {
				builder.Write(capturedInfo.Body)
				if bodyTruncated {
					builder.WriteString(
						fmt.Sprintf("\n[API REQUEST BODY TRUNCATED: captured first %d bytes]", captureLength),
					)
				}
			}
			builder.WriteString("\n\n")
			return []byte(builder.String())
		},
	)
	ginCtx.Set(logging.DeferredAPIRequestContextKey, requests)
	return index
}

func newAPIRequestLogBuilder(index int, info upstreamRequestLog, timestamp time.Time) *strings.Builder {
	builder := &strings.Builder{}
	builder.WriteString(fmt.Sprintf("=== API REQUEST %d ===\n", index))
	builder.WriteString(fmt.Sprintf("Timestamp: %s\n", timestamp.Format(time.RFC3339Nano)))
	if info.URL != "" {
		builder.WriteString(fmt.Sprintf("Upstream URL: %s\n", info.URL))
	} else {
		builder.WriteString("Upstream URL: <unknown>\n")
	}
	if info.Method != "" {
		builder.WriteString(fmt.Sprintf("HTTP Method: %s\n", info.Method))
	}
	if auth := formatAuthInfo(info); auth != "" {
		builder.WriteString(fmt.Sprintf("Auth: %s\n", auth))
	}
	builder.WriteString("\nHeaders:\n")
	writeHeaders(builder, info.Headers)
	builder.WriteString("\nBody:\n")
	return builder
}

// recordAPIResponseMetadata captures upstream response status/header information for the latest attempt.
func recordAPIResponseMetadata(
	ctx context.Context,
	cfg *config.Config,
	status int,
	headers http.Header,
	responses ...*http.Response,
) {
	usageReporterFromContext(ctx).observeResponseStatus(status, headers, "http")
	usageReporterFromContext(ctx).observeHTTPResponseURL(responses, "http_response_request_url")
	usageReporterFromContext(ctx).observeUpstreamHeaders(headers)
	logging.SetResponseHeaders(ctx, headers)
	cliproxyauth.RecordUpstreamResponseHeaders(ctx, headers)
	if !requestLogCaptureEnabled(cfg) {
		if capture := logging.ResponseLogCaptureFromContext(ctx); capture != nil && cfg != nil && !cfg.CommercialMode {
			var output strings.Builder
			writeHeaders(&output, headers)
			capture.RecordDeferredResponse(ctx, status, output.String())
		}
		return
	}
	ginCtx := ginContextFrom(ctx)
	if ginCtx == nil {
		return
	}
	_, attempt := ensureAttempt(ginCtx)
	ensureResponseIntro(ginCtx, attempt)
	addRequestTimelineEvent(
		ginCtx, "upstream.response.headers", fmt.Sprintf("attempt=%d status=%d", attempt.index, status),
	)

	if status > 0 && !attempt.statusWritten {
		writeAttemptResponse(ginCtx, attempt, []byte(fmt.Sprintf("Status: %d\n", status)))
		attempt.statusWritten = true
	}
	if !attempt.headersWritten {
		builder := &strings.Builder{}
		builder.WriteString("Headers:\n")
		writeHeaders(builder, headers)
		writeAttemptResponse(ginCtx, attempt, []byte(builder.String()))
		attempt.headersWritten = true
		writeAttemptResponse(ginCtx, attempt, []byte("\n"))
	}
}

// recordAPIResponseError retains an HTTP response returned with a failed upstream operation.
func recordAPIResponseError(ctx context.Context, cfg *config.Config, err error, responses ...*http.Response) {
	if len(responses) > 0 && responses[0] != nil {
		response := responses[0]
		recordAPIResponseMetadata(ctx, cfg, response.StatusCode, response.Header.Clone(), response)
	}
	usageReporterFromContext(ctx).observeTransportError(err, "")
	if cfg == nil || cfg.CommercialMode || err == nil {
		return
	}
	if capture := logging.ResponseLogCaptureFromContext(ctx); capture != nil {
		capture.RecordDiagnostic(err)
		return
	}
	if !cfg.RequestLog {
		return
	}
	ginCtx := ginContextFrom(ctx)
	if ginCtx == nil {
		return
	}
	_, attempt := ensureAttempt(ginCtx)
	ensureResponseIntro(ginCtx, attempt)
	addRequestTimelineEvent(ginCtx, "upstream.response.error", fmt.Sprintf("attempt=%d", attempt.index))

	if attempt.bodyStarted && !attempt.bodyHasContent {
		// Ensure body does not stay empty marker if error arrives first.
		attempt.bodyStarted = false
	}
	if attempt.errorWritten {
		writeAttemptResponse(ginCtx, attempt, []byte("\n"))
	}
	writeAttemptResponse(ginCtx, attempt, []byte(fmt.Sprintf("Error: %s\n", err.Error())))
	attempt.errorWritten = true
}

// appendAPIResponseChunk appends an upstream response chunk to Gin context for request logging.
func appendAPIResponseChunk(ctx context.Context, cfg *config.Config, chunk []byte) {
	usageReporterFromContext(ctx).observeResponseChunk(chunk)
	appendAPIResponseLogChunk(ctx, cfg, chunk)
}

// Raw reads use their framed stream observer to capture usage, so this only logs bytes.
func appendAPIResponseLogChunk(ctx context.Context, cfg *config.Config, chunk []byte) {
	logging.MarkFirstResponseByte(ctx)
	if !requestLogCaptureEnabled(cfg) {
		if capture := logging.ResponseLogCaptureFromContext(ctx); capture != nil && cfg != nil && !cfg.CommercialMode {
			capture.AppendDeferredResponse(ctx, bytes.TrimSpace(chunk))
		}
		return
	}
	data := bytes.TrimSpace(chunk)
	if len(data) == 0 {
		return
	}
	ginCtx := ginContextFrom(ctx)
	if ginCtx == nil {
		return
	}
	_, attempt := ensureAttempt(ginCtx)
	ensureResponseIntro(ginCtx, attempt)
	addRequestTimelineEventOnce(ginCtx, "upstream.response.first_body", fmt.Sprintf("attempt=%d", attempt.index))

	if !attempt.headersWritten {
		builder := &strings.Builder{}
		builder.WriteString("Headers:\n")
		writeHeaders(builder, nil)
		writeAttemptResponse(ginCtx, attempt, []byte(builder.String()))
		attempt.headersWritten = true
		writeAttemptResponse(ginCtx, attempt, []byte("\n"))
	}
	if !attempt.bodyStarted {
		writeAttemptResponse(ginCtx, attempt, []byte("Body:\n"))
		attempt.bodyStarted = true
	}
	if attempt.bodyHasContent {
		writeAttemptResponse(ginCtx, attempt, []byte("\n\n"))
	}
	writeAttemptResponse(ginCtx, attempt, data)
	attempt.bodyHasContent = true
}

func recordAPIWebsocketRequest(ctx context.Context, cfg *config.Config, info upstreamRequestLog) {
	usageReporterFromContext(ctx).observeUpstreamRequest(info)
	info.URL = util.SanitizeUpstreamURL(info.URL)
	if !requestLogCaptureEnabled(cfg) {
		return
	}
	ginCtx := ginContextFrom(ctx)
	if ginCtx == nil {
		return
	}

	builder := &strings.Builder{}
	builder.WriteString(fmt.Sprintf("Timestamp: %s\n", time.Now().Format(time.RFC3339Nano)))
	builder.WriteString("Event: api.websocket.request\n")
	if info.URL != "" {
		builder.WriteString(fmt.Sprintf("Upstream URL: %s\n", info.URL))
	}
	if auth := formatAuthInfo(info); auth != "" {
		builder.WriteString(fmt.Sprintf("Auth: %s\n", auth))
	}
	builder.WriteString("Headers:\n")
	writeHeaders(builder, info.Headers)
	builder.WriteString("\nBody:\n")
	if len(info.Body) > 0 {
		builder.Write(info.Body)
	} else {
		builder.WriteString("<empty>")
	}
	builder.WriteString("\n")

	addRequestTimelineEvent(ginCtx, "upstream.websocket.request", upstreamRequestTimelineDetail(1, info))
	appendAPIWebsocketTimeline(ginCtx, []byte(builder.String()))
}

func recordAPIWebsocketHandshake(
	ctx context.Context,
	cfg *config.Config,
	status int,
	headers http.Header,
	responses ...*http.Response,
) {
	usageReporterFromContext(ctx).observeResponseStatus(status, headers, "websocket")
	usageReporterFromContext(ctx).observeHTTPResponseURL(responses, "ws_handshake_request_url")
	usageReporterFromContext(ctx).observeUpstreamHeaders(headers)
	logging.SetResponseHeaders(ctx, headers)
	cliproxyauth.RecordUpstreamResponseHeaders(ctx, headers)
	if !requestLogCaptureEnabled(cfg) {
		return
	}
	ginCtx := ginContextFrom(ctx)
	if ginCtx == nil {
		return
	}

	builder := &strings.Builder{}
	builder.WriteString(fmt.Sprintf("Timestamp: %s\n", time.Now().Format(time.RFC3339Nano)))
	builder.WriteString("Event: api.websocket.handshake\n")
	if status > 0 {
		builder.WriteString(fmt.Sprintf("Status: %d\n", status))
	}
	builder.WriteString("Headers:\n")
	writeHeaders(builder, headers)
	builder.WriteString("\n")

	addRequestTimelineEvent(ginCtx, "upstream.websocket.handshake", fmt.Sprintf("status=%d", status))
	appendAPIWebsocketTimeline(ginCtx, []byte(builder.String()))
}

func recordAPIWebsocketUpgradeRejection(
	ctx context.Context,
	cfg *config.Config,
	info upstreamRequestLog,
	status int,
	headers http.Header,
	body []byte,
	responses ...*http.Response,
) {
	defer func() {
		reporter := usageReporterFromContext(ctx)
		reporter.observeResponseStatus(status, headers, "websocket")
		reporter.observeHTTPResponseURL(responses, "ws_handshake_request_url")
		reporter.observeUpstreamHeaders(headers)
	}()
	logging.SetResponseHeaders(ctx, headers)
	if !requestLogCaptureEnabled(cfg) {
		return
	}
	ginCtx := ginContextFrom(ctx)
	if ginCtx == nil {
		return
	}

	// The HTTP upgrade log describes the same attempt and must retain its request observations.
	logCtx := context.WithValue(ctx, usageReporterContextKey{}, (*usageReporter)(nil))
	recordAPIRequest(logCtx, cfg, info)
	recordAPIResponseMetadata(ctx, cfg, status, headers, responses...)
	appendAPIResponseChunk(ctx, cfg, body)
}

func websocketUpgradeRequestURL(rawURL string) string {
	trimmedURL := strings.TrimSpace(rawURL)
	if trimmedURL == "" {
		return ""
	}
	parsed, err := url.Parse(trimmedURL)
	if err != nil {
		return trimmedURL
	}
	switch strings.ToLower(parsed.Scheme) {
	case "ws":
		parsed.Scheme = "http"
	case "wss":
		parsed.Scheme = "https"
	}
	return parsed.String()
}

func appendAPIWebsocketResponse(ctx context.Context, cfg *config.Config, payload []byte) {
	usageReporterFromContext(ctx).observeResponseChunk(payload)
	logging.MarkFirstResponseByte(ctx)
	if !requestLogCaptureEnabled(cfg) {
		return
	}
	data := bytes.TrimSpace(payload)
	if len(data) == 0 {
		return
	}
	ginCtx := ginContextFrom(ctx)
	if ginCtx == nil {
		return
	}
	markAPIResponseTimestamp(ginCtx)
	addRequestTimelineEventOnce(ginCtx, "upstream.websocket.first_response", "")

	builder := &strings.Builder{}
	builder.WriteString(fmt.Sprintf("Timestamp: %s\n", time.Now().Format(time.RFC3339Nano)))
	builder.WriteString("Event: api.websocket.response\n")
	builder.Write(data)
	builder.WriteString("\n")

	appendAPIWebsocketTimeline(ginCtx, []byte(builder.String()))
}

func recordAPIWebsocketError(ctx context.Context, cfg *config.Config, stage string, err error) {
	usageReporterFromContext(ctx).observeTransportError(err, stage)
	if !requestLogCaptureEnabled(cfg) || err == nil {
		return
	}
	ginCtx := ginContextFrom(ctx)
	if ginCtx == nil {
		return
	}
	markAPIResponseTimestamp(ginCtx)
	addRequestTimelineEvent(ginCtx, "upstream.websocket.error", fmt.Sprintf("stage=%s", strings.TrimSpace(stage)))

	builder := &strings.Builder{}
	builder.WriteString(fmt.Sprintf("Timestamp: %s\n", time.Now().Format(time.RFC3339Nano)))
	builder.WriteString("Event: api.websocket.error\n")
	if trimmed := strings.TrimSpace(stage); trimmed != "" {
		builder.WriteString(fmt.Sprintf("Stage: %s\n", trimmed))
	}
	builder.WriteString(fmt.Sprintf("Error: %s\n", err.Error()))

	appendAPIWebsocketTimeline(ginCtx, []byte(builder.String()))
}

func markAntigravityCreditsPath(ctx context.Context) {
	if ginCtx := ginContextFrom(ctx); ginCtx != nil {
		ginCtx.Set("__antigravity_credits_used__", true)
	}
}

func ginContextFrom(ctx context.Context) *gin.Context {
	ginCtx, _ := util.GinContextValue(ctx).(*gin.Context)
	if ginCtx == nil {
		ginCtx, _ = ctx.Value("gin").(*gin.Context)
	}
	return ginCtx
}

func addRequestTimelineEvent(ginCtx *gin.Context, name string, detail string) {
	timeline := requestTimelineFromGin(ginCtx)
	if timeline == nil {
		return
	}
	timeline.Add(name, detail)
}

func addRequestTimelineEventOnce(ginCtx *gin.Context, name string, detail string) {
	timeline := requestTimelineFromGin(ginCtx)
	if timeline == nil {
		return
	}
	timeline.AddOnce(name, detail)
}

func requestTimelineFromGin(ginCtx *gin.Context) *logging.RequestTimeline {
	if ginCtx == nil {
		return nil
	}
	value, exists := ginCtx.Get(logging.RequestTimelineGinKey)
	if !exists {
		return nil
	}
	timeline, _ := value.(*logging.RequestTimeline)
	return timeline
}

func upstreamRequestTimelineDetail(index int, info upstreamRequestLog) string {
	parts := []string{fmt.Sprintf("attempt=%d", index)}
	if endpoint := upstreamEndpoint(info.URL); endpoint != "" {
		parts = append(parts, "endpoint="+endpoint)
	}
	if provider := strings.TrimSpace(info.Provider); provider != "" {
		parts = append(parts, "provider="+provider)
	}
	return strings.Join(parts, " ")
}

func upstreamEndpoint(rawURL string) string {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || parsed == nil {
		return ""
	}
	endpoint := parsed.Host
	if parsed.Path != "" {
		endpoint += parsed.Path
	}
	return endpoint
}

func getAttempts(ginCtx *gin.Context) []*upstreamAttempt {
	if ginCtx == nil {
		return nil
	}
	if value, exists := ginCtx.Get(apiAttemptsKey); exists {
		if attempts, ok := value.([]*upstreamAttempt); ok {
			return attempts
		}
	}
	return nil
}

func ensureAttempt(ginCtx *gin.Context) ([]*upstreamAttempt, *upstreamAttempt) {
	attempts := getAttempts(ginCtx)
	if len(attempts) == 0 {
		attempt := &upstreamAttempt{
			index:          1,
			responseSource: apiResponseSourceOrNil(ginCtx),
		}
		missingRequest := []byte("=== API REQUEST 1 ===\n<missing>\n\n")
		if source, ok := apiRequestSource(ginCtx); ok &&
			!fileBodySourceFailed(ginCtx, apiRequestSourceFailedKey) {
			if errWrite := source.AppendBytes(missingRequest); errWrite == nil {
				missingRequest = nil
			} else {
				log.WithError(errWrite).Warn("failed to append missing api request log part")
				moveFileBodySourceToFallback(
					ginCtx,
					logging.APIRequestSourceContextKey,
					apiRequestSourceFailedKey,
					source,
					requestLogFallbackBuffer(ginCtx, apiRequestKey),
				)
			}
		}
		if len(missingRequest) > 0 {
			requestLogFallbackBuffer(ginCtx, apiRequestKey).Append(missingRequest)
		}
		attempts = []*upstreamAttempt{attempt}
		ginCtx.Set(apiAttemptsKey, attempts)
	}
	return attempts, attempts[len(attempts)-1]
}

func ensureResponseIntro(ginCtx *gin.Context, attempt *upstreamAttempt) {
	if attempt == nil || attempt.responseIntroWritten {
		return
	}
	attempts := getAttempts(ginCtx)
	for _, previous := range slices.Backward(attempts) {

		if previous == nil || previous == attempt || !previous.responseIntroWritten {
			continue
		}
		if missing := 2 - previous.trailingNewlines; missing > 0 {
			writeAttemptResponse(ginCtx, attempt, []byte(strings.Repeat("\n", missing)))
		}
		break
	}
	writeAttemptResponse(ginCtx, attempt, []byte(fmt.Sprintf("=== API RESPONSE %d ===\n", attempt.index)))
	writeAttemptResponse(ginCtx, attempt, []byte(fmt.Sprintf("Timestamp: %s\n", time.Now().Format(time.RFC3339Nano))))
	writeAttemptResponse(ginCtx, attempt, []byte("\n"))
	attempt.responseIntroWritten = true
}

func writeAttemptResponse(ginCtx *gin.Context, attempt *upstreamAttempt, payload []byte) {
	if attempt == nil || len(payload) == 0 {
		return
	}
	trailing := 0
	for i := len(payload) - 1; i >= 0 && payload[i] == '\n' && trailing < 2; i-- {
		trailing++
	}
	if trailing == len(payload) {
		trailing = min(2, trailing+attempt.trailingNewlines)
	}
	attempt.trailingNewlines = trailing
	if attempt.responseSource == nil {
		attempt.responseSource = apiResponseSourceOrNil(ginCtx)
	}
	if attempt.responseSource != nil && !fileBodySourceFailed(ginCtx, apiResponseSourceFailedKey) {
		if errWrite := attempt.responseSource.AppendBytes(payload); errWrite == nil {
			if ginCtx != nil {
				ginCtx.Set(logging.APIResponseCapturedContextKey, true)
			}
			return
		} else {
			log.WithError(errWrite).Warn("failed to append api response log part")
			if moveFileBodySourceToFallback(
				ginCtx,
				logging.APIResponseSourceContextKey,
				apiResponseSourceFailedKey,
				attempt.responseSource,
				requestLogFallbackBuffer(ginCtx, apiResponseKey),
			) {
				attempt.responseSource = nil
			}
		}
	}
	requestLogFallbackBuffer(ginCtx, apiResponseKey).Append(payload)
}

func apiRequestSource(ginCtx *gin.Context) (*logging.FileBodySource, bool) {
	return fileBodySourceFromGin(ginCtx, logging.APIRequestSourceContextKey)
}

func apiResponseSourceOrNil(ginCtx *gin.Context) *logging.FileBodySource {
	source, ok := fileBodySourceFromGin(ginCtx, logging.APIResponseSourceContextKey)
	if !ok {
		return nil
	}
	return source
}

func appendAPIWebsocketTimeline(ginCtx *gin.Context, chunk []byte) {
	if ginCtx == nil {
		return
	}
	data := bytes.TrimSpace(chunk)
	if len(data) == 0 {
		return
	}
	if source, ok := apiWebsocketTimelineSource(ginCtx); ok &&
		!fileBodySourceFailed(ginCtx, apiWebsocketTimelineSourceFailedKey) {
		if errAppend := source.AppendPart(data); errAppend == nil {
			return
		} else {
			log.WithError(errAppend).Warn("failed to append api websocket timeline log part")
			moveFileBodySourceToFallback(
				ginCtx,
				logging.APIWebsocketTimelineSourceContextKey,
				apiWebsocketTimelineSourceFailedKey,
				source,
				requestLogFallbackBuffer(ginCtx, apiWebsocketTimelineKey),
			)
		}
	}
	appendAPIWebsocketTimelineBytes(ginCtx, data)
}

func appendAPIWebsocketTimelineBytes(ginCtx *gin.Context, data []byte) {
	if ginCtx == nil || len(data) == 0 {
		return
	}
	buffer := requestLogFallbackBuffer(ginCtx, apiWebsocketTimelineKey)
	if buffer.Len() > 0 {
		if !buffer.HasSuffix([]byte("\n")) {
			buffer.Append([]byte("\n"))
		}
		buffer.Append([]byte("\n"))
	} else if source, ok := apiWebsocketTimelineSource(ginCtx); ok && source.HasPayload() {
		buffer.Append([]byte("\n"))
	}
	buffer.Append(data)
}

func apiWebsocketTimelineSource(ginCtx *gin.Context) (*logging.FileBodySource, bool) {
	return fileBodySourceFromGin(ginCtx, logging.APIWebsocketTimelineSourceContextKey)
}

func fileBodySourceFromGin(ginCtx *gin.Context, key string) (*logging.FileBodySource, bool) {
	if ginCtx == nil {
		return nil, false
	}
	value, exists := ginCtx.Get(key)
	if !exists {
		return nil, false
	}
	source, ok := value.(*logging.FileBodySource)
	if !ok || source == nil {
		return nil, false
	}
	return source, true
}

func requestLogFallbackBuffer(ginCtx *gin.Context, key string) *logging.BoundedLogBuffer {
	if ginCtx == nil {
		return logging.NewBoundedLogBuffer()
	}
	if value, exists := ginCtx.Get(key); exists {
		if buffer, ok := value.(*logging.BoundedLogBuffer); ok && buffer != nil {
			return buffer
		}
	}
	buffer := logging.NewBoundedLogBuffer()
	ginCtx.Set(key, buffer)
	return buffer
}

func fileBodySourceFailed(ginCtx *gin.Context, key string) bool {
	if ginCtx == nil {
		return false
	}
	value, exists := ginCtx.Get(key)
	failed, _ := value.(bool)
	return exists && failed
}

func moveFileBodySourceToFallback(
	ginCtx *gin.Context,
	sourceKey string,
	failedKey string,
	source *logging.FileBodySource,
	fallback *logging.BoundedLogBuffer,
) bool {
	if source == nil {
		return true
	}
	if source.HasPayload() {
		existing, errRead := source.Bytes()
		if errRead != nil {
			if ginCtx != nil {
				ginCtx.Set(failedKey, true)
			}
			log.WithError(errRead).Warn("failed to read log source for fallback; retaining source prefix")
			return false
		}
		fallback.Append(existing)
	}
	disableFileBodySource(ginCtx, sourceKey, source)
	return true
}

func disableFileBodySource(ginCtx *gin.Context, key string, source *logging.FileBodySource) {
	if ginCtx != nil {
		ginCtx.Set(key, (*logging.FileBodySource)(nil))
	}
	if source == nil {
		return
	}
	if errCleanup := source.Cleanup(); errCleanup != nil {
		fileBodySourceCleanupQueue(ginCtx).Add(source)
		log.WithError(errCleanup).Warn("failed to clean up disabled log part files")
	}
}

func fileBodySourceCleanupQueue(ginCtx *gin.Context) *logging.FileBodySourceCleanupQueue {
	if ginCtx == nil {
		return nil
	}
	if value, exists := ginCtx.Get(logging.FileBodySourceCleanupQueueContextKey); exists {
		if queue, ok := value.(*logging.FileBodySourceCleanupQueue); ok && queue != nil {
			return queue
		}
	}
	queue := &logging.FileBodySourceCleanupQueue{}
	ginCtx.Set(logging.FileBodySourceCleanupQueueContextKey, queue)
	return queue
}

func markAPIResponseTimestamp(ginCtx *gin.Context) {
	if ginCtx == nil {
		return
	}
	if _, exists := ginCtx.Get("API_RESPONSE_TIMESTAMP"); exists {
		return
	}
	ginCtx.Set("API_RESPONSE_TIMESTAMP", time.Now())
	addRequestTimelineEventOnce(ginCtx, "upstream.response.done", "")
}

func writeHeaders(builder *strings.Builder, headers http.Header) {
	if builder == nil {
		return
	}
	if len(headers) == 0 {
		builder.WriteString("<none>\n")
		return
	}
	keys := make([]string, 0, len(headers))
	for key := range headers {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		values := headers[key]
		if len(values) == 0 {
			builder.WriteString(fmt.Sprintf("%s:\n", key))
			continue
		}
		for _, value := range values {
			masked := util.MaskSensitiveHeaderValue(key, value)
			builder.WriteString(fmt.Sprintf("%s: %s\n", key, masked))
		}
	}
}

func formatAuthInfo(info upstreamRequestLog) string {
	var parts []string
	if trimmed := strings.TrimSpace(info.Provider); trimmed != "" {
		parts = append(parts, fmt.Sprintf("provider=%s", trimmed))
	}
	if trimmed := strings.TrimSpace(info.AuthID); trimmed != "" {
		parts = append(parts, fmt.Sprintf("auth_id=%s", trimmed))
	}
	if trimmed := strings.TrimSpace(info.AuthLabel); trimmed != "" {
		parts = append(parts, fmt.Sprintf("label=%s", trimmed))
	}

	authType := strings.ToLower(strings.TrimSpace(info.AuthType))
	authValue := strings.TrimSpace(info.AuthValue)
	switch authType {
	case "api_key":
		if authValue != "" {
			parts = append(parts, fmt.Sprintf("type=api_key value=%s", util.HideAPIKey(authValue)))
		} else {
			parts = append(parts, "type=api_key")
		}
	case "oauth":
		parts = append(parts, "type=oauth")
	default:
		if authType != "" {
			if authValue != "" {
				parts = append(parts, fmt.Sprintf("type=%s value=%s", authType, authValue))
			} else {
				parts = append(parts, fmt.Sprintf("type=%s", authType))
			}
		}
	}

	return strings.Join(parts, ", ")
}

func summarizeErrorBody(contentType string, body []byte) string {
	isHTML := strings.Contains(strings.ToLower(contentType), "text/html")
	if !isHTML {
		trimmed := bytes.TrimSpace(bytes.ToLower(body))
		if bytes.HasPrefix(trimmed, []byte("<!doctype html")) || bytes.HasPrefix(trimmed, []byte("<html")) {
			isHTML = true
		}
	}
	if isHTML {
		if title := extractHTMLTitle(body); title != "" {
			return util.RedactCredentialSecrets(title)
		}
		return "[html body omitted]"
	}

	if message := extractJSONErrorMessage(body); message != "" {
		return util.RedactCredentialSecrets(message)
	}

	return util.RedactCredentialSecrets(string(body))
}

func extractHTMLTitle(body []byte) string {
	lower := bytes.ToLower(body)
	start := bytes.Index(lower, []byte("<title"))
	if start == -1 {
		return ""
	}
	gt := bytes.IndexByte(lower[start:], '>')
	if gt == -1 {
		return ""
	}
	start += gt + 1
	end := bytes.Index(lower[start:], []byte("</title>"))
	if end == -1 {
		return ""
	}
	title := string(body[start : start+end])
	title = html.UnescapeString(title)
	title = strings.TrimSpace(title)
	if title == "" {
		return ""
	}
	return strings.Join(strings.Fields(title), " ")
}

// extractJSONErrorMessage attempts to extract error.message from JSON error responses
func extractJSONErrorMessage(body []byte) string {
	result := gjson.GetBytes(body, "error.message")
	if result.Exists() && result.String() != "" {
		return result.String()
	}
	return ""
}

// logWithRequestID returns a logrus Entry with request_id field populated from context.
// If no request ID is found in context, it returns the standard logger.
func logWithRequestID(ctx context.Context) *log.Entry {
	if ctx == nil {
		return log.NewEntry(log.StandardLogger())
	}
	requestID := logging.GetRequestID(ctx)
	if requestID == "" {
		return log.NewEntry(log.StandardLogger())
	}
	return log.WithField("request_id", requestID)
}

func observeResponseTokenEvent(ctx context.Context, payload []byte) {
	if ctx == nil || !logging.GetFirstResponseTokenAt(ctx).IsZero() || !isResponseTokenEvent(payload) {
		return
	}
	logging.MarkFirstResponseToken(ctx)
}

func isResponseTokenEvent(payload []byte) bool {
	payload = bytes.TrimSpace(payload)
	if bytes.Equal(payload, []byte("[DONE]")) {
		return true
	}
	if !gjson.ValidBytes(payload) {
		data, present, valid := sseDataPayload(payload)
		if !present || !valid {
			return false
		}
		payload = data
	}
	if isOpenAICompatTokenEvent(payload) {
		return true
	}
	root := gjson.ParseBytes(payload)
	return isResponsesTokenEvent(root) || isClaudeTokenEvent(root) || isGeminiTokenEvent(root) ||
		root.Get("event_type").Exists() && translatorcommon.InteractionsTokenEvent(root)
}

func isResponsesTokenEvent(root gjson.Result) bool {
	switch root.Get("type").String() {
	case "response.reasoning_summary_text.delta", "response.reasoning.delta", "response.reasoning_text.delta",
		"response.output_text.delta", "response.text.delta", "response.function_call_arguments.delta",
		"response.custom_tool_call_input.delta", "response.code_interpreter_call_code.delta",
		"response.mcp_call_arguments.delta", "response.shell_call_command.delta", "response.refusal.delta",
		"response.audio.transcript.delta":
		return root.Get("delta").String() != ""
	case "response.audio.delta":
		return root.Get("delta").String() != "" || root.Get("data").String() != ""
	case "response.image_generation_call.partial_image":
		return root.Get("partial_image_b64").String() != ""
	case "response.reasoning_summary_text.done", "response.reasoning_text.done", "response.output_text.done":
		return root.Get("text").String() != ""
	case "response.refusal.done":
		return root.Get("refusal").String() != ""
	case "response.function_call_arguments.done", "response.mcp_call_arguments.done":
		return root.Get("arguments").String() != ""
	case "response.custom_tool_call_input.done":
		return root.Get("input").String() != ""
	case "response.code_interpreter_call_code.done":
		return root.Get("code").String() != ""
	case "response.shell_call_command.added", "response.shell_call_command.done":
		return root.Get("command").String() != ""
	case "response.reasoning_summary_part.done":
		return root.Get("part.text").String() != ""
	case "response.content_part.done":
		return root.Get("part.text").String() != "" || root.Get("part.refusal").String() != ""
	case "response.output_item.done":
		return helps.ResponsesOutputItemHasToken(root.Get("item"))
	case "response.completed", "response.done", "response.incomplete", "response.failed", "error":
		return true
	}
	return false
}

func isClaudeTokenEvent(root gjson.Result) bool {
	switch root.Get("type").String() {
	case "content_block_delta":
		for _, key := range []string{"text", "thinking", "partial_json", "signature"} {
			if root.Get("delta."+key).String() != "" {
				return true
			}
		}
	case "content_block_start":
		return root.Get("content_block.text").String() != "" || root.Get("content_block.thinking").String() != ""
	case "message_delta":
		return root.Get("delta.stop_reason").String() != ""
	case "message_stop":
		return true
	}
	for _, block := range root.Get("content").Array() {
		if block.Get("text").String() != "" || block.Get("thinking").String() != "" ||
			(block.Get("type").String() == "tool_use" && block.Get("name").String() != "") {
			return true
		}
	}
	return false
}

func isGeminiTokenEvent(root gjson.Result) bool {
	return root.Get("response.error").Exists() || geminiOutputOrFinish(root, true)
}

func geminiOutputOrFinish(root gjson.Result, includeFinish bool) bool {
	candidates := root.Get("candidates")
	if !candidates.Exists() {
		candidates = root.Get("response.candidates")
	}
	for _, candidate := range candidates.Array() {
		for _, part := range candidate.Get("content.parts").Array() {
			if part.Get("text").String() != "" || part.Get("thoughtText").String() != "" ||
				part.Get("functionCall.name").String() != "" || part.Get("inlineData.data").String() != "" {
				return true
			}
			if thought := part.Get("thought"); thought.Type == gjson.String && thought.String() != "" {
				return true
			}
		}
		if includeFinish && candidate.Get("finishReason").String() != "" {
			return true
		}
	}
	return false
}
