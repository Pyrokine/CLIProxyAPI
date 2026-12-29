package handlers

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	coreexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	coreusage "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/usage"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/pluginapi"
)

func TestReceiveInitialModelExecutionChunkCancellation(t *testing.T) {
	for _, deadline := range []bool{false, true} {
		for _, ready := range []string{"payload", "error", "closed", "nil"} {
			name := "canceled/" + ready
			if deadline {
				name = "deadline/" + ready
			}
			t.Run(
				name, func(t *testing.T) {
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					wantStatus, wantErr := 499, context.Canceled
					if deadline {
						ctx, cancel = context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
						defer cancel()
						wantStatus, wantErr = http.StatusGatewayTimeout, context.DeadlineExceeded
					}
					cancel()
					data := make(chan []byte, 1)
					errs := make(chan *ErrorMessage, 1)
					switch ready {
					case "payload":
						data <- []byte("payload")
					case "error":
						errs <- &ErrorMessage{StatusCode: http.StatusBadGateway, Error: errors.New("startup error")}
					case "closed":
						close(data)
						close(errs)
					case "nil":
						data, errs = nil, nil
					}
					pending, _, _, errMsg := receiveInitialModelExecutionChunk(ctx, data, errs)
					if len(pending) != 0 || errMsg == nil || errMsg.StatusCode != wantStatus ||
						!errors.Is(errMsg.Error, wantErr) {
						t.Fatalf("startup pending=%+v error=%+v, want %d/%v", pending, errMsg, wantStatus, wantErr)
					}
					if chunks, errMsg := prepareModelExecutionStream(ctx, data, errs); chunks != nil || errMsg == nil ||
						errMsg.StatusCode != wantStatus || !errors.Is(errMsg.Error, wantErr) {
						t.Fatalf("canceled preparation chunks=%v error=%+v", chunks, errMsg)
					}
				},
			)
		}
	}
}

func TestReceiveInitialModelExecutionChunkCanceledWhileWaiting(t *testing.T) {
	for _, ready := range []string{"payload", "error", "closed"} {
		t.Run(
			ready, func(t *testing.T) {
				synctest.Test(
					t, func(t *testing.T) {
						ctx, cancel := context.WithCancel(t.Context())
						defer cancel()
						data := make(chan []byte, 1)
						errs := make(chan *ErrorMessage, 1)
						result := make(chan *ErrorMessage, 1)
						go func() {
							pending, _, _, errMsg := receiveInitialModelExecutionChunk(ctx, data, errs)
							if len(pending) != 0 {
								t.Errorf("payload returned after cancellation: %+v", pending)
							}
							result <- errMsg
						}()
						synctest.Wait()
						cancel()
						switch ready {
						case "payload":
							data <- []byte("payload")
						case "error":
							errs <- &ErrorMessage{StatusCode: http.StatusBadGateway, Error: errors.New("startup error")}
						case "closed":
							close(data)
							close(errs)
						}
						if errMsg := <-result; errMsg == nil || errMsg.StatusCode != 499 ||
							!errors.Is(errMsg.Error, context.Canceled) {
							t.Fatalf("waiting startup returned %+v, want 499/context.Canceled", errMsg)
						}
					},
				)
			},
		)
	}
}

func TestModelExecutionStreamCancellationBeforeFirstChunk(t *testing.T) {
	for _, entry := range []string{"model", "protocol"} {
		for _, timing := range []string{"before source result", "waiting", "deadline"} {
			t.Run(
				entry+"/"+timing, func(t *testing.T) {
					synctest.Test(
						t, func(t *testing.T) {
							usage := coreusage.NewManager(4)
							t.Cleanup(usage.Stop)
							outer, finishOuter := coreusage.WithStreamDelivery(
								coreusage.WithManager(t.Context(), usage),
							)
							defer finishOuter(context.Canceled)
							stopOuter := coreusage.SupportStreamDelivery(outer)
							defer stopOuter()
							outer = coreexecutor.WithStreamDeliveryAcknowledgement(outer)
							ctx, cancel := context.WithCancel(outer)
							defer cancel()
							wantStatus, wantErr := 499, context.Canceled
							if timing == "deadline" {
								ctx, cancel = context.WithTimeout(outer, time.Second)
								defer cancel()
								wantStatus, wantErr = http.StatusGatewayTimeout, context.DeadlineExceeded
							}
							entered := make(chan context.Context, 1)
							producerExited := make(chan struct{})
							executor := &lifecycleCaptureExecutor{
								stream: func(
									executionCtx context.Context, _ *coreauth.Auth, _ coreexecutor.Request,
									_ coreexecutor.Options,
								) (*coreexecutor.StreamResult, error) {
									entered <- executionCtx
									chunks := make(chan coreexecutor.StreamChunk)
									go func() {
										defer close(producerExited)
										defer close(chunks)
										<-executionCtx.Done()
									}()
									if timing == "before source result" {
										cancel()
									}
									return &coreexecutor.StreamResult{Chunks: chunks}, nil
								},
							}
							model := "sdk-startup-cancel-" + entry
							handler := newLifecycleHandler(t, model, executor)
							completed := make(chan pluginapi.RequestCompletion, 2)
							handler.SetPluginHost(
								&lifecycleTestHost{
									completeRequest: func(_ context.Context, completion pluginapi.RequestCompletion) {
										completed <- completion
									},
								},
							)
							result := make(
								chan struct {
									stream ModelExecutionStream
									err    *ErrorMessage
								}, 1,
							)
							go func() {
								var stream ModelExecutionStream
								var errMsg *ErrorMessage
								if entry == "model" {
									stream, errMsg = handler.ExecuteModelStream(
										ctx, ModelExecutionRequest{
											EntryProtocol: "openai", Model: model, Stream: true,
										},
									)
								} else {
									stream, errMsg = handler.ExecuteProtocolStreamWithAuthManager(
										ctx, ProtocolExecutionRequest{
											EntryProtocol: "openai", Model: model, Stream: true,
										},
									)
								}
								result <- struct {
									stream ModelExecutionStream
									err    *ErrorMessage
								}{stream: stream, err: errMsg}
							}()
							nested := <-entered
							if coreexecutor.StreamDeliveryAcknowledgement(nested) ||
								coreusage.StreamDeliveryTracked(nested) ||
								coreusage.StreamDeliverySupported(nested) {
								t.Fatal("SDK execution inherited the parent delivery ownership")
							}
							if timing != "before source result" {
								synctest.Wait()
								if timing == "deadline" {
									<-ctx.Done()
								} else {
									cancel()
								}
							}
							got := <-result
							if got.err == nil || got.err.StatusCode != wantStatus || !errors.Is(
								got.err.Error, wantErr,
							) ||
								got.stream.StatusCode != 0 || got.stream.Headers != nil || got.stream.Chunks != nil {
								t.Fatalf(
									"SDK stream=%+v error=%+v, want zero stream and %d/%v", got.stream, got.err,
									wantStatus, wantErr,
								)
							}
							<-producerExited
							completion := <-completed
							if completion.Outcome != pluginapi.RequestCompletionCanceled ||
								completion.StatusCode != 0 || completion.Error != wantErr.Error() {
								t.Fatalf("startup completion=%+v, want canceled/%v", completion, wantErr)
							}
							synctest.Wait()
							select {
							case completion := <-completed:
								t.Fatalf("duplicate completion: %+v", completion)
							default:
							}
							if !coreexecutor.StreamDeliveryAcknowledgement(outer) ||
								!coreusage.StreamDeliveryTracked(outer) ||
								!coreusage.StreamDeliverySupported(outer) {
								t.Fatal("SDK execution changed the parent delivery ownership")
							}
						},
					)
				},
			)
		}
	}
}

func TestModelExecutionStreamWithoutCancellation(t *testing.T) {
	for _, entry := range []string{"model", "protocol"} {
		for _, tc := range []struct {
			name string
			ctx  context.Context
		}{{name: "background", ctx: context.Background()}, {name: "nil"}} {
			t.Run(
				entry+"/"+tc.name, func(t *testing.T) {
					const payload = "data: [DONE]\n\n"
					executor := &lifecycleCaptureExecutor{
						stream: func(
							context.Context,
							*coreauth.Auth,
							coreexecutor.Request,
							coreexecutor.Options,
						) (*coreexecutor.StreamResult, error) {
							chunks := make(chan coreexecutor.StreamChunk, 1)
							chunks <- coreexecutor.StreamChunk{Payload: []byte(payload)}
							close(chunks)
							return &coreexecutor.StreamResult{Chunks: chunks}, nil
						},
					}
					handler := newLifecycleHandler(t, "sdk-completed-stream", executor)
					var stream ModelExecutionStream
					var errMsg *ErrorMessage
					if entry == "model" {
						stream, errMsg = handler.ExecuteModelStream(
							tc.ctx, ModelExecutionRequest{
								EntryProtocol: "openai", Model: "sdk-completed-stream", Stream: true,
							},
						)
					} else {
						stream, errMsg = handler.ExecuteProtocolStreamWithAuthManager(
							tc.ctx, ProtocolExecutionRequest{
								EntryProtocol: "openai", Model: "sdk-completed-stream", Stream: true,
							},
						)
					}
					if errMsg != nil || stream.StatusCode != http.StatusOK || stream.Chunks == nil {
						t.Fatalf("completed stream=%+v error=%+v", stream, errMsg)
					}
					if chunk, ok := <-stream.Chunks; !ok || chunk.Err != nil || string(chunk.Payload) != payload {
						t.Fatalf("completed stream first chunk=%+v open=%t", chunk, ok)
					}
					if chunk, ok := <-stream.Chunks; ok {
						t.Fatalf("unexpected completed stream chunk: %+v", chunk)
					}
				},
			)
		}
	}
}

func TestPrepareModelExecutionStreamEmptyWithoutCancellation(t *testing.T) {
	for _, tc := range []struct {
		name string
		ctx  context.Context
	}{{name: "background", ctx: context.Background()}, {name: "nil"}} {
		t.Run(
			tc.name, func(t *testing.T) {
				data := make(chan []byte)
				errs := make(chan *ErrorMessage)
				close(data)
				close(errs)
				chunks, errMsg := prepareModelExecutionStream(tc.ctx, data, errs)
				if errMsg != nil || chunks == nil {
					t.Fatalf("empty stream chunks=%v error=%+v", chunks, errMsg)
				}
				if chunk, ok := <-chunks; ok {
					t.Fatalf("unexpected empty stream chunk: %+v", chunk)
				}
			},
		)
	}
}
