package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/quota"
	"github.com/tidwall/gjson"
)

func TestQuotaClaudeQueryStatusEvidence(t *testing.T) {
	for _, tc := range []struct {
		code   int
		body   string
		status quota.Status
		issue  string
	}{
		{429, `{"error":{"message":"account_banned private-text"}}`, quota.StatusError, quota.QueryRateLimited},
		{
			403, `{"error":{"type":"permission_error","message":"account_banned"}}`,
			quota.StatusError, quota.QueryAccessDenied,
		},
		{429, `{"error":{"model":"one","code":"usage_limit_reached"}}`, quota.StatusError, quota.QueryRateLimited},
		{403, `{"error":{"code":"account_banned"}}`, quota.StatusBanned, ""},
		{429, `{"error":{"type":"insufficient_quota"}}`, quota.StatusQuotaExceeded, ""},
	} {
		calls := 0
		call := func(_ context.Context, req quota.APICallRequest) (*quota.APICallResponse, error) {
			calls++
			if req.URL != claudeUsageURL {
				t.Errorf("unexpected request: %q", req.URL)
			}
			return &quota.APICallResponse{
				StatusCode: tc.code, Body: []byte(tc.body), Header: http.Header{"Retry-After": {"123"}},
			}, nil
		}
		fetch := func(ctx context.Context, entry *quota.Entry) (quota.FetchResult, error) {
			return fetchClaudeQuotaResultContext(ctx, call, entry.AuthIndex)
		}
		s := quota.NewSchedulerWithResult(quota.DefaultConfig(), fetch)
		s.Register("a", quota.TypeClaude, "index")
		start := time.Now()
		s.RefreshNow(nil)
		entry := s.GetStatus().Credentials["claude::a"]
		if calls != 1 || entry.Status != tc.status || entry.QueryIssue != tc.issue ||
			strings.Contains(entry.Error, "private-text") ||
			entry.RetryAt == nil || entry.RetryAt.Before(start.Add(123*time.Second)) ||
			entry.RetryAt.After(time.Now().Add(123*time.Second)) {
			t.Fatalf("query %d: calls=%d entry=%+v", tc.code, calls, entry)
		}
	}
}

func TestQuotaAntigravityCompletesOnlyMatchingGeminiWindows(t *testing.T) {
	const first = `{"groups":[{"id":"gemini","buckets":[
		{"id":"gemini-weekly","window":"weekly","remainingFraction":0}]}],"opaque":9007199254740993}`
	const second = `{"groups":[{"id":"gemini","buckets":[
		{"id":"gemini-5h","window":"5h","remainingFraction":0.77},
		{"id":"gemini-weekly","window":"weekly","remainingFraction":1}]}]}`
	const other = `{"groups":[{"id":"argon","buckets":[
		{"id":"argon-weekly","window":"weekly","remainingFraction":1}]}]}`
	for _, tc := range []struct {
		name, primary, fallback string
		calls                   int
		partial                 bool
	}{
		{"split pool", first, second, 3, false},
		{"other pool", first, other, 4, true},
		{"weekly only", other, other, 2, false},
		{"already complete", second, first, 2, false},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				calls := 0
				call := func(_ context.Context, req quota.APICallRequest) (*quota.APICallResponse, error) {
					calls++
					body := tc.fallback
					if req.URL == antigravityLoadCodeAssistURL {
						body = `{"paidTier":{"id":"tier"}}`
					} else if calls == 1 {
						body = tc.primary
					}
					return &quota.APICallResponse{StatusCode: 200, Body: []byte(body)}, nil
				}
				result, err := fetchAntigravityQuotaResultContext(t.Context(), call, "index", "test")
				if err != nil || calls != tc.calls || (result.Completeness == quota.FetchPartial) != tc.partial {
					t.Fatalf("calls=%d result=%+v error=%v", calls, result, err)
				}
				root := gjson.ParseBytes(result.Data)
				if tc.primary == first && (root.Get("quota.opaque").Raw != "9007199254740993" ||
					root.Get("quota.groups.0.buckets.0.remainingFraction").Raw != "0") {
					t.Fatalf("primary changed: %s", result.Data)
				}
				if tc.partial && (root.Get("missing_gemini_windows.0").String() != "5h" ||
					root.Get("quota.groups.0.buckets.#").Int() != 1) {
					t.Fatalf("missing became zero: %s", result.Data)
				}
				if tc.name == "split pool" && (root.Get("quota.groups.0.buckets.#").Int() != 2 ||
					root.Get("quota.groups.0.buckets.1.remainingFraction").Float() != 0.77) {
					t.Fatalf("wrong merge: %s", result.Data)
				}
			},
		)
	}
}

func TestQuotaXAIUnifiedBillingOmitsLegacyMonthlyQuery(t *testing.T) {
	for _, raw := range []string{``, `,"creditUsagePercent":0`, `,"creditUsagePercent":92`} {
		calls := 0
		call := func(_ context.Context, req quota.APICallRequest) (*quota.APICallResponse, error) {
			calls++
			if req.URL != xaiBillingCreditsURL {
				t.Fatalf("unexpected call: %s", req.URL)
			}
			body := `{"config":{"isUnifiedBillingUser":true,"currentPeriod":{"type":"weekly"},
				"monthlyLimit":{"val":599},"used":{"val":689}` + raw + `}}`
			return &quota.APICallResponse{StatusCode: 200, Body: []byte(body)}, nil
		}
		result, err := fetchXAIQuotaResultContext(t.Context(), call, "fixture")
		if err != nil {
			t.Fatalf("calls=%d error=%v", calls, err)
		}
		var payload xaiQuotaPayload
		if calls != 1 || json.Unmarshal(result.Data, &payload) != nil ||
			!payload.Normalized.UnifiedBilling ||
			payload.Normalized.MonthlyLimit != nil || payload.Normalized.Remaining != nil ||
			(payload.Normalized.UsagePercent == nil) != (raw == "") {
			t.Fatalf("calls=%d data=%s", calls, result.Data)
		}
	}
}
