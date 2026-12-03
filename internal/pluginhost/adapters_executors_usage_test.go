package pluginhost

import (
	"context"
	"errors"
	"testing"

	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	coreexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	coreusage "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/usage"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/pluginapi"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
)

func TestExecutorAdapterUsesStreamDeliveryAndTerminalCancellation(t *testing.T) {
	for _, tc := range []struct {
		name       string
		completion string
		tracked    bool
		delivery   error
		pluginErr  error
		failed     bool
	}{
		{"delivery failure", "response.completed", true, errors.New("synthetic write failure"), nil, true},
		{"terminal cancellation", "response.completed", false, nil, context.Canceled, false},
		{"nonterminal cancellation", "response.in_progress", false, nil, context.Canceled, true},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				records := registerExecutorUsageCapture(t)
				chunks := make(chan pluginapi.ExecutorStreamChunk, 2)
				chunks <- pluginapi.ExecutorStreamChunk{
					Payload: []byte("data: {\"type\":" +
						"\"" + tc.completion + "\",\"usage\":{\"input_tokens\":3,\"output_tokens\":2}}\n\n"),
				}
				if tc.pluginErr != nil {
					chunks <- pluginapi.ExecutorStreamChunk{Err: tc.pluginErr}
				}
				close(chunks)
				adapter := &executorAdapter{
					host: New(), pluginID: "stream-fixture", provider: "plugin-fixture",
					executor: &fakeExecutor{
						executeStream: func(context.Context, pluginapi.ExecutorRequest) (
							pluginapi.ExecutorStreamResponse, error,
						) {
							return pluginapi.ExecutorStreamResponse{Chunks: chunks}, nil
						},
					},
					inputFormats:  []sdktranslator.Format{sdktranslator.FormatOpenAIResponse},
					outputFormats: []sdktranslator.Format{sdktranslator.FormatOpenAIResponse},
				}
				ctx := t.Context()
				complete := func(error) {}
				if tc.tracked {
					ctx, complete = coreusage.WithStreamDelivery(ctx)
					defer complete(context.Canceled)
				}
				result, err := adapter.ExecuteStream(
					ctx,
					&coreauth.Auth{ID: "auth-fixture", Provider: "plugin-fixture"},
					coreexecutor.Request{
						Model:   "model",
						Format:  sdktranslator.FormatOpenAIResponse,
						Payload: []byte(`{"model":"model"}`),
					},
					coreexecutor.Options{Stream: true},
				)
				if err != nil {
					t.Fatal(err)
				}
				for range result.Chunks {
				}
				complete(tc.delivery)
				record := readExecutorUsageRecord(t, records)
				if record.Failed != tc.failed {
					t.Fatalf("usage failed=%t, want %t", record.Failed, tc.failed)
				}
			},
		)
	}
}
