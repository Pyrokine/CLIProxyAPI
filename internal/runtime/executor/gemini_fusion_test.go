package executor

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
)

func TestGeminiFusionStreamUsesStructuredFilterAndRealEOFRules(t *testing.T) {
	const promptBlock = `data: {"promptFeedback":{"blockReason":"SAFETY","blockReasonMessage":"private detail"}}` +
		"\n\n"
	const candidateFilter = `data: {"candidates":[{"finishReason":"SAFETY"}]}` + "\n\n"
	const usage = `data: {"usageMetadata":{"promptTokenCount":7,"totalTokenCount":7}}` + "\n\n"
	const stop = `data: {"candidates":[{"finishReason":"STOP"}]}` + "\n\n"
	const content = `data: {"candidates":[{"content":{"parts":[{"text":"visible"}]}}]}` + "\n\n"
	readFailure := errors.New("synthetic body read failure")
	for _, tc := range []struct {
		name, wire  string
		status      int
		filter      bool
		readFailure bool
	}{
		{"prompt block", promptBlock + usage, http.StatusBadRequest, false, false},
		{
			"candidate block before prompt block", candidateFilter + promptBlock + usage,
			http.StatusBadRequest, false, false,
		},
		{"empty terminal", usage + stop, http.StatusBadGateway, false, false},
		{"filter before usage and later stop", candidateFilter + usage + stop, 0, true, false},
		{"read error before filter delivery", candidateFilter + usage, 0, false, true},
		{"truncated after output", content + usage, http.StatusBadGateway, false, false},
	} {
		for _, provider := range []string{"gemini", "vertex"} {
			t.Run(
				provider+"/"+tc.name, func(t *testing.T) {
					ctx, records := xaiOutcomeContext(t)
					ctx = util.WithRoundTripper(
						ctx, xaiOutcomeTransport(
							func(r *http.Request) (*http.Response, error) {
								response := xaiOutcomeHTTPResponse(r, tc.wire)
								response.Header.Set("Content-Type", "text/event-stream")
								if tc.readFailure {
									response.Body = &errorAfterFirstLineBody{
										reader: bytes.NewReader([]byte(tc.wire)), err: readFailure,
									}
								}
								return response, nil
							},
						),
					)
					var exec cliproxyauth.ProviderExecutor = NewGeminiExecutor(&config.Config{})
					if provider == "vertex" {
						exec = NewGeminiVertexExecutor(&config.Config{})
					}
					result, err := exec.ExecuteStream(
						ctx, &cliproxyauth.Auth{
							ID: t.Name(), Provider: provider, Attributes: map[string]string{
								"api_key": "synthetic", "base_url": "https://gemini.synthetic.invalid",
							},
						}, cliproxyexecutor.Request{
							Model:   "gemini-2.5-flash",
							Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"fixture"}]}]}`),
						},
						cliproxyexecutor.Options{
							SourceFormat: sdktranslator.FormatGemini, ResponseFormat: sdktranslator.FormatGemini,
						},
					)
					if err != nil {
						t.Fatal(err)
					}
					var output strings.Builder
					for chunk := range result.Chunks {
						output.Write(chunk.Payload)
						if chunk.Err != nil {
							err = chunk.Err
						}
					}
					if testExecutorStatusCode(err) != tc.status || (tc.readFailure != errors.Is(err, readFailure)) ||
						strings.Count(
							output.String(), `"SAFETY"`,
						) != map[bool]int{true: 1}[tc.filter] || strings.Contains(output.String(), `"STOP"`) ||
						strings.Contains(output.String(), "private detail") {
						t.Fatalf("error=%v downstream=%q", err, output.String())
					}
					if tc.name == "truncated after output" {
						var truncated interface{ IsStreamTruncated() bool }
						if !errors.As(err, &truncated) || !truncated.IsStreamTruncated() {
							t.Fatal(err)
						}
					}
					observed := records()
					if len(observed) != 1 || observed[0].Failed != (err != nil) || observed[0].Detail.TotalTokens != 7 {
						t.Fatalf("usage records=%+v", observed)
					}
				},
			)
		}
	}
}

func TestGeminiFusionInteractionsHTTPErrorRetainsRetryAndReadError(t *testing.T) {
	readErr := errors.New("synthetic response read error")
	for _, stream := range []bool{false, true} {
		t.Run(
			fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
				ctx := util.WithRoundTripper(
					t.Context(), xaiOutcomeTransport(
						func(r *http.Request) (*http.Response, error) {
							return &http.Response{
								Request: r, StatusCode: http.StatusTooManyRequests,
								Header: http.Header{"Retry-After": {"8"}}, Body: &errorAfterFirstLineBody{
									reader: bytes.NewReader(
										[]byte(
											(`{"error":{"code":429,"details":[{"@type":"type.googleapis.com/` +
												`google.rpc.RetryInfo","retryDelay":"2s"}]}}`),
										),
									),
									err: readErr,
								},
							}, nil
						},
					),
				)
				exec := NewGeminiInteractionsExecutor(&config.Config{})
				auth := &cliproxyauth.Auth{
					ID: t.Name(), Provider: "gemini-interactions",
					Attributes: map[string]string{"api_key": "fixture", "base_url": "https://gemini.synthetic.invalid"},
				}
				req := cliproxyexecutor.Request{Model: "gemini-2.5-flash", Payload: []byte(`{"input":"hi"}`)}
				opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatInteractions}
				var err error
				if stream {
					_, err = exec.ExecuteStream(ctx, auth, req, opts)
				} else {
					_, err = exec.Execute(ctx, auth, req, opts)
				}
				var retry interface{ RetryAfter() *time.Duration }
				if !errors.Is(
					err, readErr,
				) || testExecutorStatusCode(err) != http.StatusTooManyRequests || !errors.As(
					err, &retry,
				) || retry.RetryAfter() == nil || *retry.RetryAfter() != 2*time.Second {
					t.Fatalf("structured retry, status or read error lost: %v", err)
				}
			},
		)
	}
}

func TestGeminiFusionCountRequiresAnExplicitInteger(t *testing.T) {
	for _, provider := range []string{"gemini", "vertex"} {
		for _, body := range []string{
			`{"totalTokens":0}`, `{"totalTokens":2.5}`, `{"usageMetadata":{}}`,
			`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED"}}`,
		} {
			t.Run(
				provider+"/"+body, func(t *testing.T) {
					ctx := util.WithRoundTripper(
						t.Context(), xaiOutcomeTransport(
							func(r *http.Request) (*http.Response, error) {
								if !strings.HasSuffix(r.URL.Path, ":countTokens") {
									t.Errorf("unexpected endpoint %s", r.URL)
								}
								return &http.Response{
									StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Request: r,
								}, nil
							},
						),
					)
					var exec cliproxyauth.ProviderExecutor = NewGeminiExecutor(&config.Config{})
					if provider == "vertex" {
						exec = NewGeminiVertexExecutor(&config.Config{})
					}
					result, err := exec.CountTokens(
						ctx, &cliproxyauth.Auth{
							ID: t.Name(), Provider: provider, Attributes: map[string]string{
								"api_key": "synthetic", "base_url": "https://gemini.synthetic.invalid",
							},
						}, cliproxyexecutor.Request{
							Model:   "gemini-2.5-flash",
							Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"fixture"}]}]}`),
						},
						cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini},
					)
					if body == `{"totalTokens":0}` {
						if err != nil || !bytes.Contains(result.Payload, []byte(`"totalTokens":0`)) {
							t.Fatalf("legal zero count: %s %v", result.Payload, err)
						}
					} else if err == nil || len(result.Payload) != 0 {
						t.Fatalf("invalid count succeeded: %s %v", result.Payload, err)
					}
				},
			)
		}
	}
}
