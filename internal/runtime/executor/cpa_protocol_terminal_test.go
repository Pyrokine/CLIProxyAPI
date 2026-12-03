package executor

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
)

func TestCPAProtocolCodexBillingExhaustionBeforePayload(t *testing.T) {
	ctx := util.WithRoundTripper(
		t.Context(), proxyTestRoundTripper(
			func(req *http.Request) (*http.Response, error) {
				body := "data: {\"type\":\"response.created\",\"response\":{\"id\":\"fixture\"}}\n\n" +
					"data: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":" +
					"\"credit_balance_exhausted\",\"message\":\"fixture\"}}}\n\n"
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"text/event-stream"}},
					Body:       io.NopCloser(strings.NewReader(body)),
				}, nil
			},
		),
	)
	auth := &cliproxyauth.Auth{
		Provider:   "codex",
		Attributes: map[string]string{"base_url": "https://fixture.invalid", "api_key": "fixture"},
	}
	result, err := newCodexExecutor(
		&config.Config{},
	).ExecuteStream(
		ctx, auth, cliproxyexecutor.Request{
			Model: "gpt-5", Payload: []byte(
				`{"input":"hello"}`),
		}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse, Stream: true},
	)
	if err != nil {
		t.Fatal(err)
	}
	first, ok := <-result.Chunks
	if !ok || len(first.Payload) != 0 || first.Err == nil {
		t.Fatalf("billing exhaustion emitted an initial payload: %+v", first)
	}
	var disposition cliproxyexecutor.ExecutionDispositionError
	if statusErrCode(first.Err) != http.StatusTooManyRequests || !errors.As(first.Err, &disposition) ||
		disposition.ExecutionDisposition().EffectScope != cliproxyexecutor.StateEffectScopeCredential ||
		disposition.ExecutionDisposition().RetryDirective != cliproxyexecutor.RetryDirectiveNextAuth {
		t.Fatalf("unexpected billing error and retry policy: %+v", first.Err)
	}
	for chunk := range result.Chunks {
		t.Fatalf("unexpected event after billing error: %+v", chunk)
	}
}

func TestCPAProtocolKimiChatEOFOnlyCompletesFinishedChoice(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		wantError  bool
	}{
		{"truncated", "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"partial\"}}]}\n\n", true},
		{"finished", "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n", false},
		{"named error", "event: error\ndata: {\"error\":{\"message\":\"fixture upstream error\"}}\n\n", true},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				ctx := util.WithRoundTripper(
					t.Context(),
					kimiTokenRoundTripper(
						func(req *http.Request) (*http.Response, error) {
							return &http.Response{
								StatusCode: http.StatusOK,
								Header:     http.Header{"Content-Type": {"text/event-stream"}},
								Body:       io.NopCloser(strings.NewReader(tc.body)),
							}, nil
						},
					),
				)
				auth := &cliproxyauth.Auth{Provider: "kimi", Metadata: map[string]any{"access_token": "fixture"}}
				result, err := NewKimiExecutor(
					&config.Config{},
				).ExecuteStream(
					ctx, auth, cliproxyexecutor.Request{
						Model:   "kimi-k3",
						Payload: []byte(`{"messages":[{"role":"user","content":"hello"}]}`),
					},
					cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI, Stream: true},
				)
				if err != nil {
					t.Fatal(err)
				}
				var streamErr error
				for chunk := range result.Chunks {
					if chunk.Err != nil {
						streamErr = chunk.Err
					}
				}
				if (streamErr != nil) != tc.wantError {
					t.Fatalf("stream error = %v, want error %v", streamErr, tc.wantError)
				}
			},
		)
	}
}

func TestCPAProtocolKimiChatCancellationRequiresDeliveredFinish(t *testing.T) {
	for _, tc := range []struct {
		name, choices string
		readErr       error
		wantFailure   bool
	}{
		{"finish delivered then canceled", `[{"index":0,"finish_reason":"stop"}]`, nil, false},
		{"unfinished choice then canceled", `[{"index":0,"finish_reason":null}]`, nil, true},
		{
			"another choice still active", `[{"index":0,"finish_reason":"stop"},{"index":1,` +
				`"finish_reason":null}]`, nil, true,
		},
		{"read error after finish", `[{"index":0,"finish_reason":"stop"}]`, io.ErrUnexpectedEOF, true},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				ctx, events := xaiOutcomeContext(t)
				ctx, cancel := context.WithCancel(ctx)
				defer cancel()
				wire := "data: " + `{"choices":` + tc.choices + `,"usage":{"prompt_tokens":` +
					`7,"completion_tokens":3,"total_tokens":10}}` + "\n\n"
				ctx = util.WithRoundTripper(
					ctx, kimiTokenRoundTripper(
						func(req *http.Request) (*http.Response, error) {
							resp := xaiOutcomeHTTPResponse(req, wire)
							if tc.readErr != nil {
								resp.Body = &errorAfterFirstLineBody{
									reader: bytes.NewReader([]byte(wire)), err: tc.readErr,
								}
							} else {
								resp.Body = &cancelThenEOFBody{
									reader: strings.NewReader(wire),
									ctx:    ctx, started: make(chan struct{}),
								}
							}
							return resp, nil
						},
					),
				)
				auth := &cliproxyauth.Auth{Provider: "kimi", Metadata: map[string]any{"access_token": "fixture"}}
				req := cliproxyexecutor.Request{
					Model:   "kimi-k3",
					Payload: []byte(`{"messages":[{"role":"user","content":"hello"}]}`),
				}
				result, err := NewKimiExecutor(&config.Config{}).ExecuteStream(
					ctx, auth, req,
					cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI, Stream: true},
				)
				if err != nil {
					t.Fatal(err)
				}
				for chunk := range result.Chunks {
					if len(chunk.Payload) > 0 && tc.readErr == nil {
						cancel()
					}
				}
				records := events()
				if len(records) != 1 || records[0].Failed != tc.wantFailure || records[0].Completed == tc.wantFailure ||
					records[0].Detail.TotalTokens != 10 {
					t.Fatalf("unexpected usage after stream ended: %+v", records)
				}
			},
		)
	}
}

func TestCPAProtocolMetaDonePreservesIncompleteStatus(t *testing.T) {
	payload := []byte(
		"event: response.done\ndata: {\"type\":\"response.done\",\"response\":{\"status\":\"incomplete\"}}\n\n",
	)
	reporter := newUsageReporter(t.Context(), NewMetaExecutor(&config.Config{}), "fixture", nil)
	out, err := metaCompletedEvent(payload, nil, reporter, &streamUsageBuffer{})
	if err != nil || gjson.GetBytes(out, "type").String() != "response.incomplete" {
		t.Fatalf("unexpected Meta terminal result: %s, %v", out, err)
	}
}

func TestCPAProtocolSummarizeErrorBodyRedactsCredentials(t *testing.T) {
	for _, test := range []struct{ contentType, raw, want string }{
		{
			"application/json", `{"error":{"message":"rejected ya29.fixture-credentials at ` +
				`?plt=fixture&usable=1"}}`, "rejected [REDACTED] at ?plt=[REDACTED]&usable=1",
		},
		{"text/html", `<html><title>Invalid 1//fixture-more</title></html>`, "Invalid [REDACTED]"},
		{"text/plain", `blocked sk-fixture-0123456789`, "blocked [REDACTED]"},
	} {
		if got := summarizeErrorBody(test.contentType, []byte(test.raw)); got != test.want {
			t.Errorf("%s summary = %q, want %q", test.contentType, got, test.want)
		}
	}
	if got := util.MaskSensitiveHeaderValue("Copilot-Session-Token", "fixture-session"); got != "[REDACTED]" {
		t.Errorf("Copilot session header was not fully masked")
	}
}

func TestCPAProtocolCodexPreludeReleasesAtBudget(t *testing.T) {
	var prelude codexStreamPrelude
	for range 48 {
		if !prelude.hold(2, [][]byte{[]byte("x")}) {
			t.Fatal("prelude filled before frame limit")
		}
	}
	if prelude.hold(2, nil) {
		t.Fatal("prelude allowed over 48 frames")
	}
	out := make(chan cliproxyexecutor.StreamChunk, 48)
	if !prelude.flush(context.Background(), out) || len(out) != 48 || prelude.hold(0, nil) {
		t.Fatal("prelude did not release all frames exactly once")
	}
	var oversized codexStreamPrelude
	if oversized.hold(1<<20, [][]byte{[]byte("x")}) {
		t.Fatal("prelude exceeded its byte cap")
	}
}
