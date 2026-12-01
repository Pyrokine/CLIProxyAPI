package antigravity

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestUpstreamHTTPErrorPreservesStatusCode(t *testing.T) {
	client := &http.Client{
		Transport: roundTripperFunc(
			func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusForbidden,
					Header:     make(http.Header),
					Body: io.NopCloser(
						strings.NewReader(
							`{"error":{"code":403,"message":"permission denied"}}`,
						),
					),
				}, nil
			},
		),
	}
	auth := NewAuth(nil, client)

	tests := map[string]func() error{
		"token exchange": func() error {
			_, err := auth.ExchangeCodeForTokens(context.Background(), "code", "http://localhost/callback")
			return err
		},
		"user info": func() error {
			_, err := auth.FetchUserInfo(context.Background(), "access-token")
			return err
		},
		"project discovery": func() error {
			_, err := auth.FetchProjectID(context.Background(), "access-token")
			return err
		},
		"onboarding": func() error {
			_, err := auth.onboardUser(context.Background(), "access-token", "free-tier")
			return err
		},
	}
	for name, call := range tests {
		t.Run(
			name, func(t *testing.T) {
				err := call()
				if err == nil {
					t.Fatal("expected upstream HTTP error")
				}
				var statusError interface{ StatusCode() int }
				if !errors.As(err, &statusError) {
					t.Fatalf("error type = %T, want status-coded error", err)
				}
				if statusError.StatusCode() != http.StatusForbidden {
					t.Fatalf("status code = %d, want %d", statusError.StatusCode(), http.StatusForbidden)
				}
			},
		)
	}
}

func TestProjectDiscoveryPreservesOperationOutcome(t *testing.T) {
	for _, tc := range []struct {
		name, operation, retryAfter string
		status                      int
		cause                       error
	}{
		{"permission", `{"done":true,"error":{"code":7,"message":"private-fixture"}}`, "", http.StatusForbidden, nil},
		{"quota", `{"done":true,"error":{"status":"RESOURCE_EXHAUSTED"}}`, "17", http.StatusTooManyRequests, nil},
		{"cancelled", `{"done":true,"error":{"code":1}}`, "", 0, context.Canceled},
		{"missing", `{"done":true,"response":{}}`, "", 0, errProjectIDNotFound},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				calls := 0
				client := &http.Client{
					Transport: roundTripperFunc(
						func(*http.Request) (*http.Response, error) {
							calls++
							body := `{}`
							if calls == 2 {
								body = tc.operation
							}
							return &http.Response{
								StatusCode: http.StatusOK,
								Body:       io.NopCloser(strings.NewReader(body)),
								Header:     http.Header{"Retry-After": []string{tc.retryAfter}},
							}, nil
						},
					),
				}
				_, err := NewAuth(nil, client).FetchProjectID(t.Context(), "fixture-token")
				if calls != 2 || err == nil || strings.Contains(err.Error(), "private-fixture") {
					t.Fatalf("project discovery error = %v, calls = %d", err, calls)
				}
				if tc.cause != nil && !errors.Is(err, tc.cause) {
					t.Fatalf("error = %v, want %v", err, tc.cause)
				}
				if tc.status == 0 {
					return
				}
				var httpErr *HTTPStatusError
				if !errors.As(err, &httpErr) || httpErr.StatusCode() != tc.status {
					t.Fatalf("error = %v, want status %d", err, tc.status)
				}
				if delay := httpErr.RetryAfter(); tc.retryAfter != "" && (delay == nil || *delay != 17*time.Second) {
					t.Fatalf("retry hint = %v", delay)
				}
			},
		)
	}
}

func TestAntigravityProjectDenialRetainsOnlyRecognizedAccountAction(t *testing.T) {
	const details = `"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"VALIDATION_REQUIRED"}]`
	for _, tc := range []struct {
		name, body, reason string
		status             int
	}{
		{
			"http", `{"error":{"message":"` + strings.Repeat("测试fixture", 60) + `",` + details + `}}`,
			"VALIDATION_REQUIRED", http.StatusForbidden,
		},
		{
			"completed-operation", `{"done":true,"error":{"code":7,` + details + `}}`, "VALIDATION_REQUIRED",
			http.StatusOK,
		},
		{"untyped", `{"error":{"details":[{"reason":"VALIDATION_REQUIRED"}]}}`, "", http.StatusForbidden},
		{
			"over-limit",
			`{"error":{"message":"` + strings.Repeat("f", antigravityAuthErrorLimit) + `",` + details + `}}`, "",
			http.StatusForbidden,
		},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				body := strings.NewReader(tc.body)
				client := &http.Client{
					Transport: roundTripperFunc(
						func(req *http.Request) (*http.Response, error) {
							if _, ok := req.Context().Deadline(); !ok {
								t.Error("project discovery request did not have a deadline")
							}
							return &http.Response{
								StatusCode: tc.status, Header: http.Header{}, Body: io.NopCloser(body),
							}, nil
						},
					),
				}
				_, err := NewAuth(nil, client).FetchProjectID(t.Context(), "fixture-token")
				var denied *HTTPStatusError
				if !errors.As(
					err, &denied,
				) || denied.StatusCode() != http.StatusForbidden || denied.AccountActionReason() != tc.reason ||
					errors.Is(err, errProjectIDNotFound) || strings.Contains(err.Error(), "测试fixture") {
					t.Fatalf("project denial = %v", err)
				}
				if tc.name == "over-limit" &&
					(len(tc.body)-body.Len() != antigravityAuthErrorLimit+1 || !strings.Contains(
						err.Error(), "details unavailable",
					)) {
					t.Fatalf("oversize denial read %d bytes; error = %v", len(tc.body)-body.Len(), err)
				}
			},
		)
	}
}

func TestAntigravityAuthResponseRejectsOversize(t *testing.T) {
	client := &http.Client{
		Transport: roundTripperFunc(
			func(*http.Request) (*http.Response, error) {
				body := `{"projectId":"fixture","email":"fixture@example.test","access_token":"fixture"}` +
					strings.Repeat(
						" ",
						antigravityAuthResponseLimit,
					)
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
			},
		),
	}
	auth := NewAuth(nil, client)
	_, projectErr := auth.FetchProjectID(t.Context(), "fixture-token")
	_, userErr := auth.FetchUserInfo(t.Context(), "fixture-token")
	_, tokenErr := auth.ExchangeCodeForTokens(t.Context(), "fixture-code", "http://localhost/callback")
	for _, err := range []error{projectErr, userErr, tokenErr} {
		if err == nil || !strings.Contains(err.Error(), "response exceeds") || errors.Is(err, errProjectIDNotFound) {
			t.Errorf("oversized response returned %v", err)
		}
	}
}
