package pluginhost

import (
	"context"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/logging"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	coreexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/pluginapi"
	sdk "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
)

func TestPluginInteractionsCountTranslation(t *testing.T) {
	for _, test := range []struct {
		format             sdk.Format
		input, count, want string
	}{
		{
			sdk.FormatGemini, `{"contents":[{"role":"user","parts":[{"text":"test"}]}]}`,
			`{"total_input_tokens":17}`,
			`{"totalTokens":17,"promptTokensDetails":[{"modality":"TEXT","tokenCount":17}]}`,
		},
		{
			sdk.FormatClaude, `{"messages":[{"role":"user","content":"test"}]}`,
			`{"usage":{"total_input_tokens":0,"total_tokens":7}}`, `{"input_tokens":0}`,
		},
		{sdk.FormatClaude, `{"messages":[]}`, `{"usage":{"input_tokens":19}}`, `{"input_tokens":19}`},
		{sdk.FormatClaude, `{"messages":[]}`, `{"usage":{"total_input_tokens":-1}}`, ""},
	} {
		adapter := &executorAdapter{
			host: newHostWithRecords(), provider: "count-fixture",
			inputFormats: []sdk.Format{sdk.FormatInteractions}, outputFormats: []sdk.Format{sdk.FormatInteractions},
			executor: &fakeExecutor{
				countTokens: func(
					_ context.Context, req pluginapi.ExecutorRequest,
				) (pluginapi.ExecutorResponse, error) {
					if req.Format != sdk.FormatInteractions.String() {
						t.Errorf("unexpected plugin format %s", req.Format)
					}
					return pluginapi.ExecutorResponse{Payload: []byte(test.count)}, nil
				},
			},
		}
		out, err := adapter.CountTokens(
			t.Context(),
			nil,
			coreexecutor.Request{Model: "gemini-fixture", Format: test.format, Payload: []byte(test.input)},
			coreexecutor.Options{SourceFormat: test.format, ResponseFormat: test.format},
		)
		if (err != nil) != (test.want == "") || string(out.Payload) != test.want {
			t.Errorf("%s count %s: got %s, %v; want %s", test.format, test.count, out.Payload, err, test.want)
		}
	}
	for _, body := range []string{
		`{"steps":[],"total_input_tokens":1}`, `{"interaction":{"id":"x"},"usage":{"total_tokens":1}}`,
	} {
		if _, recognized, _ := pluginExecutorTokenCount(sdk.FormatInteractions, []byte(body)); recognized {
			t.Errorf("response mistaken for count: %s", body)
		}
	}
}

func TestPluginInteractionsStreamTimingAndUsage(t *testing.T) {
	for _, status := range []string{"completed", "failed"} {
		t.Run(
			status, func(t *testing.T) {
				records := registerExecutorUsageCapture(t)
				ctx := logging.WithResponseTimingHolder(t.Context())
				in := make(chan pluginapi.ExecutorStreamChunk, 1)
				adapter := &executorAdapter{
					host: newHostWithRecords(), pluginID: "interaction-test", provider: "fixture",
					inputFormats:  []sdk.Format{sdk.FormatInteractions},
					outputFormats: []sdk.Format{sdk.FormatInteractions},
					executor: &fakeExecutor{
						executeStream: func(
							context.Context, pluginapi.ExecutorRequest,
						) (pluginapi.ExecutorStreamResponse, error) {
							return pluginapi.ExecutorStreamResponse{Chunks: in}, nil
						},
					},
				}
				result, err := adapter.ExecuteStream(
					ctx,
					&coreauth.Auth{ID: "fixture", Provider: "fixture"},
					coreexecutor.Request{
						Model:   "requested",
						Format:  sdk.FormatInteractions,
						Payload: []byte(`{"input":"hello"}`),
					},
					coreexecutor.Options{Stream: true},
				)
				if err != nil {
					t.Fatal(err)
				}
				in <- pluginapi.ExecutorStreamChunk{
					Payload: []byte(
						`data: {"event_type":"interaction.created","interaction":{"model":"initial",` +
							`"usage":{"total_input_tokens":10}}}` + "\n\n" +
							`data: {"event_type":"step.delta","delta":{"type":"thought_signature",` +
							`"signature":"fixture"}}` + "\n\n"),
				}
				<-result.Chunks
				<-result.Chunks
				if logging.GetFirstResponseByteAt(ctx).IsZero() || !logging.GetFirstResponseTokenAt(ctx).IsZero() {
					t.Fatal("metadata must mark first byte only")
				}
				in <- pluginapi.ExecutorStreamChunk{
					Payload: []byte(
						`data: {"event_type":"step.delta","delta":{"type":"thought_summary",` +
							`"content":{"text":"plan"}}}` + "\n\n"),
				}
				<-result.Chunks
				first := logging.GetFirstResponseTokenAt(ctx)
				in <- pluginapi.ExecutorStreamChunk{
					Payload: []byte(
						`data: {"event_type":"interaction.completed","interaction":{"status":"` + status +
							`","model":"final","usage":{"total_thought_tokens":2,` +
							`"total_output_tokens":3,"total_tokens":15}}}` + "\n\n"),
				}
				close(in)
				for range result.Chunks {
				}
				record := readExecutorUsageRecord(t, records)
				if first.IsZero() || logging.GetFirstResponseTokenAt(ctx) != first || record.ResponseModel != "final" ||
					record.Failed != (status == "failed") || record.Detail.InputTokens != 10 ||
					record.Detail.OutputTokens != 3 ||
					record.Detail.ReasoningTokens != 2 || record.Detail.TotalTokens != 15 {
					t.Fatalf("first output %v, record %+v", first, record)
				}
			},
		)
	}
}

func TestPluginInteractionsStreamOutput(t *testing.T) {
	for _, frame := range []string{
		`{"event_type":"interaction.created","interaction":{"error":null}}`,
		`{"event_type":"interaction.status_update","status":"in_progress"}`,
		`{"event_type":"step.start","step":{"type":"function_call","id":"a"}}`,
		`{"event_type":"step.delta","delta":{"type":"thought_signature","signature":"fixture"}}`,
		`{"event_type":"step.delta","delta":{"type":"arguments_delta","arguments":""}}`,
		`{"event_type":"step.delta","delta":{"type":"image","data":""}}`,
		`{"event_type":"step.stop","step":{"type":"model_output","content":[]}}`,
		`{"event_type":"done"}`,
	} {
		if executorStreamHasOutput([]byte(frame)) {
			t.Errorf("metadata counted as output: %s", frame)
		}
	}
	for _, frame := range []string{
		`{"event_type":"step.delta","delta":{"type":"text","content":{"text":"hello"}}}`,
		`{"event_type":"step.start","step":{"type":"function_call","name":"find"}}`,
		`{"event_type":"step.delta","delta":{"type":"arguments_delta","arguments":"{"}}`,
		`{"event_type":"step.stop","step":{"type":"thought","summary":[{"text":"thinking"}]}}`,
		`{"event_type":"step.delta","delta":{"type":"image","uri":"https://example.test/image"}}`,
		`{"event_type":"step.delta","delta":{"type":"audio","data":"YQ=="}}`,
		`{"event_type":"finish"}`, `{"event_type":"interaction.completed"}`, `{"event_type":"error"}`,
	} {
		if !executorStreamHasOutput([]byte(frame)) {
			t.Errorf("output not detected: %s", frame)
		}
	}
}
