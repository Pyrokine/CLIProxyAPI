package executor

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/auth/antigravity"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/quota"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	exec "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
)

const googleUltraMaxDelay = 45 * 24 * time.Hour

// FetchQuota always fetches a fresh snapshot for the management scheduler.
func (e *GoogleUltraExecutor) FetchQuota(ctx context.Context, auth *coreauth.Auth) (quota.GoogleUltraUsage, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, googleUltraUsageURL, nil)
	if err != nil {
		return quota.GoogleUltraUsage{}, err
	}
	if err := e.PrepareRequest(req, auth); err != nil {
		return quota.GoogleUltraUsage{}, err
	}
	client := newOriginBoundHTTPClient(ctx, e.cfg, auth)
	client.Timeout = 15 * time.Second
	return fetchGoogleUltraUsage(client, req)
}

func fetchGoogleUltraUsage(client *http.Client, request *http.Request) (quota.GoogleUltraUsage, error) {
	resp, err := client.Do(request)
	if err != nil {
		if request.Context().Err() != nil {
			return quota.GoogleUltraUsage{}, request.Context().Err()
		}
		return quota.GoogleUltraUsage{}, errors.New("google-ultra: quota request failed")
	}
	defer closeHTTPResponseBody(resp, "google-ultra: close quota response body")
	if resp.StatusCode != http.StatusOK {
		return quota.GoogleUltraUsage{}, statusErr{
			code: resp.StatusCode,
			msg:  fmt.Sprintf("google-ultra quota returned status %d", resp.StatusCode),
		}
	}
	const limit = 256 << 10
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || len(data) > limit {
		return quota.GoogleUltraUsage{}, errors.New("google-ultra: unreadable or oversized quota response")
	}
	return quota.ParseGoogleUltraUsage(data)
}

type googleUltraAllowance struct {
	sync.Mutex
	value   quota.GoogleUltraUsage
	valid   bool
	expires time.Time
	flight  *googleUltraFlight
}

type googleUltraFlight struct {
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int
	value   quota.GoogleUltraUsage
	valid   bool
}

// Only the monthly 429 path probes usage. Each caller may leave independently.
func (e *GoogleUltraExecutor) probeAllowance(ctx context.Context, auth *coreauth.Auth) (quota.GoogleUltraUsage, bool) {
	if ctx.Err() != nil || auth == nil || e.allowances == nil {
		return quota.GoogleUltraUsage{}, false
	}
	key := sha256.Sum256(fmt.Appendf(nil, "%q:%d:%q", auth.ID, auth.Generation, coreauth.AccessTokenSHA256(auth)))
	entry := e.allowances.GetOrAdd(key, func() *googleUltraAllowance { return new(googleUltraAllowance) })
	entry.Lock()
	if time.Now().Before(entry.expires) {
		defer entry.Unlock()
		return entry.value, entry.valid
	}
	flight := entry.flight
	if flight == nil {
		flightCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		request, err := http.NewRequestWithContext(flightCtx, http.MethodGet, googleUltraUsageURL, nil)
		if err != nil || e.PrepareRequest(request, auth) != nil {
			cancel()
			entry.Unlock()
			return quota.GoogleUltraUsage{}, false
		}
		client := newOriginBoundHTTPClient(ctx, e.cfg, auth)
		flight = &googleUltraFlight{cancel: cancel, done: make(chan struct{})}
		entry.flight = flight
		go entry.fetch(flight, client, request)
	}
	flight.waiters++
	entry.Unlock()
	select {
	case <-flight.done:
		return flight.value, flight.valid && ctx.Err() == nil
	case <-ctx.Done():
		entry.Lock()
		flight.waiters--
		if entry.flight == flight && flight.waiters == 0 {
			entry.flight = nil
			flight.cancel()
		}
		entry.Unlock()
		return quota.GoogleUltraUsage{}, false
	}
}

func (a *googleUltraAllowance) fetch(flight *googleUltraFlight, client *http.Client, req *http.Request) {
	defer flight.cancel()
	defer close(flight.done)
	value, err := fetchGoogleUltraUsage(client, req)
	flight.value, flight.valid = value, err == nil
	a.Lock()
	defer a.Unlock()
	if a.flight != flight {
		return
	}
	a.flight = nil
	now := time.Now()
	if err != nil {
		log.WithError(err).Debug("google-ultra: could not obtain monthly quota reset time")
		if status, ok := errors.AsType[statusErr](err); ok &&
			(status.code == 400 || status.code == 403 || status.code == 404) {
			a.value, a.valid, a.expires = quota.GoogleUltraUsage{}, false, now.Add(30*time.Second)
		}
		return
	}
	a.value, a.valid, a.expires = value, true, now.Add(2*time.Minute)
	if value.ResetTime != nil && value.ResetTime.Before(a.expires) {
		a.expires = *value.ResetTime
	}
}

type googleUltraLimit struct {
	statusErr
	monthly bool
}

func (e googleUltraLimit) IsCredentialScoped() bool { return e.monthly }
func (e googleUltraLimit) Unwrap() error            { return e.statusErr }
func (e googleUltraLimit) ExecutionDisposition() exec.ExecutionDisposition {
	d := e.statusErr.ExecutionDisposition()
	d.EffectScope = exec.StateEffectScopeExactModel
	if e.monthly {
		d.EffectScope = exec.StateEffectScopeCredential
	}
	return d
}

func googleUltraMonthly(message string) bool {
	message = strings.ToLower(message)
	return strings.Contains(message, "monthly") &&
		(strings.Contains(message, "allowance") || strings.Contains(message, "google ai ultra")) &&
		(strings.Contains(message, "reached") || strings.Contains(message, "exhausted") ||
			strings.Contains(message, "exceeded") || strings.Contains(message, "wait for it to reset"))
}

var googleUltraDelayUnit = regexp.MustCompile(`^(\d+)\s+(day|hour|minute|second)s?\b`)

func googleUltraRefreshDelay(message string) *time.Duration {
	_, text, ok := strings.Cut(strings.ToLower(message), "refreshes in ")
	if !ok {
		return nil
	}
	var total time.Duration
	for {
		match := googleUltraDelayUnit.FindStringSubmatch(text)
		if match == nil {
			break
		}
		unit := map[string]time.Duration{
			"day": 24 * time.Hour, "hour": time.Hour, "minute": time.Minute, "second": time.Second,
		}[match[2]]
		count, err := strconv.ParseInt(match[1], 10, 64)
		if err != nil || count > int64((googleUltraMaxDelay-total)/unit) {
			return nil
		}
		total += time.Duration(count) * unit
		text = strings.TrimPrefix(strings.TrimLeft(text[len(match[0]):], ", "), "and ")
	}
	if total <= 0 {
		return nil
	}
	return &total
}

func googleUltraResetDelay(value quota.GoogleUltraUsage) *time.Duration {
	if value.RemainingPercentage != 0 || value.ResetTime == nil {
		return nil
	}
	delay := time.Until(*value.ResetTime)
	if delay <= 0 || delay > googleUltraMaxDelay {
		return nil
	}
	return &delay
}

func (c *googleUltraCall) upstreamError(ctx context.Context, status int, payload []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	rejection := newUpstreamStatusErr(status, payload, c.response.Header)
	if status != http.StatusTooManyRequests || rejection.requestScoped {
		return rejection
	}
	rpc := antigravity.RPCError(payload)
	if nested := gjson.GetBytes(payload, "interaction.error"); nested.IsObject() {
		rpc = nested
		payload = []byte(nested.Raw)
	}
	message := rpc.Get("message").Str
	if rpc.Type == gjson.String {
		message = rpc.Str
	} else if !gjson.ValidBytes(payload) {
		message = string(payload)
	}
	if rejection.retryAfter == nil {
		rejection.retryAfter, _ = parseRetryDelay(payload)
	}
	if rejection.retryAfter == nil {
		rejection.retryAfter = googleUltraRefreshDelay(message)
	}
	limit := googleUltraLimit{statusErr: rejection, monthly: googleUltraMonthly(message)}
	if !limit.monthly || limit.retryAfter != nil {
		return limit
	}
	value, ok := c.executor.probeAllowance(ctx, c.auth)
	if err := ctx.Err(); err != nil {
		return err
	}
	if !ok {
		signals := c.auth.Quota.Signals
		remaining := strings.TrimSpace(strings.TrimSuffix(signals["monthly_quota_remaining_percent"], "%"))
		if remaining != "" {
			if n, err := strconv.ParseFloat(remaining, 64); err != nil || n != 0 {
				return limit
			}
		}
		reset := signals["monthly_quota_reset_at"]
		if reset == "" {
			reset = signals["reset_time"]
		}
		if at, err := time.Parse(time.RFC3339Nano, reset); err == nil {
			value.ResetTime = &at
		}
	}
	limit.retryAfter = googleUltraResetDelay(value)
	return limit
}
