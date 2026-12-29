package redisqueue

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	internallogging "github.com/Pyrokine/CLIProxyAPI/v6/internal/logging"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	coresession "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/session"
	coreusage "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/usage"
	"github.com/google/uuid"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
)

func init() {
	coreusage.RegisterPlugin(newUsagePlugin())
}

// newUsagePlugin creates the Redis usage queue adapter for the compatibility queue.
func newUsagePlugin() coreusage.Plugin { return NewUsagePluginForQueue(defaultQueue) }

// NewUsagePluginForQueue creates an adapter bound to one service's queue.
func NewUsagePluginForQueue(queue *Queue) coreusage.Plugin {
	if queue == nil {
		queue = defaultQueue
	}
	return &usageQueuePlugin{queue: queue}
}

type usageQueuePlugin struct {
	queue *Queue
}

func cloneThinking(src *coreusage.Thinking) *coreusage.Thinking {
	if src == nil {
		return nil
	}
	dst := *src
	if src.Budget != nil {
		dst.Budget = new(*src.Budget)
	}
	if dst.Intensity == "" && dst.Mode == "" && dst.Level == "" && dst.Budget == nil {
		return nil
	}
	return &dst
}

func (p *usageQueuePlugin) HandleHomeFeedback(ctx context.Context, record coreusage.Record) {
	p.HandleUsage(ctx, record)
}

func (p *usageQueuePlugin) HandleUsage(ctx context.Context, record coreusage.Record) {
	if p == nil {
		return
	}
	queue := p.queue
	if queue == nil {
		queue = defaultQueue
	}
	if !queue.Enabled() || (!record.Fail.StateOnly && !queue.usageStatisticsOn()) {
		return
	}

	timestamp := record.RequestedAt
	if timestamp.IsZero() {
		timestamp = time.Now()
	}

	modelName := strings.TrimSpace(record.Model)
	if modelName == "" {
		modelName = "unknown"
	}
	aliasName := strings.TrimSpace(record.Alias)
	if aliasName == "" {
		aliasName = modelName
	}
	provider := strings.TrimSpace(record.Provider)
	if provider == "" {
		provider = "unknown"
	}
	authType := strings.TrimSpace(record.AuthType)
	if authType == "" {
		authType = "unknown"
	}
	var apiKey, source string
	if !record.Fail.StateOnly {
		apiKey = util.HideAPIKey(strings.TrimSpace(record.APIKey))
		source = record.Source
		if source != "" && !record.SourceRedacted {
			switch {
			case record.SourceKind == coreusage.CredentialSourceKindAPIKey:
				source = util.HideAPIKey(source)
			case record.SourceKind == coreusage.CredentialSourceKindIdentity || coreusage.IsSensitiveTarget(source):
				source = record.AuthIndex
			}
		}
	}
	requestID := strings.TrimSpace(internallogging.GetRequestID(ctx))
	traceID := strings.TrimSpace(record.RequestID)
	if traceID == "" {
		traceID = requestID
	}
	executionID := strings.TrimSpace(record.ExecutionID)
	if executionID == "" {
		executionID = coreusage.ExecutionIDFromContext(ctx)
	}
	if executionID == "" && !record.Fail.StateOnly {
		executionID = uuid.NewString()
	}
	reasoningEffort := strings.TrimSpace(record.ReasoningEffort)
	if reasoningEffort == "" {
		reasoningEffort = coreusage.ReasoningEffortFromContext(ctx)
	}
	requestServiceTier := strings.TrimSpace(record.ServiceTier)
	if requestServiceTier == "" {
		requestServiceTier = strings.TrimSpace(record.RequestServiceTier)
	}
	if requestServiceTier == "" {
		requestServiceTier = coreusage.ServiceTierFromContext(ctx)
	}
	responseServiceTier := strings.TrimSpace(record.ResponseServiceTier)
	if responseServiceTier == "" {
		responseServiceTier = strings.TrimSpace(record.Detail.ResponseServiceTier)
	}
	executorType := strings.TrimSpace(record.ExecutorType)
	if executorType == "" {
		executorType = "unknown"
	}

	usageDetail := coreusage.EnsureTokenBreakdownForProvider(record.Detail, record.Provider, record.ExecutorType)
	tokens := tokenStats{
		InputTokens:            usageDetail.InputTokens,
		OutputTokens:           usageDetail.OutputTokens,
		ReasoningTokens:        usageDetail.ReasoningTokens,
		CachedTokens:           usageDetail.CachedTokens,
		CacheReadTokens:        usageDetail.CacheReadTokens,
		CacheReadTokensPresent: true,
		CacheCreationTokens:    usageDetail.CacheCreationTokens,
		TotalTokens:            usageDetail.TotalTokens,
	}
	var clientMetadata internallogging.ClientRequestMetadata
	if !record.Fail.StateOnly {
		clientMetadata = internallogging.GetClientRequestMetadata(ctx)
	}
	sessionID := strings.TrimSpace(record.SessionID)
	parentSessionID := strings.TrimSpace(record.ParentSessionID)
	if sessionID == "" {
		sessionID = strings.TrimSpace(clientMetadata.SessionID)
		parentSessionID = strings.TrimSpace(clientMetadata.ParentSessionID)
	} else if parentSessionID == "" && sessionID == strings.TrimSpace(clientMetadata.SessionID) {
		parentSessionID = strings.TrimSpace(clientMetadata.ParentSessionID)
	}
	sessionID = coresession.NormalizeToCanonicalUUID(sessionID)
	parentSessionID = coresession.NormalizeToCanonicalUUID(parentSessionID)
	if sessionID == "" || sessionID == parentSessionID {
		parentSessionID = ""
	}
	var nodeKind string
	var isFork, isCompaction bool
	if sessionID != "" && sessionID == coresession.NormalizeToCanonicalUUID(clientMetadata.SessionID) {
		nodeKind = strings.TrimSpace(clientMetadata.NodeKind)
		isFork = clientMetadata.IsFork
		isCompaction = clientMetadata.IsCompaction
	}

	failed := record.Failed
	if !failed {
		failed = !resolveSuccess(ctx)
	}
	fail := resolveFail(ctx, record, failed)

	detail := requestDetail{
		Timestamp:        timestamp,
		LatencyMs:        record.Latency.Milliseconds(),
		TTFTMs:           record.TimeToFirstByteMs,
		Thinking:         cloneThinking(record.Thinking),
		Source:           source,
		AuthIndex:        record.AuthIndex,
		AccessTokenHash:  record.AccessTokenSHA256,
		ClientIP:         strings.TrimSpace(clientMetadata.ClientIP),
		ResolvedClientIP: strings.TrimSpace(clientMetadata.ResolvedClientIP),
		XForwardedFor:    strings.TrimSpace(clientMetadata.XForwardedFor),
		UserAgent:        strings.TrimSpace(clientMetadata.UserAgent),
		Tokens:           tokens,
		Failed:           failed,
		Generate:         coreusage.GenerateEnabled(record.Generate),
		Fail:             fail,
		ResponseHeaders:  util.SanitizeResponseHeaders(record.ResponseHeaders),
	}

	payload, err := json.Marshal(
		queuedUsageDetail{
			requestDetail:        detail,
			AccountingVersion:    coreusage.TokenAccountingSchemaVersion,
			TokenBreakdown:       usageDetail.TokenBreakdown,
			Provider:             provider,
			queuedUpstream:       observedUpstream(&record),
			ExecutorType:         executorType,
			Model:                modelName,
			Stream:               record.Stream,
			Alias:                aliasName,
			Endpoint:             resolveEndpoint(ctx),
			AuthType:             authType,
			APIKey:               apiKey,
			RequestID:            requestID,
			ExecutionID:          executionID,
			SelectionID:          record.SelectionID,
			TraceID:              traceID,
			SessionID:            sessionID,
			ParentSessionID:      parentSessionID,
			NodeKind:             nodeKind,
			IsFork:               isFork,
			IsCompaction:         isCompaction,
			ReasoningEffort:      reasoningEffort,
			ServiceTier:          requestServiceTier,
			RequestedServiceTier: strings.TrimSpace(record.RequestedServiceTier),
			SentServiceTier:      strings.TrimSpace(record.SentServiceTier),
			ResponseServiceTier:  responseServiceTier,
			ResponseModel:        strings.TrimSpace(record.ResponseModel),
			ClientModel:          strings.TrimSpace(record.ClientModel),
			UpstreamModel:        strings.TrimSpace(record.UpstreamModel),
			ResponseProvider:     strings.TrimSpace(record.ResponseProvider),
			EffectiveServiceTier: responseServiceTier,
			BillingMetadata:      coreusage.CloneBillingMetadata(usageDetail.BillingMetadata),
			Measurements:         usageDetail.MeasurementSlice(),
		},
	)
	if err != nil {
		log.WithError(err).Warn("redisqueue: failed to encode usage")
		return
	}
	if record.Fail.StateOnly {
		queue.EnqueueForHome(payload)
		return
	}
	queue.Enqueue(payload)
}

type queuedUpstream struct {
	BaseURL               string                      `json:"base_url,omitempty"`
	UpstreamURL           string                      `json:"upstream_url,omitempty"`
	UpstreamOrigin        string                      `json:"upstream_origin,omitempty"`
	UpstreamEndpoint      string                      `json:"upstream_endpoint,omitempty"`
	UpstreamTransport     string                      `json:"upstream_transport,omitempty"`
	ResponseURL           string                      `json:"response_url,omitempty"`
	ResponseURLSource     string                      `json:"response_url_source,omitempty"`
	ResponseURLStatus     string                      `json:"response_url_status,omitempty"`
	UpstreamNextHopStatus string                      `json:"upstream_next_hop_status,omitempty"`
	Diagnosis             *coreusage.RequestDiagnosis `json:"diagnosis,omitempty"`
}

func observedUpstream(record *coreusage.Record) queuedUpstream {
	if record.Fail.StateOnly {
		return queuedUpstream{}
	}
	result := queuedUpstream{
		BaseURL: coreusage.SafeTargetURL(record.BaseURL), Diagnosis: coreusage.CloneDiagnosis(record.Diagnosis),
	}
	if result.Diagnosis != nil && result.Diagnosis.NotDispatched {
		return result
	}
	var attempts []coreusage.RequestAttempt
	if result.Diagnosis != nil {
		attempts = result.Diagnosis.Attempts
	}
	if len(attempts) == 0 {
		attempts = []coreusage.RequestAttempt{
			{
				UpstreamURL: record.UpstreamURL, ResponseURL: record.ResponseURL,
				ResponseURLSource: record.ResponseURLSource,
			},
		}
	}
	for i := range attempts {
		sanitizeQueueAttempt(&attempts[i])
	}
	last := &attempts[len(attempts)-1]
	result.UpstreamURL, result.UpstreamTransport = last.UpstreamURL, last.Transport
	result.ResponseURL, result.ResponseURLSource = last.ResponseURL, last.ResponseURLSource
	if last.ResponseURL != "" {
		result.ResponseURLStatus = "observed"
	} else {
		switch record.ResponseURLStatus {
		case "no_response", "unavailable", "not_provided", "connection_reused":
			result.ResponseURLStatus = record.ResponseURLStatus
		}
	}
	if record.UpstreamNextHopStatus == "not_reported" {
		result.UpstreamNextHopStatus = record.UpstreamNextHopStatus
	}
	if last.UpstreamURL != "" {
		scheme, address, _ := strings.Cut(last.UpstreamURL, "://")
		host, path, _ := strings.Cut(address, "/")
		result.UpstreamOrigin = scheme + "://" + host
		result.UpstreamEndpoint = "/" + path
		if last.Method != "" && last.Transport != "websocket" {
			result.UpstreamEndpoint = last.Method + " " + result.UpstreamEndpoint
		}
	}
	return result
}

func sanitizeQueueAttempt(a *coreusage.RequestAttempt) {
	a.UpstreamURL = coreusage.SafeTargetURL(a.UpstreamURL)
	a.ResponseURL = coreusage.SafeTargetURL(a.ResponseURL)
	switch {
	case a.UpstreamURL == "":
		a.Transport = ""
	case strings.HasPrefix(a.UpstreamURL, "ws:") || strings.HasPrefix(a.UpstreamURL, "wss:"):
		a.Transport = "websocket"
	case a.ResponseURLSource == "bridge_final_url" || a.Transport == "websocket_relay":
		a.Transport = "websocket_relay"
	case a.Transport == "":
		a.Transport = "http"
	}
	switch a.ResponseURLSource {
	case "http_response_request_url", "ws_handshake_request_url", "ws_connection_handshake_url", "bridge_final_url":
		if a.ResponseURL == "" {
			a.ResponseURLSource = ""
		}
	default:
		a.ResponseURLSource = ""
	}
}

type queuedUsageDetail struct {
	Measurements []coreusage.Measurement `json:"measurements,omitempty"`
	requestDetail
	queuedUpstream
	AccountingVersion    int                        `json:"accounting_version"`
	TokenBreakdown       coreusage.TokenBreakdown   `json:"token_breakdown"`
	Provider             string                     `json:"provider"`
	ExecutorType         string                     `json:"executor_type"`
	Model                string                     `json:"model"`
	Stream               bool                       `json:"stream"`
	Alias                string                     `json:"alias"`
	Endpoint             string                     `json:"endpoint"`
	AuthType             string                     `json:"auth_type"`
	APIKey               string                     `json:"api_key"`
	RequestID            string                     `json:"request_id"`
	ExecutionID          string                     `json:"execution_id,omitempty"`
	SelectionID          string                     `json:"selection_id,omitempty"`
	TraceID              string                     `json:"trace_id,omitempty"`
	SessionID            string                     `json:"session_id,omitempty"`
	ParentSessionID      string                     `json:"parent_session_id,omitempty"`
	NodeKind             string                     `json:"node_kind,omitempty"`
	IsFork               bool                       `json:"is_fork,omitempty"`
	IsCompaction         bool                       `json:"is_compaction,omitempty"`
	ReasoningEffort      string                     `json:"reasoning_effort"`
	ServiceTier          string                     `json:"service_tier"`
	RequestedServiceTier string                     `json:"requested_service_tier,omitempty"`
	SentServiceTier      string                     `json:"sent_service_tier,omitempty"`
	ResponseServiceTier  string                     `json:"response_service_tier,omitempty"`
	ResponseModel        string                     `json:"response_model,omitempty"`
	ClientModel          string                     `json:"client_model,omitempty"`
	UpstreamModel        string                     `json:"upstream_model,omitempty"`
	ResponseProvider     string                     `json:"response_provider,omitempty"`
	EffectiveServiceTier string                     `json:"effective_service_tier,omitempty"`
	BillingMetadata      *coreusage.BillingMetadata `json:"billing_metadata,omitempty"`
}

type requestDetail struct {
	Timestamp        time.Time           `json:"timestamp"`
	LatencyMs        int64               `json:"latency_ms"`
	TTFTMs           int64               `json:"ttft_ms"`
	Thinking         *coreusage.Thinking `json:"thinking,omitempty"`
	Source           string              `json:"source"`
	AuthIndex        string              `json:"auth_index"`
	AccessTokenHash  string              `json:"access_token_sha256,omitempty"`
	ClientIP         string              `json:"client_ip"`
	ResolvedClientIP string              `json:"resolved_client_ip"`
	XForwardedFor    string              `json:"x_forwarded_for"`
	UserAgent        string              `json:"user_agent"`
	Tokens           tokenStats          `json:"tokens"`
	Failed           bool                `json:"failed"`
	Generate         bool                `json:"generate"`
	Fail             failDetail          `json:"fail"`
	ResponseHeaders  http.Header         `json:"response_headers,omitempty"`
}

type tokenStats struct {
	InputTokens            int64 `json:"input_tokens"`
	OutputTokens           int64 `json:"output_tokens"`
	ReasoningTokens        int64 `json:"reasoning_tokens"`
	CachedTokens           int64 `json:"cached_tokens"`
	CacheReadTokens        int64 `json:"cache_read_tokens"`
	CacheReadTokensPresent bool  `json:"cache_read_tokens_present"`
	CacheCreationTokens    int64 `json:"cache_creation_tokens"`
	TotalTokens            int64 `json:"total_tokens"`
}

type failDetail struct {
	StatusCode      int            `json:"status_code"`
	Body            string         `json:"body"`
	Code            string         `json:"code,omitempty"`
	CredentialScope bool           `json:"credential_scope,omitempty"`
	RetryAfter      *time.Duration `json:"retry_after_ns,omitempty"`
	StateOnly       bool           `json:"state_only,omitempty"`
}

func resolveFail(ctx context.Context, record coreusage.Record, failed bool) failDetail {
	fail := failDetail{
		StatusCode:      record.Fail.StatusCode,
		Body:            record.Fail.Body,
		CredentialScope: record.Fail.CredentialScope,
		RetryAfter:      record.Fail.RetryAfter,
		StateOnly:       record.Fail.StateOnly,
	}
	if !failed {
		return failDetail{StatusCode: 200}
	}
	if fail.StatusCode <= 0 {
		fail.StatusCode = internallogging.GetResponseStatus(ctx)
	}
	if fail.StatusCode <= 0 {
		fail.StatusCode = 500
	}
	switch record.Fail.Code {
	case coreusage.FailureRequestScopedCode, coreusage.FailureStreamTruncatedCode, coreusage.FailureForceCooldownCode:
		fail.Code = record.Fail.Code
	default:
		code := gjson.Get(fail.Body, "error.code").String()
		if code == "" {
			code = gjson.Get(fail.Body, "code").String()
		}
		switch code {
		case "context_length_exceeded", "invalid_request_error", "insufficient_quota", "rate_limit_exceeded",
			"credential_quota", "transient_rate_limit", coreusage.FailureRequestScopedCode,
			coreusage.FailureStreamTruncatedCode, "content_policy_violation", "model_not_found", "server_error":
			fail.Code = code
		}
	}
	return fail
}

func resolveSuccess(ctx context.Context) bool {
	status := internallogging.GetResponseStatus(ctx)
	if status == 0 {
		return true
	}
	return status < httpStatusBadRequest
}

func resolveEndpoint(ctx context.Context) string {
	endpoint, _, _ := strings.Cut(internallogging.GetEndpoint(ctx), "?")
	endpoint, _, _ = strings.Cut(endpoint, "#")
	return strings.TrimSpace(endpoint)
}

const httpStatusBadRequest = 400
