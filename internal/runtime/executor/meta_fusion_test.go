package executor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
)

func TestMetaFusionWire(t *testing.T) {
	for _, tc := range []struct {
		name, model, input, wantRetention string
		format                            sdktranslator.Format
		cfg                               *config.Config
		check                             func(*testing.T, gjson.Result)
	}{
		{
			"retention and includes", "muse-spark-1.3",
			(`{"input":"hi","prompt_cache_retention":"24h","include":["output.encrypted_content",` +
				`"reasoning.encrypted_content","web_search_call.results"]}`),
			"24h", sdktranslator.FormatOpenAIResponse, nil,
			func(t *testing.T, body gjson.Result) {
				if body.Get("include.#").Int() != 1 || body.Get("include.0").Str != "reasoning.encrypted_content" {
					t.Fatal(body.Raw)
				}
			},
		},
		{
			"no default retention", "muse-spark-1.3", `{"input":"hi","prompt_cache_retention":false}`, "",
			sdktranslator.FormatOpenAIResponse, nil, nil,
		},
		{
			"explicit Muse tool", "muse-wonder-1.0",
			(`{"input":"hi","tools":[{"type":"function","namespace":"muse","name":"submit_reminder_decision",` +
				`"parameters":{"type":"object"}},{"type":"function","name":"lookup"}]}`),
			"", sdktranslator.FormatOpenAIResponse, nil,
			func(t *testing.T, body gjson.Result) {
				if body.Get("tools.0.name").Str != "muse" || body.Get(
					"tools.0.tools.0.parameters.type").Str != "object" || body.Get("tools.1.name").Str != "lookup" {
					t.Fatal(body.Raw)
				}
			},
		},
		{
			"rules stay final", "muse-wonder-1.0",
			(`{"input":"hi","prompt_cache_retention":"24h","tools":[{"type":"function","namespace":"muse",` +
				`"name":"submit_reminder_decision"}]}`),
			"5m", sdktranslator.FormatOpenAIResponse,
			&config.Config{
				Payload: config.PayloadConfig{
					Override: []config.PayloadRule{
						{
							Models: []config.PayloadModelRule{{Name: "muse-wonder-1.0"}},
							Params: map[string]any{"prompt_cache_retention": "5m"},
						},
					},
					Filter: []config.PayloadFilterRule{
						{
							Models: []config.PayloadModelRule{{Name: "muse-wonder-1.0"}}, Params: []string{"tools"},
						},
					},
				},
			}, func(t *testing.T, body gjson.Result) {
				if body.Get("tools").Exists() {
					t.Fatal(body.Raw)
				}
			},
		},
		{
			"Chat inline audio", "muse-ember-1.0",
			(`{"messages":[{"role":"user","content":[{"type":"text","text":"hi"},{"type":"input_audio",` +
				`"input_audio":{"data":"UklGRg==","format":"wav"}}]}]}`),
			"", sdktranslator.FormatOpenAI, nil,
			func(t *testing.T, body gjson.Result) {
				part := body.Get("input.0.content.1")
				if body.Get("input.0.content.0.text").Str != "hi" || part.Get("input_audio.data").Str != "UklGRg==" ||
					part.Get("input_audio.format").Str != "wav" || part.Get("data").Exists() {
					t.Fatal(body.Raw)
				}
			},
		},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				ctx := util.WithRoundTripper(
					t.Context(), xaiOutcomeTransport(
						func(r *http.Request) (*http.Response, error) {
							data, err := io.ReadAll(r.Body)
							if err != nil {
								return nil, err
							}
							if r.URL.Host != "meta.synthetic.invalid" || r.URL.Path != "/responses" {
								t.Errorf("unexpected outbound request: %s", r.URL)
							}
							body := gjson.ParseBytes(data)
							if body.Get("model").Str != tc.model ||
								body.Get("prompt_cache_retention").Str != tc.wantRetention ||
								(tc.wantRetention == "" && body.Get("prompt_cache_retention").Exists()) {
								t.Errorf("unexpected retention or model: %s", body.Raw)
							}
							if tc.check != nil {
								tc.check(t, body)
							}
							return &http.Response{
								StatusCode: 200,
								Body: io.NopCloser(
									strings.NewReader(`{"object":"response","status":"completed","output":[]}`),
								),
								Request: r,
							}, nil
						},
					),
				)
				e := NewMetaExecutor(tc.cfg)
				if _, err := e.Execute(
					ctx, metaTerminalTestAuth(t), cliproxyexecutor.Request{Model: tc.model, Payload: []byte(tc.input)},
					cliproxyexecutor.Options{SourceFormat: tc.format},
				); err != nil {
					t.Fatal(err)
				}
			},
		)
	}
}

func TestMetaFusionSubscriptionAndTerminal(t *testing.T) {
	const terminal = `{"type":"response.completed","response":{"status":"completed","output":[],` +
		metaTerminalUsageFixture + `}}`
	const private = "event: response.subscription_usage\r\ndata: {\"subscription\":{\"marker\":\"private\"}}\r\n\r\n" +
		("data: {\"type\":\"response.subscription_usage\",\"response\":{\"model\":\"private\",\"usage\":{" +
			"\"total_tokens\":999}}}\n\n")
	for _, complete := range []bool{false, true} {
		t.Run(
			fmt.Sprintf("complete=%v", complete), func(t *testing.T) {
				ctx, usageRecords := xaiOutcomeContext(t)
				ctx, cancel := context.WithCancel(ctx)
				defer cancel()
				wire := private
				if complete {
					wire += metaTerminalFixtureWire(terminal)
				}
				e := NewMetaExecutor(&config.Config{})
				stream, err := e.ExecuteStream(
					metaTerminalTestContext(t, ctx, strings.NewReader(wire)), metaTerminalTestAuth(t),
					cliproxyexecutor.Request{Model: "meta-model", Payload: []byte(`{"input":"fixture"}`)},
					cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse},
				)
				if err != nil {
					t.Fatal(err)
				}
				var terminalCount int
				var streamErr error
				for chunk := range stream.Chunks {
					if chunk.Err != nil {
						streamErr = chunk.Err
					}
					if strings.Contains(string(chunk.Payload), "private") {
						t.Fatal("subscription event escaped")
					}
					if strings.Contains(string(chunk.Payload), "response.completed") {
						terminalCount++
						cancel()
					}
				}
				records := usageRecords()
				if len(records) != 1 || records[0].Completed != complete {
					t.Fatalf("records: %+v", records)
				}
				if complete {
					if streamErr != nil || terminalCount != 1 || records[0].Detail.TotalTokens != 11 {
						t.Fatalf("terminal=%d error=%v records=%+v", terminalCount, streamErr, records)
					}
				} else {
					var truncated interface{ IsStreamTruncated() bool }
					if !errors.As(
						streamErr, &truncated,
					) || !truncated.IsStreamTruncated() || records[0].Detail.TotalTokens != 0 {
						t.Fatalf("expected truncation without private usage: %v %+v", streamErr, records)
					}
				}
			},
		)
	}
}

func TestMetaFusionCompaction(t *testing.T) {
	for _, status := range []string{"completed", "incomplete"} {
		t.Run(
			status, func(t *testing.T) {
				var writes int
				ctx := util.WithRoundTripper(
					t.Context(), xaiOutcomeTransport(
						func(r *http.Request) (*http.Response, error) {
							writes++
							data, err := io.ReadAll(r.Body)
							if err != nil {
								return nil, err
							}
							body := gjson.ParseBytes(data)
							if writes == 1 {
								if strings.Contains(
									body.Raw, "compaction_trigger",
								) || body.Get("tools").Exists() || body.Get("text.format").Exists() {
									t.Errorf("summary request: %s", body.Raw)
								}
							} else if !strings.Contains(body.Get("input.0.content.0.text").Str, "synthetic summary") {
								t.Errorf("capsule not expanded on the wire: %s", body.Raw)
							}
							terminal := fmt.Sprintf(
								(`{"type":"response.%s","response":{"model":"muse-spark-1.3","status":"%s",` +
									`"output":[{"type":"message","role":"assistant","content":[{` +
									`"type":"output_text","text":"synthetic summary"}]}],"usage":{"input_tokens":7,` +
									`"output_tokens":4,"input_tokens_details":{"cached_tokens":2},` +
									`"output_tokens_details":{"reasoning_tokens":1}}}}`),
								status,
								status,
							)
							return &http.Response{
								StatusCode: 200,
								Body:       io.NopCloser(strings.NewReader(metaTerminalFixtureWire(terminal))),
								Request:    r,
							}, nil
						},
					),
				)
				auth := metaTerminalTestAuth(t)
				opts := cliproxyexecutor.Options{
					SourceFormat: sdktranslator.FormatOpenAIResponse, Metadata: map[string]any{
						cliproxyexecutor.CallerScopeMetadataKey:      "synthetic-caller",
						cliproxyexecutor.ExecutionSessionMetadataKey: "synthetic-session",
					},
				}
				req := cliproxyexecutor.Request{
					Model: "muse-spark-1.3",
					Payload: []byte(
						(`{"input":[{"type":"message","role":"user","content":[{"type":"input_text",` +
							`"text":"fixture"}]},{"type":"compaction_trigger"}],"text":{"format":{` +
							`"type":"json_object"}},"tools":[{"type":"function","name":"lookup"}]}`),
					),
				}
				e := NewMetaExecutor(&config.Config{})
				result, err := e.ExecuteStream(ctx, auth, req, opts)
				if status == "incomplete" {
					if err == nil || result != nil || writes != 1 {
						t.Fatalf("incomplete summary generated a capsule: %v %v", result, err)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				events, err := readMetaTerminalTestStream(t, result)
				if err != nil || len(events) == 0 {
					t.Fatalf("missing compaction stream: %v %v", events, err)
				}
				end := events[len(events)-1]
				if end.Get("type").Str != "response.completed" ||
					end.Get("response.usage.input_tokens_details.cached_tokens").Int() != 2 ||
					end.Get("response.usage.output_tokens_details.reasoning_tokens").Int() != 1 {
					t.Fatal(end.Raw)
				}
				capsule := end.Get("response.output.0.encrypted_content").Str
				if !strings.HasPrefix(capsule, responsesCompactionCapsulePrefix) {
					t.Fatal("missing scoped capsule")
				}
				req.Payload = fmt.Appendf(nil, `{"input":[{"type":"compaction","encrypted_content":%q}]}`, capsule)
				if _, err := e.Execute(ctx, auth, req, opts); err != nil {
					t.Fatal(err)
				}
				opts.Metadata[cliproxyexecutor.CallerScopeMetadataKey] = "another-caller"
				if _, err := e.Execute(ctx, auth, req, opts); err == nil || writes != 2 {
					t.Fatalf("foreign caller reached the upstream: writes=%d err=%v", writes, err)
				}
			},
		)
	}
}
