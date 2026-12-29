package usage

import (
	"context"
	"errors"
	"io"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/logging"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
)

// RequestDiagnosis contains no error text, headers or credential identifiers.
type RequestDiagnosis struct {
	FailureSummary
	NotDispatched bool             `json:"not_dispatched,omitempty"`
	ReceivedAt    time.Time        `json:"received_at,omitzero"`
	RoutingMs     *int64           `json:"routing_ms,omitempty"`
	Attempts      []RequestAttempt `json:"attempts,omitempty"`
	Omitted       int              `json:"omitted,omitempty"`
}

type FailureSummary struct {
	Category     string    `json:"category,omitempty"`
	Stage        string    `json:"stage,omitempty"`
	StatusCode   int       `json:"status_code,omitempty"`
	RetryAfterMs *int64    `json:"retry_after_ms,omitempty"`
	RetryAt      time.Time `json:"retry_at,omitzero"`
}

type RequestAttempt struct {
	FailureSummary
	Method            string    `json:"method,omitempty"`
	SentSpeed         string    `json:"sent_speed,omitempty"`
	Provider          string    `json:"provider,omitempty"`
	Model             string    `json:"model,omitempty"`
	Transport         string    `json:"transport,omitempty"`
	Outcome           string    `json:"outcome,omitempty"`
	UpstreamURL       string    `json:"upstream_url,omitempty"`
	ResponseURL       string    `json:"response_url,omitempty"`
	ResponseURLSource string    `json:"response_url_source,omitempty"`
	StartedAt         time.Time `json:"started_at,omitzero"`
	HeadersMs         *int64    `json:"headers_ms,omitempty"`
	FirstOutputMs     *int64    `json:"first_output_ms,omitempty"`
	GenerationMs      *int64    `json:"generation_ms,omitempty"`
	DurationMs        *int64    `json:"duration_ms,omitempty"`
}

func (f *FailureSummary) SetRetryAfter(wait *time.Duration, now time.Time) {
	if wait != nil && *wait >= 0 {
		f.RetryAfterMs = new(wait.Milliseconds())
		f.RetryAt = now.Add(*wait).UTC()
	}
}

func FailureCategory(err error, status int) string {
	var cooldown interface{ IsModelCooldown() bool }
	var timeout interface{ Timeout() bool }
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &timeout) && timeout.Timeout():
		return "timeout"
	case errors.As(err, &cooldown) && cooldown.IsModelCooldown():
		return "cooldown"
	case FailureCodeFromError(err) == FailureStreamTruncatedCode, errors.Is(err, io.EOF):
		return "missing_terminal"
	case errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, io.ErrClosedPipe):
		return "read_error"
	case status == 401:
		return "unauthorized"
	case status == 402:
		return "payment_required"
	case status == 403:
		return "forbidden"
	case status == 408 || status == 504:
		return "timeout"
	case status == 429:
		return "rate_limited"
	case status >= 400 && status < 500:
		return "rejected"
	case status >= 500 && status <= 599:
		return "upstream_error"
	default:
		return "unknown"
	}
}

const maxDiagnosisAttempts = 16

// AppendAttempt retains the most recent attempts, including the final result.
func (d *RequestDiagnosis) AppendAttempt(attempt RequestAttempt) {
	if len(d.Attempts) >= maxDiagnosisAttempts {
		d.Omitted += len(d.Attempts) - maxDiagnosisAttempts + 1
		d.Attempts = d.Attempts[len(d.Attempts)-maxDiagnosisAttempts+1:]
	}
	d.Attempts = append(d.Attempts, attempt)
}

func diagnosisDuration(value *int64) *int64 {
	if value == nil || *value < 0 || *value > (1<<63-1)/int64(time.Millisecond) {
		return nil
	}
	return new(*value)
}

func (f *FailureSummary) normalize() {
	switch f.Category {
	case "", "canceled", "timeout", "cooldown", "read_error", "missing_terminal", "unauthorized",
		"payment_required", "forbidden", "rate_limited", "rejected", "upstream_error", "no_route", "connection",
		"delivery", "unknown":
	default:
		f.Category = "unknown"
	}
	switch f.Stage {
	case "routing", "prepare", "connect", "response", "stream", "delivery":
	default:
		f.Stage = ""
	}
	if f.StatusCode < 100 || f.StatusCode > 599 {
		f.StatusCode = 0
	}
	f.RetryAfterMs = diagnosisDuration(f.RetryAfterMs)
	if f.RetryAfterMs == nil {
		f.RetryAt = time.Time{}
	}
}

var sensitiveTarget = regexp.MustCompile(
	`(?i)[\x00-\x1f\x7f@%?#=;\\]|[\w+-]{80,}|` +
		`(?:^|[^a-z0-9])(?:sk-|dca:|ya29\.|xai-[\w-]{16}|gh[pousr]_|github_pat_|AIza|eyJ[\w-]+\.|xox[baprs]-|1//|` +
		`(?:tokens?|secrets?|credentials?|password|authorization|bearer|` +
		`(?:api[_-]?)?keys?|accounts?|users?)(?:[^a-z0-9]|$))`,
)

// IsSensitiveTarget identifies secrets and private account labels in usage destinations.
func IsSensitiveTarget(value string) bool {
	return sensitiveTarget.MatchString(value)
}

// SafeTargetURL retains the observed protocol, origin and safe endpoint, without user info or query values.
func SafeTargetURL(raw string) string {
	if raw == "" {
		return ""
	}
	raw, _, _ = strings.Cut(raw, "?")
	raw, _, _ = strings.Cut(raw, "#")
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Hostname() == "" || len(u.Host) > 320 || len(u.EscapedPath()) > 1024 ||
		IsSensitiveTarget(u.Host) || IsSensitiveTarget(u.Path) || strings.Contains(u.Path, "://") {
		return ""
	}
	switch u.Scheme {
	case "http", "https", "ws", "wss":
		u.User = nil
		return u.String()
	default:
		return ""
	}
}

// CloneDiagnosis also validates metadata restored from legacy JSON and backups.
func CloneDiagnosis(source *RequestDiagnosis) *RequestDiagnosis {
	if source == nil {
		return nil
	}
	d := *source
	d.normalize()
	d.RoutingMs = diagnosisDuration(d.RoutingMs)
	start := max(0, len(source.Attempts)-maxDiagnosisAttempts)
	d.Omitted = max(0, min(d.Omitted, 1<<31-1)) + start
	d.Attempts = append([]RequestAttempt(nil), source.Attempts[start:]...)
	for i := range d.Attempts {
		a := &d.Attempts[i]
		a.normalize()
		a.Provider = logging.RouteIdentifier(a.Provider, 64)
		a.Model = logging.RouteIdentifier(a.Model, 256)
		a.UpstreamURL = SafeTargetURL(a.UpstreamURL)
		a.ResponseURL = SafeTargetURL(a.ResponseURL)
		if a.ResponseURL == "" {
			a.ResponseURLSource = ""
		}
		switch a.ResponseURLSource {
		case "http_response_request_url", "ws_handshake_request_url", "ws_connection_handshake_url", "bridge_final_url":
		default:
			a.ResponseURLSource = ""
		}
		switch a.Method {
		case "GET", "POST", "PUT", "PATCH", "DELETE", "HEAD":
		default:
			a.Method = ""
		}
		switch a.SentSpeed {
		case "fast", "standard", "ultrafast":
		default:
			a.SentSpeed = ""
		}
		if a.Transport != "http" && a.Transport != "websocket" && a.Transport != "websocket_relay" {
			a.Transport = ""
		}
		if a.Outcome != "completed" && a.Outcome != "failed" {
			a.Outcome = "unknown"
		}
		a.HeadersMs = diagnosisDuration(a.HeadersMs)
		a.FirstOutputMs = diagnosisDuration(a.FirstOutputMs)
		a.GenerationMs = diagnosisDuration(a.GenerationMs)
		a.DurationMs = diagnosisDuration(a.DurationMs)
	}
	d.NotDispatched = d.NotDispatched && len(d.Attempts) == 0 && d.Omitted == 0
	return &d
}

type recordDelivery uint8

const (
	attemptDelivery recordDelivery = iota + 1
	requestDelivery
	accountingDelivery
)

type requestTrackerKey struct{}

// RequestTracker belongs to one handler invocation, never to a reusable session or client request ID.
type RequestTracker struct {
	mu         sync.Mutex
	model      string
	stream     bool
	start      time.Time
	stage      string
	diagnosis  RequestDiagnosis
	pending    *Record
	unreported *RequestAttempt
	dispatched bool
	finished   bool
	final      FailureSummary
}

func WithRequestTracker(ctx context.Context, model string, stream bool) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	// The upgrade timestamp belongs to the whole WebSocket connection, not each message.
	var received time.Time
	if !executor.DownstreamWebsocket(ctx) {
		received = logging.RequestReceivedAt(ctx)
	}
	start := received
	if start.IsZero() {
		start = time.Now()
	}
	return context.WithValue(
		ctx, requestTrackerKey{}, &RequestTracker{
			model: model, stream: stream, stage: "routing", start: start,
			diagnosis: RequestDiagnosis{ReceivedAt: received},
		},
	)
}

func RequestTrackerFromContext(ctx context.Context) *RequestTracker {
	if ctx == nil {
		return nil
	}
	tracker, _ := ctx.Value(requestTrackerKey{}).(*RequestTracker)
	return tracker
}

func (t *RequestTracker) ObserveRoute(event executor.RouteTraceEvent) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	switch event.Action {
	case "attempt.prepare_started", "attempt.prepare_failed", "attempt.intercept_failed", "attempt.model_rejected":
		t.stage = "prepare"
	case "attempt.execute_started", "attempt.execute_retried":
		t.stage = ""
		if !t.dispatched {
			t.diagnosis.RoutingMs = new(max(0, time.Since(t.start).Milliseconds()))
		}
		if t.unreported != nil {
			t.diagnosis.AppendAttempt(*t.unreported)
		}
		t.unreported = &RequestAttempt{Provider: event.Provider, Model: event.TargetModel, StartedAt: time.Now()}
		// The next report can arrive after the handler finishes, for example after image delivery.
		if t.pending != nil {
			if hasMeteredUsage(t.pending) {
				t.pending.delivery = accountingDelivery
			} else {
				t.pending = nil
			}
		}
		t.dispatched = true
	case "attempt.completed":
		if a := t.unreported; a != nil {
			a.Outcome = "completed"
			a.DurationMs = new(time.Since(a.StartedAt).Milliseconds())
		}
	case "attempt.failed":
		if a := t.unreported; a != nil {
			a.Outcome = "failed"
			a.StatusCode = event.HTTPStatus
			a.Category = FailureCategory(nil, event.HTTPStatus)
			a.DurationMs = new(time.Since(a.StartedAt).Milliseconds())
			switch event.DispatchPhase {
			case executor.DispatchPhaseNotSent:
				a.Stage = "prepare"
			case executor.DispatchPhaseResponseStarted:
				a.Stage = "response"
			case executor.DispatchPhaseDownstreamCommitted:
				a.Stage = "delivery"
			}
			if event.RetryAfterMS > 0 && diagnosisDuration(&event.RetryAfterMS) != nil {
				a.SetRetryAfter(new(time.Duration(event.RetryAfterMS)*time.Millisecond), time.Now())
			}
		}
	case "route.selection_failed", "cooldown.wait", "cooldown.failed", "cooldown.completed":
		t.stage = "routing"
	}
}

// ExpectReport lets asynchronous executors supply their own terminal record.
func (t *RequestTracker) ExpectReport() {
	if t != nil {
		t.mu.Lock()
		t.unreported = nil
		t.mu.Unlock()
	}
}

func (t *RequestTracker) AddAttempt(attempt RequestAttempt) {
	if t != nil {
		t.mu.Lock()
		t.diagnosis.AppendAttempt(attempt)
		t.mu.Unlock()
	}
}

func hasMeteredUsage(r *Record) bool {
	if EnsureTokenBreakdownForProvider(r.Detail, r.Provider, r.ExecutorType).TotalTokens > 0 {
		return true
	}
	for _, metadata := range []*BillingMetadata{r.Detail.BillingMetadata, r.BillingMetadata} {
		if metadata != nil {
			for _, charge := range metadata.Charges {
				if charge.Quantity > 0 {
					return true
				}
			}
		}
	}
	return false
}

func (t *RequestTracker) capture(record *Record) *Record {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.unreported = nil
	if record.Diagnosis == nil {
		return nil
	}
	t.dispatched = true
	pending := cloneRecord(*record)
	for _, attempt := range pending.Diagnosis.Attempts {
		t.diagnosis.AppendAttempt(attempt)
	}
	t.diagnosis.Omitted += pending.Diagnosis.Omitted
	record.delivery = attemptDelivery
	pending.Fail.Body = ""
	if t.finished {
		// Image handlers and stream producers can acknowledge delivery after the handler returns.
		t.finalize(&pending)
		pending.delivery = requestDelivery
		return &pending
	}
	prior := t.pending
	t.pending = &pending
	if prior != nil && hasMeteredUsage(prior) {
		// Independent billable calls must keep their own provider, price and reservation.
		prior.delivery = accountingDelivery
		return prior
	}
	return nil
}

func (t *RequestTracker) finalize(record *Record) {
	d := t.diagnosis
	if record.Diagnosis != nil {
		d.FailureSummary = record.Diagnosis.FailureSummary
	}
	if t.final.Category != "" {
		interrupted := t.final.Category == "canceled" || t.final.Category == "timeout"
		if interrupted && t.stage != "" {
			t.final.Stage = t.stage
		}
		if !record.Failed || d.Category == "" || t.final.Category == "cooldown" || len(d.Attempts) == 0 ||
			interrupted && (t.stage != "" || t.final.Category != d.Category) {
			d.FailureSummary = t.final
		} else if t.final.RetryAfterMs != nil {
			d.RetryAfterMs, d.RetryAt = t.final.RetryAfterMs, t.final.RetryAt
		}
		record.Failed, record.Completed = true, false
	}
	record.TotalDurationMs = max(record.TotalDurationMs, time.Since(t.start).Milliseconds())
	record.TimeToFirstByteMs = 0
	if len(d.Attempts) > 0 {
		last := d.Attempts[len(d.Attempts)-1]
		if last.FirstOutputMs != nil && !last.StartedAt.IsZero() {
			record.TimeToFirstByteMs = max(0, last.StartedAt.Sub(t.start).Milliseconds()) + *last.FirstOutputMs
		}
	}
	record.Diagnosis = CloneDiagnosis(&d)
}

func (t *RequestTracker) recordWithoutReport(ctx context.Context) *Record {
	model := logging.RouteIdentifier(t.model, 256)
	r := &Record{
		RequestedAt: t.start, Model: model, ClientModel: model, Stream: t.stream,
		APIKey: APIKeyIdentityFromContext(ctx), Generate: new(false),
	}
	a := t.unreported
	if a == nil {
		t.diagnosis.NotDispatched = true
		t.final.Stage = t.stage
		if t.stage == "routing" && (t.final.Category == "unknown" || t.final.Category == "upstream_error") {
			t.final.Category = "no_route"
		}
		return r
	}
	r.Provider = logging.RouteIdentifier(a.Provider, 64)
	if a.Outcome == "completed" {
		r.Completed = true
		r.Generate = new(GenerateFromContext(ctx))
	} else if t.final.Category != "cooldown" {
		a.Outcome = "failed"
		if t.final.Category == "unknown" && a.Category != "" {
			t.final.Category = a.Category
		}
		if t.final.StatusCode == 0 {
			t.final.StatusCode = a.StatusCode
		}
		if t.final.RetryAfterMs == nil {
			t.final.RetryAfterMs, t.final.RetryAt = a.RetryAfterMs, a.RetryAt
		}
		t.final.Stage = a.Stage
		a.FailureSummary = t.final
	}
	t.diagnosis.AppendAttempt(*a)
	return r
}

// Finish publishes one request to statistics while external usage plugins retain each provider result.
func (t *RequestTracker) Finish(ctx context.Context, failure FailureSummary) {
	if t == nil {
		return
	}
	t.mu.Lock()
	if t.finished {
		t.mu.Unlock()
		return
	}
	t.finished = true
	failure.normalize()
	t.final = failure
	record := t.pending
	t.pending = nil
	var prior *Record
	if record != nil && record.delivery == accountingDelivery {
		prior, record = record, nil
	}
	if !t.dispatched && failure.Category != "" ||
		t.unreported != nil && (failure.Category != "" || t.unreported.Outcome == "completed") {
		record = t.recordWithoutReport(ctx)
	}
	if record != nil {
		t.finalize(record)
		record.delivery = requestDelivery
	}
	t.mu.Unlock()
	if prior != nil {
		_ = PublishRecord(context.WithoutCancel(ctx), *prior)
	}
	if record != nil {
		_ = PublishRecord(context.WithoutCancel(ctx), *record)
	}
}
