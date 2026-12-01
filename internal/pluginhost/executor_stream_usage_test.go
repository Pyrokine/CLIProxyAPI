package pluginhost

import (
	"bytes"
	"context"
	"testing"

	internallogging "github.com/Pyrokine/CLIProxyAPI/v6/internal/logging"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	coreexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/pluginapi"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
)

func TestExecutorAdapterCountsCompleteJSONPayloadsWithoutNewlines(t *testing.T) {
	first := `{"usage":{"input_tokens":5,"output_tokens":0},"service_tier":"flex"}`
	last := `{"usage":{"input_tokens":5,"output_tokens":8},"service_tier":"priority"}`
	wantFirst := `{"usage":{"input_tokens":5,"output_tokens":0,"input_tokens_details":{"` +
		`cached_tokens":0},"output_tokens_details":{"reasoning_tokens":0}},"ser` +
		`vice_tier":"flex"}`
	wantLast := `{"usage":{"input_tokens":5,"output_tokens":8,"input_tokens_details":{"` +
		`cached_tokens":0},"output_tokens_details":{"reasoning_tokens":0}},"ser` +
		`vice_tier":"priority"}`
	for _, scenario := range []struct {
		name     string
		payloads []string
		want     string
	}{
		{"complete payloads", []string{first, last}, wantFirst + wantLast},
		{"fragmented payloads", []string{first[:20], first[20:], last[:30], last[30:]}, first + last},
		{
			"SSE control", []string{"data: " + first + "\n\n", "data: " + last + "\n\n"},
			"data: " + wantFirst + "\n\ndata: " + wantLast + "\n\n",
		},
	} {
		t.Run(
			scenario.name, func(t *testing.T) {
				records := registerExecutorUsageCapture(t)
				chunks := make(chan pluginapi.ExecutorStreamChunk, len(scenario.payloads))
				for _, payload := range scenario.payloads {
					chunks <- pluginapi.ExecutorStreamChunk{Payload: []byte(payload)}
				}
				close(chunks)
				format := sdktranslator.FormatOpenAIResponse
				adapter := &executorAdapter{
					host: New(), pluginID: "fixture-usage", provider: "fixture-provider",
					executor: &fakeExecutor{
						executeStream: func(
							context.Context,
							pluginapi.ExecutorRequest,
						) (pluginapi.ExecutorStreamResponse, error) {
							return pluginapi.ExecutorStreamResponse{Chunks: chunks}, nil
						},
					},
					inputFormats: []sdktranslator.Format{format}, outputFormats: []sdktranslator.Format{format},
				}
				auth := &coreauth.Auth{ID: "fixture-selected", Provider: adapter.provider, Index: "fixture-index"}
				result, err := adapter.ExecuteStream(
					context.Background(), auth, coreexecutor.Request{
						Model: "fixture-model", Format: format, Payload: []byte(`{"model":"fixture-model"}`),
					}, coreexecutor.Options{Stream: true},
				)
				if err != nil {
					t.Fatal(err)
				}
				var delivered []byte
				for chunk := range result.Chunks {
					if chunk.Err != nil {
						t.Fatal(chunk.Err)
					}
					delivered = append(delivered, chunk.Payload...)
				}
				if !bytes.Equal(delivered, []byte(scenario.want)) {
					t.Fatalf("payload changed: %q, want %q", delivered, scenario.want)
				}
				record := readExecutorUsageRecord(t, records)
				if record.Failed || !record.Stream || record.AuthID != auth.ID || record.AuthIndex != auth.Index ||
					record.Detail.InputTokens != 5 ||
					record.Detail.OutputTokens != 8 ||
					record.Detail.TotalTokens != 13 ||
					record.ResponseServiceTier != "priority" {
					t.Fatalf("native stream usage = %#v, want selected identity and 5/8/13 tokens", record)
				}
				assertNoSecondExecutorUsage(t, records)
			},
		)
	}
}

func TestExecutorAdapterResponsesStreamTiming(t *testing.T) {
	for _, withOutput := range []bool{false, true} {
		name := "packet only"
		if withOutput {
			name = "completed reasoning"
		}
		t.Run(
			name, func(t *testing.T) {
				records := registerExecutorUsageCapture(t)
				chunks := make(chan pluginapi.ExecutorStreamChunk)
				var pluginCtx context.Context
				format := sdktranslator.FormatOpenAIResponse
				adapter := &executorAdapter{
					host: New(), pluginID: "fixture-stream-timing", provider: "fixture-provider",
					executor: &fakeExecutor{
						executeStream: func(
							ctx context.Context,
							_ pluginapi.ExecutorRequest,
						) (pluginapi.ExecutorStreamResponse, error) {
							pluginCtx = ctx
							return pluginapi.ExecutorStreamResponse{Chunks: chunks}, nil
						},
					},
					inputFormats: []sdktranslator.Format{format}, outputFormats: []sdktranslator.Format{format},
				}
				auth := &coreauth.Auth{ID: "fixture-selected", Provider: adapter.provider, Index: "fixture-index"}
				result, err := adapter.ExecuteStream(
					t.Context(), auth, coreexecutor.Request{
						Model: "fixture-model", Format: format, Payload: []byte(`{"model":"fixture-model"}`),
					}, coreexecutor.Options{Stream: true},
				)
				if err != nil {
					t.Fatal(err)
				}
				send := func(frame string) {
					t.Helper()
					chunks <- pluginapi.ExecutorStreamChunk{Payload: []byte(frame)}
					if chunk, ok := <-result.Chunks; !ok || chunk.Err != nil || len(chunk.Payload) == 0 {
						t.Fatalf("plugin frame not delivered: %+v, open=%t", chunk, ok)
					}
				}
				send(": heartbeat\n\n")
				if !internallogging.GetFirstResponseByteAt(pluginCtx).IsZero() {
					t.Fatal("heartbeat marked first response byte")
				}
				send("data: " + `{"type":"response.created","response":{"id":"resp_fixture"}}` + "\n\n")
				firstByte := internallogging.GetFirstResponseByteAt(pluginCtx)
				if firstByte.IsZero() {
					t.Fatal("plugin did not record the first response packet")
				}
				send(
					"data: " + `{"type":"response.output_item.done",` +
						`"item":{"type":"reasoning","summary":[{"type":"summary_text","text":" "}]}}` + "\n\n",
				)
				if !internallogging.GetFirstResponseTokenAt(pluginCtx).IsZero() {
					t.Fatal("metadata or blank reasoning marked the first token")
				}
				firstOutput := firstByte
				if withOutput {
					send(
						"data: " + `{"type":"response.output_item.done",` +
							`"item":{"type":"reasoning","content":[{"type":"reasoning_text","text":"analysis"}]}}` +
							"\n\n",
					)
					firstOutput = internallogging.GetFirstResponseTokenAt(pluginCtx)
					if firstOutput.IsZero() || firstOutput.Before(firstByte) {
						t.Fatal("completed reasoning did not record the first token after the packet")
					}
					send("data: " + `{"type":"response.output_text.delta","delta":"answer"}` + "\n\n")
					if !internallogging.GetFirstResponseTokenAt(pluginCtx).Equal(firstOutput) {
						t.Fatal("later output replaced first token")
					}
				}
				send(
					"data: " + `{"type":"response.completed","response":{"id":"resp_fixture",` +
						`"usage":{"input_tokens":3,"output_tokens":2,"total_tokens":5}}}` + "\n\n",
				)
				close(chunks)
				for chunk := range result.Chunks {
					if chunk.Err != nil {
						t.Fatal(chunk.Err)
					}
				}
				if !withOutput && !internallogging.GetFirstResponseTokenAt(pluginCtx).IsZero() {
					t.Fatal("usage-only terminal marked the first token")
				}
				record := readExecutorUsageRecord(t, records)
				want := firstOutput.Sub(record.RequestedAt).Milliseconds()
				if record.Failed || record.AuthID != auth.ID || record.TimeToFirstByteMs != want ||
					record.Detail.TotalTokens != 5 {
					t.Fatalf("plugin usage = %+v, want timing %d ms and 5 tokens", record, want)
				}
				assertNoSecondExecutorUsage(t, records)
			},
		)
	}
}
