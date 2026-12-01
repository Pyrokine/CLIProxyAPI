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
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/logging"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
)

const metaTerminalUsageFixture = `"usage":{"input_tokens":7,"output_tokens":4,"total_tokens":11}`

func metaTerminalFixtureWire(events ...string) string {
	var wire strings.Builder
	for _, event := range events {
		wire.WriteString("event: " + gjson.Get(event, "type").Str + "\r\ndata: " + event + "\r\n\r\n")
	}
	return wire.String()
}

func metaTerminalTestContext(t *testing.T, ctx context.Context, reader io.Reader) context.Context {
	t.Helper()
	return util.WithRoundTripper(
		ctx, xaiOutcomeTransport(
			func(req *http.Request) (*http.Response, error) {
				if req.URL.Host != "meta.synthetic.invalid" || req.URL.Path != "/responses" {
					t.Errorf("unexpected request: %s", req.URL)
				}
				return &http.Response{
					StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}},
					Body: io.NopCloser(reader), Request: req,
				}, nil
			},
		),
	)
}

func metaTerminalTestAuth(t *testing.T) *cliproxyauth.Auth {
	return &cliproxyauth.Auth{
		ID: t.Name(), Provider: "meta", Attributes: map[string]string{
			"api_key": "synthetic-key", "base_url": "https://meta.synthetic.invalid",
		},
	}
}

func readMetaTerminalTestStream(t *testing.T, result *cliproxyexecutor.StreamResult) ([]gjson.Result, error) {
	t.Helper()
	var records []gjson.Result
	var streamErr error
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			if streamErr != nil {
				t.Errorf("stream reported multiple failures: %v and %v", streamErr, chunk.Err)
			}
			streamErr = chunk.Err
			continue
		}
		if raw := bytes.TrimSpace(chunk.Payload); gjson.ValidBytes(raw) {
			records = append(records, gjson.ParseBytes(raw))
			continue
		}
		for frame := chunk.Payload; len(frame) > 0; {
			n := sseFrameLen(frame)
			if n == 0 {
				t.Fatalf("invalid SSE frame: %s", frame)
			}
			if data, present, valid := sseDataPayload(frame[:n]); present && valid {
				records = append(records, gjson.ParseBytes(data))
			}
			frame = frame[n:]
		}
	}
	return records, streamErr
}

func TestMetaTerminalOutputAcrossRegisteredFormats(t *testing.T) {
	const created = `{"type":"response.created","sequence_number":2,"response":{"id":"resp-meta","model":"meta-model"}}`
	const message = `{"type":"message","id":"msg","role":"assistant","status":"completed","content":[` +
		`{"type":"output_text","text":"answer "},{"type":"refusal","text":"sample refusal"}]}`
	const completed = (`{"type":"response.completed","sequence_number":3,"response":{` +
		`"id":"resp-meta","status":"completed",`) +
		`"output":[` + message + `],` + metaTerminalUsageFixture + `}}`
	const alreadyDelivered = ((`{"type":"response.refusal.delta","sequence_number":3,"item_id":"msg",` +
		`"content_index":0,"delta":"sample `) +
		`refusal"}`)
	const deliveredAtSecondIndex = (`{"type":"response.completed","sequence_number":4,"response":{` +
		`"status":"completed","output":[`) +
		(`{"type":"reasoning"},{"type":"message","id":"msg","content":[{` +
			`"type":"refusal","refusal":"sample refusal"}]}],`) + metaTerminalUsageFixture + `}}`
	const partial = (`{"type":"response.output_text.delta","sequence_number":3,"output_index":0,"content_index":0,` +
		`"delta":"answer"}`)
	const incomplete = `{"type":"response.incomplete","sequence_number":4,"response":{"status":"incomplete",` +
		`"incomplete_details":{"reason":"max_output_tokens"},"output":[` +
		message + `],` + metaTerminalUsageFixture + `}}`
	const doneOnly = `{"type":"response.output_item.done","sequence_number":3,"output_index":0,"item":` + message + `}`
	const patched = `{"type":"response.completed","sequence_number":4,"response":{"status":"completed","output":[],` +
		metaTerminalUsageFixture + `}}`

	for _, format := range []sdktranslator.Format{
		sdktranslator.FormatOpenAIResponse, sdktranslator.FormatOpenAI, sdktranslator.FormatClaude,
		sdktranslator.FormatCodex, sdktranslator.FormatGemini, sdktranslator.FormatInteractions,
	} {
		for _, tc := range []struct {
			name         string
			frames       []string
			wantText     string
			wantChatText string
			completion   string
		}{
			{
				"terminal-only", []string{created, completed}, "answer sample refusal", "answer sample refusal",
				"completed",
			},
			{
				"already-streamed-ID-only", []string{created, alreadyDelivered, deliveredAtSecondIndex},
				"sample refusal", "sample refusal", "completed",
			},
			{
				"partial-and-incomplete", []string{created, partial, incomplete}, "answer" + "sample refusal",
				"answer sample refusal", "incomplete",
			},
			{
				"from-real-output-item-done", []string{created, doneOnly, patched}, "answer sample refusal",
				"answer sample refusal", "completed",
			},
		} {
			t.Run(
				format.String()+"/"+tc.name, func(t *testing.T) {
					ctx, usageRecords := xaiOutcomeContext(t)
					ctx = logging.WithResponseTimingHolder(ctx)
					ctx = metaTerminalTestContext(t, ctx, strings.NewReader(metaTerminalFixtureWire(tc.frames...)))
					req := cliproxyexecutor.Request{Model: "meta-model", Payload: []byte(`{"input":"fixture"}`)}
					opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatCodex, ResponseFormat: format}
					result, err := NewMetaExecutor(&config.Config{}).ExecuteStream(
						ctx, metaTerminalTestAuth(t), req, opts,
					)
					if err != nil {
						t.Fatal(err)
					}
					events, err := readMetaTerminalTestStream(t, result)
					if err != nil {
						t.Fatal(err)
					}
					var text strings.Builder
					var terminalCount int
					var stop string
					var lastSequence int64 = -1
					for _, event := range events {
						kind := event.Get("type").Str
						switch format {
						case sdktranslator.FormatOpenAIResponse, sdktranslator.FormatCodex:
							if seq := event.Get("sequence_number").Int(); seq <= lastSequence {
								t.Fatalf("Responses event order is invalid: %s", event.Raw)
							} else {
								lastSequence = seq
							}
							switch kind {
							case "response.output_text.delta", "response.refusal.delta":
								text.WriteString(event.Get("delta").Str)
							case "response.output_item.done":
								if tc.name == "from-real-output-item-done" {
									text.WriteString(
										event.Get(
											"item.content.0.text",
										).Str + event.Get(
											"item.content.1.text",
										).Str,
									)
								}
							case "response.completed", "response.incomplete":
								terminalCount++
								stop = kind
							}
							if item := event.Get("item.type").Str; item != "" && item != "message" {
								t.Errorf("unexpected item event: %s", event.Raw)
							}
						case sdktranslator.FormatOpenAI:
							text.WriteString(event.Get("choices.0.delta.content").Str)
							if reason := event.Get("choices.0.finish_reason").Str; reason != "" {
								terminalCount++
								stop = reason
							}
							if event.Get("choices.0.delta.tool_calls").Exists() {
								t.Errorf("unexpected tool call: %s", event.Raw)
							}
						case sdktranslator.FormatClaude:
							text.WriteString(event.Get("delta.text").Str)
							if kind == "message_delta" {
								stop = event.Get("delta.stop_reason").Str
							}
							if kind == "message_stop" {
								terminalCount++
							}
							if event.Get("content_block.type").Str == "tool_use" {
								t.Errorf("unexpected tool call: %s", event.Raw)
							}
						case sdktranslator.FormatGemini:
							for _, part := range event.Get("candidates.0.content.parts").Array() {
								text.WriteString(part.Get("text").Str)
							}
							if event.Get("usageMetadata.totalTokenCount").Exists() {
								terminalCount++
								stop = event.Get("candidates.0.finishReason").Str
							}
						case sdktranslator.FormatInteractions:
							switch event.Get("event_type").Str {
							case "step.delta":
								text.WriteString(event.Get("delta.text").Str)
							case "interaction.completed":
								terminalCount++
								stop = event.Get("interaction.status").Str
							}
						}
					}
					wantText, wantStop := tc.wantText, "response."+tc.completion
					switch format {
					case sdktranslator.FormatOpenAI:
						wantText, wantStop = tc.wantChatText, "stop"
						if tc.completion == "incomplete" {
							wantStop = "length"
						}
					case sdktranslator.FormatClaude:
						wantStop = "end_turn"
						if tc.completion == "incomplete" {
							wantStop = "max_tokens"
						}
					case sdktranslator.FormatGemini:
						wantStop = ""
						if tc.completion == "incomplete" {
							wantStop = "MAX_TOKENS"
						}
					case sdktranslator.FormatInteractions:
						wantStop = tc.completion
					}
					if terminalCount != 1 || stop != wantStop || text.String() != wantText {
						t.Fatalf(
							"text=%q terminal=%d stop=%s, want %q / 1 / %s", text.String(), terminalCount, stop,
							wantText, wantStop,
						)
					}
					if logging.GetFirstResponseTokenAt(ctx).IsZero() {
						t.Error("missing first output observation")
					}
					records := usageRecords()
					if len(records) != 1 || records[0].Failed || !records[0].Completed ||
						records[0].Detail.InputTokens != 7 ||
						records[0].Detail.OutputTokens != 4 ||
						records[0].Detail.TotalTokens != 11 {
						t.Fatalf("unexpected usage: %+v", records)
					}
				},
			)
		}
	}
}

func TestMetaTerminalOutputRequiresAnUpstreamTerminal(t *testing.T) {
	const output = `"output":[{"type":"message","id":"msg","content":[{"type":"refusal","refusal":"undelivered"}]}]`
	for _, event := range []string{
		`{"type":"response.in_progress","response":{` + output + `,` + metaTerminalUsageFixture + `}}`,
		`{"type":"response.failed","response":{"status":"failed","status_code":502,` +
			output + `,` + metaTerminalUsageFixture + `}}`,
		`{"type":"response.completed","response":{"status":"failed","status_code":502,` +
			output + `,` + metaTerminalUsageFixture + `}}`,
	} {
		t.Run(
			gjson.Get(event, "type").Str, func(t *testing.T) {
				ctx, usageRecords := xaiOutcomeContext(t)
				ctx = metaTerminalTestContext(t, ctx, strings.NewReader(metaTerminalFixtureWire(event)))
				result, err := NewMetaExecutor(&config.Config{}).ExecuteStream(
					ctx, metaTerminalTestAuth(t),
					cliproxyexecutor.Request{Model: "meta-model", Payload: []byte(`{"input":"fixture"}`)},
					cliproxyexecutor.Options{
						SourceFormat: sdktranslator.FormatCodex, ResponseFormat: sdktranslator.FormatOpenAIResponse,
					},
				)
				if err != nil {
					t.Fatal(err)
				}
				events, err := readMetaTerminalTestStream(t, result)
				var disposition cliproxyexecutor.ExecutionDispositionError
				if !errors.As(
					err, &disposition,
				) ||
					disposition.ExecutionDisposition().DispatchPhase != cliproxyexecutor.DispatchPhaseResponseStarted ||
					disposition.ExecutionDisposition().RetryDirective != cliproxyexecutor.RetryDirectiveNoRetry {
					t.Fatalf("failure allowed a new dispatch: %v", err)
				}
				for _, frame := range events {
					if kind := frame.Get("type").Str; kind != "response.in_progress" {
						t.Fatalf("unexpected terminal or delivery after failure: %s", frame.Raw)
					}
				}
				records := usageRecords()
				if len(records) != 1 || !records[0].Failed || records[0].Completed ||
					records[0].Detail.TotalTokens != 11 {
					t.Fatalf("unexpected failed usage: %+v", records)
				}
			},
		)
	}
}

func TestMetaTerminalOutputPreservesCustomPatchFrames(t *testing.T) {
	const tool = ((`{"id":"patch-item","type":"custom_tool_call","call_id":"patch-call",` +
		`"name":"apply_patch","input":"fixture `) +
		`patch"}`)
	const message = (`{"id":"msg","type":"message","role":"assistant","content":[{` +
		`"type":"output_text","text":"reported patch"}]}`)
	wire := metaTerminalFixtureWire(
		`{"type":"response.output_item.done","output_index":0,"item":`+tool+`}`,
		`{"type":"response.completed","response":{"status":"completed","output":[`+tool+`,`+message+`]}}`,
	)
	ctx := metaTerminalTestContext(t, t.Context(), strings.NewReader(wire))
	result, err := NewMetaExecutor(&config.Config{}).ExecuteStream(
		ctx, metaTerminalTestAuth(t),
		cliproxyexecutor.Request{
			Model:   "meta-model",
			Payload: []byte(`{"input":"fixture","tools":[{"type":"custom","name":"apply_patch"}]}`),
		},
		cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse},
	)
	if err != nil {
		t.Fatal(err)
	}
	events, err := readMetaTerminalTestStream(t, result)
	if err != nil {
		t.Fatal(err)
	}
	var toolDone, outputText int
	for _, frame := range events {
		switch frame.Get("type").Str {
		case "response.output_item.done":
			if frame.Get("item.type").Str == "custom_tool_call" {
				toolDone++
				if frame.Get("item.call_id").Str != "patch-call" || frame.Get("item.input").Str != "fixture patch" {
					t.Fatalf("custom patch changed: %s", frame.Raw)
				}
			}
		case "response.output_text.delta":
			if frame.Get("output_index").Int() != 1 || frame.Get("delta").Str != "reported patch" {
				t.Fatalf("terminal message changed: %s", frame.Raw)
			}
			outputText++
		}
	}
	if toolDone != 1 || outputText != 1 || events[len(events)-1].Get("response.output.0.call_id").Str != "patch-call" {
		t.Fatalf("custom patch or message not delivered once: %v", events)
	}
}

type metaTerminalCancelReader struct {
	io.Reader
	cancel context.CancelFunc
}

func (r metaTerminalCancelReader) Read(p []byte) (int, error) {
	r.cancel()
	return r.Reader.Read(p)
}

func TestMetaTerminalOutputStopsDeliveryWhenCanceled(t *testing.T) {
	const terminal = `{"type":"response.completed","response":{"status":"completed","output":[` +
		`{"type":"message","id":"msg","content":[{"type":"refusal","refusal":"not delivered"}]}],` +
		metaTerminalUsageFixture + `}}`
	ctx, usageRecords := xaiOutcomeContext(t)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	reader := metaTerminalCancelReader{Reader: strings.NewReader(metaTerminalFixtureWire(terminal)), cancel: cancel}
	ctx = metaTerminalTestContext(t, ctx, reader)
	stream, err := NewMetaExecutor(&config.Config{}).ExecuteStream(
		ctx, metaTerminalTestAuth(t),
		cliproxyexecutor.Request{Model: "meta-model", Payload: []byte(`{"input":"fixture"}`)},
		cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse},
	)
	if err != nil {
		t.Fatal(err)
	}
	if events, err := readMetaTerminalTestStream(
		t, stream,
	); len(events) != 0 || err != nil || !errors.Is(ctx.Err(), context.Canceled) {
		t.Fatalf("events=%v, error=%v, context=%v", events, err, ctx.Err())
	}
	records := usageRecords()
	if len(records) != 1 || !records[0].Failed || records[0].Completed || records[0].Detail.TotalTokens != 11 {
		t.Fatalf("unexpected canceled usage: %+v", records)
	}
}

func TestMetaTerminalOutputNonStreamRefusalConsumers(t *testing.T) {
	const terminal = (`{"type":"response.incomplete","response":{"status":"incomplete","incomplete_details":{` +
		`"reason":"content_filter"},`) +
		`"output":[{"type":"message","role":"assistant","content":[{"type":"refusal","refusal":"sample refusal"}]}],` +
		metaTerminalUsageFixture + `}}`
	for _, tc := range []struct {
		format                         sdktranslator.Format
		textPath, reasonPath, wantStop string
	}{
		{
			sdktranslator.FormatOpenAIResponse, "output.0.content.0.refusal", "incomplete_details.reason",
			"content_filter",
		},
		{sdktranslator.FormatOpenAI, "choices.0.message.content", "choices.0.finish_reason", "content_filter"},
		{sdktranslator.FormatClaude, "content.0.text", "stop_reason", "refusal"},
		{sdktranslator.FormatGemini, "candidates.0.content.parts.0.text", "candidates.0.finishReason", "SAFETY"},
		{sdktranslator.FormatInteractions, "steps.0.content.0.text", "status", "incomplete"},
	} {
		t.Run(
			tc.format.String(), func(t *testing.T) {
				ctx := metaTerminalTestContext(t, t.Context(), strings.NewReader(metaTerminalFixtureWire(terminal)))
				res, err := NewMetaExecutor(&config.Config{}).Execute(
					ctx, metaTerminalTestAuth(t),
					cliproxyexecutor.Request{Model: "meta-model", Payload: []byte(`{"input":"fixture"}`)},
					cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatCodex, ResponseFormat: tc.format},
				)
				if err != nil || gjson.GetBytes(res.Payload, tc.textPath).Str != "sample refusal" ||
					gjson.GetBytes(res.Payload, tc.reasonPath).Str != tc.wantStop {
					t.Fatalf("unexpected refusal response: %s (%v)", res.Payload, err)
				}
			},
		)
	}
}
