package executor

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptrace"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/logging"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

func TestAntigravityProjectDiscoveryTraceKeepsPhaseAndCancellation(t *testing.T) {
	logger := log.StandardLogger()
	oldLevel := logger.GetLevel()
	logger.SetLevel(log.DebugLevel)
	oldHooks := logger.ReplaceHooks(make(log.LevelHooks))
	hook := logtest.NewLocal(logger)
	t.Cleanup(func() { logger.ReplaceHooks(oldHooks); logger.SetLevel(oldLevel) })
	ctx := logging.WithRequestID(t.Context(), "synthetic-discovery-request")
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var requests int
	ctx = util.WithRoundTripper(
		ctx, xaiOutcomeTransport(
			func(r *http.Request) (*http.Response, error) {
				requests++
				trace := httptrace.ContextClientTrace(r.Context())
				if trace == nil || trace.GotConn == nil {
					t.Fatal("selected transport did not receive the discovery trace")
				}
				trace.GotConn(httptrace.GotConnInfo{Reused: true})
				cancel()
				return nil, r.Context().Err()
			},
		),
	)
	exec := NewAntigravityExecutor(nil)
	_, err := exec.fetchAntigravityProjectID(ctx, &cliproxyauth.Auth{Index: "synthetic-index"}, "synthetic-access")
	if requests != 1 || !errors.Is(err, context.Canceled) {
		t.Fatalf("discovery changed transport or cancellation: calls=%d err=%v", requests, err)
	}
	for _, entry := range hook.AllEntries() {
		if entry.Message == "antigravity upstream connection acquired" &&
			entry.Data["operation"] == "project_discovery" &&
			entry.Data["request_id"] == "synthetic-discovery-request" &&
			entry.Data["auth_index"] == "synthetic-index" &&
			entry.Data["reused"] == true &&
			entry.Data["upstream_host"] != "" {
			return
		}
	}
	t.Fatal("project discovery phase was not observed")
}
