package quota

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// FetchError contains only the operation and verified response metadata, never the provider body.
type FetchError struct {
	Operation   string
	HTTPStatus  int
	RetryAt     time.Time
	Restriction Status
}

func (e *FetchError) Error() string {
	return fmt.Sprintf("%s returned status %d", e.Operation, e.HTTPStatus)
}

func (r *APICallResponse) Failure(operation string, observedAt time.Time) *FetchError {
	err := &FetchError{Operation: operation, HTTPStatus: r.StatusCode}
	for name, values := range r.Header {
		if !strings.EqualFold(name, "Retry-After") {
			continue
		}
		for _, raw := range values {
			value := strings.TrimSpace(raw)
			deadline, parseErr := http.ParseTime(value)
			if parseErr != nil {
				seconds, parseErr := strconv.ParseUint(value, 10, 64)
				if parseErr != nil || seconds > uint64(MaxRefreshIntervalSeconds) {
					continue
				}
				deadline = observedAt.Add(time.Duration(seconds) * time.Second)
			}
			if deadline.After(observedAt) && deadline.After(err.RetryAt) {
				err.RetryAt = deadline.UTC()
			}
		}
	}
	return err
}

const (
	QueryRateLimited  = "rate_limited"
	QueryAccessDenied = "access_denied"
	QueryUnauthorized = "unauthorized"
)

func classifyError(err error) (Status, string, time.Time) {
	var failure *FetchError
	if !errors.As(err, &failure) {
		var coded interface{ StatusCode() int }
		if !errors.As(err, &coded) {
			return StatusError, "", time.Time{}
		}
		failure = &FetchError{HTTPStatus: coded.StatusCode()}
	}
	if failure.Restriction == StatusBanned || failure.Restriction == StatusQuotaExceeded {
		return failure.Restriction, "", failure.RetryAt
	}
	switch failure.HTTPStatus {
	case http.StatusTooManyRequests:
		return StatusError, QueryRateLimited, failure.RetryAt
	case http.StatusForbidden:
		return StatusError, QueryAccessDenied, failure.RetryAt
	case http.StatusUnauthorized:
		return StatusError, QueryUnauthorized, failure.RetryAt
	case http.StatusPaymentRequired:
		return StatusQuotaExceeded, "", failure.RetryAt
	}
	return StatusError, "", failure.RetryAt
}

// Old schedulers persisted a ban on the HTTP status alone. Leave unrelated bans untouched.
func restoreQueryIssue(state *EntryState) {
	if state.Status != StatusBanned || state.QueryIssue != "" || state.VerifiedRestriction {
		return
	}
	for _, operation := range []string{
		"claude usage", "codex usage", "gemini quota", "kimi usage", "antigravity quota", "xai weekly credits",
	} {
		switch state.Error {
		case operation + " returned status 429":
			state.QueryIssue = QueryRateLimited
		case operation + " returned status 403":
			state.QueryIssue = QueryAccessDenied
		default:
			continue
		}
		state.Status = StatusError
		if state.QueryIssue == QueryAccessDenied {
			state.NextRefresh, state.RetryAt = nil, nil
		}
		state.StateRevision++
		return
	}
}

func restrictionReason(disabled bool, status Status, issue string) string {
	switch {
	case disabled:
		return "disabled"
	case status == StatusBanned || status == StatusQuotaExceeded:
		return string(status)
	case issue == QueryAccessDenied || issue == QueryUnauthorized:
		return issue
	}
	return ""
}

func (e *Entry) skipReasonLocked(bulk bool, now time.Time) string {
	if e.QueryIssue == QueryRateLimited && e.RetryAt != nil && now.Before(*e.RetryAt) {
		return QueryRateLimited
	}
	if bulk {
		return restrictionReason(e.Disabled, e.Status, e.QueryIssue)
	}
	return ""
}

// SetBulkRefreshGuard checks live routing restrictions after a queued target gets a worker.
func (s *Scheduler) SetBulkRefreshGuard(guard func(RefreshTarget) string) {
	s.mu.Lock()
	s.bulkRefreshGuard = guard
	s.mu.Unlock()
}
