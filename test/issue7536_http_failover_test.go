package test

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestIssue7536GoogleHTTPKeepsUncertainAndRejectedResultsTerminal(t *testing.T) {
	for _, tc := range []struct {
		name, body, mediaType, wantMessage string
		status, wantStatus                 int
		transportErr                       error
	}{
		{
			name: "signature-only truncated stream", status: http.StatusOK, mediaType: "text/event-stream",
			body: "data: " + `{"candidates":[{"content":{"parts":[{"thought":true,` +
				`"thoughtSignature":"opaque-provider-fixture"}]}}]}` + "\n\n",
			wantStatus: http.StatusBadGateway, wantMessage: "before a terminal frame",
		},
		{
			name: "visible text before truncation", status: http.StatusOK, mediaType: "text/event-stream",
			body:       "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"partial answer\"}]}}]}\n\n",
			wantStatus: http.StatusOK, wantMessage: "event: error",
		},
		{
			name: "accepted business rejection", status: http.StatusOK, mediaType: "text/event-stream",
			body: "data: " + `{"error":{"code":400,"status":"INVALID_ARGUMENT",` +
				`"message":"fixture input rejected"}}` + "\n\n",
			wantStatus: http.StatusBadRequest, wantMessage: "fixture input rejected",
		},
		{
			name: "request rejected without retry", status: http.StatusBadRequest, mediaType: "application/json",
			body:       `{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"fixture request rejected"}}`,
			wantStatus: http.StatusBadRequest, wantMessage: "fixture request rejected",
		},
		{name: "unknown dispatch outcome", transportErr: io.ErrUnexpectedEOF},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				rec, hosts := sendGoogleFixture(
					t, t.Context(), "gemini", "/v1/messages", true, func(r *http.Request) (*http.Response, error) {
						if tc.transportErr != nil {
							return nil, tc.transportErr
						}
						return fixtureHTTPResponse(r, tc.status, tc.mediaType, tc.body), nil
					},
				)
				body := rec.Body.String()
				if strings.Join(hosts, ",") != "primary.invalid" ||
					(tc.wantStatus == 0 && rec.Code < 400) || (tc.wantStatus != 0 && rec.Code != tc.wantStatus) ||
					!strings.Contains(body, tc.wantMessage) || strings.Contains(body, "event: message_stop") ||
					strings.Contains(body, "alternate delivery") {
					t.Fatalf("HTTP=%d upstream=%v body=%s", rec.Code, hosts, body)
				}
			},
		)
	}

	t.Run(
		"completed tool call", func(t *testing.T) {
			const wire = "data: " + `{"candidates":[{"content":{"parts":[` +
				`{"functionCall":{"name":"lookup","args":{"item":"fixture"}}}]},"finishReason":"STOP"}],` +
				`"usageMetadata":{"promptTokenCount":2,"candidatesTokenCount":2,"totalTokenCount":4}}` + "\n\n"
			rec, hosts := sendGoogleFixture(
				t, t.Context(), "gemini", "/v1/messages", true, func(r *http.Request) (*http.Response, error) {
					return fixtureHTTPResponse(r, http.StatusOK, "text/event-stream", wire), nil
				},
			)
			body := rec.Body.String()
			if rec.Code != http.StatusOK || strings.Join(hosts, ",") != "primary.invalid" ||
				!strings.Contains(body, `"stop_reason":"tool_use"`) || strings.Count(
				body, "event: message_stop",
			) != 1 ||
				strings.Contains(body, "event: error") {
				t.Fatalf("HTTP=%d upstream=%v body=%s", rec.Code, hosts, body)
			}
		},
	)

	t.Run(
		"caller cancellation", func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			rec, hosts := sendGoogleFixture(
				t, ctx, "gemini", "/v1/messages", true, func(r *http.Request) (*http.Response, error) {
					cancel()
					<-r.Context().Done()
					return nil, r.Context().Err()
				},
			)
			if strings.Join(hosts, ",") != "primary.invalid" || strings.Contains(
				rec.Body.String(), "event: message_stop",
			) {
				t.Fatalf("HTTP=%d upstream=%v body=%s", rec.Code, hosts, rec.Body)
			}
		},
	)
}
