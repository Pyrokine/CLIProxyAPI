package pluginhost

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/api/handlers"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/api/handlers/openai"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	coreexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	sdkconfig "github.com/Pyrokine/CLIProxyAPI/v6/sdk/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/pluginabi"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/pluginapi"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/tidwall/gjson"
)

type schedulerRejectionExecutor struct {
	*stubRefreshCompatExecutor
	calls atomic.Int32
}

func (e *schedulerRejectionExecutor) Execute(
	context.Context,
	*coreauth.Auth,
	coreexecutor.Request,
	coreexecutor.Options,
) (coreexecutor.Response, error) {
	e.calls.Add(1)
	return coreexecutor.Response{}, errors.New("executor reached after scheduler rejection")
}

func (e *schedulerRejectionExecutor) ExecuteStream(
	context.Context,
	*coreauth.Auth,
	coreexecutor.Request,
	coreexecutor.Options,
) (*coreexecutor.StreamResult, error) {
	e.calls.Add(1)
	return nil, errors.New("executor reached after scheduler rejection")
}

func TestSchedulerRejectionDetailsReachHTTPStreamAndWebsocket(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, rpc := range []bool{false, true} {
		for _, status := range []int{http.StatusTooManyRequests, http.StatusServiceUnavailable} {
			t.Run(
				fmt.Sprintf("rpc=%t/status=%d", rpc, status), func(t *testing.T) {
					var picks atomic.Int32
					retry := 2
					waitHeader := "2"
					if status == http.StatusServiceUnavailable {
						retry, waitHeader = 0, ""
					}
					body := []byte(`{"error":{"type":"rate_limit_error","code":"usage_limit_reached",` +
						`"message":"selection rejected","resets_at":9007199254740993}}`)
					plugin := pluginapi.Plugin{
						Capabilities: pluginapi.Capabilities{
							Scheduler: schedulerFunc(
								func(context.Context, pluginapi.SchedulerPickRequest) (
									pluginapi.SchedulerPickResponse,
									error,
								) {
									picks.Add(1)
									return pluginapi.SchedulerPickResponse{
										Handled: true, Reject: true, RejectCode: "selection_blocked",
										RejectReason: "selection rejected", RejectHTTPStatus: status,
										RejectRetryAfterSeconds: retry, RejectBody: body,
									}, nil
								},
							),
						},
					}
					if rpc {
						var err error
						plugin, err = registerRPCPlugin(
							t.Context(), nil, "scheduler", newTestSymbolLookup(&testPlugin{registerResult: plugin}),
							pluginabi.MethodPluginRegister, nil,
						)
						if err != nil {
							t.Fatal(err)
						}
					}
					host := newHostWithRecords(capabilityRecord{id: "scheduler", plugin: plugin})
					manager := coreauth.NewManager(nil, &coreauth.RoundRobinSelector{}, nil)
					executor := &schedulerRejectionExecutor{
						stubRefreshCompatExecutor: &stubRefreshCompatExecutor{id: "gemini"},
					}
					manager.RegisterExecutor(executor)
					id, model := "scheduler-details-"+t.Name(), "scheduler-details-model-"+t.Name()
					if _, err := manager.Register(
						t.Context(), &coreauth.Auth{ID: id, Provider: "gemini", Status: coreauth.StatusActive},
					); err != nil {
						t.Fatal(err)
					}
					registry.GetGlobalRegistry().RegisterClient(id, "gemini", []*registry.ModelInfo{{ID: model}})
					t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
					manager.SetPluginScheduler(host)
					handler := handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{PassthroughHeaders: true}, manager)
					request := []byte(fmt.Sprintf(`{"model":%q,"input":[]}`, model))
					for _, stream := range []bool{false, true} {
						var message *handlers.ErrorMessage
						if stream {
							chunks, _, errs := handler.ExecuteStreamChunksWithAuthManager(
								t.Context(), "openai-response", model, request, "",
							)
							if chunks != nil {
								t.Fatal("rejected stream returned a data channel")
							}
							message = <-errs
						} else {
							_, _, message = handler.ExecuteWithAuthManager(
								t.Context(), "openai-response", model, request, "",
							)
						}
						if message == nil || message.StatusCode != status {
							t.Fatalf("error = %+v", message)
						}
						recorder := httptest.NewRecorder()
						c, _ := gin.CreateTestContext(recorder)
						c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
						message.Addon = http.Header{"Retry-After": {"999"}, "Retry-After-Ms": {"999000"}}
						if err := handler.WriteErrorResponseWithError(c, message); err != nil {
							t.Fatal(err)
						}
						if recorder.Code != status || recorder.Header().Get("Retry-After") != waitHeader ||
							recorder.Header().Get("Retry-After-Ms") != "" ||
							gjson.Get(recorder.Body.String(), "error.resets_at").Raw != "9007199254740993" {
							t.Fatalf(
								"HTTP status=%d headers=%v body=%s", recorder.Code, recorder.Header(), recorder.Body,
							)
						}
					}
					responses := openai.NewResponsesAPIHandler(handler)
					server := httptest.NewServer(
						http.HandlerFunc(
							func(w http.ResponseWriter, r *http.Request) {
								c, _ := gin.CreateTestContext(w)
								c.Request = r
								responses.ResponsesWebsocket(c)
							},
						),
					)
					defer server.Close()
					conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
					if err != nil {
						t.Fatal(err)
					}
					defer func() {
						if err := conn.Close(); err != nil {
							t.Errorf("close WebSocket: %v", err)
						}
					}()
					if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
						t.Fatal(err)
					}
					if err := conn.WriteMessage(
						websocket.TextMessage,
						[]byte(fmt.Sprintf(`{"type":"response.create","model":%q,"input":[]}`, model)),
					); err != nil {
						t.Fatal(err)
					}
					_, payload, err := conn.ReadMessage()
					if err != nil {
						t.Fatal(err)
					}
					if gjson.GetBytes(payload, "status").Int() != int64(status) || gjson.GetBytes(
						payload, "error.code",
					).String() != "usage_limit_reached" || gjson.GetBytes(
						payload, "headers.Retry-After",
					).String() != waitHeader {
						t.Fatalf("WS error = %s", payload)
					}
					if picks.Load() != 3 || executor.calls.Load() != 0 {
						t.Fatalf("picks=%d executor calls=%d", picks.Load(), executor.calls.Load())
					}
				},
			)
		}
	}
}
