package executor

import (
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor/helps"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
)

func TestClaudePayloadDefaultRespectsExplicitTokenBudget(t *testing.T) {
	exec := NewClaudeExecutor(
		&config.Config{
			Payload: config.PayloadConfig{
				Default: []config.PayloadRule{
					{
						Models: []config.PayloadModelRule{{Name: "*"}}, Params: map[string]any{"max_tokens": 888},
					},
				},
			},
		},
	)
	auth := &cliproxyauth.Auth{Provider: "claude", Attributes: map[string]string{"api_key": "synthetic"}}
	for _, tc := range []struct {
		from sdktranslator.Format
		body string
		want int64
	}{
		{sdktranslator.FormatOpenAI, `{"messages":[{"role":"user","content":"hello"}]}`, 888},
		{
			sdktranslator.FormatOpenAI, `{"messages":[{"role":"user","content":"hello"}],"max_completion_tokens":456}`,
			456,
		},
		{sdktranslator.FormatOpenAIResponse, `{"input":"hello"}`, 888},
		{sdktranslator.FormatOpenAIResponse, `{"input":"hello","max_output_tokens":456}`, 456},
		{sdktranslator.FormatGemini, `{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}`, 888},
		{
			sdktranslator.FormatGemini,
			`{"contents":[{"role":"user","parts":[{"text":"hello"}]}],"generationConfig":{"maxOutputTokens":456}}`, 456,
		},
		{sdktranslator.FormatClaude, `{"messages":[{"role":"user","content":"hello"}],"max_tokens":456}`, 456},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(
				fmt.Sprintf("%s/%d/stream=%t", tc.from, tc.want, stream), func(t *testing.T) {
					prepared, err := exec.prepareClaudeRequest(
						t.Context(), auth,
						cliproxyexecutor.Request{Model: "claude-sonnet-4-6", Payload: []byte(tc.body)},
						cliproxyexecutor.Options{SourceFormat: tc.from}, stream,
					)
					if err != nil {
						t.Fatal(err)
					}
					raw, err := io.ReadAll(prepared.httpReq.Body)
					_ = prepared.httpReq.Body.Close()
					if got := gjson.GetBytes(raw, "max_tokens").Int(); err != nil || got != tc.want {
						t.Fatalf("upstream max_tokens = %d, want %d, err=%v", got, tc.want, err)
					}
				},
			)
		}
	}
}

func TestClaudePreservedThinkingBindingUsesWireModelAndPayloadRules(t *testing.T) {
	redacted := base64.StdEncoding.EncodeToString([]byte("synthetic"))
	history := `"messages":[{"role":"user","content":"first"},{"role":"assistant","content":[` +
		`{"type":"redacted_thinking","data":"` + redacted + `"},{"type":"text","text":"answer"}]},` +
		`{"role":"user","content":"next"}]`
	for _, tt := range []struct {
		name, model, base, thinking, wantMode, wantBinding string
		filter                                             bool
	}{
		{name: "Fable 5.2 default", model: "claude-fable-5-2", wantMode: "adaptive", wantBinding: "drop_block"},
		{name: "Opus 5.6 default", model: "claude-opus-5-6", wantMode: "adaptive", wantBinding: "drop_block"},
		{name: "Sonnet 5.6 default", model: "claude-sonnet-5-6", wantMode: "adaptive", wantBinding: "drop_block"},
		{
			name: "native policy", model: "claude-opus-5-5",
			thinking: `,"thinking":{"type":"adaptive","block_binding":{"prefix_mismatch_behavior":"error"}}`,
			wantMode: "adaptive", wantBinding: "error",
		},
		{
			name: "Sonnet between tools", model: "claude-sonnet-5-5", thinking: `,"thinking":{"type":"disabled"}`,
			wantMode: "between_tools",
		},
		{name: "operator filter", model: "claude-fable-5-2", filter: true},
		{name: "custom endpoint", model: "claude-fable-5-2", base: "https://synthetic.invalid"},
	} {
		t.Run(
			tt.name, func(t *testing.T) {
				cfg := &config.Config{}
				if tt.filter {
					cfg.Payload.Filter = []config.PayloadFilterRule{
						{
							Models: []config.PayloadModelRule{{Name: "*"}}, Params: []string{"thinking"},
						},
					}
				}
				exec := NewClaudeExecutor(cfg)
				auth := &cliproxyauth.Auth{
					Provider: "claude", Attributes: map[string]string{"api_key": "synthetic", "base_url": tt.base},
				}
				req := cliproxyexecutor.Request{
					Model: tt.model, Payload: []byte(`{"max_tokens":128,` + history + tt.thinking + `}`),
				}
				opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude}
				assertRequest := func(upstream *http.Request) {
					t.Helper()
					body, err := io.ReadAll(upstream.Body)
					_ = upstream.Body.Close()
					if err != nil {
						t.Fatal(err)
					}
					if got := gjson.GetBytes(body, "thinking.type").String(); got != tt.wantMode {
						t.Errorf("thinking mode = %q, want %q", got, tt.wantMode)
					}
					if got := gjson.GetBytes(
						body, "thinking.block_binding.prefix_mismatch_behavior",
					).String(); got != tt.wantBinding {
						t.Errorf("binding policy = %q, want %q", got, tt.wantBinding)
					}
					betas := strings.Join(helps.HeaderValuesCaseInsensitive(upstream.Header, "Anthropic-Beta"), ",")
					if tt.wantBinding != "" && !containsTrimmedString(
						strings.Split(betas, ","), claudeThinkingBindingBeta,
					) {
						t.Error("request carrying a binding policy omitted the binding beta")
					}
				}
				for _, stream := range []bool{false, true} {
					prepared, err := exec.prepareClaudeRequest(t.Context(), auth, req, opts, stream)
					if err != nil {
						t.Fatal(err)
					}
					assertRequest(prepared.httpReq)
				}
				if tt.base != "" {
					return
				}
				countCalls := 0
				ctx := util.WithRoundTripper(
					t.Context(), proxyTestRoundTripper(
						func(r *http.Request) (*http.Response, error) {
							countCalls++
							if r.URL.Path != "/v1/messages/count_tokens" {
								t.Errorf("unexpected count endpoint %q", r.URL.Path)
							}
							assertRequest(r)
							return &http.Response{
								Request: r, StatusCode: http.StatusOK, Header: http.Header{},
								Body: io.NopCloser(strings.NewReader(`{"input_tokens":4}`)),
							}, nil
						},
					),
				)
				if _, err := exec.CountTokens(ctx, auth, req, opts); err != nil || countCalls != 1 {
					t.Fatalf("upstream count requests = %d, error = %v", countCalls, err)
				}
			},
		)
	}
}

func TestClaudeClosesResponseOnceWhenDecoderSetupFails(t *testing.T) {
	exec := NewClaudeExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{Provider: "claude", Attributes: map[string]string{"api_key": "synthetic"}}
	req := cliproxyexecutor.Request{
		Model:   "claude-sonnet-4-6",
		Payload: []byte(`{"max_tokens":128,"messages":[{"role":"user","content":"fixture"}]}`),
	}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude}
	for _, path := range []string{"messages", "count_tokens"} {
		for _, status := range []int{http.StatusOK, http.StatusBadRequest} {
			t.Run(
				fmt.Sprintf("%s/%d", path, status), func(t *testing.T) {
					body := &claudeDecodeTrackingBody{Reader: strings.NewReader("")}
					ctx := util.WithRoundTripper(
						t.Context(), proxyTestRoundTripper(
							func(r *http.Request) (*http.Response, error) {
								return &http.Response{
									Request: r, StatusCode: status, Body: body,
									Header: http.Header{"Content-Encoding": {"unsupported-fixture"}},
								}, nil
							},
						),
					)
					var err error
					if path == "count_tokens" {
						_, err = exec.CountTokens(ctx, auth, req, opts)
					} else {
						_, err = exec.Execute(ctx, auth, req, opts)
					}
					if err == nil || !strings.Contains(
						err.Error(), "unsupported content encoding",
					) || body.closeCount != 1 {
						t.Fatalf("response body closed %d times, error = %v", body.closeCount, err)
					}
				},
			)
		}
	}
}

func TestClaudeMinuteThrottleKeepsQuotaWindowsDistinct(t *testing.T) {
	body := []byte(
		(`{"error":{"type":"rate_limit_error","message":"This request would exceed the requests per minute rate ` +
			`limit. Please try again later."}}`),
	)
	for _, quota := range []bool{false, true} {
		headers := http.Header{}
		headers.Set("Retry-After", "2")
		headers.Set("Anthropic-Ratelimit-Unified-Reset", strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10))
		if quota {
			headers.Set("Anthropic-Ratelimit-Unified-Status", "rejected")
		}
		ordinary := claudeRateLimitErrorFrom(
			classifyClaudeUpstreamError(
				http.StatusTooManyRequests, body, false, headers,
			),
		)
		fastErr := newClaudeFastDirectResponseError(
			&http.Response{StatusCode: http.StatusTooManyRequests, Header: headers}, body, false,
		)
		fast, ok := errors.AsType[*claudeFastDirectResponseError](fastErr)
		if !ok {
			t.Fatalf("fast response error = %T, want *claudeFastDirectResponseError", fastErr)
		}
		for _, result := range []*claudeRateLimitError{ordinary, fast.rateLimit} {
			if result == nil || result.retryAfter == nil {
				t.Fatal("missing retry schedule")
			}
			if (*result.retryAfter > time.Minute) != quota || result.IsCredentialScoped() != quota {
				t.Fatalf(
					"quota=%t: delay=%v, credential scope=%t", quota, *result.retryAfter, result.IsCredentialScoped(),
				)
			}
		}
	}
}
