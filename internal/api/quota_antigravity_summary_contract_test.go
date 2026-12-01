package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/quota"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	"github.com/tidwall/gjson"
)

func TestAntigravityQuotaProjectIDUsesReadOnlyProviderScopedAuth(t *testing.T) {
	for _, test := range []struct {
		name       string
		provider   string
		metadata   map[string]any
		attributes map[string]string
		want       string
	}{
		{
			name: "metadata", provider: "antigravity", metadata: map[string]any{"project_id": " project-meta "},
			want: "project-meta",
		},
		{
			name: "metadata alias", provider: "antigravity", metadata: map[string]any{"projectId": "project-alias"},
			want: "project-alias",
		},
		{
			name: "attributes", provider: "antigravity",
			attributes: map[string]string{"project_id": " project-attribute "}, want: "project-attribute",
		},
		{
			name: "virtual project", provider: "antigravity",
			attributes: map[string]string{"gemini_virtual_project": "virtual-project"}, want: "virtual-project",
		},
		{
			name: "blank metadata", provider: "antigravity", metadata: map[string]any{"project_id": " "},
			attributes: map[string]string{"project_id": "attribute"}, want: "attribute",
		},
		{
			name: "non-string metadata", provider: "antigravity", metadata: map[string]any{"project_id": 42},
			attributes: map[string]string{"project_id": "attribute"}, want: "attribute",
		},
		{
			name: "metadata precedence", provider: "antigravity", metadata: map[string]any{"project_id": "meta"},
			attributes: map[string]string{"project_id": "attribute"}, want: "meta",
		},
		{name: "missing field", provider: "antigravity"},
		{name: "other provider", provider: "codex", metadata: map[string]any{"project_id": "foreign"}},
	} {
		t.Run(
			test.name, func(t *testing.T) {
				manager := coreauth.NewManager(nil, nil, nil)
				auth, err := manager.Register(
					t.Context(), &coreauth.Auth{
						ID: "fixture-project", Provider: test.provider, Metadata: test.metadata,
						Attributes: test.attributes,
					},
				)
				if err != nil {
					t.Fatal(err)
				}
				before := manager.List()
				if got := antigravityQuotaProjectID(manager, auth.Index); got != test.want {
					t.Errorf("project=%q, want %q", got, test.want)
				}
				if !reflect.DeepEqual(before, manager.List()) {
					t.Fatal("project lookup mutated auth state")
				}
				if got := antigravityQuotaProjectID(manager, "missing-index"); got != "" {
					t.Errorf("missing target returned %q", got)
				}
			},
		)
	}
	if got := antigravityQuotaProjectID(nil, "index"); got != "" {
		t.Errorf("nil manager returned %q", got)
	}
}

func TestAntigravitySummaryHTTPPreservesGroupedWindowsAndPartialTier(t *testing.T) {
	const grouped = `{"groups":[{"displayName":"Models","description":"Shared limits","buck` +
		`ets":[{"bucketId":"weekly-id","window":"weekly","displayName":"Weekly"` +
		`,"remainingFraction":0,"resetTime":"2026-11-13T00:00:00Z"},{"bucket_id` +
		`":"five-id","window":"5h","remaining_fraction":0.75,"reset_time":"2026` +
		`-11-06T05:00:00Z"}]}],"opaque_integer":9007199254740993}`
	const flat = `{"buckets":[{"modelId":"model","remainingFraction":0.5}]}`
	for _, test := range []struct {
		name      string
		firstBody string
		firstCode int
		quotaBody string
		badTier   bool
		wantCalls int
	}{
		{name: "grouped", quotaBody: grouped, wantCalls: 2},
		{
			name: "secondary after HTTP error", firstCode: http.StatusServiceUnavailable, quotaBody: grouped,
			wantCalls: 3,
		},
		{name: "secondary after invalid schema", firstBody: `{"groups":{}}`, quotaBody: grouped, wantCalls: 3},
		{name: "secondary after invalid JSON", firstBody: `{invalid`, quotaBody: grouped, wantCalls: 3},
		{name: "secondary after empty grouped response", firstBody: `{"groups":[]}`, quotaBody: grouped, wantCalls: 3},
		{
			name: "secondary after unusable buckets",
			firstBody: (`{"groups":[{"buckets":[{}, {"remainingFraction":"unknown"}, {"remainingFraction":-1}, {` +
				`"remainingFraction":1.01}]}]}`),
			quotaBody: grouped, wantCalls: 3,
		},
		{name: "legacy flat response", quotaBody: flat, wantCalls: 2},
		{
			name: "legacy zero quota", quotaBody: `{"buckets":[{"modelId":"model","remaining_fraction":"0"}]}`,
			wantCalls: 2,
		},
		{name: "invalid optional tier", quotaBody: grouped, badTier: true, wantCalls: 2},
	} {
		t.Run(
			test.name, func(t *testing.T) {
				calls := 0
				server := httptest.NewServer(
					http.HandlerFunc(
						func(w http.ResponseWriter, r *http.Request) {
							calls++
							if r.Method != http.MethodPost {
								t.Errorf("method=%s", r.Method)
							}
							if r.URL.Path == "/v1internal:loadCodeAssist" {
								if test.badTier {
									_, _ = io.WriteString(w, `{invalid`)
								} else {
									_, _ = io.WriteString(w, `{"paidTier":{"id":"g1-ultra-tier","name":"Ultra"}}`)
								}
								return
							}
							if r.URL.Path != "/v1internal:retrieveUserQuotaSummary" {
								t.Errorf("unexpected quota path %s", r.URL.Path)
							}
							var body map[string]string
							if err := json.NewDecoder(r.Body).Decode(&body); err != nil ||
								body["project"] != `fixture-"project` {
								t.Errorf("project request = %v, error=%v", body, err)
							}
							if r.Header.Get("X-Test-Upstream-Host") == "daily-cloudcode-pa.googleapis.com" {
								if test.firstCode != 0 {
									w.WriteHeader(test.firstCode)
									return
								}
								if test.firstBody != "" {
									_, _ = io.WriteString(w, test.firstBody)
									return
								}
							}
							_, _ = io.WriteString(w, test.quotaBody)
						},
					),
				)
				defer server.Close()
				apiCall := func(ctx context.Context, request quota.APICallRequest) (*quota.APICallResponse, error) {
					if request.AuthIndex != "fixture-auth" || request.Header["Authorization"] != "Bearer $TOKEN$" {
						t.Errorf("auth binding or token placeholder changed")
					}
					original, err := url.Parse(request.URL)
					if err != nil {
						return nil, err
					}
					req, err := http.NewRequestWithContext(
						ctx, request.Method, server.URL+original.Path, strings.NewReader(request.Data),
					)
					if err != nil {
						return nil, err
					}
					req.Header.Set("X-Test-Upstream-Host", original.Host)
					response, err := server.Client().Do(req)
					if err != nil {
						return nil, err
					}
					defer func(closeResource func() error) {
						if err := closeResource(); err != nil {
							t.Errorf("close quota fixture response: %v", err)
						}
					}(response.Body.Close)
					body, err := io.ReadAll(response.Body)
					return &quota.APICallResponse{
						StatusCode: response.StatusCode, Header: response.Header, Body: body,
					}, err
				}
				result, err := fetchAntigravityQuotaResultContext(
					t.Context(), apiCall, "fixture-auth", `fixture-"project`,
				)
				if err != nil || calls != test.wantCalls {
					t.Fatalf("calls=%d, error=%v", calls, err)
				}
				var payload map[string]json.RawMessage
				if err := json.Unmarshal(result.Data, &payload); err != nil {
					t.Fatal(err)
				}
				if string(payload["quota"]) != test.quotaBody || len(payload["server_time_offset_ms"]) == 0 {
					t.Fatalf("quota body or server-time metadata changed: %s", result.Data)
				}
				if test.badTier {
					if result.Completeness != quota.FetchPartial || result.PartialError == "" ||
						len(payload["codeAssist"]) != 0 {
						t.Fatalf("optional tier failure discarded quota or hid partial state: %+v", result)
					}
				} else if result.Completeness != quota.FetchComplete || len(payload["codeAssist"]) == 0 {
					t.Fatalf("complete snapshot lost tier: %+v", result)
				}
			},
		)
	}
}

func TestAntigravitySummaryMissingProjectCancellationAndPriorityStatus(t *testing.T) {
	calls := 0
	apiCall := func(context.Context, quota.APICallRequest) (*quota.APICallResponse, error) {
		calls++
		status := http.StatusServiceUnavailable
		if calls == 1 {
			status = http.StatusForbidden
		}
		return &quota.APICallResponse{StatusCode: status}, nil
	}
	if _, err := fetchAntigravityQuotaResultContext(t.Context(), apiCall, "fixture-auth"); err == nil || calls != 0 {
		t.Fatalf("missing project made %d requests, error=%v", calls, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := fetchAntigravityQuotaResultContext(ctx, apiCall, "fixture-auth", "project"); !errors.Is(
		err, context.Canceled,
	) || calls != 0 {
		t.Fatalf("cancelled request made %d calls, error=%v", calls, err)
	}
	if _, err := fetchAntigravityQuotaResultContext(
		t.Context(), apiCall, "fixture-auth", "project",
	); err == nil || !strings.Contains(err.Error(), "403") || calls != 3 {
		t.Fatalf("priority failure/candidate count changed: calls=%d, error=%v", calls, err)
	}
}

func antigravityVerificationFixture(url string) string {
	return fmt.Sprintf(
		`{"error":{"code":403,"status":"PERMISSION_DENIED","message":"synthetic-private-message",`+
			`"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"VALIDATION_REQUIRED",`+
			`"metadata":{"validation_url":%q,"validation_url_link_text":"synthetic-private-label"}}]}}`, url,
	)
}

func TestAntigravityQuotaVerificationRequiresTypedDetailsAndExactLink(t *testing.T) {
	const officialURL = "https://accounts.google.com/signin/continue"
	valid := antigravityVerificationFixture(officialURL)
	for _, test := range []struct {
		name   string
		status int
		body   string
		want   quota.AntigravityVerification
	}{
		{"official", http.StatusForbidden, valid, quota.AntigravityVerificationWithLink},
		{
			"camel case", http.StatusForbidden, strings.Replace(valid, `"validation_url":`, `"validationUrl":`, 1),
			quota.AntigravityVerificationWithLink,
		},
		{
			"without link", http.StatusForbidden, antigravityVerificationFixture(""),
			quota.AntigravityVerificationRequired,
		},
		{
			"query", http.StatusForbidden,
			antigravityVerificationFixture(officialURL + "?continue=https://example.invalid"),
			quota.AntigravityVerificationRequired,
		},
		{
			"fragment", http.StatusForbidden, antigravityVerificationFixture(officialURL + "#private"),
			quota.AntigravityVerificationRequired,
		},
		{
			"authority", http.StatusForbidden,
			antigravityVerificationFixture("https://user@accounts.google.com/signin/continue"),
			quota.AntigravityVerificationRequired,
		},
		{
			"other path", http.StatusForbidden,
			antigravityVerificationFixture("https://accounts.google.com/o/oauth2/v2/auth"),
			quota.AntigravityVerificationRequired,
		},
		{
			"unrelated detail link", http.StatusForbidden, `{"error":{"details":[` +
				`{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"VALIDATION_REQUIRED"},` +
				`{"metadata":{"validation_url":"` + officialURL + `"}}]}}`, quota.AntigravityVerificationRequired,
		},
		{"url alone", http.StatusForbidden, strings.Replace(valid, "VALIDATION_REQUIRED", "TOS_VIOLATION", 1), 0},
		{"message alone", http.StatusForbidden, `{"error":{"message":"VALIDATION_REQUIRED"}}`, 0},
		{"untyped reason", http.StatusForbidden, `{"error":{"details":[{"reason":"VALIDATION_REQUIRED"}]}}`, 0},
		{
			"details object", http.StatusForbidden,
			`{"error":{"details":{"@type":"type.googleapis.com/google.rpc.ErrorInfo",` +
				`"reason":"VALIDATION_REQUIRED"}}}`, 0,
		},
		{"invalid JSON", http.StatusForbidden, valid + " trailing", 0},
		{"other HTTP status", http.StatusNotFound, valid, 0},
	} {
		t.Run(
			test.name, func(t *testing.T) {
				got := antigravityQuotaVerification(
					&quota.APICallResponse{
						StatusCode: test.status, Body: []byte(test.body),
					},
				)
				if got != test.want {
					t.Fatalf("verification = %v, want %v", got, test.want)
				}
			},
		)
	}
}

func TestAntigravityQuotaVerificationThroughManagementStatus(t *testing.T) {
	t.Setenv("MANAGEMENT_PASSWORD", "test-management-password")
	const quotaData = ((`{"groups":[{"displayName":"retained-usage","buckets":[{` +
		`"window":"weekly","remainingFraction":0}]}],`) +
		`"opaque_integer":9007199254740993}`)
	const otherAuth = "other-synthetic-account"
	phase, calls := "success", 0
	var accountIndex string
	previous := http.DefaultTransport
	http.DefaultTransport = managementPanelRoundTripper(
		func(req *http.Request) (*http.Response, error) {
			if req.URL.Hostname() != "127.0.0.1" || req.URL.Path != "/v0/management/api-call" {
				return nil, errors.New("unexpected synthetic transport target")
			}
			var call quota.APICallRequest
			if err := json.NewDecoder(req.Body).Decode(&call); err != nil {
				return nil, err
			}
			if accountIndex == "" || call.AuthIndex != accountIndex ||
				call.Header["Authorization"] != "Bearer $TOKEN$" || call.Method != http.MethodPost {
				return nil, errors.New("quota request lost its credential binding")
			}
			calls++
			status, body := http.StatusOK, quotaData
			switch call.URL {
			case antigravityLoadCodeAssistURL:
				if phase == "empty" {
					t.Error("requested auxiliary tier without a usable quota summary")
				}
				body = `{"paidTier":{"id":"fixture-tier"}}`
				if phase == "partial" {
					status, body = http.StatusForbidden, antigravityVerificationFixture(
						quota.AntigravityVerificationURL+"?private=1",
					)
				}
			case antigravityQuotaURLs[0], antigravityQuotaURLs[1], antigravityQuotaURLs[2]:
				switch {
				case phase == "empty":
					body = `{"groups":[]}`
				case phase == "challenge" || phase == "alternate" && call.URL == antigravityQuotaURLs[0]:
					status, body = http.StatusForbidden, antigravityVerificationFixture(
						quota.AntigravityVerificationURL,
					)
				case phase == "ordinary":
					status, body = http.StatusForbidden,
						`{"error":{"message":"VALIDATION_REQUIRED synthetic-private-message"}}`
				}
			default:
				return nil, errors.New("unexpected synthetic provider path")
			}
			wire := fmt.Sprintf(`{"status_code":%d,"body":%q}`, status, body)
			return &http.Response{
				StatusCode: http.StatusOK, Header: make(http.Header),
				Body: io.NopCloser(strings.NewReader(wire)), Request: req,
			}, nil
		},
	)
	t.Cleanup(func() { http.DefaultTransport = previous })
	server := newTestServer(t)
	manager := server.handlers.AuthManager
	register := func(id string) *coreauth.Auth {
		t.Helper()
		auth, err := manager.Register(
			t.Context(), &coreauth.Auth{
				ID: id, FileName: id + ".json", Provider: "antigravity", Status: coreauth.StatusActive,
				Metadata: map[string]any{"project_id": "synthetic-project"},
			},
		)
		if err != nil {
			t.Fatal(err)
		}
		return auth
	}
	account := register("synthetic-account")
	other := register(otherAuth)
	if got := registerAuthManagerForQuota(server.quotaScheduler, manager); got != 2 {
		t.Fatalf("registered %d synthetic accounts, want 2", got)
	}
	accountIndex = account.EnsureIndex()
	otherIndex := other.EnsureIndex()
	otherKey := quota.BindingEntryKey(quota.TypeAntigravity, other.FileName, otherIndex)
	targets, missing := server.quotaScheduler.ResolveRefreshTargets([]string{account.FileName})
	if len(targets) != 1 || len(missing) != 0 || targets[0].AuthIndex != accountIndex {
		t.Fatalf("unexpected quota target: %v, missing = %v", targets, missing)
	}
	read := func(authorized bool) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/v0/management/quota/status", nil)
		req.RemoteAddr = "127.0.0.1:12345"
		if authorized {
			req.Header.Set("Authorization", "Bearer test-management-password")
		}
		response := httptest.NewRecorder()
		server.engine.ServeHTTP(response, req)
		return response
	}
	for _, test := range []struct {
		phase, status, freshness, code, url string
		calls                               int
	}{
		{"success", "success", "fresh", "", "", 2},
		{"empty", "error", "stale", "", "", 3},
		{"challenge", "banned", "stale", "VALIDATION_REQUIRED", "https://accounts.google.com/signin/continue", 3},
		{"ordinary", "banned", "stale", "", "", 3},
		{"alternate", "success", "fresh", "", "", 3},
		{"partial", "success", "partial", "VALIDATION_REQUIRED", "", 2},
	} {
		phase, calls = test.phase, 0
		result := server.quotaScheduler.RefreshTarget(t.Context(), targets[0])
		if phase == "empty" && result.Outcome != quota.RefreshOutcomeFailed {
			t.Fatalf("empty summaries returned %v, want a failed refresh", result)
		}
		response := read(true)
		body := response.Body.Bytes()
		if calls != test.calls || response.Code != http.StatusOK ||
			!strings.Contains(response.Header().Get("Cache-Control"), "no-store") {
			t.Fatalf("%s: refresh %v, calls %d, management HTTP status %d", phase, result, calls, response.Code)
		}
		entries := gjson.GetBytes(body, "credentials").Map()
		entry, otherEntry := entries[targets[0].EntryKey], entries[otherKey]
		if entry.Get("auth_index").String() != accountIndex || otherEntry.Get("auth_index").String() != otherIndex ||
			entry.Get("status").String() != test.status || entry.Get("freshness").String() != test.freshness ||
			entry.Get("antigravity_verification.code").String() != test.code ||
			entry.Get("antigravity_verification.url").String() != test.url ||
			otherEntry.Get("antigravity_verification").Exists() ||
			entry.Get("data.quota").Raw != quotaData || strings.Contains(string(body), "synthetic-private") ||
			strings.Contains(string(body), "private=1") {
			t.Fatalf("%s: unexpected redacted status: %s", phase, body)
		}
		if phase == "challenge" {
			denied := read(false)
			if denied.Code != http.StatusUnauthorized || strings.Contains(
				denied.Body.String(), "antigravity_verification",
			) {
				t.Fatalf("unauthenticated response: %d %s", denied.Code, denied.Body.String())
			}
		}
	}

	// Update the credential before the scheduler sees the replacement.
	account.Metadata = map[string]any{"project_id": "different-synthetic-project"}
	updated, err := manager.Update(t.Context(), account)
	if err != nil || updated == nil || updated.EnsureIndex() != accountIndex {
		t.Fatalf("failed to replace the same synthetic credential index: %v", err)
	}
	response := read(true)
	body := response.Body.String()
	if response.Code != http.StatusOK || strings.Contains(body, "antigravity_verification") ||
		!strings.Contains(body, "retained-usage") {
		t.Fatalf("the replaced credential exposed old verification or lost quota: %d %s", response.Code, body)
	}
	registerAuthManagerForQuota(server.quotaScheduler, manager)
	stale := server.quotaScheduler.RefreshTarget(t.Context(), targets[0])
	if stale.Outcome != quota.RefreshOutcomeInconclusive {
		t.Fatalf("the old target was not rejected after replacement: %v", stale)
	}
}
