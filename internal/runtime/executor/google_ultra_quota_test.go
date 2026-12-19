package executor

import (
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	exec "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
)

func TestGoogleUltraManagerMonthlyCooldown(t *testing.T) {
	e, auth, req, opts := googleUltraFixture()
	auth.ID, auth.Status = "google-ultra-quota-test", coreauth.StatusActive
	mgr := coreauth.NewManager(nil, nil, nil)
	mgr.SetRetryConfig(0, 0, 0)
	mgr.SetHomeClientProvider(func() coreauth.HomeClient { return nil })
	mgr.RegisterExecutor(e)
	registry.GetGlobalRegistry().RegisterClient(
		auth.ID, auth.Provider, []*registry.ModelInfo{
			{ID: req.Model}, {ID: "gemini-4-hydrogen"},
		},
	)
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })
	var attempts atomic.Int32
	reset := time.Now().Add(7 * 24 * time.Hour).UTC()
	transport := proxyTestRoundTripper(
		func(r *http.Request) (*http.Response, error) {
			switch r.URL.String() {
			case googleUltraInteractionsURL:
				attempts.Add(1)
				response := googlePayloadResponse(r, `{"error":{"message":"Monthly allowance exhausted"}}`)
				response.StatusCode = 429
				return response, nil
			case googleUltraUsageURL:
				return googlePayloadResponse(r, fmt.Sprintf(`{"resetTime":%q}`, reset.Format(time.RFC3339Nano))), nil
			default:
				return nil, errors.New("unexpected request")
			}
		},
	)
	mgr.SetRoundTripperProvider(transport)
	ctx := util.WithRoundTripper(t.Context(), transport)
	if _, err := mgr.Register(ctx, auth); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Execute(ctx, []string{auth.Provider}, req, opts); err == nil {
		t.Fatal("monthly exhaustion was ignored")
	}
	updated, ok := mgr.GetByID(auth.ID)
	if !ok || updated.StateEffectScope != exec.StateEffectScopeCredential || !updated.Quota.Exceeded ||
		updated.Quota.NextRecoverAt.Sub(reset).Abs() > time.Second {
		t.Fatalf(
			"scope=%v exceeded=%v reset=%v attempts=%d", updated.StateEffectScope, updated.Quota.Exceeded,
			updated.Quota.NextRecoverAt, attempts.Load(),
		)
	}
	req.Model = "gemini-4-hydrogen"
	if _, err := mgr.Execute(ctx, []string{auth.Provider}, req, opts); err == nil || attempts.Load() != 1 {
		t.Fatal("sibling model was allowed to consume the exhausted allowance")
	}
}

func TestGoogleUltraMonthlyLimitInBand(t *testing.T) {
	for _, stream := range []bool{false, true} {
		e, auth, req, opts := googleUltraFixture()
		ctx := util.WithRoundTripper(
			t.Context(), googlePayloadTransport(
				func(r *http.Request) (*http.Response, error) {
					if r.URL.String() != googleUltraInteractionsURL {
						return nil, errors.New("explicit deadline should win")
					}
					body := `{"event_type":"error","error":{"status":"RESOURCE_EXHAUSTED",` +
						`"message":"Monthly allowance reached, refreshes in 2 days, 3 hours and 15 seconds"}}`
					if stream {
						body = "data: " + body + "\n\n"
					}
					return googlePayloadResponse(r, body), nil
				},
			),
		)
		var err error
		if stream {
			result, streamErr := e.ExecuteStream(ctx, auth, req, opts)
			if streamErr != nil {
				t.Fatal(streamErr)
			}
			for chunk := range result.Chunks {
				err = chunk.Err
			}
		} else {
			_, err = e.Execute(ctx, auth, req, opts)
		}
		limit, ok := errors.AsType[googleUltraLimit](err)
		if !ok || !limit.IsCredentialScoped() || limit.RetryAfter() == nil ||
			*limit.RetryAfter() != 51*time.Hour+15*time.Second {
			t.Fatalf("stream=%t error=%v", stream, err)
		}
	}
}
