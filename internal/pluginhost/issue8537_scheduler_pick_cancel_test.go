package pluginhost

import (
	"context"
	"errors"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/pluginapi"
)

func TestHostPickAuthDiscardsCanceledSelection(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	calls := 0
	host := newHostWithRecords(
		capabilityRecord{
			id: "scheduler",
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					Scheduler: schedulerFunc(
						func(context.Context, pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, error) {
							calls++
							cancel()
							return pluginapi.SchedulerPickResponse{Handled: true, AuthID: "auth-1"}, nil
						},
					),
				},
			},
		},
	)
	for range 2 {
		resp, handled, err := host.PickAuth(ctx, schedulerRequest("auth-1"))
		if !errors.Is(err, context.Canceled) || !handled || resp.AuthID != "" {
			t.Fatalf("selection from canceled context: %+v, %t, %v", resp, handled, err)
		}
	}
	if calls != 1 {
		t.Fatalf("plugin was called %d times, want once", calls)
	}
}
