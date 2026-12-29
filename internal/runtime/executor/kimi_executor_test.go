package executor

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	kimiauth "github.com/Pyrokine/CLIProxyAPI/v6/internal/auth/kimi"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/buildinfo"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/logging"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/usage"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

type kimiTokenRoundTripper func(*http.Request) (*http.Response, error)

func (f kimiTokenRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

type kimiContextErrorReader struct {
	ctx context.Context
}

func (r *kimiContextErrorReader) Read(_ []byte) (int, error) {
	<-r.ctx.Done()
	return 0, r.ctx.Err()
}

func waitForKimiUsageRecord(t *testing.T, records <-chan usage.Record, alias string) usage.Record {
	t.Helper()
	deadline := time.After(time.Second)
	for {
		select {
		case record := <-records:
			if record.Alias == alias {
				return record
			}
		case <-deadline:
			t.Fatalf("timed out waiting for Kimi usage record %q", alias)
		}
	}
}

func TestKimiAIChatRecordsFinalNativeReasoningEffort(t *testing.T) {
	for _, effort := range []string{"high", "none", "auto"} {
		t.Run(
			effort, func(t *testing.T) {
				plugin := &captureUsagePlugin{records: make(chan usage.Record, 4)}
				registerTestUsagePlugin(t, plugin)
				alias := "kimi-ai-native-" + effort
				ctx := usage.WithRequestedModelAlias(context.Background(), alias)
				var body []byte
				ctx = util.WithRoundTripper(
					ctx, kimiTokenRoundTripper(
						func(req *http.Request) (*http.Response, error) {
							var err error
							body, err = io.ReadAll(req.Body)
							if err != nil {
								return nil, err
							}
							return &http.Response{
								StatusCode: http.StatusOK,
								Header:     http.Header{"Content-Type": []string{"application/json"}},
								Body: io.NopCloser(
									strings.NewReader(
										`{"id":"fixture-response","object":"chat.completion","model":"kimi-k3",` +
											`"choices":[{"index":0,"message":{"role":"assistant","content":"fixture` +
											`"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tok` +
											`ens":1,"total_tokens":2}}`,
									),
								),
							}, nil
						},
					),
				)
				executor := NewKimiAIExecutor(&config.Config{})
				auth := &cliproxyauth.Auth{
					Provider: "kimi-ai",
					Metadata: map[string]any{"access_token": "fixture-key"},
				}
				payload := []byte(
					`{"model":"kimi-k3","messages":[{"role":"user","content":"fixture"}],` +
						`"reasoning_effort":` +
						`"` +
						effort +
						`"}`,
				)
				if _, err := executor.Execute(
					ctx, auth, cliproxyexecutor.Request{Model: "kimi-k3", Payload: payload},
					cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI},
				); err != nil {
					t.Fatal(err)
				}
				wantType := "enabled"
				if effort == "none" {
					wantType = "disabled"
				}
				if gjson.GetBytes(body, "thinking.type").String() != wantType {
					t.Fatalf("final native thinking = %s", body)
				}
				wantEffort := effort
				if effort == "auto" {
					wantEffort = "low"
				}
				if wantType == "enabled" && gjson.GetBytes(body, "thinking.effort").String() != wantEffort {
					t.Fatalf("final native effort changed: %s", body)
				}
				record := waitForKimiUsageRecord(t, plugin.records, alias)
				if record.Provider != "kimi-ai" || record.ReasoningEffort != wantEffort {
					t.Fatalf(
						"usage provider=%q effort=%q, want kimi-ai/%s; body=%s", record.Provider,
						record.ReasoningEffort, wantEffort, body,
					)
				}
			},
		)
	}
}

func TestNewKimiExecutorInitializesDelegatedClaudeConfig(t *testing.T) {
	cfg := &config.Config{}
	cfg.RequestLog = true
	executor := NewKimiExecutor(cfg)

	if executor.cfg != cfg {
		t.Fatal("Kimi executor config was not initialized")
	}
	if executor.ClaudeExecutor.cfg != cfg {
		t.Fatal("delegated Claude executor config was not initialized")
	}
	if got := executor.ClaudeExecutor.upstreamRequestLogProvider(); got != "kimi" {
		t.Fatalf("delegated request log provider = %q, want kimi", got)
	}
}

func TestKimiExecutorRequestToFormatMatchesWireProtocol(t *testing.T) {
	executor := NewKimiExecutor(&config.Config{})
	tests := []struct {
		name   string
		source sdktranslator.Format
		count  bool
		stream bool
		want   sdktranslator.Format
	}{
		{name: "Claude", source: sdktranslator.FormatClaude, want: sdktranslator.FormatClaude},
		{
			name:   "Claude streaming",
			source: sdktranslator.FormatClaude,
			stream: true,
			want:   sdktranslator.FormatClaude,
		},
		{name: "OpenAI", source: sdktranslator.FormatOpenAI, want: sdktranslator.FormatOpenAI},
		{
			name:   "OpenAI streaming",
			source: sdktranslator.FormatOpenAI,
			stream: true,
			want:   sdktranslator.FormatOpenAI,
		},
		{
			name: "OpenAI Responses", source: sdktranslator.FormatOpenAIResponse,
			want: sdktranslator.FormatOpenAIResponse,
		},
		{
			name: "OpenAI Responses streaming", source: sdktranslator.FormatOpenAIResponse, stream: true,
			want: sdktranslator.FormatOpenAIResponse,
		},
		{
			name: "count tokens", source: sdktranslator.FormatOpenAIResponse, count: true,
			want: sdktranslator.FormatClaude,
		},
	}
	for _, testCase := range tests {
		t.Run(
			testCase.name, func(t *testing.T) {
				got := executor.RequestToFormat(
					cliproxyexecutor.Request{},
					cliproxyexecutor.Options{
						SourceFormat: testCase.source, CountTokens: testCase.count, Stream: testCase.stream,
					},
				)
				if got != testCase.want {
					t.Fatalf("RequestToFormat() = %q, want %q", got, testCase.want)
				}
			},
		)
	}
}

func TestKimiExecutorResponsesNormalizesCompleteToolBatch(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, provider := range []string{"kimi", "kimi-ai"} {
			t.Run(
				provider+"/"+map[bool]string{false: "non-stream", true: "stream"}[stream], func(t *testing.T) {
					var upstreamBody []byte
					ctx := util.WithRoundTripper(
						context.Background(), kimiTokenRoundTripper(
							func(req *http.Request) (*http.Response, error) {
								var err error
								upstreamBody, err = io.ReadAll(req.Body)
								if err != nil {
									return nil, err
								}
								body := `{"id":"fixture-response","status":"completed","output":[],"usage":{"in` +
									`put_tokens":1,"output_tokens":1,"total_tokens":2}}`
								if stream {
									body = "event: response.completed\ndata: {\"type\":" +
										"\"response.completed\",\"response\":" +
										body +
										"}\n\n"
								}
								return &http.Response{
									StatusCode: http.StatusOK, Header: make(http.Header),
									Body: io.NopCloser(strings.NewReader(body)),
								}, nil
							},
						),
					)
					payload := []byte(`{
						"tools":[{"type":"namespace","name":"files","tools":[
							{"type":"function","name":"find","parameters":{"$defs":{"value":{"type":"string"}},
							"properties":{"term":{"$ref":"#/$defs/value"}}}}
						]}],
						"input":[
							{"type":"function_call","call_id":"a","name":"one","arguments":"{}"},
							{"type":"function_call","call_id":"b","name":"two","arguments":"{}"},
							{"role":"developer","content":"keep"},
							{"type":"function_call_output","call_id":"a","output":"first"},
							{"type":"function_call_output","call_id":"b","output":"second"},
							{"type":"additional_tools","tools":[{"type":"function","name":"read",
								"parameters":{"properties":{"term":{"type":"string"}}}}]},
							{"type":"tool_search_call","call_id":"search"},
							{"type":"tool_search_output","call_id":"search","tools":[
								{"type":"namespace","name":"results","children":[{"type":"function","name":"list",
									"parameters":{"definitions":{"value":{"type":"string"}},
									"properties":{"term":{"$ref":"#/definitions/value"}}}}]}
							]}
						]
					}`)
					exec := NewKimiExecutor(&config.Config{})
					if provider == "kimi-ai" {
						exec = NewKimiAIExecutor(&config.Config{})
					}
					auth := &cliproxyauth.Auth{
						Provider: provider, Metadata: map[string]any{"access_token": "fixture-key"},
					}
					req := cliproxyexecutor.Request{Model: "kimi-k3", Payload: payload}
					opts := cliproxyexecutor.Options{
						SourceFormat:   sdktranslator.FormatOpenAIResponse,
						ResponseFormat: sdktranslator.FormatOpenAIResponse, Stream: stream,
					}
					if stream {
						result, err := exec.ExecuteStream(ctx, auth, req, opts)
						if err != nil {
							t.Fatal(err)
						}
						for chunk := range result.Chunks {
							if chunk.Err != nil {
								t.Fatal(chunk.Err)
							}
						}
					} else if _, err := exec.Execute(ctx, auth, req, opts); err != nil {
						t.Fatal(err)
					}
					items := gjson.GetBytes(upstreamBody, "input").Array()
					if len(items) != 8 || items[2].Get("call_id").String() != "a" ||
						items[3].Get("call_id").String() != "b" ||
						items[4].Get("role").String() != "developer" ||
						items[5].Get("type").String() != "additional_tools" ||
						items[6].Get("type").String() != "tool_search_call" ||
						items[7].Get("call_id").String() != "search" {
						t.Fatalf("outbound batch order = %s", upstreamBody)
					}
					for _, path := range []string{
						"tools.0.tools.0.parameters", "input.5.tools.0.parameters",
						"input.7.tools.0.children.0.parameters",
					} {
						schema := gjson.GetBytes(upstreamBody, path)
						if schema.Get("type").Str != "object" || schema.Get("properties.term.type").Str != "string" ||
							schema.Get("$defs").Exists() || schema.Get("definitions").Exists() ||
							schema.Get("properties.term.$ref").Exists() {
							t.Errorf("outbound schema at %s = %s", path, schema.Raw)
						}
					}
				},
			)
		}
	}
}

func TestKimiExecutorResponsesPassthroughHeadersAndUsage(t *testing.T) {
	plugin := &captureUsagePlugin{records: make(chan usage.Record, 4)}
	registerTestUsagePlugin(t, plugin)

	var upstreamURL string
	var upstreamBody []byte
	var upstreamHeaders http.Header
	ctx := usage.WithRequestedModelAlias(context.Background(), "kimi-responses-passthrough")
	ctx = util.WithSessionID(ctx, "kimi-session")
	ctx = util.WithRoundTripper(
		ctx, kimiTokenRoundTripper(
			func(req *http.Request) (*http.Response, error) {
				upstreamURL = req.URL.String()
				upstreamHeaders = req.Header.Clone()
				var errRead error
				upstreamBody, errRead = io.ReadAll(req.Body)
				if errRead != nil {
					return nil, errRead
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body: io.NopCloser(
						strings.NewReader(
							`{"id":"resp_123","object":"response","status":"completed","model":"k3","output":` +
								`[{"type":"message","role":"assistant","content":[{"type":"output_text","` +
								`text":"hello world"}]}],"usage":{"total_tokens":10,"input_tokens":6,"` +
								`output_tokens":4}}`,
						),
					),
				}, nil
			},
		),
	)

	executor := NewKimiExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		Provider: "kimi",
		Attributes: map[string]string{
			"header:X-Copied":       "$x-client-value",
			"header:X-CPA-Session":  "$CPA-SESSION-ID",
			"header:Authorization":  "must-not-replace",
			"header:Content-Length": "999",
		},
		Metadata: map[string]any{"access_token": "test-kimi-key"},
	}
	payload := []byte(
		`{"model":"kimi-k3","input":[{"type":"message","role":"user","content":` +
			`[{"type":"input_text","text":` +
			`"hello"}]}]}`,
	)
	resp, err := executor.Execute(
		ctx, auth, cliproxyexecutor.Request{Model: "kimi-k3", Payload: payload}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatOpenAIResponse,
			ResponseFormat: sdktranslator.FormatOpenAIResponse,
			Headers:        http.Header{"X-Client-Value": []string{"from-options"}},
		},
	)
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if want := strings.TrimSuffix(kimiauth.APIBaseURL, "/") + "/v1/responses"; upstreamURL != want {
		t.Fatalf("upstream URL = %q, want %q", upstreamURL, want)
	}
	if got := gjson.GetBytes(upstreamBody, "model").String(); got != "k3" {
		t.Fatalf("upstream model = %q, want k3; body=%s", got, upstreamBody)
	}
	if got := upstreamHeaders.Get("Authorization"); got != "Bearer test-kimi-key" {
		t.Fatalf("Authorization = %q, want Bearer test-kimi-key", got)
	}
	if got := upstreamHeaders.Get("X-Copied"); got != "from-options" {
		t.Fatalf("X-Copied = %q, want from-options", got)
	}
	if got := upstreamHeaders.Get("X-CPA-Session"); got != "kimi-session" {
		t.Fatalf("X-CPA-Session = %q, want kimi-session", got)
	}
	if got := upstreamHeaders.Get("Content-Length"); got != "" {
		t.Fatalf("Content-Length = %q, want empty", got)
	}
	if got := gjson.GetBytes(resp.Payload, "output.0.content.0.text").String(); got != "hello world" {
		t.Fatalf("response output text = %q, want hello world", got)
	}

	record := waitForKimiUsageRecord(t, plugin.records, "kimi-responses-passthrough")
	if record.Failed || record.Detail.InputTokens != 6 || record.Detail.OutputTokens != 4 ||
		record.Detail.TotalTokens != 10 {
		t.Fatalf("usage record = %#v", record)
	}
}

func TestKimiExecutorResponsesFallsBackToGinDynamicHeaderSource(t *testing.T) {
	ginContext, _ := gin.CreateTestContext(httptest.NewRecorder())
	ginContext.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	ginContext.Request.Header.Set("X-Client-Value", "from-gin")

	var upstreamHeaders http.Header
	ctx := util.WithGinContext(context.Background(), ginContext)
	ctx = util.WithRoundTripper(
		ctx, kimiTokenRoundTripper(
			func(req *http.Request) (*http.Response, error) {
				upstreamHeaders = req.Header.Clone()
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body: io.NopCloser(
						strings.NewReader(
							`{"id":"resp_123","object":"response","status":"completed","output":[]}`,
						),
					),
					Request: req,
				}, nil
			},
		),
	)

	executor := NewKimiExecutor(&config.Config{})
	_, err := executor.Execute(
		ctx,
		&cliproxyauth.Auth{
			Provider: "kimi",
			Attributes: map[string]string{
				"header:X-Copied":       "$X-CLIENT-VALUE",
				"header:Content-Length": "999",
			},
			Metadata: map[string]any{"access_token": "test-kimi-key"},
		},
		cliproxyexecutor.Request{
			Model: "kimi-k3",
			Payload: []byte(
				`{"model":"kimi-k3","input":[{"type":"message","role":"user","content":` +
					`[{"type":"input_text","text":` +
					`"hello"}]}]}`,
			),
		},
		cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatOpenAIResponse,
			ResponseFormat: sdktranslator.FormatOpenAIResponse,
		},
	)
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if got := upstreamHeaders.Get("X-Copied"); got != "from-gin" {
		t.Fatalf("X-Copied = %q, want from-gin", got)
	}
	if got := upstreamHeaders.Get("Content-Length"); got != "" {
		t.Fatalf("Content-Length = %q, want empty", got)
	}
}

func TestKimiExecutorResponsesWithoutUsageFinalizesZero(t *testing.T) {
	plugin := &captureUsagePlugin{records: make(chan usage.Record, 2)}
	registerTestUsagePlugin(t, plugin)
	ctx := usage.WithRequestedModelAlias(context.Background(), "kimi-responses-no-usage")
	ctx = util.WithRoundTripper(
		ctx, kimiTokenRoundTripper(
			func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body: io.NopCloser(
						strings.NewReader(
							`{"id":"resp_123","object":"response","status":"completed","output":[]}`,
						),
					),
				}, nil
			},
		),
	)
	executor := NewKimiExecutor(&config.Config{})
	_, err := executor.Execute(
		ctx,
		&cliproxyauth.Auth{Provider: "kimi", Metadata: map[string]any{"access_token": "test-key"}},
		cliproxyexecutor.Request{Model: "kimi-k3", Payload: []byte(`{"input":"hello"}`)},
		cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FormatOpenAIResponse, ResponseFormat: sdktranslator.FormatOpenAIResponse,
		},
	)
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	record := waitForKimiUsageRecord(t, plugin.records, "kimi-responses-no-usage")
	if record.Failed || record.Detail.InputTokens != 0 || record.Detail.OutputTokens != 0 ||
		record.Detail.TotalTokens != 0 {
		t.Fatalf("usage record = %#v, want successful zero usage", record)
	}
	select {
	case duplicate := <-plugin.records:
		t.Fatalf("duplicate usage record = %#v", duplicate)
	case <-time.After(20 * time.Millisecond):
	}
}

func TestKimiExecutorResponsesStreamPreservesSSEAndTerminalUsage(t *testing.T) {
	for _, eventType := range []string{"response.completed", "response.incomplete", "response.done"} {
		t.Run(
			eventType, func(t *testing.T) {
				plugin := &captureUsagePlugin{records: make(chan usage.Record, 2)}
				registerTestUsagePlugin(t, plugin)
				alias := "kimi-stream-" + eventType
				var upstreamBody []byte
				ctx := usage.WithRequestedModelAlias(context.Background(), alias)
				ctx = util.WithRoundTripper(
					ctx, kimiTokenRoundTripper(
						func(req *http.Request) (*http.Response, error) {
							var errRead error
							upstreamBody, errRead = io.ReadAll(req.Body)
							if errRead != nil {
								return nil, errRead
							}
							sse := "event: response.output_text.delta\n" +
								"data: {\"type\":\"response.output_text.delta\",\"delta\":\"hello stream\"}\n\n" +
								"event: " + eventType + "\n" +
								"data: {\"type\":\"" +
								eventType +
								("\",\"response\":{\"usage\":" +
									"{\"total_tokens\":12,\"input_tokens\":5," +
									"\"output_tokens\":" +
									"7}}}\n\n")
							return &http.Response{
								StatusCode: http.StatusOK,
								Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
								Body:       io.NopCloser(strings.NewReader(sse)),
							}, nil
						},
					),
				)

				executor := NewKimiExecutor(&config.Config{})
				result, err := executor.ExecuteStream(
					ctx,
					&cliproxyauth.Auth{Provider: "kimi", Metadata: map[string]any{"access_token": "test-key"}},
					cliproxyexecutor.Request{Model: "kimi-k3", Payload: []byte(`{"input":"hello"}`)},
					cliproxyexecutor.Options{
						SourceFormat:   sdktranslator.FormatOpenAIResponse,
						ResponseFormat: sdktranslator.FormatOpenAIResponse, Stream: true,
					},
				)
				if err != nil {
					t.Fatalf("ExecuteStream() error = %v", err)
				}
				var chunks strings.Builder
				for chunk := range result.Chunks {
					if chunk.Err != nil {
						t.Fatalf("stream chunk error = %v", chunk.Err)
					}
					chunks.Write(chunk.Payload)
				}
				combined := chunks.String()
				for _, want := range []string{
					"event: response.output_text.delta\n", "data: {", "\n\nevent: " + eventType + "\n", "hello stream",
				} {
					if !strings.Contains(combined, want) {
						t.Fatalf("stream output missing %q: %q", want, combined)
					}
				}
				if !gjson.GetBytes(upstreamBody, "stream").Bool() {
					t.Fatalf("upstream stream flag = false; body=%s", upstreamBody)
				}
				record := waitForKimiUsageRecord(t, plugin.records, alias)
				if record.Failed || record.Detail.InputTokens != 5 || record.Detail.OutputTokens != 7 ||
					record.Detail.TotalTokens != 12 {
					t.Fatalf("usage record = %#v", record)
				}
			},
		)
	}
}

func TestKimiExecutorResponsesStreamReadErrorWinsOverUsage(t *testing.T) {
	plugin := &captureUsagePlugin{records: make(chan usage.Record, 2)}
	registerTestUsagePlugin(t, plugin)
	ctx := usage.WithRequestedModelAlias(context.Background(), "kimi-stream-read-error")
	ctx = util.WithRoundTripper(
		ctx, kimiTokenRoundTripper(
			func(req *http.Request) (*http.Response, error) {
				body := []byte(("event: response.completed\ndata: {\"type\":\"response.completed\",\"" +
					"response\":{\"usage\":{\"input_tokens\":3,\"output_tokens\":4,\"total_tokens\":7}}}\n"))
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       io.NopCloser(&terminalErrorReader{data: body, err: io.ErrUnexpectedEOF}),
				}, nil
			},
		),
	)
	executor := NewKimiExecutor(&config.Config{})
	result, err := executor.ExecuteStream(
		ctx,
		&cliproxyauth.Auth{Provider: "kimi", Metadata: map[string]any{"access_token": "test-key"}},
		cliproxyexecutor.Request{Model: "kimi-k3", Payload: []byte(`{"input":"hello"}`)},
		cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FormatOpenAIResponse, ResponseFormat: sdktranslator.FormatOpenAIResponse,
			Stream: true,
		},
	)
	if err != nil {
		t.Fatalf("ExecuteStream() error = %v", err)
	}
	var streamErr error
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			streamErr = chunk.Err
		}
	}
	if !errors.Is(streamErr, io.ErrUnexpectedEOF) {
		t.Fatalf("stream error = %v, want unexpected EOF", streamErr)
	}
	record := waitForKimiUsageRecord(t, plugin.records, "kimi-stream-read-error")
	if !record.Failed || record.Detail.InputTokens != 3 ||
		record.Detail.OutputTokens != 4 || record.Detail.TotalTokens != 7 {
		t.Fatalf("usage record = %#v, want failed observed usage", record)
	}
}

func TestKimiExecutorResponsesStreamCancellationFinalizesFailure(t *testing.T) {
	plugin := &captureUsagePlugin{records: make(chan usage.Record, 2)}
	registerTestUsagePlugin(t, plugin)
	ctx, cancel := context.WithCancel(usage.WithRequestedModelAlias(context.Background(), "kimi-stream-cancel"))
	ctx = util.WithRoundTripper(
		ctx, kimiTokenRoundTripper(
			func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       io.NopCloser(&kimiContextErrorReader{ctx: req.Context()}),
				}, nil
			},
		),
	)
	executor := NewKimiExecutor(&config.Config{})
	result, err := executor.ExecuteStream(
		ctx,
		&cliproxyauth.Auth{Provider: "kimi", Metadata: map[string]any{"access_token": "test-key"}},
		cliproxyexecutor.Request{Model: "kimi-k3", Payload: []byte(`{"input":"hello"}`)},
		cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FormatOpenAIResponse, ResponseFormat: sdktranslator.FormatOpenAIResponse,
			Stream: true,
		},
	)
	if err != nil {
		t.Fatalf("ExecuteStream() error = %v", err)
	}
	cancel()
	var streamErr error
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			streamErr = chunk.Err
		}
	}
	if !errors.Is(streamErr, context.Canceled) {
		t.Fatalf("stream error = %v, want context canceled", streamErr)
	}
	record := waitForKimiUsageRecord(t, plugin.records, "kimi-stream-cancel")
	if !record.Failed {
		t.Fatalf("usage record = %#v, want failure", record)
	}
}

func TestKimiExecutorResponsesCompactErrors(t *testing.T) {
	executor := NewKimiExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		Attributes: map[string]string{}, Metadata: map[string]any{"access_token": "test-kimi-key"},
	}
	req := cliproxyexecutor.Request{Model: "kimi-k3", Payload: []byte(`{"model":"kimi-k3","input":[]}`)}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse, Alt: "responses/compact"}
	_, errExecute := executor.Execute(context.Background(), auth, req, opts)
	var statusCoder interface{ StatusCode() int }
	if !errors.As(errExecute, &statusCoder) || statusCoder.StatusCode() != http.StatusNotImplemented {
		t.Fatalf("Execute(compact) error = %v, want status 501", errExecute)
	}
	_, errStream := executor.ExecuteStream(context.Background(), auth, req, opts)
	if !errors.As(errStream, &statusCoder) || statusCoder.StatusCode() != http.StatusBadRequest {
		t.Fatalf("ExecuteStream(compact) error = %v, want status 400", errStream)
	}
}

const kimiCompactionTestOutput = (`[{"type":"message","role":"assistant","status":"completed","content":[{` +
	`"type":"output_text","text":"summary `) +
	`from the selected Kimi model"}]}]`

const kimiCompactionTestUsage = (`{"input_tokens":12,"output_tokens":6,"total_tokens":18,` +
	`"input_tokens_details":{"cached_tokens":4},`) +
	`"output_tokens_details":{"reasoning_tokens":2}}`

const kimiCompactionTestResponse = `{"object":"response","status":"completed","model":"kimi-for-coding","output":` +
	kimiCompactionTestOutput + `,"usage":` + kimiCompactionTestUsage + `}`

func kimiCompactionFixture() (*cliproxyauth.Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) {
	auth := &cliproxyauth.Auth{
		ID: "fixture-kimi", Provider: "kimi", Generation: 3,
		Attributes: map[string]string{"base_url": "https://kimi.test/coding/v1"},
		Metadata:   map[string]any{"access_token": "synthetic-kimi-token"},
	}
	req := cliproxyexecutor.Request{
		Model: "kimi-k2.8", Payload: []byte(`{"stream":true,"input":[
		{"type":"message","role":"user","content":"Keep the example marker"},
		{"type":"function_call","call_id":"call_1","name":"example","arguments":"{}"},
		{"type":"function_call_output","call_id":"call_1","output":"old result"},
		{"type":"additional_tools","tools":[]},
		{"type":"configuration_update"},
		{"type":"compaction_trigger"}]}`),
	}
	opts := cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatOpenAIResponse, Metadata: map[string]any{
			cliproxyexecutor.CallerScopeMetadataKey:        "caller-a",
			cliproxyexecutor.CanonicalSessionIDMetadataKey: "session-a",
		},
	}
	return auth, req, opts
}

func TestKimiResponsesCompactionTriggerAndReplay(t *testing.T) {
	for _, provider := range []string{"kimi", "kimi-ai"} {
		t.Run(
			provider, func(t *testing.T) {
				ctx, finish := xaiOutcomeContext(t)
				auth, trigger, opts := kimiCompactionFixture()
				auth.Provider = provider
				ctx = usage.WithAPIKeyIdentity(ctx, "caller-a")
				var sent [][]byte
				ctx = util.WithRoundTripper(
					ctx, kimiTokenRoundTripper(
						func(r *http.Request) (*http.Response, error) {
							if r.Method != http.MethodPost ||
								r.URL.String() != "https://kimi.test/coding/v1/responses" ||
								r.Header.Get("Authorization") != "Bearer synthetic-kimi-token" {
								t.Fatal("request went outside the selected Responses endpoint or credential")
							}
							body, err := io.ReadAll(r.Body)
							if err != nil {
								return nil, err
							}
							sent = append(sent, body)
							resp := xaiOutcomeHTTPResponse(r, kimiCompactionTestResponse)
							if gjson.GetBytes(body, "stream").Bool() {
								resp.Body = io.NopCloser(
									strings.NewReader(
										("event: response.completed\ndata: " +
											"{\"type\":\"response.completed\"," +
											"\"response\":") + kimiCompactionTestResponse + "}\n\n",
									),
								)
							}
							resp.Header.Set("X-Request-Id", "fixture-upstream")
							return resp, nil
						},
					),
				)
				cfg := &config.Config{
					Payload: config.PayloadConfig{
						Override: []config.PayloadRule{
							{
								Models: []config.PayloadModelRule{
									{
										Name: "kimi-k2.8", Headers: map[string]string{"X-Fixture-Summary": "yes"},
									},
								},
								Params: map[string]any{
									"max_output_tokens": 2048, "stream": true, "background": true,
									"text.format.type": "json_object",
									"tools.0.type":     "function", "tools.0.name": "configured_tool",
									"tool_choice": "required",
								},
							},
						},
					},
				}
				executor := NewKimiExecutor(cfg)
				other := NewKimiAIExecutor(cfg)
				if provider == "kimi-ai" {
					executor, other = other, executor
				}
				summaryOpts := opts
				summaryOpts.Headers = http.Header{"X-Fixture-Summary": {"yes"}}
				stream, err := executor.ExecuteStream(ctx, auth, trigger, summaryOpts)
				if err != nil {
					t.Fatal(err)
				}
				var compacted gjson.Result
				var events []string
				for chunk := range stream.Chunks {
					if chunk.Err != nil {
						t.Fatal(chunk.Err)
					}
					data, _, _ := sseDataPayload(chunk.Payload)
					event := gjson.ParseBytes(data)
					events = append(events, event.Get("type").Str)
					if event.Get("type").Str == "response.completed" {
						compacted = event.Get("response")
					}
				}
				if stream.Headers.Get("Content-Type") != "text/event-stream" ||
					stream.Headers.Get("X-Request-Id") != "fixture-upstream" ||
					strings.Join(
						events, ",",
					) != ("response.created,response.in_progress,response.output_item.added,"+
						"response.output_item.done,response.completed") ||
					compacted.Get("model").Str != trigger.Model ||
					compacted.Get("usage").Raw != kimiCompactionTestUsage ||
					len(sent) != 1 {
					t.Fatalf(
						"unexpected compact stream: events=%v, terminal=%s, dispatches=%d", events, compacted.Raw,
						len(sent),
					)
				}
				wire := gjson.ParseBytes(sent[0])
				input := wire.Get("input").Array()
				if wire.Get("model").Str != "kimi-for-coding" ||
					wire.Get("stream").Bool() || wire.Get("max_output_tokens").Int() != 2048 ||
					wire.Get("tools").Exists() || wire.Get("text").Exists() ||
					wire.Get("background").Exists() ||
					wire.Get("tool_choice").Str != "none" ||
					len(input) != 4 ||
					input[2].Get("output").Str != "old result" ||
					!strings.Contains(
						input[3].Raw, "summary of the preceding conversation",
					) {
					t.Fatalf("unexpected compact wire request: %s", sent[0])
				}

				replay := trigger
				item := compacted.Get("output.0")
				if item.Get("type").Str != "compaction" || !strings.HasPrefix(
					item.Get("encrypted_content").Str, responsesCompactionCapsulePrefix,
				) ||
					strings.Contains(item.Raw, "summary from the selected Kimi model") {
					t.Fatal("stream returned plaintext or did not produce a capsule")
				}
				plainHistory := `{"input":[{"type":"compaction","encrypted_content":"foreign-envelope"},` +
					item.Raw + `,{"type":"message","role":"user","content":"continue"}`
				replay.Payload = []byte(plainHistory + `]}`)
				result, err := executor.Execute(ctx, auth, replay, opts)
				if err != nil || gjson.GetBytes(
					result.Payload, "output.0.content.0.text",
				).Str != "summary from the selected Kimi model" || len(sent) != 2 {
					t.Fatalf("ordinary continuation returned %s, dispatches=%d, err=%v", result.Payload, len(sent), err)
				}
				stream, err = executor.ExecuteStream(ctx, auth, replay, opts)
				if err != nil {
					t.Fatal(err)
				}
				var normalStream bytes.Buffer
				for chunk := range stream.Chunks {
					if chunk.Err != nil {
						t.Fatal(chunk.Err)
					}
					normalStream.Write(chunk.Payload)
				}
				if len(sent) != 3 || !gjson.GetBytes(
					sent[2], "stream",
				).Bool() || !strings.Contains(normalStream.String(), `"type":"message"`) {
					t.Fatal("ordinary continuation did not preserve the upstream stream")
				}
				for _, body := range sent[1:3] {
					input := gjson.GetBytes(body, "input").Array()
					if len(input) != 2 || input[0].Get("role").Str != "developer" ||
						!strings.Contains(
							input[0].Raw, "summary from the selected Kimi model",
						) || input[1].Get("content").Str != "continue" {
						t.Fatalf("continuation did not restore only its own summary and next input: %s", body)
					}
				}
				originalOpts := opts
				originalOpts.OriginalRequest = []byte(plainHistory + `,{"type":"compaction_trigger"}]}`)
				result, err = executor.Execute(ctx, auth, replay, originalOpts)
				if err != nil || gjson.GetBytes(result.Payload, "object").Str != "response.compaction" ||
					gjson.GetBytes(result.Payload, "usage").Raw != kimiCompactionTestUsage || len(sent) != 4 ||
					!bytes.Contains(sent[3], []byte("summary from the selected Kimi model")) || gjson.GetBytes(
					sent[3], "stream",
				).Bool() {
					t.Fatalf(
						"original-only trigger did not compact restored history: output=%s, err=%v", result.Payload,
						err,
					)
				}
				for _, scope := range []string{
					"caller", "session", "credential", "generation", "token", "endpoint", "provider", "wire model",
					"logical model",
				} {
					t.Run(
						scope, func(t *testing.T) {
							selected,
								attemptCtx, selectedAuth, req, selectedOpts := executor, ctx, auth.Clone(), replay, opts
							switch scope {
							case "caller":
								attemptCtx = usage.WithAPIKeyIdentity(ctx, "caller-b")
							case "session":
								selectedOpts.Metadata = map[string]any{
									cliproxyexecutor.CanonicalSessionIDMetadataKey: "session-b",
								}
							case "credential":
								selectedAuth.ID = "another-credential"
							case "generation":
								selectedAuth.Generation++
							case "token":
								selectedAuth.Metadata["access_token"] = "another-token"
							case "endpoint":
								selectedAuth.Attributes["base_url"] = "https://kimi.test/other"
							case "provider":
								selected = other
							case "wire model":
								req.Model = "kimi-k3"
							case "logical model":
								req.Model = "kimi-k2.7-code"
							}
							_, err := selected.Execute(attemptCtx, selectedAuth, req, selectedOpts)
							if statusErrCode(err) != http.StatusBadRequest || len(sent) != 4 {
								t.Fatalf(
									"changed scope was not rejected before dispatch: err=%v, dispatches=%d", err,
									len(sent),
								)
							}
						},
					)
				}
				records := finish()
				if len(records) != 4 || records[0].Failed || !records[0].Stream ||
					records[0].Provider != provider ||
					records[0].ResponseModel != "kimi-for-coding" ||
					records[0].Detail.InputTokens != 12 ||
					records[0].Detail.CachedTokens != 4 ||
					records[0].Detail.ReasoningTokens != 2 ||
					records[0].Detail.TotalTokens != 18 {
					t.Fatalf("summary did not report actual usage once: %+v", records)
				}
			},
		)
	}
}

func TestKimiResponsesCompactionRequestBoundaries(t *testing.T) {
	for _, name := range []string{
		"legacy compact", "no trigger", "foreign history", "missing caller", "derived session",
		"previous response", "stored item", "duplicate model", "different final model", "invalid capsule", "redirect",
	} {
		t.Run(
			name, func(t *testing.T) {
				auth, req, opts := kimiCompactionFixture()
				code, wantCalls := http.StatusBadRequest, 0
				cfg := &config.Config{}
				switch name {
				case "legacy compact":
					opts.Alt, code = "responses/compact", http.StatusNotImplemented
				case "no trigger":
					req.Payload = []byte(
						`{"context_management":[{"type":"compaction","compact_threshold":5000}],"input":"continue"}`,
					)
					code, wantCalls = http.StatusOK, 1
				case "foreign history":
					req.Payload = []byte(`{"input":[{"type":"compaction","encrypted_content":"foreign-envelope"}]}`)
					code, wantCalls = http.StatusOK, 1
				case "missing caller":
					delete(opts.Metadata, cliproxyexecutor.CallerScopeMetadataKey)
				case "derived session":
					delete(opts.Metadata, cliproxyexecutor.CanonicalSessionIDMetadataKey)
					opts.Metadata[cliproxyexecutor.DerivedSessionIDMetadataKey] = "first-turn-hash"
				case "previous response":
					req.Payload = append([]byte(`{"previous_response_id":"external-response",`), req.Payload[1:]...)
				case "stored item":
					req.Payload = []byte(
						`{"input":[{"type":"item_reference","id":"external-item"},{"type":"compaction_trigger"}]}`,
					)
				case "duplicate model":
					req.Payload = append([]byte(`{"model":"kimi-k2.8","model":"wrong-model",`), req.Payload[1:]...)
				case "different final model":
					cfg.Payload.Override = []config.PayloadRule{
						{
							Models: []config.PayloadModelRule{{Name: "kimi-k2.8"}},
							Params: map[string]any{"model": "different-wire-model"},
						},
					}
				case "invalid capsule":
					req.Payload = []byte(
						`{"input":[{"type":"compaction","encrypted_content":"cpa-ag-compact-v1:invalid"}]}`,
					)
				case "redirect":
					code, wantCalls = http.StatusTemporaryRedirect, 1
				}
				calls := 0
				ctx := util.WithRoundTripper(
					t.Context(), kimiTokenRoundTripper(
						func(r *http.Request) (*http.Response, error) {
							calls++
							if r.URL.Path != "/coding/v1/responses" {
								t.Fatal("request followed redirect outside the selected endpoint")
							}
							body, err := io.ReadAll(r.Body)
							if err != nil {
								return nil, err
							}
							if name == "foreign history" && gjson.GetBytes(
								body, "input.0.encrypted_content",
							).Str != "foreign-envelope" {
								t.Fatal("ordinary provider history was modified")
							}
							resp := xaiOutcomeHTTPResponse(r, kimiCompactionTestResponse)
							if name == "redirect" {
								resp.StatusCode = code
								resp.Header.Set("Location", "/outside-scope")
							}
							return resp, nil
						},
					),
				)
				executor := NewKimiExecutor(cfg)
				result, err := executor.Execute(ctx, auth, req, opts)
				if code == http.StatusOK {
					if err != nil || gjson.GetBytes(result.Payload, "output.0.type").Str != "message" {
						t.Fatalf("ordinary request activated local compaction: output=%s, err=%v", result.Payload, err)
					}
				} else if statusErrCode(err) != code || len(result.Payload) != 0 {
					t.Fatalf("unexpected request disposition: response=%s, err=%v", result.Payload, err)
				}
				if name == "legacy compact" {
					if stream, err := executor.ExecuteStream(
						ctx, auth, req, opts,
					); stream != nil || statusErrCode(err) != http.StatusBadRequest {
						t.Fatalf("legacy endpoint accepted streaming compaction: stream=%v, err=%v", stream, err)
					}
				}
				if calls != wantCalls {
					t.Fatalf("upstream dispatches=%d, want %d", calls, wantCalls)
				}
			},
		)
	}
}

func TestKimiResponsesCompactionRejectsInvalidSummary(t *testing.T) {
	for _, tc := range []struct{ name, body, message string }{
		{
			"incomplete",
			`{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"output":` +
				kimiCompactionTestOutput,
			"max_output_tokens",
		},
		{
			"refusal with text",
			`{"status":"completed","output":[{"type":"message","role":"assistant","content":[{` +
				`"type":"output_text","text":"partial"},{"type":"refusal","refusal":"fixture"}]}]`,
			"refused",
		},
		{
			"error with text",
			`{"status":"completed","error":{"message":"failed"},"output":` + kimiCompactionTestOutput,
			"did not complete",
		},
		{"missing status", `{"output":` + kimiCompactionTestOutput, "did not complete"},
		{
			"other protocol",
			`{"status":"completed","output":[],"choices":[{"message":{"content":"not Responses output"}}]`,
			"no output text",
		},
		{
			"tool and text", `{"status":"completed","output":[{"type":"function_call"},` + strings.TrimPrefix(
				kimiCompactionTestOutput, "[",
			), "non-text",
		},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				ctx, finish := xaiOutcomeContext(t)
				calls := 0
				ctx = util.WithRoundTripper(
					ctx, kimiTokenRoundTripper(
						func(r *http.Request) (*http.Response, error) {
							calls++
							return xaiOutcomeHTTPResponse(r, tc.body+`,"usage":`+kimiCompactionTestUsage+`}`), nil
						},
					),
				)
				executor := NewKimiExecutor(&config.Config{})
				auth, req, opts := kimiCompactionFixture()
				resp, err := executor.ExecuteStream(ctx, auth, req, opts)
				var disposition cliproxyexecutor.ExecutionDispositionError
				if resp != nil || statusErrCode(err) != http.StatusBadGateway || !strings.Contains(
					err.Error(), tc.message,
				) ||
					!errors.As(
						err, &disposition,
					) || disposition.ExecutionDisposition().RetryDirective != cliproxyexecutor.RetryDirectiveNoRetry ||
					calls != 1 {
					t.Fatalf(
						"invalid result was not rejected as a completed attempt: response=%v, err=%v, dispatches=%d",
						resp, err, calls,
					)
				}
				records := finish()
				if len(records) != 1 || !records[0].Failed || records[0].Detail.TotalTokens != 18 ||
					records[0].Detail.CachedTokens != 4 {
					t.Fatalf("summary failure lost observed usage: %+v", records)
				}
			},
		)
	}
}

func TestKimiResponsesCompactionCountTokensKeepsWireScope(t *testing.T) {
	auth, req, opts := kimiCompactionFixture()
	executor := NewKimiExecutor(&config.Config{})
	var calls int
	var redirect bool
	ctx := util.WithRoundTripper(
		t.Context(), kimiTokenRoundTripper(
			func(r *http.Request) (*http.Response, error) {
				calls++
				if calls == 1 {
					return xaiOutcomeHTTPResponse(
						r, `{"status":"completed","output":`+kimiCompactionTestOutput+`}`,
					), nil
				}
				if r.URL.String() != "https://kimi.test/coding/v1/messages/count_tokens?beta=true" ||
					r.Header.Get("Authorization") != "Bearer synthetic-kimi-token" {
					t.Fatal("count used an unexpected target or credential")
				}
				body, err := io.ReadAll(r.Body)
				if err != nil {
					return nil, err
				}
				if gjson.GetBytes(body, "model").Str != "kimi-for-coding" || !bytes.Contains(
					body, []byte("summary from the selected Kimi model"),
				) ||
					!bytes.Contains(body, []byte("continue")) || bytes.Contains(
					body, []byte(responsesCompactionCapsulePrefix),
				) {
					t.Fatalf("count did not use the same restored history: %s", body)
				}
				resp := xaiOutcomeHTTPResponse(r, `{"input_tokens":42}`)
				if redirect {
					resp.StatusCode = http.StatusTemporaryRedirect
					resp.Header.Set("Location", "/another-count-endpoint")
				}
				return resp, nil
			},
		),
	)
	compacted, err := executor.Execute(ctx, auth, req, opts)
	if err != nil {
		t.Fatalf("execute compaction without provider usage: %v", err)
	}
	if gjson.GetBytes(compacted.Payload, "usage").Exists() {
		t.Fatalf("summary without provider usage invented a count: %s", compacted.Payload)
	}
	req.Payload = []byte(`{"input":[` + gjson.GetBytes(
		compacted.Payload, "output.0",
	).Raw + `,{"type":"message","role":"user","content":"continue"}]}`)
	count, err := executor.CountTokens(ctx, auth, req, opts)
	if err != nil {
		t.Fatalf("CountTokens failed after %d dispatches: %v", calls, err)
	}
	if gjson.GetBytes(count.Payload, "input_tokens").Int() != 42 || calls != 2 {
		t.Fatalf("CountTokens returned %s with %d dispatches", count.Payload, calls)
	}
	otherCredential := auth.Clone()
	otherCredential.Attributes["api_key"] = "another-key-preferred-by-the-Claude-adapter"
	_, err = executor.CountTokens(ctx, otherCredential, req, opts)
	if statusErrCode(err) != http.StatusBadRequest || !strings.Contains(
		err.Error(), "credential changed",
	) || calls != 2 {
		t.Fatalf("CountTokens accepted a changed wire credential: err=%v, dispatches=%d", err, calls)
	}
	modelOverride := NewKimiExecutor(
		&config.Config{
			Payload: config.PayloadConfig{
				Override: []config.PayloadRule{
					{
						Models: []config.PayloadModelRule{{Name: "kimi-for-coding", Protocol: "claude"}},
						Params: map[string]any{"model": "different-wire-model"},
					},
				},
			},
		},
	)
	_, err = modelOverride.CountTokens(ctx, auth, req, opts)
	if statusErrCode(err) != http.StatusBadRequest || !strings.Contains(err.Error(), "model changed") || calls != 2 {
		t.Fatalf("CountTokens accepted a changed wire model: err=%v, dispatches=%d", err, calls)
	}
	redirect = true
	_, err = executor.CountTokens(ctx, auth, req, opts)
	if statusErrCode(err) != http.StatusTemporaryRedirect || calls != 3 {
		t.Fatalf("CountTokens followed a different endpoint: err=%v, dispatches=%d", err, calls)
	}
}

func TestKimiExecutorPreservesAssistantContentAndToolCallsFromResponsesHistory(t *testing.T) {
	var upstreamBody []byte
	ctx := util.WithRoundTripper(
		context.Background(), kimiTokenRoundTripper(
			func(req *http.Request) (*http.Response, error) {
				var errRead error
				upstreamBody, errRead = io.ReadAll(req.Body)
				if errRead != nil {
					return nil, errRead
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body: io.NopCloser(
						strings.NewReader(
							`{"id":"resp_test","object":"response","status":"completed","model":"k3","output"` +
								`:[{"type":"message","role":"assistant","content":[{"type":"output_text","` +
								`text":"done"}]}],"usage":{"total_tokens":2,"input_tokens":1,"output_tokens":` +
								`1}}`,
						),
					),
				}, nil
			},
		),
	)

	executor := NewKimiExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		ID:         "kimi-responses-history",
		Provider:   "kimi",
		Attributes: map[string]string{},
		Metadata:   map[string]any{"access_token": "test-token"},
	}
	payload := []byte(("{\n\t\t\"model\":\"kimi-k3\",\n\t\t\"input\":[\n\t\t\t{\"type\":\"reasoning\",\"id\":" +
		"\"rs_1\",\"summary\":[{\"type\":\"summary_text\",\"text\":\"inspect the next step\"}]},\n\t\t\t{\"" +
		"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"Step 3 " +
		"completed; continue to step 4.\"}]},\n\t\t\t{\"type\":\"function_call\",\"call_id\":\"call_4\",\"" +
		"name\":\"exec_command\",\"arguments\":\"{\\\"cmd\\\":\\\"pwd\\\"}\"},\n\t\t\t{\"type\":\"" +
		"function_call_output\",\"call_id\":\"call_4\",\"output\":\"ok\"}\n\t\t]\n\t}"))

	_, err := executor.Execute(
		ctx, auth, cliproxyexecutor.Request{
			Model:   "kimi-k3",
			Payload: payload,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatOpenAIResponse,
			OriginalRequest: payload,
		},
	)
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}

	input := gjson.GetBytes(upstreamBody, "input").Array()
	if got := len(input); got != 4 {
		t.Fatalf("upstream input count = %d, want 4; body=%s", got, upstreamBody)
	}
	if got := input[0].Get("summary.0.text").String(); got != "inspect the next step" {
		t.Fatalf("reasoning summary text = %q, want inspect the next step; body=%s", got, upstreamBody)
	}
	if got := input[1].Get("content.0.text").String(); got != "Step 3 completed; continue to step 4." {
		t.Fatalf("assistant content = %q, want preserved text; body=%s", got, upstreamBody)
	}
	if got := input[2].Get("call_id").String(); got != "call_4" {
		t.Fatalf("function call ID = %q, want call_4; body=%s", got, upstreamBody)
	}
	if got := input[3].Get("call_id").String(); got != "call_4" {
		t.Fatalf("function output call ID = %q, want call_4; body=%s", got, upstreamBody)
	}
}

func TestKimiExecutorClaudeStreamForwardsHeadersAndLogsKimiProvider(t *testing.T) {
	for _, test := range []struct {
		name, profile, provider, responseModel string
		withDelta                              bool
	}{
		{"original default", "", "", "k3", false},
		{"original CLI profile", "claude-code-cli", "", "kimi-k3", false},
		{"explicit headers precedence", "", "kimi", "k3", true},
	} {
		t.Run(
			test.name, func(t *testing.T) {
				gin.SetMode(gin.TestMode)
				recorder := httptest.NewRecorder()
				ginCtx, _ := gin.CreateTestContext(recorder)
				ginCtx.Request = httptest.NewRequest(http.MethodPost, "/v1/messages?beta=true", nil)
				if test.withDelta {
					ginCtx.Request.Header.Set("Anthropic-Beta", "gin-beta-must-not-win")
				}
				responseStart := "event: message_start\n" +
					`data: {"type":"message_start","message":{"id":"msg_test","type":"message","role":"assistant",` +
					`"model":"` + test.responseModel + `","content":[],"stop_reason":null,"stop_sequence":null,` +
					`"usage":{"input_tokens":1,"output_tokens":0}}}` + "\n\n"
				responseDelta := ""
				if test.withDelta {
					responseDelta = "event: message_delta\n" +
						`data: {"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},` +
						`"usage":{"output_tokens":1}}` + "\n\n"
				}

				var upstreamRequest *http.Request
				ctx := util.WithGinContext(context.Background(), ginCtx)
				ctx = util.WithRoundTripper(
					ctx, kimiTokenRoundTripper(
						func(req *http.Request) (*http.Response, error) {
							upstreamRequest = req.Clone(req.Context())
							upstreamRequest.Header = req.Header.Clone()
							return &http.Response{
								StatusCode: http.StatusOK,
								Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
								Body: io.NopCloser(
									strings.NewReader(
										responseStart + responseDelta + "event: message_stop\n" +
											`data: {"type":"message_stop"}` + "\n\n",
									),
								),
							}, nil
						},
					),
				)

				cfg := &config.Config{}
				cfg.RequestLog = true
				executor := NewKimiExecutor(cfg)
				auth := &cliproxyauth.Auth{
					ID:         "kimi-test-auth",
					Provider:   test.provider,
					Attributes: map[string]string{},
					Metadata:   map[string]any{"access_token": "test-token"},
				}
				if test.profile != "" {
					auth.Attributes["fingerprint_profile"] = test.profile
				}
				payload := []byte(
					`{"model":"kimi-k3","max_tokens":32,"messages":[{"role":"user","content":"hello"}]}`,
				)
				result, err := executor.ExecuteStream(
					ctx, auth, cliproxyexecutor.Request{
						Model:   "kimi-k3",
						Payload: payload,
					}, cliproxyexecutor.Options{
						Stream:          true,
						SourceFormat:    sdktranslator.FormatClaude,
						OriginalRequest: payload,
						Headers: http.Header{
							"Anthropic-Beta": []string{"client-beta-one", "client-beta-two"},
						},
					},
				)
				if err != nil {
					t.Fatalf("ExecuteStream() error = %v", err)
				}
				var output strings.Builder
				for chunk := range result.Chunks {
					if chunk.Err != nil {
						t.Fatalf("stream chunk error = %v", chunk.Err)
					}
					output.Write(chunk.Payload)
				}
				if !strings.Contains(output.String(), `"model":"kimi-k3"`) {
					t.Fatalf("stream output = %q, want requested model kimi-k3", output.String())
				}
				if upstreamRequest == nil {
					t.Fatal("upstream request was not captured")
				}
				wantURL := strings.TrimSuffix(kimiauth.APIBaseURL, "/") + "/v1/messages?beta=true"
				if got := upstreamRequest.URL.String(); got != wantURL {
					t.Fatalf("upstream URL = %q, want %q", got, wantURL)
				}
				upstreamBetas := upstreamRequest.Header.Get("Anthropic-Beta")
				if test.profile == "" && upstreamBetas != "client-beta-one,client-beta-two" {
					t.Fatalf("Anthropic-Beta = %q, want caller beta values only", upstreamBetas)
				}
				for _, beta := range []string{"oauth-2025-04-20", "interleaved-thinking-2025-05-14"} {
					if strings.Contains(upstreamBetas, beta) != (test.profile != "") {
						t.Fatalf("profile=%q beta %s presence differs: %q", test.profile, beta, upstreamBetas)
					}
				}
				for _, beta := range []string{"client-beta-one", "client-beta-two"} {
					if !strings.Contains(upstreamBetas, beta) {
						t.Fatalf("Anthropic-Beta = %q, want %q", upstreamBetas, beta)
					}
				}
				if strings.Contains(upstreamBetas, "gin-beta-must-not-win") {
					t.Fatalf(
						"Anthropic-Beta = %q, explicit options headers must take precedence",
						upstreamBetas,
					)
				}

				requestValue, ok := ginCtx.Get(apiRequestKey)
				if !ok {
					t.Fatal("missing API_REQUEST")
				}
				requestLog, ok := requestValue.(*logging.BoundedLogBuffer)
				if !ok {
					t.Fatalf("API_REQUEST type = %T, want *logging.BoundedLogBuffer", requestValue)
				}
				requestText := requestLog.String()
				for _, want := range []string{
					"=== API REQUEST 1 ===",
					"Upstream URL: " + wantURL,
					"Auth: provider=kimi",
					"Anthropic-Beta: " + upstreamBetas,
					`"model":"k3"`,
				} {
					if !strings.Contains(requestText, want) {
						t.Fatalf("API_REQUEST = %q, want %q", requestText, want)
					}
				}

				responseValue, ok := ginCtx.Get(apiResponseKey)
				if !ok {
					t.Fatal("missing API_RESPONSE")
				}
				responseLog, ok := responseValue.(*logging.BoundedLogBuffer)
				if !ok {
					t.Fatalf("API_RESPONSE type = %T, want *logging.BoundedLogBuffer", responseValue)
				}
				responseText := responseLog.String()
				for _, want := range []string{
					"=== API RESPONSE 1 ===", "Status: 200", `data: {"type":"message_stop"}`,
				} {
					if !strings.Contains(responseText, want) {
						t.Fatalf("API_RESPONSE = %q, want %q", responseText, want)
					}
				}
				for key, text := range map[string]string{apiRequestKey: requestText, apiResponseKey: responseText} {
					if strings.Contains(text, "<missing>") {
						t.Fatalf("%s contains an uncaptured request", key)
					}
				}
			},
		)
	}
}

func TestApplyKimiHeadersUsesBuildVersion(t *testing.T) {
	req, errRequest := http.NewRequest(http.MethodPost, "https://example.test", nil)
	if errRequest != nil {
		t.Fatalf("http.NewRequest() error = %v", errRequest)
	}
	applyKimiHeaders(req, "token", true)

	if got := req.Header.Get("User-Agent"); got != "CLIProxyAPI/"+buildinfo.Version {
		t.Fatalf("User-Agent = %q, want %q", got, "CLIProxyAPI/"+buildinfo.Version)
	}
	if got := req.Header.Get("X-Msh-Platform"); got != "CLIProxyAPI" {
		t.Fatalf("X-Msh-Platform = %q, want CLIProxyAPI", got)
	}
	if got := req.Header.Get("X-Msh-Version"); got != buildinfo.Version {
		t.Fatalf("X-Msh-Version = %q, want %q", got, buildinfo.Version)
	}
	if got := req.Header.Get("Accept"); got != "text/event-stream" {
		t.Fatalf("Accept = %q, want text/event-stream", got)
	}
}

func TestNormalizeKimiUpstreamModel(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"kimi-k3[1m]", "k3"},
		{"kimi-k3", "k3"},
		{"Kimi-K3[1M]", "k3"},
		{"k3[1m]", "k3"},
		{"k3", "k3"},
		{"kimi-k2.6", "k2.6"},
		{"kimi-k2.6[1m]", "k2.6"},
		{"kimi-k3(1024)", "k3(1024)"},
		{"kimi-k3[1m](1024)", "k3(1024)"},
		{"kimi-k2.6(high)", "k2.6(high)"},
		{"kimi-k2.6[1m](high)", "k2.6(high)"},
		{"kimi-k2.7-code", "kimi-for-coding"},
		{"kimi-k2.7-code-highspeed", "kimi-for-coding-highspeed"},
		{"Kimi-K2.7-Code", "kimi-for-coding"},
		{"kimi-k2.7-code-highspeed(high)", "kimi-for-coding-highspeed(high)"},
		{"kimi-k2.7-code[1m](high)", "kimi-for-coding(high)"},
		{"k2.7-code", "kimi-for-coding"},
		{"k2.7-code-highspeed", "kimi-for-coding-highspeed"},
		{"kimi-k3.2-flash", "k3.2-flash"},
		{"kimi-k3.2-flash[1m](high)", "k3.2-flash(high)"},
		{"kimi-k2.8", "kimi-for-coding"},
		{"kimi-k2.8-code", "kimi-for-coding"},
		{"Kimi-K2.8", "kimi-for-coding"},
		{"Kimi-K2.8-Code", "kimi-for-coding"},
		{"k2.8", "kimi-for-coding"},
		{"k2.8-code", "kimi-for-coding"},
		{"kimi-k2.8-preview", "kimi-for-coding"},
		{"k2.8-preview", "kimi-for-coding"},
		{"kimi-k2.8(max)", "kimi-for-coding(max)"},
		{"kimi-k2.8-code[1m](high)", "kimi-for-coding(high)"},
		{"kimi-for-coding", "kimi-for-coding"},
		{"kimi-for-coding-highspeed", "kimi-for-coding-highspeed"},
		{"Kimi-For-Coding", "kimi-for-coding"},
		{"kimi-for-coding-highspeed(high)", "kimi-for-coding-highspeed(high)"},
		{"kimi-for-coding[1m]", "kimi-for-coding"},
		{"for-coding", "kimi-for-coding"},
		{"for-coding-highspeed", "kimi-for-coding-highspeed"},
	}

	for _, c := range cases {
		got := normalizeKimiUpstreamModel(c.in)
		if got != c.want {
			t.Errorf("normalizeKimiUpstreamModel(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestNormalizeKimiTemperature(t *testing.T) {
	tests := []struct {
		name       string
		body       string
		wantExists bool
		want       float64
	}{
		{
			name:       "enabled valid",
			body:       `{"thinking":{"type":"enabled"},"temperature":1}`,
			wantExists: true,
			want:       1,
		},
		{name: "enabled invalid", body: `{"thinking":{"type":"enabled"},"temperature":0.6}`},
		{name: "default valid", body: `{"temperature":1}`, wantExists: true, want: 1},
		{name: "default invalid", body: `{"temperature":0.6}`},
		{
			name: "disabled valid", body: `{"thinking":{"type":"disabled"},"temperature":0.6}`, wantExists: true,
			want: 0.6,
		},
		{name: "disabled invalid", body: `{"thinking":{"type":"disabled"},"temperature":1}`},
		{name: "absent", body: `{"thinking":{"type":"enabled"}}`},
		{name: "original absent", body: `{"model":"kimi-for-coding"}`},
		{
			name:       "original enabled valid",
			body:       `{"model":"kimi-for-coding","thinking":{"type":"enabled","effort":"high"},"temperature":1.0}`,
			wantExists: true, want: 1,
		},
		{
			name: "original enabled invalid 0.7",
			body: `{"model":"kimi-for-coding","thinking":{"type":"enabled","effort":"high"},"temperature":0.7}`,
		},
		{
			name: "original enabled invalid 0.6",
			body: `{"model":"kimi-for-coding","thinking":{"type":"enabled","effort":"high"},"temperature":0.6}`,
		},
		{
			name: "original disabled valid",
			body: `{"model":"kimi-for-coding","thinking":{"type":"disabled"},"temperature":0.6}`, wantExists: true,
			want: 0.6,
		},
		{
			name: "original disabled invalid 1.0",
			body: `{"model":"kimi-for-coding","thinking":{"type":"disabled"},"temperature":1.0}`,
		},
		{
			name: "original disabled invalid 0.7",
			body: `{"model":"kimi-for-coding","thinking":{"type":"disabled"},"temperature":0.7}`,
		},
		{name: "original implicit enabled", body: `{"model":"kimi-for-coding","temperature":0.5}`},
	}
	for _, testCase := range tests {
		t.Run(
			testCase.name, func(t *testing.T) {
				out := normalizeKimiTemperature([]byte(testCase.body))
				temperature := gjson.GetBytes(out, "temperature")
				if temperature.Exists() != testCase.wantExists {
					t.Fatalf(
						"temperature exists = %t, want %t; body=%s",
						temperature.Exists(),
						testCase.wantExists,
						out,
					)
				}
				if testCase.wantExists && temperature.Float() != testCase.want {
					t.Fatalf("temperature = %v, want %v; body=%s", temperature.Float(), testCase.want, out)
				}
			},
		)
	}
}

func TestNormalizeKimiToolsInlinesLocalRefs(t *testing.T) {
	body := []byte(("{\n\t\t\"tools\":[{\"type\":\"function\",\"name\":\"lookup\",\"parameters\":{\"$defs\":{" +
		"\"entry\":{\"type\":\"string\"}},\"properties\":{\"value\":{\"$ref\":\"#/$defs/entry\"}}}}],\n\t\t\"" +
		"functions\":[{\"name\":\"legacy\",\"parameters\":{\"definitions\":{\"entry\":{\"type\":\"integer\"}}" +
		",\"properties\":{\"value\":{\"$ref\":\"#/definitions/entry\"}}}}]\n\t}"))
	out, err := normalizeKimiTools(body)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"tools.0.parameters", "functions.0.parameters"} {
		schema := gjson.GetBytes(out, path)
		if got := schema.Get("type").String(); got != "object" {
			t.Fatalf("%s type = %q, want object; body=%s", path, got, out)
		}
		if schema.Get("$defs").Exists() || schema.Get("definitions").Exists() ||
			schema.Get("properties.value.$ref").Exists() {
			t.Fatalf("%s retained definitions or $ref: %s", path, schema.Raw)
		}
	}
	if got := gjson.GetBytes(out, "tools.0.parameters.properties.value.type").String(); got != "string" {
		t.Fatalf("tool ref type = %q, want string; body=%s", got, out)
	}
	if got := gjson.GetBytes(out, "functions.0.parameters.properties.value.type").String(); got != "integer" {
		t.Fatalf("legacy function ref type = %q, want integer; body=%s", got, out)
	}
}

func TestKimiExecutorCountTokensUsesKimiUpstream(t *testing.T) {
	called := false
	ctx := util.WithRoundTripper(
		context.Background(), kimiTokenRoundTripper(
			func(req *http.Request) (*http.Response, error) {
				called = true
				wantURL := strings.TrimSuffix(kimiauth.APIBaseURL, "/") + "/v1/messages/count_tokens"
				if got := req.URL.Scheme + "://" + req.URL.Host + req.URL.Path; got != wantURL {
					t.Fatalf("count_tokens URL = %q, want %q", got, wantURL)
				}
				body, errRead := io.ReadAll(req.Body)
				if errRead != nil {
					t.Fatalf("read count_tokens body: %v", errRead)
				}
				if got := gjson.GetBytes(body, "model").String(); got != "k3" {
					t.Fatalf("count_tokens model = %q, want k3; body = %s", got, body)
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"input_tokens":7}`)),
				}, nil
			},
		),
	)
	executor := NewKimiExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		Provider:   "kimi",
		Attributes: map[string]string{},
		Metadata:   map[string]any{"access_token": "test-token"},
	}
	resp, errCount := executor.CountTokens(
		ctx, auth, cliproxyexecutor.Request{
			Model:   "kimi-k3",
			Payload: []byte(`{"model":"ignored","messages":[{"role":"user","content":"hello"}]}`),
		}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude},
	)
	if errCount != nil {
		t.Fatalf("CountTokens() error = %v", errCount)
	}
	if !called {
		t.Fatal("Kimi count_tokens upstream was not called")
	}
	if got := gjson.GetBytes(resp.Payload, "input_tokens").Int(); got != 7 {
		t.Fatalf("input_tokens = %d, want 7; payload = %s", got, resp.Payload)
	}
}

func TestNormalizeKimiToolMessageLinks_UsesCallIDFallback(t *testing.T) {
	body := []byte(("{\n\t\t\"messages\":[\n\t\t\t{\"role\":\"assistant\",\"tool_calls\":[{\"id\":\"" +
		"list_directory:1\",\"type\":\"function\",\"function\":{\"name\":\"list_directory\",\"arguments\":\"{" +
		"}\"}}]},\n\t\t\t{\"role\":\"tool\",\"call_id\":\"list_directory:1\",\"content\":\"[]\"}\n\t\t]\n\t}"))

	out, err := normalizeKimiToolMessageLinks(body)
	if err != nil {
		t.Fatalf("normalizeKimiToolMessageLinks() error = %v", err)
	}

	got := gjson.GetBytes(out, "messages.1.tool_call_id").String()
	if got != "list_directory:1" {
		t.Fatalf("messages.1.tool_call_id = %q, want %q", got, "list_directory:1")
	}
}

func TestNormalizeKimiToolMessageLinks_InferSinglePendingID(t *testing.T) {
	body := []byte(("{\n\t\t\"messages\":[\n\t\t\t{\"role\":\"assistant\",\"tool_calls\":[{\"id\":\"call_123\"" +
		",\"type\":\"function\",\"function\":{\"name\":\"read_file\",\"arguments\":\"{}\"}}]},\n\t\t\t{\"" +
		"role\":\"tool\",\"content\":\"file-content\"}\n\t\t]\n\t}"))

	out, err := normalizeKimiToolMessageLinks(body)
	if err != nil {
		t.Fatalf("normalizeKimiToolMessageLinks() error = %v", err)
	}

	got := gjson.GetBytes(out, "messages.1.tool_call_id").String()
	if got != "call_123" {
		t.Fatalf("messages.1.tool_call_id = %q, want %q", got, "call_123")
	}
}

func TestNormalizeKimiToolMessageLinks_AmbiguousMissingIDIsNotInferred(t *testing.T) {
	body := []byte(`{
		"messages":[
			{"role":"assistant","tool_calls":[
				{"id":"call_1","type":"function","function":{"name":"list_directory","arguments":"{}"}},
				{"id":"call_2","type":"function","function":{"name":"read_file","arguments":"{}"}}
			]},
			{"role":"tool","content":"result-without-id"}
		]
	}`)

	out, err := normalizeKimiToolMessageLinks(body)
	if err != nil {
		t.Fatalf("normalizeKimiToolMessageLinks() error = %v", err)
	}

	if gjson.GetBytes(out, "messages.1.tool_call_id").Exists() {
		t.Fatalf(
			"messages.1.tool_call_id should be absent for ambiguous case, got %q",
			gjson.GetBytes(out, "messages.1.tool_call_id").String(),
		)
	}
}

func TestNormalizeKimiToolMessageLinks_PreservesExistingToolCallID(t *testing.T) {
	body := []byte(("{\n\t\t\"messages\":[\n\t\t\t{\"role\":\"assistant\",\"tool_calls\":[{\"id\":\"call_1\"," +
		"\"type\":\"function\",\"function\":{\"name\":\"list_directory\",\"arguments\":\"{}\"}}]},\n\t\t\t{\"" +
		"role\":\"tool\",\"tool_call_id\":\"call_1\",\"call_id\":\"different-id\",\"content\":\"result\"}\n\t" +
		"\t]\n\t}"))

	out, err := normalizeKimiToolMessageLinks(body)
	if err != nil {
		t.Fatalf("normalizeKimiToolMessageLinks() error = %v", err)
	}

	got := gjson.GetBytes(out, "messages.1.tool_call_id").String()
	if got != "call_1" {
		t.Fatalf("messages.1.tool_call_id = %q, want %q", got, "call_1")
	}
}

func TestNormalizeKimiToolMessageLinks_InheritsPreviousReasoningForAssistantToolCalls(t *testing.T) {
	body := []byte("{\n\t\t\"messages\":[\n\t\t\t{\"role\":\"assistant\",\"content\":\"pla" +
		"n\",\"reasoning_content\":\"previous reasoning\"},\n\t\t\t{\"role\":\"" +
		`assistant","tool_calls":[{"id":"call_1","type":"function","function":{` +
		"\"name\":\"list_directory\",\"arguments\":\"{}\"}}]}\n\t\t]\n\t}")

	out, err := normalizeKimiToolMessageLinks(body)
	if err != nil {
		t.Fatalf("normalizeKimiToolMessageLinks() error = %v", err)
	}

	got := gjson.GetBytes(out, "messages.1.reasoning_content").String()
	if got != "previous reasoning" {
		t.Fatalf("messages.1.reasoning_content = %q, want %q", got, "previous reasoning")
	}
}

func TestNormalizeKimiToolMessageLinks_InsertsFallbackReasoningWhenMissing(t *testing.T) {
	body := []byte(("{\n\t\t\"messages\":[\n\t\t\t{\"role\":\"assistant\",\"tool_calls\":[{\"id\":\"call_1\"," +
		"\"type\":\"function\",\"function\":{\"name\":\"list_directory\",\"arguments\":\"{}\"}}]}\n\t\t]\n\t}"))

	out, err := normalizeKimiToolMessageLinks(body)
	if err != nil {
		t.Fatalf("normalizeKimiToolMessageLinks() error = %v", err)
	}

	reasoning := gjson.GetBytes(out, "messages.0.reasoning_content")
	if !reasoning.Exists() {
		t.Fatalf("messages.0.reasoning_content should exist")
	}
	if reasoning.String() != "[reasoning unavailable]" {
		t.Fatalf("messages.0.reasoning_content = %q, want %q", reasoning.String(), "[reasoning unavailable]")
	}
}

func TestNormalizeKimiToolMessageLinks_DoesNotReuseUnavailableReasoning(t *testing.T) {
	body := []byte(("{\n\t\t\"messages\":[\n\t\t\t{\"role\":\"assistant\",\"reasoning_content\":\"[reasoning " +
		"unavailable]\"},\n\t\t\t{\"role\":\"assistant\",\"content\":\"current summary\",\"tool_calls\":[{\"" +
		"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"list_directory\",\"arguments\":\"{}\"" +
		"}}]}\n\t\t]\n\t}"))
	out, err := normalizeKimiToolMessageLinks(body)
	if err != nil {
		t.Fatalf("normalizeKimiToolMessageLinks() error = %v", err)
	}
	if got := gjson.GetBytes(out, "messages.1.reasoning_content").String(); got != "current summary" {
		t.Fatalf("messages.1.reasoning_content = %q, want current summary", got)
	}
}

func TestNormalizeKimiToolMessageLinks_UnavailableDoesNotOverrideUsableReasoning(t *testing.T) {
	body := []byte(("{\n\t\t\"messages\":[\n\t\t\t{\"role\":\"assistant\",\"reasoning_content\":\"real " +
		"reasoning\"},\n\t\t\t{\"role\":\"assistant\",\"reasoning_content\":\"[reasoning unavailable]\"},\n\t" +
		"\t\t{\"role\":\"assistant\",\"tool_calls\":[{\"id\":\"call_1\",\"type\":\"function\",\"function\":{" +
		"\"name\":\"list_directory\",\"arguments\":\"{}\"}}]}\n\t\t]\n\t}"))
	out, err := normalizeKimiToolMessageLinks(body)
	if err != nil {
		t.Fatalf("normalizeKimiToolMessageLinks() error = %v", err)
	}
	if got := gjson.GetBytes(out, "messages.2.reasoning_content").String(); got != "real reasoning" {
		t.Fatalf("messages.2.reasoning_content = %q, want real reasoning", got)
	}
}

func TestNormalizeKimiToolMessageLinks_ReplacesUnavailableReasoning(t *testing.T) {
	body := []byte(("{\n\t\t\"messages\":[\n\t\t\t{\"role\":\"assistant\",\"content\":\"assistant summary\",\"" +
		"tool_calls\":[{\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"list_directory\",\"" +
		"arguments\":\"{}\"}}],\"reasoning_content\":\"[reasoning unavailable]\"}\n\t\t]\n\t}"))
	out, err := normalizeKimiToolMessageLinks(body)
	if err != nil {
		t.Fatalf("normalizeKimiToolMessageLinks() error = %v", err)
	}
	if got := gjson.GetBytes(out, "messages.0.reasoning_content").String(); got != "assistant summary" {
		t.Fatalf("messages.0.reasoning_content = %q, want assistant summary", got)
	}
}

func TestNormalizeKimiToolMessageLinks_UsesContentAsReasoningFallback(t *testing.T) {
	body := []byte("{\n\t\t\"messages\":[\n\t\t\t{\"role\":\"assistant\",\"content\":[{\"t" +
		`ype":"text","text":"first line"},{"type":"text","text":"second line"}]` +
		`,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"li` +
		"st_directory\",\"arguments\":\"{}\"}}]}\n\t\t]\n\t}")

	out, err := normalizeKimiToolMessageLinks(body)
	if err != nil {
		t.Fatalf("normalizeKimiToolMessageLinks() error = %v", err)
	}

	got := gjson.GetBytes(out, "messages.0.reasoning_content").String()
	if got != "first line\nsecond line" {
		t.Fatalf("messages.0.reasoning_content = %q, want %q", got, "first line\nsecond line")
	}
}

func TestNormalizeKimiToolMessageLinks_ReplacesEmptyReasoningContent(t *testing.T) {
	body := []byte(("{\n\t\t\"messages\":[\n\t\t\t{\"role\":\"assistant\",\"content\":\"assistant summary\",\"" +
		"tool_calls\":[{\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"list_directory\",\"" +
		"arguments\":\"{}\"}}],\"reasoning_content\":\"\"}\n\t\t]\n\t}"))

	out, err := normalizeKimiToolMessageLinks(body)
	if err != nil {
		t.Fatalf("normalizeKimiToolMessageLinks() error = %v", err)
	}

	got := gjson.GetBytes(out, "messages.0.reasoning_content").String()
	if got != "assistant summary" {
		t.Fatalf("messages.0.reasoning_content = %q, want %q", got, "assistant summary")
	}
}

func TestNormalizeKimiToolMessageLinks_PreservesExistingAssistantReasoning(t *testing.T) {
	body := []byte(("{\n\t\t\"messages\":[\n\t\t\t{\"role\":\"assistant\",\"tool_calls\":[{\"id\":\"call_1\"," +
		"\"type\":\"function\",\"function\":{\"name\":\"list_directory\",\"arguments\":\"{}\"}}],\"" +
		"reasoning_content\":\"keep me\"}\n\t\t]\n\t}"))

	out, err := normalizeKimiToolMessageLinks(body)
	if err != nil {
		t.Fatalf("normalizeKimiToolMessageLinks() error = %v", err)
	}

	got := gjson.GetBytes(out, "messages.0.reasoning_content").String()
	if got != "keep me" {
		t.Fatalf("messages.0.reasoning_content = %q, want %q", got, "keep me")
	}
}

func TestNormalizeKimiToolMessageLinks_RepairsIDsAndReasoningTogether(t *testing.T) {
	body := []byte(("{\n\t\t\"messages\":[\n\t\t\t{\"role\":\"assistant\",\"tool_calls\":[{\"id\":\"call_1\"," +
		"\"type\":\"function\",\"function\":{\"name\":\"list_directory\",\"arguments\":\"{}\"}}],\"" +
		"reasoning_content\":\"r1\"},\n\t\t\t{\"role\":\"tool\",\"call_id\":\"call_1\",\"content\":\"[]\"},\n" +
		"\t\t\t{\"role\":\"assistant\",\"tool_calls\":[{\"id\":\"call_2\",\"type\":\"function\",\"function\":" +
		"{\"name\":\"read_file\",\"arguments\":\"{}\"}}]},\n\t\t\t{\"role\":\"tool\",\"call_id\":\"call_2\"," +
		"\"content\":\"file\"}\n\t\t]\n\t}"))

	out, err := normalizeKimiToolMessageLinks(body)
	if err != nil {
		t.Fatalf("normalizeKimiToolMessageLinks() error = %v", err)
	}

	if got := gjson.GetBytes(out, "messages.1.tool_call_id").String(); got != "call_1" {
		t.Fatalf("messages.1.tool_call_id = %q, want %q", got, "call_1")
	}
	if got := gjson.GetBytes(out, "messages.3.tool_call_id").String(); got != "call_2" {
		t.Fatalf("messages.3.tool_call_id = %q, want %q", got, "call_2")
	}
	if got := gjson.GetBytes(out, "messages.2.reasoning_content").String(); got != "r1" {
		t.Fatalf("messages.2.reasoning_content = %q, want %q", got, "r1")
	}
}

func TestNormalizeKimiToolMessageLinks_DropsEmptyAssistantWithoutToolLink(t *testing.T) {
	body := []byte(`{
		"messages":[
			{"role":"user","content":"start"},
			{"role":"assistant","content":""},
			{"role":"assistant","content":"   "},
			{"role":"assistant","content":"","tool_calls":null},
			{"role":"assistant","content":[{"type":"text","text":"  "}]},
			{"role":"assistant"},
			{"role":"assistant","content":"keep"},
			{"role":"user","content":"next"}
		]
	}`)

	out, err := normalizeKimiToolMessageLinks(body)
	if err != nil {
		t.Fatalf("normalizeKimiToolMessageLinks() error = %v", err)
	}

	messages := gjson.GetBytes(out, "messages").Array()
	if len(messages) != 3 {
		t.Fatalf("messages length = %d, want 3, raw = %s", len(messages), gjson.GetBytes(out, "messages").Raw)
	}
	if got := messages[0].Get("content").String(); got != "start" {
		t.Fatalf("messages.0.content = %q, want %q", got, "start")
	}
	if got := messages[1].Get("content").String(); got != "keep" {
		t.Fatalf("messages.1.content = %q, want %q", got, "keep")
	}
	if got := messages[2].Get("content").String(); got != "next" {
		t.Fatalf("messages.2.content = %q, want %q", got, "next")
	}
}

func TestNormalizeKimiToolMessageLinks_PreservesAssistantWithToolLinkOrReasoning(t *testing.T) {
	body := []byte("{\n\t\t\"messages\":[\n\t\t\t{\"role\":\"assistant\",\"content\":\"\"," +
		`"tool_calls":[{"id":"call_1","type":"function","function":{"name":"lis` +
		"t_directory\",\"arguments\":\"{}\"}}]},\n\t\t\t{\"role\":\"assistant\"" +
		`,"content":"","function_call":{"name":"legacy_call","arguments":"{}"}}` +
		",\n\t\t\t{\"role\":\"assistant\",\"content\":\"\",\"reasoning_content" +
		"\":\"thought\"},\n\t\t\t{\"role\":\"assistant\",\"content\":[{\"type\"" +
		":\"text\",\"text\":\" visible \"}]}\n\t\t]\n\t}")

	out, err := normalizeKimiToolMessageLinks(body)
	if err != nil {
		t.Fatalf("normalizeKimiToolMessageLinks() error = %v", err)
	}

	messages := gjson.GetBytes(out, "messages").Array()
	if len(messages) != 4 {
		t.Fatalf("messages length = %d, want 4, raw = %s", len(messages), gjson.GetBytes(out, "messages").Raw)
	}
	if !messages[0].Get("tool_calls").Exists() {
		t.Fatalf("messages.0.tool_calls should exist")
	}
	if !messages[1].Get("function_call").Exists() {
		t.Fatalf("messages.1.function_call should exist")
	}
	if got := messages[2].Get("reasoning_content").String(); got != "thought" {
		t.Fatalf("messages.2.reasoning_content = %q, want %q", got, "thought")
	}
	if got := messages[3].Get("content.0.text").String(); got != " visible " {
		t.Fatalf("messages.3.content.0.text = %q, want %q", got, " visible ")
	}
}

func TestKimiResponseTranslationFailureMatchesUsage(t *testing.T) {
	for _, provider := range []string{"kimi", "kimi-ai"} {
		for _, mode := range []struct {
			name   string
			format sdktranslator.Format
			stream bool
			path   string
		}{
			{"chat", sdktranslator.FormatOpenAI, false, "/v1/chat/completions"},
			{"chat-stream", sdktranslator.FormatOpenAI, true, "/v1/chat/completions"},
			{"responses", sdktranslator.FormatOpenAIResponse, false, "/v1/responses"},
			{"responses-stream", sdktranslator.FormatOpenAIResponse, true, "/v1/responses"},
		} {
			for _, tc := range []struct {
				name       string
				errorState bool
				output     []byte
				failed     bool
			}{
				{"empty-with-error", true, nil, true},
				{"output-with-error", true, []byte(`{"error":"translation rejected"}`), true},
				{"empty-without-error", false, nil, true},
				{"success", false, []byte(`{"result":"ok"}`), false},
			} {
				if mode.stream && tc.name == "empty-without-error" {
					continue
				}
				t.Run(
					provider+"/"+mode.name+"/"+tc.name, func(t *testing.T) {
						format := sdktranslator.Format("formal-" + provider + "-" + mode.name + "-" + tc.name)
						setState := func(param *any) {
							if tc.errorState {
								*param = xaiCompactTranslationFailure{}
							}
						}
						sdktranslator.Register(
							format, mode.format, nil, sdktranslator.ResponseTransform{
								NonStream: func(_ context.Context, _ string, _, _, _ []byte, param *any) []byte {
									setState(param)
									return bytes.Clone(tc.output)
								},
								Stream: func(_ context.Context, _ string, _, _, raw []byte, param *any) [][]byte {
									if !bytes.HasPrefix(raw, []byte("data:")) ||
										bytes.Equal(bytes.TrimSpace(raw), []byte("data: [DONE]")) {
										return nil
									}
									setState(param)
									if len(tc.output) == 0 {
										return nil
									}
									return [][]byte{bytes.Clone(tc.output)}
								},
							},
						)
						t.Cleanup(
							func() {
								sdktranslator.Register(
									format, mode.format, nil, sdktranslator.ResponseTransform{},
								)
							},
						)
						ctx, finish := xaiOutcomeContext(t)
						calls := 0
						ctx = util.WithRoundTripper(
							ctx, xaiOutcomeTransport(
								func(req *http.Request) (*http.Response, error) {
									calls++
									if req.URL.Host != "kimi-fixture.invalid" || req.URL.Path != mode.path {
										return nil, errors.New(
											"unexpected synthetic target: " + req.URL.String(),
										)
									}
									body := `{"id":"kimi-chat","choices":[{"message":` +
										`{"role":"assistant","content":"ok"},` +
										`"delta":{"content":"ok"},"finish_reason":"stop"}],` +
										`"usage":{"prompt_tokens":7,"completion_tokens":3,"total_tokens":10}}`
									if mode.format == sdktranslator.FormatOpenAIResponse {
										body = (`{"id":"kimi-response","object":"response","status":` +
											`"completed",` +
											`"output`) +
											`":[],"usage":{"input_tokens":7,"output_tokens":3,"total_tokens":10}}`
										if mode.stream {
											body = `{"type":"response.completed","response":` + body + `}`
										}
									}
									if mode.stream {
										body = "data: " + body + "\n\n"
									}
									return xaiOutcomeHTTPResponse(req, body), nil
								},
							),
						)
						exec := NewKimiExecutor(&config.Config{})
						if provider == "kimi-ai" {
							exec = NewKimiAIExecutor(&config.Config{})
						}
						auth := &cliproxyauth.Auth{
							ID: "kimi-translation-synthetic", Provider: provider, Attributes: map[string]string{
								"base_url": "https://kimi-fixture.invalid/v1", "api_key": "synthetic-fixture",
							},
						}
						payload := []byte(`{"messages":[{"role":"user","content":"hello"}]}`)
						if mode.format == sdktranslator.FormatOpenAIResponse {
							payload = []byte(`{"input":"hello"}`)
						}
						req := cliproxyexecutor.Request{Model: "kimi-k3", Payload: payload}
						opts := cliproxyexecutor.Options{
							SourceFormat: mode.format, ResponseFormat: format, Stream: mode.stream,
						}
						var output []byte
						var resultErr error
						if mode.stream {
							result, err := exec.ExecuteStream(ctx, auth, req, opts)
							if err != nil {
								t.Fatal(err)
							}
							for chunk := range result.Chunks {
								output = append(output, chunk.Payload...)
								if chunk.Err != nil {
									resultErr = chunk.Err
								}
							}
						} else {
							response, err := exec.Execute(ctx, auth, req, opts)
							output, resultErr = response.Payload, err
						}
						if tc.failed {
							if statusErrCode(resultErr) != http.StatusBadGateway || len(output) != 0 {
								t.Errorf("translation failure accepted: error=%v output=%s", resultErr, output)
							}
							if tc.errorState && resultErr != nil && !strings.Contains(
								resultErr.Error(), "translation rejected",
							) {
								t.Errorf("translation reason lost: %v", resultErr)
							}
						} else if resultErr != nil || !bytes.Equal(output, tc.output) {
							t.Errorf("success changed: error=%v output=%s", resultErr, output)
						}
						if calls != 1 {
							t.Errorf("calls=%d, want 1", calls)
						}
						records := finish()
						if len(records) != 1 {
							t.Fatalf("usage records=%d, want 1", len(records))
						}
						record := records[0]
						if record.Failed != tc.failed || record.Completed == tc.failed ||
							record.Detail.InputTokens != 7 ||
							record.Detail.OutputTokens != 3 ||
							record.Detail.TotalTokens != 10 {
							t.Errorf("usage contradicts final outcome: %+v", record)
						}
						if tc.failed && record.Fail.Body == "" {
							t.Errorf("failure reason missing: %+v", record)
						}
					},
				)
			}
		}
	}
}
