package executor

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/home"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/usage"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

func TestOpenAICompatExecutorUsesConfigSnapshot(t *testing.T) {
	cfg := &config.Config{}
	var absent *OpenAICompatExecutor
	if executor := NewOpenAICompatExecutor("compat", cfg); !executor.UsesConfig(cfg) ||
		executor.UsesConfig(&config.Config{}) || executor.UsesConfig(nil) || absent.UsesConfig(cfg) {
		t.Fatal("executor did not distinguish configuration owners")
	}
}

func TestOpenAICompatExecutorAcceptedStreamTerminal(t *testing.T) {
	const delta = ((`{"id":"chat_fixture","model":"compat-model",` +
		`"object":"chat.completion.chunk","choices":[{"index":0,`) +
		`"delta":{"role":"assistant","content":"partial answer"},"finish_reason":null}]}`)
	const finish = (`{"id":"chat_fixture","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},` +
		`"finish_reason":"stop"}]}`)
	const usageFrame = (("data: {\"choices\":[],\r\ndata: \"usage\":{\"prompt_tokens\":7," +
		"\"completion_tokens\":3,\"total_tokens\":10}") +
		"}\r\n\r\n")
	readFailure := errors.New("synthetic response interrupted")
	for _, tc := range []struct {
		name, after, marker string
		format              sdktranslator.Format
		readErr             error
		outcome             cliproxyexecutor.ExecutionOutcome
	}{
		{
			"Claude usage before truncated EOF", usageFrame, "", sdktranslator.FormatClaude, nil,
			cliproxyexecutor.ExecutionOutcomeUnknown,
		},
		{
			"Claude finish before EOF", usageFrame + string(encodeSSEDataFrame([]byte(finish))), "message_stop",
			sdktranslator.FormatClaude, nil, "",
		},
		{
			"Claude delivered terminal", string(encodeSSEDataFrame([]byte(finish))) + usageFrame, "message_stop",
			sdktranslator.FormatClaude, readFailure, "",
		},
		{"Claude actual DONE", usageFrame + "data: [DONE]\n\n", "message_stop", sdktranslator.FormatClaude, nil, ""},
		{
			"Claude incomplete DONE frame", usageFrame + "data: [DONE]\n", "", sdktranslator.FormatClaude, nil,
			cliproxyexecutor.ExecutionOutcomeUnknown,
		},
		{
			"Responses failed with usage",
			("event: response.failed\n\ndata: {\"response\":{\"error\":{\"status\":429,\"message\":\"synthetic " +
				"generation failed\"},\"usage\":{\"input_tokens\":7,\"output_tokens\":3,\"total_tokens\":10}}}" +
				"\n\ndata: [DONE]\n\n"),
			"", sdktranslator.FormatOpenAIResponse, nil, cliproxyexecutor.ExecutionOutcomeFailed,
		},
		{
			"Responses unfinished choice",
			("data: {\"choices\":[{\"index\":0,\"finish_reason\":\"stop\"},{\"index\":1,\"delta\":{" +
				"\"content\":\"unfinished choice\"}}]}\n\n") + usageFrame,
			"", sdktranslator.FormatOpenAIResponse, nil, cliproxyexecutor.ExecutionOutcomeUnknown,
		},
		{
			"Responses truncated transport", usageFrame + "data: {\"type\":", "", sdktranslator.FormatOpenAIResponse,
			readFailure, cliproxyexecutor.ExecutionOutcomeUnknown,
		},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				capture := &captureUsagePlugin{records: make(chan usage.Record, 4)}
				registerTestUsagePlugin(t, capture)
				input := []byte(`{"model":"compat-model","messages":[{"role":"user","content":"hello"}],"stream":true}`)
				ctx := util.WithRoundTripper(
					t.Context(), openAICompatRoundTripFunc(
						func(req *http.Request) (*http.Response, error) {
							wire := string(encodeSSEDataFrame([]byte(delta))) + tc.after
							var reader io.Reader = strings.NewReader(wire)
							if tc.readErr != nil {
								reader = &terminalErrorReader{data: []byte(wire), err: tc.readErr}
							}
							return &http.Response{StatusCode: 200, Body: io.NopCloser(reader), Request: req}, nil
						},
					),
				)
				auth := &cliproxyauth.Auth{Attributes: map[string]string{"base_url": "http://127.0.0.1:1/v1"}}
				result, err := NewOpenAICompatExecutor("compat", &config.Config{}).ExecuteStream(
					ctx, auth,
					cliproxyexecutor.Request{Model: "compat-model", Payload: input},
					cliproxyexecutor.Options{
						SourceFormat: sdktranslator.FormatOpenAI, ResponseFormat: tc.format, Stream: true,
					},
				)
				if err != nil {
					t.Fatal(err)
				}
				output, streamErr := collectOpenAICompatFusionStream(t, result)
				if !strings.Contains(output, "partial answer") {
					t.Fatalf("initial delta was not delivered: %s", output)
				}
				if tc.outcome != "" {
					assertOpenAICompatAcceptedError(t, streamErr, tc.outcome)
					if strings.Contains(output, `"type":"response.completed"`) || strings.Contains(
						output, `"type":"message_stop"`,
					) {
						t.Fatalf("unconfirmed output ended with a success event: %s", output)
					}
					if tc.readErr != nil && !errors.Is(streamErr, tc.readErr) {
						t.Fatalf("transport cause was lost: %v", streamErr)
					}
					if tc.outcome == cliproxyexecutor.ExecutionOutcomeFailed {
						var upstream interface{ StatusCode() int }
						if !errors.As(streamErr, &upstream) || upstream.StatusCode() != http.StatusTooManyRequests ||
							!strings.Contains(streamErr.Error(), "synthetic generation failed") {
							t.Fatalf("accepted failed event lost its status or body: %v", streamErr)
						}
					}
				} else if streamErr != nil || strings.Count(output, `"type":"`+tc.marker+`"`) != 1 {
					t.Fatalf("terminal %q was not delivered once: %s; %v", tc.marker, output, streamErr)
				}
				record := awaitOpenAICompatUsage(t, capture)
				if record.Failed != (tc.outcome != "") || record.Detail.InputTokens != 7 ||
					record.Detail.OutputTokens != 3 ||
					record.Detail.TotalTokens != 10 {
					t.Fatalf("wrong terminal usage: %+v", record)
				}
				select {
				case extra := <-capture.records:
					t.Fatalf("duplicate usage: %+v", extra)
				default:
				}
			},
		)
	}
}

func assertOpenAICompatAcceptedError(t *testing.T, err error, outcome cliproxyexecutor.ExecutionOutcome) {
	t.Helper()
	var typed cliproxyexecutor.ExecutionDispositionError
	if !errors.As(err, &typed) {
		t.Fatalf("missing response disposition: %v", err)
	}
	if got := typed.ExecutionDisposition(); got.DispatchPhase != cliproxyexecutor.DispatchPhaseResponseStarted ||
		got.Outcome != outcome || got.RetryDirective != cliproxyexecutor.RetryDirectiveNoRetry ||
		got.EffectScope != cliproxyexecutor.StateEffectScopeRequest {
		t.Fatalf("response disposition=%+v; want outcome=%s and request-only no-retry", got, outcome)
	}
}

func collectOpenAICompatFusionStream(t *testing.T, result *cliproxyexecutor.StreamResult) (string, error) {
	t.Helper()
	var output strings.Builder
	var streamErr error
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			if streamErr != nil {
				t.Fatalf("multiple stream errors: %v, %v", streamErr, chunk.Err)
			}
			streamErr = chunk.Err
		} else {
			output.Write(chunk.Payload)
		}
	}
	return output.String(), streamErr
}

func TestOpenAICompatExecutorTruncatedBootstrapDoesNotRedispatch(t *testing.T) {
	ctx := home.WithClientScope(t.Context(), home.ClientScope{ID: t.Name(), Enabled: false})
	cfg := &config.Config{}
	manager := cliproxyauth.NewManager(nil, nil, nil)
	manager.SetHomeClientProvider(func() cliproxyauth.HomeClient { return nil })
	manager.SetConfig(cfg)
	manager.SetRetryConfig(2, time.Second, 2)
	manager.RegisterExecutor(NewOpenAICompatExecutor("compat-fixture", cfg))
	for _, suffix := range []string{"first", "second"} {
		auth, err := manager.Register(
			cliproxyauth.WithSkipPersist(ctx), &cliproxyauth.Auth{
				ID: t.Name() + "/" + suffix, Provider: "compat-fixture", Status: cliproxyauth.StatusActive,
				Attributes: map[string]string{"base_url": "http://127.0.0.1:1/v1", "api_key": "fixture-" + suffix},
			},
		)
		if err != nil {
			t.Fatal(err)
		}
		registry.GetGlobalRegistry().RegisterClient(
			auth.ID, "compat-fixture", []*registry.ModelInfo{{ID: "compat-fixture-model"}},
		)
		manager.RefreshSchedulerEntry(auth.ID)
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })
	}
	t.Cleanup(func() { _ = manager.StopDeferredAuthRecreates(context.Background()) })
	calls := 0
	manager.SetRoundTripperProvider(
		codexReplayTransportProvider{
			transport: openAICompatRoundTripFunc(
				func(req *http.Request) (*http.Response, error) {
					calls++
					return &http.Response{
						StatusCode: http.StatusOK, Header: http.Header{"Retry-After": {"0"}},
						Body: io.NopCloser(strings.NewReader(": accepted\n\n")), Request: req,
					}, nil
				},
			),
		},
	)
	payload := []byte(`{"model":"compat-fixture-model","input":"hello","stream":true}`)
	result, err := manager.ExecuteStream(
		ctx, []string{"compat-fixture"}, cliproxyexecutor.Request{
			Model: "compat-fixture-model", Payload: payload,
		}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse, Stream: true},
	)
	if err == nil {
		_, err = collectOpenAICompatFusionStream(t, result)
	}
	assertOpenAICompatAcceptedError(t, err, cliproxyexecutor.ExecutionOutcomeUnknown)
	if calls != 1 {
		t.Fatalf("accepted bootstrap dispatched %d times", calls)
	}
	for _, suffix := range []string{"first", "second"} {
		state, ok := manager.GetByID(t.Name() + "/" + suffix)
		if !ok || state.Unavailable || !state.NextRetryAfter.IsZero() {
			t.Fatalf("truncation changed credential availability: %+v", state)
		}
		if model := state.ModelStates["compat-fixture-model"]; model != nil &&
			(model.Unavailable || !model.NextRetryAfter.IsZero()) {
			t.Fatalf("truncation cooled model: %+v", model)
		}
	}
}

func TestOpenAICompatExecutorPreservesPartialHTTPResponse(t *testing.T) {
	for _, method := range []string{"chat", "chat-stream", "images", "images-stream"} {
		for _, status := range []int{http.StatusOK, http.StatusTooManyRequests} {
			t.Run(
				method+"/"+http.StatusText(status), func(t *testing.T) {
					ginCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
					ctx := util.WithGinContext(t.Context(), ginCtx)
					const raw = `{"error":{"message":"synthetic raw response"}`
					wire := raw
					if method == "chat-stream" && status == http.StatusOK {
						wire = "data: " + raw
					}
					ctx = util.WithRoundTripper(
						ctx, openAICompatRoundTripFunc(
							func(req *http.Request) (*http.Response, error) {
								return &http.Response{
									StatusCode: status, Header: http.Header{"Retry-After": {"7"}}, Request: req,
									Body: io.NopCloser(
										&terminalErrorReader{
											data: []byte(wire), err: io.ErrUnexpectedEOF,
										},
									),
								}, nil
							},
						),
					)
					executor := NewOpenAICompatExecutor("compat", &config.Config{RequestLog: true})
					auth := &cliproxyauth.Auth{Attributes: map[string]string{"base_url": "http://127.0.0.1:1/v1"}}
					payload := []byte(`{"model":"fixture","messages":[{"role":"user","content":"hi"}]}`)
					opts := cliproxyexecutor.Options{
						SourceFormat: sdktranslator.FormatOpenAI, Stream: strings.HasSuffix(method, "-stream"),
					}
					if strings.HasPrefix(method, "images") {
						opts.SourceFormat = sdktranslator.FromString("openai-image")
						payload = []byte(`{"model":"fixture","prompt":"hi"}`)
					}
					req := cliproxyexecutor.Request{Model: "fixture", Payload: payload}
					var err error
					if opts.Stream {
						var result *cliproxyexecutor.StreamResult
						result, err = executor.ExecuteStream(ctx, auth, req, opts)
						if err == nil {
							_, err = collectOpenAICompatFusionStream(t, result)
						}
					} else {
						_, err = executor.Execute(ctx, auth, req, opts)
					}
					if !errors.Is(err, io.ErrUnexpectedEOF) {
						t.Fatalf("body read cause was lost: %v", err)
					}
					assertOpenAICompatAcceptedError(t, err, cliproxyexecutor.ExecutionOutcomeUnknown)
					logBody := requestLogFallbackBuffer(ginCtx, apiResponseKey).String()
					if !strings.Contains(logBody, raw) || !strings.Contains(logBody, io.ErrUnexpectedEOF.Error()) {
						t.Fatalf("request capture lost status/body/error evidence: %s", logBody)
					}
					if status != http.StatusOK {
						var upstream interface {
							StatusCode() int
							RetryAfter() *time.Duration
						}
						if !errors.As(err, &upstream) || upstream.StatusCode() != status || err.Error() != raw ||
							upstream.RetryAfter() == nil || *upstream.RetryAfter() != 7*time.Second {
							t.Fatalf("raw rejection evidence changed: %v", err)
						}
					}
				},
			)
		}
	}
}

func TestOpenAICompatExecutorExpiredRetryDate(t *testing.T) {
	for _, status := range []int{http.StatusTooManyRequests, http.StatusServiceUnavailable} {
		for _, stream := range []bool{false, true} {
			ctx := util.WithRoundTripper(
				t.Context(), openAICompatRoundTripFunc(
					func(req *http.Request) (*http.Response, error) {
						return &http.Response{
							StatusCode: status, Header: http.Header{"Retry-After": {"Wed, 21 Oct 2015 07:28:00 GMT"}},
							Body:    io.NopCloser(strings.NewReader(`{"error":{"code":"TPMRateLimitExceeded"}}`)),
							Request: req,
						}, nil
					},
				),
			)
			instance := NewOpenAICompatExecutor("compat", &config.Config{})
			auth := &cliproxyauth.Auth{Attributes: map[string]string{"base_url": "http://127.0.0.1:1/v1"}}
			req := cliproxyexecutor.Request{
				Model: "fixture", Payload: []byte(`{"messages":[{"role":"user","content":"hi"}]}`),
			}
			opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI, Stream: stream}
			var err error
			if stream {
				_, err = instance.ExecuteStream(ctx, auth, req, opts)
			} else {
				_, err = instance.Execute(ctx, auth, req, opts)
			}
			var retryAfter interface{ RetryAfter() *time.Duration }
			if !errors.As(err, &retryAfter) || retryAfter.RetryAfter() == nil || *retryAfter.RetryAfter() != 0 {
				t.Fatalf("status=%d stream=%t lost the explicit expired date: %v", status, stream, err)
			}
			var typed cliproxyexecutor.ExecutionDispositionError
			if status == http.StatusServiceUnavailable && (!errors.As(
				err, &typed,
			) || typed.ExecutionDisposition().RetryDirective != cliproxyexecutor.RetryDirectiveNoRetry) {
				t.Fatalf("expired date authorized re-dispatch of a 503: %v", err)
			}
		}
	}
}

func TestOpenAICompatExecutorImageUsageAcrossReadBoundaries(t *testing.T) {
	const usageLine = `"usage":{"input_tokens":10,"output_tokens":4,"total_tokens":14}`
	const fragment = `data: {"type":"response.completed","response":{"model":"unframed-model"}}`
	const continuation = "invalid\n\n"
	for _, tc := range []struct {
		name    string
		wire    string
		readErr error
	}{
		{
			"large complete",
			"data: {\"type\":\"image_generation.completed\",\"model\":\"image-served\",\"b64_json\":\"" +
				strings.Repeat("A", 1<<20) + "\",\r\ndata: " + usageLine + "}\r\n\r\n", nil,
		},
		{
			"observed before transport error",
			"data: {\"type\":\"image_edit.completed\",\"model\":\"image-served\",\n" +
				"data: " + usageLine + "}\n\n", io.ErrUnexpectedEOF,
		},
		{
			"usage on native error",
			("event: image_edit.failed\ndata: {\"error\":{\"message\":\"synthetic error\"}," +
				"\"model\":\"image-served\",\n") +
				"data: " + usageLine + "}\n\n", nil,
		},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				capture := &captureUsagePlugin{records: make(chan usage.Record, 4)}
				registerTestUsagePlugin(t, capture)
				ctx := util.WithRoundTripper(
					t.Context(), openAICompatRoundTripFunc(
						func(req *http.Request) (*http.Response, error) {
							reader := io.MultiReader(
								strings.NewReader(fragment), strings.NewReader(continuation+tc.wire),
							)
							if tc.readErr != nil {
								reader = io.MultiReader(reader, &terminalErrorReader{err: tc.readErr})
							}
							return &http.Response{StatusCode: 200, Request: req, Body: io.NopCloser(reader)}, nil
						},
					),
				)
				result, err := NewOpenAICompatExecutor("compat", &config.Config{}).ExecuteStream(
					ctx,
					&cliproxyauth.Auth{Attributes: map[string]string{"base_url": "http://127.0.0.1:1/v1"}},
					cliproxyexecutor.Request{Model: "image-fixture", Payload: []byte(`{"prompt":"image fixture"}`)},
					cliproxyexecutor.Options{SourceFormat: sdktranslator.FromString("openai-image"), Stream: true},
				)
				if err != nil {
					t.Fatal(err)
				}
				body, streamErr := collectOpenAICompatFusionStream(t, result)
				wantWire := fragment + continuation + tc.wire
				if body != wantWire || !errors.Is(streamErr, tc.readErr) {
					t.Fatalf(
						"media passthrough changed: bytes=%d want=%d; read error=%v", len(body), len(wantWire),
						streamErr,
					)
				}
				record := awaitOpenAICompatUsage(t, capture)
				if !record.Stream || record.Failed != (tc.name != "large complete") ||
					record.Detail.InputTokens != 10 ||
					record.Detail.OutputTokens != 4 ||
					record.Detail.TotalTokens != 14 ||
					record.ResponseModel != "image-served" {
					t.Fatalf("actual image usage was lost: %+v", record)
				}
				select {
				case extra := <-capture.records:
					t.Fatalf("duplicate image usage: %+v", extra)
				default:
				}
			},
		)
	}
}

func TestOpenAICompatExecutorFinalServiceTierAndModel(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, filter := range []bool{false, true} {
			name := "override"
			if filter {
				name = "filter"
			}
			if stream {
				name += "/stream"
			}
			t.Run(
				name, func(t *testing.T) {
					capture := &captureUsagePlugin{records: make(chan usage.Record, 2)}
					registerTestUsagePlugin(t, capture)
					modelRules := []config.PayloadModelRule{{Name: "fixture", Protocol: "openai"}}
					cfg := &config.Config{
						Payload: config.PayloadConfig{
							Override: []config.PayloadRule{
								{
									Models: modelRules,
									Params: map[string]any{"model": "sent-model", "service_tier": "priority"},
								},
							},
						},
					}
					wantSent := "priority"
					if filter {
						cfg.Payload.Filter = []config.PayloadFilterRule{
							{
								Models: modelRules, Params: []string{"service_tier"},
							},
						}
						wantSent = ""
					}
					var sent []byte
					ctx := util.WithRoundTripper(
						usage.WithServiceTier(t.Context(), "flex"), openAICompatRoundTripFunc(
							func(req *http.Request) (*http.Response, error) {
								var err error
								sent, err = io.ReadAll(req.Body)
								if err != nil {
									return nil, err
								}
								wire := ((`{"object":"chat.completion","model":"served-model",` +
									`"service_tier":"default",`) +
									`"choices":[{"message":{"role":"assistant","content":"ok"},` +
									`"finish_reason":"stop"}]}`)
								if stream {
									wire = ("data: {\"model\":\"served-model\",\"service_tier\":\"default\"," +
										"\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}" +
										"\n\ndata: [DONE]\n\n")
								}
								return &http.Response{
									StatusCode: 200, Body: io.NopCloser(strings.NewReader(wire)), Request: req,
								}, nil
							},
						),
					)
					exec := NewOpenAICompatExecutor("compat", cfg)
					auth := &cliproxyauth.Auth{Attributes: map[string]string{"base_url": "http://127.0.0.1:1/v1"}}
					req := cliproxyexecutor.Request{
						Model: "fixture",
						Payload: []byte(
							(`{"model":"client-model","messages":[{"role":"user","content":"hi"}],` +
								`"service_tier":"flex"}`),
						),
					}
					opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI, Stream: stream}
					if stream {
						res, err := exec.ExecuteStream(ctx, auth, req, opts)
						if err != nil {
							t.Fatal(err)
						}
						if _, err = collectOpenAICompatFusionStream(t, res); err != nil {
							t.Fatal(err)
						}
					} else if _, err := exec.Execute(ctx, auth, req, opts); err != nil {
						t.Fatal(err)
					}
					if model, tier := gjson.GetBytes(sent, "model").String(), gjson.GetBytes(
						sent, "service_tier",
					); model != "sent-model" || tier.String() != wantSent || tier.Exists() != !filter {
						t.Fatalf("unexpected final provider body: %s", sent)
					}
					record := awaitOpenAICompatUsage(t, capture)
					if record.RequestedServiceTier != "flex" || record.SentServiceTier != wantSent ||
						record.ResponseServiceTier != "default" ||
						record.UpstreamModel != "sent-model" ||
						record.ResponseModel != "served-model" {
						t.Fatalf("usage did not report the final request and response: %+v", record)
					}
				},
			)
		}
	}
}

func TestOpenAICompatExecutorCompactSignatureUsesFinalTarget(t *testing.T) {
	for _, rewrite := range []bool{false, true} {
		cfg := &config.Config{}
		if rewrite {
			cfg.Payload.Override = []config.PayloadRule{
				{
					Models: []config.PayloadModelRule{{Name: "fixture", Protocol: "openai-response"}},
					Params: map[string]any{"model": "native-fixture"},
				},
			}
		}
		var sent []byte
		ctx := util.WithRoundTripper(
			t.Context(), openAICompatRoundTripFunc(
				func(req *http.Request) (*http.Response, error) {
					var err error
					sent, err = io.ReadAll(req.Body)
					if err != nil {
						return nil, err
					}
					return &http.Response{
						StatusCode: 200,
						Body:       io.NopCloser(strings.NewReader(`{"object":"response.compaction","output":[]}`)),
						Request:    req,
					}, nil
				},
			),
		)
		const payload = (`{"model":"fixture","input":[{"type":"reasoning","id":"rs_fixture",` +
			`"encrypted_content":"opaque-fixture"}]}`)
		request := cliproxyexecutor.Request{
			Model: "fixture", Payload: []byte(payload), Metadata: map[string]any{
				"cliproxy.resolved_api_key_model_info": &registry.ModelInfo{ID: "fixture", IsCompat: true},
			},
		}
		_, err := NewOpenAICompatExecutor("compat", cfg).Execute(
			ctx,
			&cliproxyauth.Auth{Attributes: map[string]string{"base_url": "http://127.0.0.1:1/v1"}}, request,
			cliproxyexecutor.Options{Alt: "responses/compact", SourceFormat: sdktranslator.FormatOpenAIResponse},
		)
		if err != nil {
			t.Fatal(err)
		}
		wantModel := "fixture"
		if rewrite {
			wantModel = "native-fixture"
		}
		if gjson.GetBytes(sent, "model").String() != wantModel ||
			gjson.GetBytes(sent, "input.0.encrypted_content").Exists() == rewrite {
			t.Fatalf("signature followed old compatibility metadata: %s", sent)
		}
	}
}

func TestOpenAICompatExecutorPromptCacheValidSourcePrecedence(t *testing.T) {
	entry := config.OpenAICompatibility{Name: "compat", SupportPromptCacheKey: true}
	exec := NewOpenAICompatExecutor("compat", &config.Config{OpenAICompatibility: []config.OpenAICompatibility{entry}})
	auth := &cliproxyauth.Auth{Provider: "compat"}
	opts := cliproxyexecutor.Options{OriginalRequest: []byte(`{"prompt_cache_key":"original-key"}`)}
	translated := []byte(`{"model":"fixture","prompt_cache_key":"translated-key"}`)
	for _, tc := range []struct{ source, want string }{
		{`{"prompt_cache_key":"prepared-key"}`, "prepared-key"},
		{`{"prompt_cache_key":{"object":"invalid"}}`, "original-key"},
		{`{"prompt_cache_key":42}`, "original-key"},
	} {
		request := cliproxyexecutor.Request{Model: "fixture", Payload: []byte(tc.source)}
		out := exec.applyPromptCacheKey(
			auth, sdktranslator.FormatOpenAI, "fixture", request, opts, translated, t.Context(),
		)
		if actual := gjson.GetBytes(out, "prompt_cache_key").String(); actual != tc.want {
			t.Fatalf("source %s: should send %q, got %q", tc.source, tc.want, actual)
		}
	}
}

func TestOpenAICompatExecutorFinalClaudeToolReasoning(t *testing.T) {
	const open = `{"max_tokens":65536,"messages":[{"role":"user","content":"hello"},{"role":"assistant","content":[`
	const closeRequest = ((`{"type":"tool_use","id":"fixture-call","name":"read_example",` +
		`"input":{}}]},{"role":"user","content":[{`) +
		`"type":"tool_result","tool_use_id":"fixture-call","content":"found"}]}]}`)
	const plain = open + closeRequest
	const realReasoning = open + `{"type":"thinking","thinking":"fixture reasoning","signature":""},` + closeRequest
	const reasonPath = "messages.1.reasoning_content"
	for _, tc := range []struct {
		name, model, payload, replacement, wantEffort, wantReason string
		compat, filter                                            bool
	}{
		{
			"compat placeholder", "fixture", `{"thinking":{"type":"enabled","budget_tokens":64000},` + plain[1:], "",
			"xhigh", " ", true, false,
		},
		{"native target", "fixture(high)", plain, "", "high", "", false, false},
		{"native reasoning retained", "fixture(high)", realReasoning, "", "high", "fixture reasoning", true, false},
		{
			"explicit type disabled", "fixture",
			`{"thinking":{"type":"disabled"},"output_config":{"effort":"high"},` + plain[1:], "", "none", "", true,
			false,
		},
		{
			"standalone effort", "fixture", `{"output_config":{"effort":"high"},` + plain[1:], "", "high", " ", true,
			false,
		},
		{"payload filter wins", "fixture(high)", plain, "", "high", "", true, true},
		{"changed final model", "fixture(high)", plain, "alternate-model", "high", "", true, false},
	} {
		for _, stream := range []bool{false, true} {
			name := tc.name
			if stream {
				name += "/stream"
			}
			t.Run(
				name, func(t *testing.T) {
					cfg := &config.Config{}
					rules := []config.PayloadModelRule{{Name: "fixture", Protocol: "openai"}}
					if tc.filter {
						cfg.Payload.Filter = []config.PayloadFilterRule{{Models: rules, Params: []string{reasonPath}}}
					}
					if tc.replacement != "" {
						cfg.Payload.Override = []config.PayloadRule{
							{
								Models: rules, Params: map[string]any{"model": tc.replacement},
							},
						}
					}
					var sent []byte
					ctx := util.WithRoundTripper(
						t.Context(), openAICompatRoundTripFunc(
							func(req *http.Request) (*http.Response, error) {
								var err error
								sent, err = io.ReadAll(req.Body)
								if err != nil {
									return nil, err
								}
								wire := (`{"choices":[{"message":{"role":"assistant","content":"ok"},` +
									`"finish_reason":"stop"}]}`)
								if stream {
									wire = ("data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}," +
										"\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
								}
								return &http.Response{
									StatusCode: 200, Request: req, Body: io.NopCloser(strings.NewReader(wire)),
								}, nil
							},
						),
					)
					auth := &cliproxyauth.Auth{Attributes: map[string]string{"base_url": "http://127.0.0.1:1/v1"}}
					req := cliproxyexecutor.Request{
						Model: tc.model, Payload: []byte(tc.payload), Metadata: map[string]any{
							"cliproxy.resolved_api_key_model_info": &registry.ModelInfo{
								ID: "fixture", IsCompat: tc.compat,
								Thinking: &registry.ThinkingSupport{
									Levels: []string{"none", "low", "high", "xhigh"}, Min: 128, Max: 128000,
									ZeroAllowed: true,
								},
							},
						},
					}
					opts := cliproxyexecutor.Options{
						SourceFormat: sdktranslator.FormatClaude, ResponseFormat: sdktranslator.FormatOpenAI,
						Stream: stream,
					}
					exec := NewOpenAICompatExecutor("compat", cfg)
					if stream {
						result, err := exec.ExecuteStream(ctx, auth, req, opts)
						if err != nil {
							t.Fatal(err)
						}
						if _, err = collectOpenAICompatFusionStream(t, result); err != nil {
							t.Fatal(err)
						}
					} else if _, err := exec.Execute(ctx, auth, req, opts); err != nil {
						t.Fatal(err)
					}
					reason, effort := gjson.GetBytes(sent, reasonPath), gjson.GetBytes(
						sent, "reasoning_effort",
					).String()
					if effort != tc.wantEffort || reason.String() != tc.wantReason ||
						reason.Exists() != (tc.wantReason != "") ||
						!gjson.GetBytes(sent, "messages.1.tool_calls.0.id").Exists() {
						t.Fatalf(
							"expected effort=%q reason=%q, got effort=%q reason=%q: %s", tc.wantEffort, tc.wantReason,
							effort, reason, sent,
						)
					}
				},
			)
		}
	}
}

func TestOpenAICompatExecutorScopedCompactionTriggerAndReplay(t *testing.T) {
	const model = "gpt-4o"
	const trigger = ((`{"model":"gpt-4o","stream":true,"input":[{"type":"message",` +
		`"role":"user","content":"fixture context"},{`) +
		`"type":"compaction_trigger"}]}`)
	const normal = `{"model":"gpt-4o","input":[{"type":"message","role":"user","content":"fixture context"}]}`
	const summary = (`{"id":"summary","object":"chat.completion","model":"gpt-4o","choices":[{"index":0,"message":{` +
		`"role":"assistant","reasoning_content":"not part of the summary","content":"Retain marker 417"},` +
		`"finish_reason":"stop"}],"usage":{"prompt_tokens":8,"completion_tokens":4,"total_tokens":12,` +
		`"prompt_tokens_details":{"cached_tokens":3},"completion_tokens_details":{"reasoning_tokens":2}}}`)
	cfg := &config.Config{
		Payload: config.PayloadConfig{
			Override: []config.PayloadRule{
				{
					Models: []config.PayloadModelRule{{Name: model, Protocol: "openai"}},
					Params: map[string]any{"max_tokens": 2048},
				},
			},
		},
	}
	exec := NewOpenAICompatExecutor("compat", cfg)
	auth := &cliproxyauth.Auth{
		ID: "fixture-credential", Generation: 5, Attributes: map[string]string{
			"base_url": "http://127.0.0.1:1/v1", "api_key": "fixture-key",
		},
	}
	opts := cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatOpenAIResponse, Metadata: map[string]any{
			cliproxyexecutor.ExecutionSessionMetadataKey: "fixture-session",
		},
	}
	var lastBody []byte
	var lastPath string
	calls := 0
	incomplete := false
	ctx := util.WithRoundTripper(
		usage.WithAPIKeyIdentity(t.Context(), "fixture-caller"), openAICompatRoundTripFunc(
			func(req *http.Request) (*http.Response, error) {
				calls++
				lastPath = req.URL.Path
				var err error
				lastBody, err = io.ReadAll(req.Body)
				if err != nil {
					return nil, err
				}
				if req.Header.Get("Authorization") != "Bearer fixture-key" {
					t.Error("selected fixture credential was not used")
				}
				wire := summary
				if incomplete {
					wire = strings.Replace(wire, `"finish_reason":"stop"`, `"finish_reason":"length"`, 1)
				}
				headers := http.Header{"Content-Type": {"application/json"}}
				if lastPath == "/v1/responses/compact" {
					wire = (`{"object":"response.compaction","status":"completed","output":[{"type":"compaction",` +
						`"encrypted_content":"native-opaque"}]}`)
				} else if gjson.GetBytes(lastBody, "stream").Bool() {
					headers.Set("Content-Type", "text/event-stream")
					wire = ("data: {\"choices\":[{\"delta\":{\"content\":\"continued\"},\"finish_reason\":\"stop\"}]}" +
						"\n\ndata: [DONE]\n\n")
				}
				return &http.Response{
					StatusCode: 200, Header: headers, Body: io.NopCloser(strings.NewReader(wire)), Request: req,
				}, nil
			},
		),
	)
	res, err := exec.ExecuteStream(ctx, auth, cliproxyexecutor.Request{Model: model, Payload: []byte(trigger)}, opts)
	if err != nil {
		t.Fatal(err)
	}
	frames, err := collectOpenAICompatFusionStream(t, res)
	if err != nil {
		t.Fatal(err)
	}
	var terminal gjson.Result
	for line := range strings.SplitSeq(frames, "\n") {
		if data, ok := strings.CutPrefix(line, "data: "); ok && gjson.Get(
			data, "type",
		).String() == "response.completed" {
			terminal = gjson.Get(data, "response")
		}
	}
	capsule := terminal.Get("output.0.encrypted_content").String()
	if calls != 1 || lastPath != "/v1/chat/completions" || gjson.GetBytes(lastBody, "stream").Bool() ||
		gjson.GetBytes(lastBody, "tools").Exists() || gjson.GetBytes(lastBody, "max_tokens").Int() != 2048 ||
		!strings.HasPrefix(
			capsule, responsesCompactionCapsulePrefix,
		) || terminal.Get("usage.input_tokens_details.cached_tokens").Int() != 3 ||
		terminal.Get("usage.output_tokens_details.reasoning_tokens").Int() != 2 || strings.Contains(
		frames, "Retain marker 417",
	) ||
		res.Headers.Get("Content-Type") != "text/event-stream" {
		t.Fatalf(
			"explicit summary contract changed: path=%s calls=%d request=%s response=%s", lastPath, calls, lastBody,
			frames,
		)
	}

	originalOnly := opts
	originalOnly.OriginalRequest = []byte(trigger)
	reply, err := exec.Execute(ctx, auth, cliproxyexecutor.Request{Model: model, Payload: []byte(normal)}, originalOnly)
	if err != nil {
		t.Fatalf("execute original trigger after %d dispatches: %v", calls, err)
	}
	if gjson.GetBytes(reply.Payload, "object").String() != "response.compaction" || calls != 2 {
		t.Fatalf("original trigger did not produce single summary: calls=%d; response=%s", calls, reply.Payload)
	}

	replay := []byte(
		(`{"input":[{"type":"compaction",` +
			`"encrypted_content":"native-opaque"},{` +
			`"type":"compaction","encrypted_content":"`) + capsule + `"},{"role":"user","content":"continue"}]}`,
	)
	req := cliproxyexecutor.Request{Model: model, Payload: replay}
	if _, err = exec.Execute(ctx, auth, req, opts); err != nil || !strings.Contains(
		string(lastBody), "Retain marker 417",
	) ||
		strings.Contains(string(lastBody), capsule) || strings.Contains(string(lastBody), "not part of the summary") ||
		strings.Contains(string(lastBody), "native-opaque") || gjson.GetBytes(
		lastBody, "messages.0.role",
	).String() != "developer" {
		t.Fatalf("recognized capsule was not safely expanded: %s; %v", lastBody, err)
	}
	continued, err := exec.ExecuteStream(ctx, auth, req, opts)
	if err != nil {
		t.Fatal(err)
	}
	if output, streamErr := collectOpenAICompatFusionStream(t, continued); streamErr != nil ||
		!strings.Contains(output, `"type":"response.completed"`) || !strings.Contains(
		string(lastBody), "Retain marker 417",
	) {
		t.Fatalf(
			"replay history did not reach streamed continuation: upstream=%s; output=%s; err=%v", lastBody, output,
			streamErr,
		)
	}
	if _, err = exec.CountTokens(ctx, auth, req, opts); err != nil || calls != 4 {
		t.Fatalf("count did not check the same scoped history offline: calls=%d; %v", calls, err)
	}
	for _, mutation := range []string{"generation", "caller", "session", "model", "malformed"} {
		copyAuth, copyOpts, copyReq, copyCtx := auth.Clone(), opts, req, ctx
		switch mutation {
		case "generation":
			copyAuth.Generation++
		case "caller":
			copyCtx = usage.WithAPIKeyIdentity(ctx, "different-caller")
		case "session":
			copyOpts.Metadata = map[string]any{cliproxyexecutor.ExecutionSessionMetadataKey: "different-session"}
		case "model":
			copyReq.Model = "gpt-other"
		case "malformed":
			copyReq.Payload = []byte(strings.Replace(
				string(replay), capsule, responsesCompactionCapsulePrefix+"broken", 1,
			))
		}
		_, err = exec.Execute(copyCtx, copyAuth, copyReq, copyOpts)
		var typed cliproxyexecutor.ExecutionDispositionError
		if !errors.As(
			err, &typed,
		) || typed.ExecutionDisposition().DispatchPhase != cliproxyexecutor.DispatchPhaseNotSent || calls != 4 {
			t.Fatalf("%s capsule could leave its scope: calls=%d err=%v", mutation, calls, err)
		}
	}
	incomplete = true
	_, err = exec.Execute(ctx, auth, cliproxyexecutor.Request{Model: model, Payload: []byte(trigger)}, opts)
	assertOpenAICompatAcceptedError(t, err, cliproxyexecutor.ExecutionOutcomeFailed)
	if calls != 5 {
		t.Fatalf("incomplete summary executed %d times", calls-4)
	}

	nativeOpts := opts
	nativeOpts.Alt = "responses/compact"
	_, err = exec.Execute(
		ctx, auth, cliproxyexecutor.Request{
			Model: model, Payload: []byte(`{"input":[{"type":"compaction","encrypted_content":"native-opaque"}]}`),
		}, nativeOpts,
	)
	if err != nil || calls != 6 || lastPath != "/v1/responses/compact" ||
		gjson.GetBytes(lastBody, "input.0.encrypted_content").String() != "native-opaque" {
		t.Fatalf("native compact contract changed: calls=%d path=%s body=%s; %v", calls, lastPath, lastBody, err)
	}
}

func TestOpenAICompatExecutorResponsesRolesAndAttachments(t *testing.T) {
	request := []byte(
		(`{"instructions":"policy","tools":[{"type":"function","name":"read_example","parameters":{` +
			`"type":"object"}}],"input":[{"role":"developer","content":"first instruction"},{"role":"user",` +
			`"content":[{"type":"input_file","file_id":"file_fixture"},{"type":"input_image",` +
			`"image_url":"data:image/png;base64,AA==","detail":"high"}]},{"type":"function_call",` +
			`"call_id":"call_demo","name":"read_example","arguments":"{}"},{"type":"function_call_output",` +
			`"call_id":"call_demo","output":"fixture result"},{"role":"developer","content":"second instruction"}]}`),
	)
	for _, stream := range []bool{false, true} {
		var sent []byte
		ctx := util.WithRoundTripper(
			t.Context(), openAICompatRoundTripFunc(
				func(req *http.Request) (*http.Response, error) {
					if req.URL.Path != "/v1/chat/completions" {
						t.Errorf("unexpected upstream path %s", req.URL.Path)
					}
					var err error
					sent, err = io.ReadAll(req.Body)
					if err != nil {
						return nil, err
					}
					wire := (`{"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},` +
						`"finish_reason":"stop"}]}`)
					if stream {
						wire = ("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"}," +
							"\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
					}
					return &http.Response{
						StatusCode: 200, Body: io.NopCloser(strings.NewReader(wire)), Request: req,
					}, nil
				},
			),
		)
		executor := NewOpenAICompatExecutor("compat", &config.Config{})
		auth := &cliproxyauth.Auth{Attributes: map[string]string{"base_url": "http://127.0.0.1:1/v1"}}
		opts := cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FormatOpenAIResponse, ResponseFormat: sdktranslator.FormatOpenAI,
			Stream: stream,
		}
		execute := func(payload []byte) error {
			req := cliproxyexecutor.Request{Model: "fixture", Payload: payload}
			if stream {
				result, err := executor.ExecuteStream(ctx, auth, req, opts)
				if err != nil {
					return err
				}
				_, err = collectOpenAICompatFusionStream(t, result)
				return err
			}
			_, err := executor.Execute(ctx, auth, req, opts)
			return err
		}
		if err := execute(request); err != nil {
			t.Fatal(err)
		}
		roles := gjson.GetBytes(sent, "messages.#.role").Raw
		if roles != `["system","developer","user","assistant","tool","developer"]` ||
			gjson.GetBytes(sent, "messages.4.tool_call_id").String() != "call_demo" ||
			gjson.GetBytes(sent, "messages.2.content.0.file.file_id").String() != "file_fixture" ||
			gjson.GetBytes(sent, "messages.2.content.1.image_url.detail").String() != "high" ||
			gjson.GetBytes(sent, "messages.2.content.1.image_url.url").String() != "data:image/png;base64,AA==" {
			t.Fatalf("stream=%t roles or attachments changed: %s", stream, sent)
		}
		sent = nil
		invalid := []byte(
			(`{"input":[{"role":"developer","content":"keep me"},{"role":"user","content":[{"type":"input_file",` +
				`"file_url":"https://fixture.invalid/f"}]}]}`),
		)
		if err := execute(invalid); err == nil || sent != nil {
			t.Fatalf("stream=%t rejected attachment reached provider: %s; %v", stream, sent, err)
		}
	}
}
