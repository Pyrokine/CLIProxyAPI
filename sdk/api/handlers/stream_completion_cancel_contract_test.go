package handlers

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	coreexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	coreusage "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/usage"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/pluginapi"
)

func TestExecuteModelStreamCanceledAtSourceEOF(t *testing.T) {
	for _, cancelAtEOF := range []bool{false, true} {
		name := "source-closed"
		if cancelAtEOF {
			name = "canceled-before-source-close"
		}
		t.Run(
			name, func(t *testing.T) {
				const payload = `{"choices":[{"delta":{"content":"fixture"}}]}`
				source := make(chan coreexecutor.StreamChunk, 1)
				source <- coreexecutor.StreamChunk{Payload: []byte(payload)}
				closeSource := sync.OnceFunc(func() { close(source) })
				defer closeSource()
				executor := &lifecycleCaptureExecutor{
					stream: func(
						context.Context,
						*coreauth.Auth,
						coreexecutor.Request,
						coreexecutor.Options,
					) (*coreexecutor.StreamResult, error) {
						return &coreexecutor.StreamResult{Chunks: source}, nil
					},
				}
				const model = "nested-eof-model"
				handler := newLifecycleHandler(t, model, executor)
				deadline, stop := context.WithTimeout(t.Context(), 5*time.Second)
				defer stop()
				outer, finishOuter := coreusage.WithStreamDelivery(deadline)
				defer finishOuter(context.Canceled)
				outer = coreexecutor.WithStreamDeliveryAcknowledgement(outer)
				ctx, cancel := context.WithCancel(outer)
				defer cancel()
				completed := make(chan pluginapi.RequestCompletion, 2)
				handler.SetPluginHost(
					&lifecycleTestHost{
						completeRequest: func(_ context.Context, completion pluginapi.RequestCompletion) {
							completed <- completion
						},
					},
				)
				stream, err := handler.ExecuteModelStream(
					ctx, ModelExecutionRequest{
						EntryProtocol: "openai", Model: model, Stream: true, Body: []byte(`{"stream":true}`),
					},
				)
				if err != nil {
					t.Fatal(err)
				}
				select {
				case chunk, ok := <-stream.Chunks:
					if !ok || chunk.Err != nil || string(chunk.Payload) != payload {
						t.Fatalf("initial nested stream chunk: open=%t, chunk=%+v", ok, chunk)
					}
				case <-deadline.Done():
					t.Fatal("nested stream did not deliver its initial payload")
				}
				if cancelAtEOF {
					cancel()
				}
				closeSource()
				select {
				case chunk, ok := <-stream.Chunks:
					if ok {
						t.Fatalf("unexpected chunk after source close: %+v", chunk)
					}
				case <-deadline.Done():
					t.Fatal("nested stream did not close")
				}
				select {
				case completion := <-completed:
					wantOutcome, wantStatus, wantError := pluginapi.RequestCompletionSucceeded, http.StatusOK, ""
					if cancelAtEOF {
						wantOutcome,
							wantStatus, wantError = pluginapi.RequestCompletionCanceled, 0, context.Canceled.Error()
					}
					if completion.Outcome != wantOutcome || completion.StatusCode != wantStatus ||
						completion.Error != wantError {
						t.Fatalf("nested completion=%+v, want %s/%d/%q", completion, wantOutcome, wantStatus, wantError)
					}
				case <-deadline.Done():
					t.Fatal("nested completion did not arrive before the outer receipt")
				}
				select {
				case completion := <-completed:
					t.Fatalf("duplicate nested completion: %+v", completion)
				default:
				}
				if !coreusage.StreamDeliveryTracked(outer) || !coreexecutor.StreamDeliveryAcknowledgement(outer) {
					t.Fatal("nested stream changed the outer delivery ownership")
				}
			},
		)
	}
}
