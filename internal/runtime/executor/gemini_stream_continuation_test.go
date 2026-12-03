package executor

import (
	"context"
	"errors"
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

func TestGeminiFamilyStreamContinuation(t *testing.T) {
	const first = `{"candidates":[{"content":{"parts":[{"text":"first fragment"}]},"finishReason":" cOnTiNuAtIoN "}],` +
		`"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":2,"totalTokenCount":5}}`
	const last = `{"candidates":[{"content":{"parts":[{"text":"last fragment"}]},"finishReason":"STOP"}],` +
		`"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":4,"totalTokenCount":7}}`
	type streamExecutor interface {
		ExecuteStream(context.Context, *cliproxyauth.Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (
			*cliproxyexecutor.StreamResult, error,
		)
	}
	cfg := &config.Config{}
	for _, provider := range []struct {
		name, mediaType string
		exec            streamExecutor
		native          sdktranslator.Format
	}{
		{"gemini", "text/event-stream", NewGeminiExecutor(cfg), sdktranslator.FormatGemini},
		{"vertex", "text/event-stream", NewGeminiVertexExecutor(cfg), sdktranslator.FormatGemini},
		{"vertex", "application/json", NewGeminiVertexExecutor(cfg), sdktranslator.FormatGemini},
		{"antigravity", "text/event-stream", NewAntigravityExecutor(cfg), sdktranslator.FormatAntigravity},
	} {
		for _, format := range []sdktranslator.Format{
			sdktranslator.FormatOpenAIResponse, sdktranslator.FormatClaude, provider.native,
		} {
			for _, ending := range []string{"eof", "stop", "cancel"} {
				t.Run(
					provider.name+"/"+provider.mediaType+"/"+format.String()+"/"+ending, func(t *testing.T) {
						ctx, records := xaiOutcomeContext(t)
						ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
						defer cancel()
						acknowledge := provider.name == "antigravity" && format == sdktranslator.FormatOpenAIResponse
						if acknowledge {
							ctx = cliproxyexecutor.WithStreamDeliveryAcknowledgement(ctx)
						}
						frame := func(payload string) string {
							if provider.name == "antigravity" {
								payload = `{"response":` + payload + `}`
							}
							if provider.mediaType == "text/event-stream" {
								return "data: " + payload + "\n\n"
							}
							return payload + "\n"
						}
						wire := frame(first)
						if ending == "stop" {
							wire += frame(last)
						}
						var upstreamCalls int
						ctx = util.WithRoundTripper(
							ctx, geminiInteractionsRoundTripper(
								func(req *http.Request) (*http.Response, error) {
									upstreamCalls++
									var body = io.NopCloser(strings.NewReader(wire))
									if ending == "cancel" {
										body = &cancelThenEOFBody{
											reader: strings.NewReader(wire), ctx: req.Context(),
											started: make(chan struct{}),
										}
									}
									return &http.Response{
										StatusCode: http.StatusOK,
										Header:     http.Header{"Content-Type": {provider.mediaType}},
										Body:       body, Request: req,
									}, nil
								},
							),
						)
						auth := &cliproxyauth.Auth{
							ID: t.Name(), Provider: provider.name,
							Attributes: map[string]string{
								"api_key": "fixture", "base_url": "https://gemini.fixture.invalid",
							},
							Metadata: map[string]any{
								"access_token": "fixture", "project_id": "fixture-project",
								"expired": time.Now().Add(time.Hour).Format(time.RFC3339),
							},
						}
						var request string
						const contents = `{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}`
						switch format {
						case sdktranslator.FormatOpenAIResponse:
							request = `{"input":"hello"}`
						case sdktranslator.FormatClaude:
							request = `{"messages":[{"role":"user","content":"hello"}],"max_tokens":16}`
						case sdktranslator.FormatAntigravity:
							request = `{"request":` + contents + `}`
						default:
							request = contents
						}
						result, err := provider.exec.ExecuteStream(
							ctx, auth, cliproxyexecutor.Request{
								Model: "gemini-2.5-pro", Payload: []byte(request),
							}, cliproxyexecutor.Options{SourceFormat: format, Stream: true},
						)
						if err != nil {
							t.Fatal(err)
						}
						var output strings.Builder
						acknowledgements := 0
						for chunk := range result.Chunks {
							output.Write(chunk.Payload)
							if chunk.Err != nil {
								err = chunk.Err
							}
							if chunk.Terminal {
								acknowledgements++
								chunk.Acknowledge(nil)
							}
							if ending == "cancel" && strings.Contains(string(chunk.Payload), "first fragment") {
								cancel()
							}
						}
						text := output.String()
						terminal := `"finishReason":"STOP"`
						switch format {
						case sdktranslator.FormatOpenAIResponse:
							terminal = `"type":"response.completed"`
						case sdktranslator.FormatClaude:
							terminal = `"type":"message_stop"`
						}
						wantSuccess := ending == "stop"
						if upstreamCalls != 1 || !strings.Contains(text, "first fragment") ||
							strings.Contains(text, "cOnTiNuAtIoN") != (format == provider.native) ||
							strings.Contains(text, `"type":"response.failed"`) ||
							strings.Contains(text, `"type":"response.incomplete"`) ||
							!wantSuccess && strings.Contains(text, "[DONE]") {
							t.Fatalf(
								"continuation altered delivery: calls=%d error=%v output=%s", upstreamCalls, err, text,
							)
						}
						wantTerminals, wantAcks, wantTokens := 0, 0, int64(5)
						if wantSuccess {
							wantTerminals, wantTokens = 1, 7
							if acknowledge {
								wantAcks = 1
							}
							if err != nil || !strings.Contains(text, "last fragment") {
								t.Fatalf("valid terminal after continuation: error=%v output=%s", err, text)
							}
						} else if ending == "eof" {
							const noRetry = cliproxyexecutor.RetryDirectiveNoRetry
							failure, ok := errors.AsType[codexIncompleteStreamError](err)
							if !ok || failure.StatusCode() != http.StatusBadGateway ||
								failure.ExecutionDisposition().RetryDirective != noRetry {
								t.Fatalf("continuation EOF error = %v, want non-retriable 502 truncation", err)
							}
						} else if err != nil && !errors.Is(err, context.Canceled) {
							t.Fatalf("continuation cancellation changed cause: %v", err)
						}
						if strings.Count(text, terminal) != wantTerminals || acknowledgements != wantAcks {
							t.Fatalf(
								"unexpected terminal delivery: acknowledgements=%d output=%s", acknowledgements, text,
							)
						}
						if got := records(); len(got) != 1 || got[0].Failed == wantSuccess ||
							got[0].Completed != wantSuccess || got[0].Detail.TotalTokens != wantTokens {
							t.Fatalf("usage after %s = %+v", ending, got)
						}
					},
				)
			}
		}
	}
}

func TestAntigravityAggregateContinuation(t *testing.T) {
	const continuation = `{"response":{"candidates":[{"finishReason":"CONTINUATION"}]}}` + "\n"
	const output = `{"response":{"candidates":[{"content":{"parts":[{"text":"fragment"}]}}],` +
		`"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":2,"totalTokenCount":5}}}` + "\n"
	const stop = `{"response":{"candidates":[{"finishReason":"STOP"}]}}` + "\n"
	for _, tc := range []struct {
		name, wire string
		completed  bool
	}{
		{"continuation at EOF", output + continuation, false},
		{"real terminal with trailing continuation", output + continuation + stop + continuation, true},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				ctx, records := xaiOutcomeContext(t)
				ctx = util.WithRoundTripper(
					ctx, antigravityStreamRoundTripper{body: io.NopCloser(strings.NewReader(tc.wire))},
				)
				auth := &cliproxyauth.Auth{
					ID: t.Name(), Provider: "antigravity",
					Attributes: map[string]string{"base_url": "https://gemini.fixture.invalid"},
					Metadata: map[string]any{
						"access_token": "fixture", "project_id": "fixture-project",
						"expired": time.Now().Add(time.Hour).Format(time.RFC3339),
					},
				}
				response, err := NewAntigravityExecutor(&config.Config{}).Execute(
					ctx, auth,
					cliproxyexecutor.Request{Model: "claude-sonnet-4-6", Payload: []byte(`{"input":"hello"}`)},
					cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse},
				)
				if tc.completed {
					if err != nil || !strings.Contains(string(response.Payload), `"status":"completed"`) ||
						!strings.Contains(string(response.Payload), "fragment") {
						t.Fatalf("aggregate terminal error=%v output=%s", err, response.Payload)
					}
				} else if failure, ok := errors.AsType[codexIncompleteStreamError](err); !ok ||
					failure.StatusCode() != http.StatusBadGateway || len(response.Payload) != 0 {
					t.Fatalf("aggregate continuation error=%v output=%s, want truncation", err, response.Payload)
				}
				if got := records(); len(got) != 1 || got[0].Completed != tc.completed ||
					got[0].Failed == tc.completed || got[0].Detail.TotalTokens != 5 {
					t.Fatalf("aggregate usage = %+v", got)
				}
			},
		)
	}
}
