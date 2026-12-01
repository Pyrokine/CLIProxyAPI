package pluginhost_test

import (
	"testing"

	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/pluginapi"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/pluginhost"
)

var (
	_ coreauth.PluginScheduler                 = (*pluginhost.Host)(nil)
	_ coreauth.PluginSchedulerAcrossPriorities = (*pluginhost.Host)(nil)
)

func TestInactiveHostDoesNotInterceptScheduling(t *testing.T) {
	for _, host := range []*pluginhost.Host{nil, {}, pluginhost.New()} {
		if host.HasScheduler() || host.SchedulerWantsAcrossPriorities() || host.SchedulerWantsAllPriorityCandidates() {
			t.Fatal("inactive host requested scheduler candidates")
		}
		resp, handled, err := host.PickAuth(
			t.Context(), pluginapi.SchedulerPickRequest{
				Candidates: []pluginapi.SchedulerAuthCandidate{{ID: "candidate"}},
			},
		)
		if err != nil || handled || resp.AuthID != "" || len(resp.ExcludeCandidates) != 0 {
			t.Fatalf("inactive host affected selection: %+v, %t, %v", resp, handled, err)
		}
	}
}
