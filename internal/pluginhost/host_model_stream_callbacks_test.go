package pluginhost

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/api/handlers"

	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/pluginapi"
)

func TestHostModelStreamBootstrapCancelsWithRPCCallOrCallbackScope(t *testing.T) {
	for _, closeScope := range []bool{false, true} {
		name := "rpc call"
		if closeScope {
			name = "callback scope"
		}
		t.Run(
			name, func(t *testing.T) {
				host := New()
				started := make(chan struct{})
				host.SetModelExecutor(
					&fakeHostModelExecutor{
						executeModelStream: func(ctx context.Context, _ handlers.ModelExecutionRequest) (
							handlers.ModelExecutionStream, *handlers.ErrorMessage,
						) {
							close(started)
							<-ctx.Done()
							return handlers.ModelExecutionStream{}, nil
						},
					},
				)
				parent, cancelParent := context.WithCancel(t.Context())
				defer cancelParent()
				callbackID, closeCallback := host.openCallbackContext(parent)
				defer closeCallback()
				rpcCtx, cancelRPC := context.WithCancel(t.Context())
				defer cancelRPC()
				request := rpcHostModelExecutionRequest{
					HostModelExecutionRequest: pluginapi.HostModelExecutionRequest{Stream: true},
					HostCallbackID:            callbackID,
				}
				req, err := json.Marshal(request)
				if err != nil {
					t.Fatal(err)
				}
				result := make(chan error, 1)
				go func() {
					_, err := host.callHostModelExecuteStream(rpcCtx, req)
					result <- err
				}()
				select {
				case <-started:
				case <-time.After(time.Second):
					t.Fatal("stream startup never reached executor")
				}
				if closeScope {
					closeCallback()
				} else {
					cancelRPC()
				}
				select {
				case err := <-result:
					if !errors.Is(err, context.Canceled) || parent.Err() != nil {
						t.Fatalf("startup error = %v, parent error = %v", err, parent.Err())
					}
				case <-time.After(time.Second):
					t.Fatal("stream startup kept waiting after cancellation")
				}
			},
		)
	}
}
