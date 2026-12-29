package pluginhost

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	internallogging "github.com/Pyrokine/CLIProxyAPI/v6/internal/logging"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/api/handlers"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/api/handlers/openai"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/tidwall/gjson"

	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	coreexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	coreusage "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/usage"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/pluginapi"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
)

func dialResponsesWebsocket(t *testing.T, base *handlers.BaseAPIHandler) *websocket.Conn {
	t.Helper()
	responses := openai.NewResponsesAPIHandler(base)
	server := httptest.NewServer(
		http.HandlerFunc(
			func(w http.ResponseWriter, r *http.Request) {
				c, _ := gin.CreateTestContext(w)
				c.Request = r
				responses.ResponsesWebsocket(c)
			},
		),
	)
	t.Cleanup(server.Close)
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	return conn
}

func TestPluginResponsesWebsocketDeliveryAndClientClose(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, scenario := range []string{
		"normal close", "abrupt close", "done", "before terminal", "incomplete", "late upstream error",
	} {
		t.Run(
			scenario, func(t *testing.T) {
				records := registerExecutorUsageCapture(t)
				stopped := make(chan struct{})
				sourceFailure := errors.New("synthetic error after completed response")
				adapter := &executorAdapter{
					host: New(), pluginID: "websocket-delivery-fixture", provider: "fixture-provider",
					inputFormats:  []sdktranslator.Format{sdktranslator.FormatOpenAIResponse},
					outputFormats: []sdktranslator.Format{sdktranslator.FormatOpenAIResponse}, executor: &fakeExecutor{
						executeStream: func(
							ctx context.Context,
							_ pluginapi.ExecutorRequest,
						) (pluginapi.ExecutorStreamResponse, error) {
							chunks := make(chan pluginapi.ExecutorStreamChunk)
							go func() {
								defer close(chunks)
								defer close(stopped)
								const created = `data: {"type":"response.created",` +
									`"response":{"id":"fixture-response",` +
									`"usage":{"input_tokens":7,"output_tokens":3,"total_tokens":10}}}` + "\n\n"
								select {
								case chunks <- pluginapi.ExecutorStreamChunk{Payload: []byte(created)}:
								case <-ctx.Done():
									return
								}
								if scenario == "before terminal" {
									<-ctx.Done()
									return
								}
								kind, status := "response.completed", "completed"
								if scenario == "incomplete" {
									kind, status = "response.incomplete", "incomplete"
								} else if scenario == "done" {
									kind = "response.done"
								}
								terminal := fmt.Sprintf(
									`data: {"type":%q,"response":{"id":"fixture-response",`+
										`"model":"served-model","status":%q,"output":[],`+
										`"usage":{"input_tokens":7,"output_tokens":3,"total_tokens":10}}}`+"\n\n",
									kind, status,
								)
								select {
								case chunks <- pluginapi.ExecutorStreamChunk{Payload: []byte(terminal)}:
								case <-ctx.Done():
									return
								}
								<-ctx.Done()
								if scenario == "late upstream error" {
									select {
									case chunks <- pluginapi.ExecutorStreamChunk{Err: sourceFailure}:
									case <-t.Context().Done():
									}
								}
							}()
							return pluginapi.ExecutorStreamResponse{Chunks: chunks}, nil
						},
					},
				}
				manager := coreauth.NewManager(nil, nil, nil)
				manager.RegisterExecutor(adapter)
				const model = "plugin-websocket-delivery-model"
				auth := &coreauth.Auth{ID: t.Name(), Provider: adapter.provider, Status: coreauth.StatusActive}
				if _, err := manager.Register(t.Context(), auth); err != nil {
					t.Fatal(err)
				}
				registry.GetGlobalRegistry().RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: model}})
				t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })
				base := handlers.NewBaseAPIHandlers(nil, manager)
				lifecycle := &deliveryContractLifecycleHost{
					Host: New(), completed: make(chan pluginapi.RequestCompletion, 2),
				}
				base.SetPluginHost(lifecycle)
				conn := dialResponsesWebsocket(t, base)
				closeClient := sync.OnceFunc(
					func() {
						if err := conn.Close(); err != nil {
							t.Errorf("close WebSocket: %v", err)
						}
					},
				)
				defer closeClient()
				if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
					t.Fatal(err)
				}
				if err := conn.WriteMessage(
					websocket.TextMessage,
					[]byte(`{"type":"response.create","model":"plugin-websocket-delivery-model","input":[]}`),
				); err != nil {
					t.Fatal(err)
				}
				for {
					_, payload, err := conn.ReadMessage()
					if err != nil {
						t.Fatal(err)
					}
					kind := gjson.GetBytes(payload, "type").String()
					if scenario == "before terminal" || kind == "response.completed" ||
						kind == "response.done" || kind == "response.incomplete" {
						break
					}
				}
				if scenario == "normal close" {
					_ = conn.WriteControl(
						websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, "done"),
						time.Now().Add(time.Second),
					)
				}
				if scenario != "late upstream error" {
					closeClient()
				}
				select {
				case <-stopped:
				case <-time.After(3 * time.Second):
					t.Fatal("plugin producer remained active")
				}
				record := readExecutorUsageRecord(t, records)
				wantFailed := scenario == "before terminal" || scenario == "incomplete" ||
					scenario == "late upstream error"
				if record.Failed != wantFailed || record.Detail.InputTokens != 7 ||
					record.Detail.OutputTokens != 3 ||
					(scenario == "before terminal" && record.Fail.StatusCode != 499) {
					t.Fatalf("scenario=%s usage=%+v", scenario, record)
				}
				select {
				case completion := <-lifecycle.completed:
					if (completion.Outcome == pluginapi.RequestCompletionSucceeded) == wantFailed {
						t.Fatalf("scenario=%s completion=%+v", scenario, completion)
					}
				case <-time.After(3 * time.Second):
					t.Fatal("request completion was not published")
				}
				assertNoSecondExecutorUsage(t, records)
			},
		)
	}
}

func TestExecutorAdapterLegacyEmptyAndErrorReleaseCapability(t *testing.T) {
	for _, withError := range []bool{false, true} {
		t.Run(
			fmt.Sprint(withError), func(t *testing.T) {
				records := registerExecutorUsageCapture(t)
				ctx, finish := coreusage.WithStreamDelivery(t.Context())
				defer finish(context.Canceled)
				chunks := make(chan pluginapi.ExecutorStreamChunk, 1)
				failure := errors.New("synthetic plugin failure")
				if withError {
					chunks <- pluginapi.ExecutorStreamChunk{Err: failure}
				}
				close(chunks)
				stopped := make(chan struct{})
				adapter := &executorAdapter{
					host: New(), pluginID: "legacy-fixture", provider: "fixture-provider", executor: &fakeExecutor{
						executeStream: func(
							ctx context.Context,
							_ pluginapi.ExecutorRequest,
						) (pluginapi.ExecutorStreamResponse, error) {
							go func() { <-ctx.Done(); close(stopped) }()
							return pluginapi.ExecutorStreamResponse{Chunks: chunks}, nil
						},
					}, inputFormats: []sdktranslator.Format{sdktranslator.FormatOpenAIResponse},
					outputFormats: []sdktranslator.Format{sdktranslator.FormatOpenAIResponse},
				}
				result, err := adapter.ExecuteStream(
					ctx, &coreauth.Auth{ID: "legacy-auth", Provider: adapter.provider}, coreexecutor.Request{
						Model: "model", Format: sdktranslator.FormatOpenAIResponse,
						Payload: []byte(`{"model":"model"}`),
					}, coreexecutor.Options{Stream: true},
				)
				if err != nil {
					t.Fatal(err)
				}
				for chunk := range result.Chunks {
					if coreusage.StreamDeliverySupported(ctx) || !withError || !errors.Is(chunk.Err, failure) {
						t.Fatalf("error chunk retained capability: %+v", chunk)
					}
				}
				if coreusage.StreamDeliverySupported(ctx) {
					t.Fatal("empty output retained capability")
				}
				finish(nil)
				select {
				case <-stopped:
				case <-time.After(time.Second):
					t.Fatal("producer context remained active")
				}
				if record := readExecutorUsageRecord(t, records); !record.Failed {
					t.Fatalf("empty/error stream usage=%+v", record)
				}
			},
		)
	}
}

func TestExecutorAdapterBoundsProducerShutdownAfterReceipt(t *testing.T) {
	records := registerExecutorUsageCapture(t)
	chunks := make(chan pluginapi.ExecutorStreamChunk, 1)
	chunks <- pluginapi.ExecutorStreamChunk{Payload: []byte("data: {\"type\":\"response.completed\"}\n\n")}
	defer close(chunks)
	adapter := &executorAdapter{
		host: New(), pluginID: "non-stopping-fixture", provider: "fixture-provider", executor: &fakeExecutor{
			executeStream: func(context.Context, pluginapi.ExecutorRequest) (pluginapi.ExecutorStreamResponse, error) {
				return pluginapi.ExecutorStreamResponse{Chunks: chunks}, nil
			},
		}, inputFormats: []sdktranslator.Format{sdktranslator.FormatOpenAIResponse},
		outputFormats: []sdktranslator.Format{sdktranslator.FormatOpenAIResponse},
	}
	result, err := adapter.ExecuteStream(
		coreexecutor.WithStreamDeliveryAcknowledgement(t.Context()),
		&coreauth.Auth{ID: "non-stopping-auth", Provider: adapter.provider}, coreexecutor.Request{
			Model: "model", Format: sdktranslator.FormatOpenAIResponse, Payload: []byte(`{"model":"model"}`),
		}, coreexecutor.Options{Stream: true},
	)
	if err != nil {
		t.Fatal(err)
	}
	first := <-result.Chunks
	first.Acknowledge(nil)
	select {
	case chunk := <-result.Chunks:
		if chunk.Err == nil || !strings.Contains(chunk.Err.Error(), "did not stop") {
			t.Fatalf("shutdown error=%+v", chunk)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("confirmed terminal waited indefinitely for the source")
	}
	for range result.Chunks {
	}
	if record := readExecutorUsageRecord(t, records); !record.Failed {
		t.Fatalf("non-stopping source usage=%+v", record)
	}
}

const completedUsageEvent = `data: {"type":"response.completed","response":{"model":"served-model",` +
	`"usage":{"input_tokens":7,"output_tokens":3,"total_tokens":10}}}`

func TestExecutorAdapterStopsProducerAfterConfirmedTerminal(t *testing.T) {
	for _, tracked := range []bool{false, true} {
		t.Run(
			map[bool]string{false: "chunk receipt", true: "legacy receipt"}[tracked], func(t *testing.T) {
				records := registerExecutorUsageCapture(t)
				chunks := make(chan pluginapi.ExecutorStreamChunk, 1)
				chunks <- pluginapi.ExecutorStreamChunk{Payload: []byte(completedUsageEvent + "\n\n")}
				stopped := make(chan struct{})
				adapter := &executorAdapter{
					host: New(), pluginID: "terminal-fixture", provider: "fixture-provider", executor: &fakeExecutor{
						executeStream: func(
							ctx context.Context,
							_ pluginapi.ExecutorRequest,
						) (pluginapi.ExecutorStreamResponse, error) {
							go func() { <-ctx.Done(); close(chunks); close(stopped) }()
							return pluginapi.ExecutorStreamResponse{Chunks: chunks}, nil
						},
					}, inputFormats: []sdktranslator.Format{sdktranslator.FormatOpenAIResponse},
					outputFormats: []sdktranslator.Format{sdktranslator.FormatOpenAIResponse},
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				finish := func(error) {}
				if tracked {
					ctx, finish = coreusage.WithStreamDelivery(ctx)
					defer finish(context.Canceled)
				} else {
					ctx = coreexecutor.WithStreamDeliveryAcknowledgement(ctx)
				}
				result, err := adapter.ExecuteStream(
					ctx, &coreauth.Auth{ID: "terminal-auth", Provider: "fixture-provider"}, coreexecutor.Request{
						Model: "requested-model", Format: sdktranslator.FormatOpenAIResponse,
						Payload: []byte(`{"model":"requested-model"}`),
					}, coreexecutor.Options{Stream: true},
				)
				if err != nil {
					t.Fatal(err)
				}
				chunk := <-result.Chunks
				select {
				case <-stopped:
					t.Fatal("producer stopped before receipt")
				default:
				}
				if tracked {
					if _, ok := <-result.Chunks; ok {
						t.Fatal("unexpected chunk after terminal")
					}
					if coreusage.StreamDeliverySupported(ctx) {
						t.Fatal("closed legacy output retained capability")
					}
					finish(nil)
					finish(errors.New("late receipt"))
					cancel()
				} else {
					if chunk.Acknowledge == nil {
						t.Fatal("terminal missing receipt")
					}
					chunk.Acknowledge(nil)
					chunk.Acknowledge(errors.New("late receipt"))
					cancel()
					for range result.Chunks {
					}
				}
				select {
				case <-stopped:
				case <-time.After(time.Second):
					t.Fatal("confirmed terminal left producer active")
				}
				record := readExecutorUsageRecord(t, records)
				if record.Failed || record.Detail.InputTokens != 7 || record.Detail.OutputTokens != 3 ||
					record.ResponseModel != "served-model" {
					t.Fatalf("usage = %+v", record)
				}
				assertNoSecondExecutorUsage(t, records)
			},
		)
	}
}

func TestExecutorAdapterMergedEventsObserveTokenAndFinalModel(t *testing.T) {
	for _, newline := range []string{"\n", "\r\n", "\r"} {
		records := registerExecutorUsageCapture(t)
		ctx := internallogging.WithResponseTimingHolder(t.Context())
		chunks := make(chan pluginapi.ExecutorStreamChunk)
		adapter := &executorAdapter{
			host: New(), pluginID: "merged-fixture", provider: "fixture-provider", executor: &fakeExecutor{
				executeStream: func(context.Context, pluginapi.ExecutorRequest) (
					pluginapi.ExecutorStreamResponse,
					error,
				) {
					return pluginapi.ExecutorStreamResponse{Chunks: chunks}, nil
				},
			}, inputFormats: []sdktranslator.Format{sdktranslator.FormatOpenAIResponse},
			outputFormats: []sdktranslator.Format{sdktranslator.FormatOpenAIResponse},
		}
		result, err := adapter.ExecuteStream(
			ctx, &coreauth.Auth{ID: "merged-auth", Provider: "fixture-provider"}, coreexecutor.Request{
				Model: "requested-model", Format: sdktranslator.FormatOpenAIResponse,
				Payload: []byte(`{"model":"requested-model"}`),
			}, coreexecutor.Options{Stream: true},
		)
		if err != nil {
			t.Fatal(err)
		}
		created := "event: response.created" + newline +
			`data: {"type":"response.created","response":{"model":"initial-model"}}` + newline + newline
		chunks <- pluginapi.ExecutorStreamChunk{Payload: []byte(created)}
		<-result.Chunks
		if internallogging.GetFirstResponseByteAt(ctx).IsZero() ||
			!internallogging.GetFirstResponseTokenAt(ctx).IsZero() {
			t.Fatal("initialization counted as token or missed first byte")
		}
		merged := `data: {"type":"response.output_text.delta","delta":"answer"}` + newline + newline +
			completedUsageEvent + newline + newline
		chunks <- pluginapi.ExecutorStreamChunk{Payload: []byte(merged)}
		close(chunks)
		for range result.Chunks {
		}
		if internallogging.GetFirstResponseTokenAt(ctx).IsZero() {
			t.Fatal("merged delta did not record first token")
		}
		record := readExecutorUsageRecord(t, records)
		if record.Failed || record.ResponseModel != "served-model" || record.Detail.TotalTokens != 10 {
			t.Fatalf("merged usage = %+v", record)
		}
	}
	if !executorStreamHasOutput([]byte(`{"response":{"candidates":[{"content":{"parts":[{"text":"answer"}]}}]}}`)) {
		t.Fatal("wrapped Gemini output missed")
	}
}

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
		{
			"wrapped terminal cancellation", "response.completed", false, nil,
			fmt.Errorf("stopped: %w", context.Canceled), false,
		},
		{"joined cancellation", "response.completed", false, nil, errors.Join(context.Canceled), false},
		{
			"joined upstream failure", "response.completed", false, nil,
			errors.Join(context.Canceled, errors.New("synthetic upstream failure")), true,
		},
		{"nonterminal cancellation", "response.in_progress", false, nil, context.Canceled, true},
		{"incomplete response", "response.incomplete", false, nil, nil, true},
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
