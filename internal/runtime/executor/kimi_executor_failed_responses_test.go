package executor

import (
	"net/http"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
)

func TestKimiFailedResponseDoesNotRedispatch(t *testing.T) {
	const model = "kimi-k3"
	mgr := cliproxyauth.NewManager(nil, nil, nil)
	mgr.SetHomeClientProvider(func() cliproxyauth.HomeClient { return nil })
	mgr.SetRetryConfig(2, time.Second, 2)
	mgr.RegisterExecutor(NewKimiExecutor(&config.Config{}))
	for _, id := range []string{"one", "two"} {
		a, err := mgr.Register(
			cliproxyauth.WithSkipPersist(t.Context()), &cliproxyauth.Auth{
				ID: t.Name() + id, Provider: "kimi", Status: cliproxyauth.StatusActive,
				Attributes: map[string]string{"api_key": "synthetic-" + id, "base_url": "https://kimi.invalid/v1"},
			},
		)
		if err != nil {
			t.Fatal(err)
		}
		registry.GetGlobalRegistry().RegisterClient(a.ID, a.Provider, []*registry.ModelInfo{{ID: model}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(a.ID) })
		mgr.RefreshSchedulerEntry(a.ID)
	}
	calls := 0
	mgr.SetRoundTripperProvider(
		codexReplayTransportProvider{
			transport: xaiOutcomeTransport(
				func(r *http.Request) (*http.Response, error) {
					calls++
					return xaiOutcomeHTTPResponse(
						r,
						`{"status":"failed","error":{"code":"model_not_found"},"usage":{"input_tokens":7}}`,
					), nil
				},
			),
		},
	)
	_, err := mgr.Execute(
		t.Context(),
		[]string{"kimi"},
		cliproxyexecutor.Request{Model: model, Payload: []byte(`{"input":"test"}`)},
		cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse},
	)
	if err == nil || calls != 1 {
		t.Fatalf("received a failed response after dispatch: calls=%d, error=%v", calls, err)
	}
}

func TestKimiResponsesStreamFailureKeepsUsage(t *testing.T) {
	ctx, finish := xaiOutcomeContext(t)
	ctx = util.WithRoundTripper(
		ctx, xaiOutcomeTransport(
			func(req *http.Request) (*http.Response, error) {
				const data = `{"type":"response.failed","response":{"status":"failed","error":{"status":429},` +
					`"usage":{"input_tokens":8,"output_tokens":2,"total_tokens":10}}}`
				return xaiOutcomeHTTPResponse(req, "data: "+data+"\n\n"), nil
			},
		),
	)
	result, err := NewKimiExecutor(&config.Config{}).ExecuteStream(
		ctx,
		&cliproxyauth.Auth{
			ID:         t.Name(),
			Provider:   "kimi",
			Attributes: map[string]string{"base_url": "https://kimi.invalid/v1"},
		},
		cliproxyexecutor.Request{Model: "kimi-k3", Payload: []byte(`{"input":"test"}`)},
		cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse, Stream: true},
	)
	if err != nil {
		t.Fatal(err)
	}
	_, err = collectOpenAICompatFusionStream(t, result)
	assertOpenAICompatAcceptedError(t, err, cliproxyexecutor.ExecutionOutcomeFailed)
	if records := finish(); len(records) != 1 || !records[0].Failed || records[0].Detail.TotalTokens != 10 {
		t.Fatalf("unexpected stream usage: %+v", records)
	}
}

func TestKimiResponsesBusinessFailureKeepsUsageOnce(t *testing.T) {
	const usage = `"usage":{"input_tokens":7,"output_tokens":3,"total_tokens":10}`
	for _, test := range []struct {
		name, body string
		status     int
	}{
		{"failed", `{"status":"failed","service_tier":"default",` + usage + `}`, http.StatusBadGateway},
		{"nested", `{"type":"response.failed","response":{"error":{"status":429},` + usage + `}}`, 429},
		{"error", `{"error":{"message":"generation failed"},` + usage + `}`, http.StatusBadGateway},
		{"completed", `{"status":"completed","error":null,"output":[],` + usage + `}`, 0},
	} {
		t.Run(
			test.name, func(t *testing.T) {
				ctx, finish := xaiOutcomeContext(t)
				calls := 0
				ctx = util.WithRoundTripper(
					ctx, xaiOutcomeTransport(
						func(req *http.Request) (*http.Response, error) {
							calls++
							return xaiOutcomeHTTPResponse(req, test.body), nil
						},
					),
				)
				auth := &cliproxyauth.Auth{
					ID:         t.Name(),
					Provider:   "kimi",
					Attributes: map[string]string{"base_url": "https://kimi.invalid/v1"},
				}
				out, err := NewKimiExecutor(&config.Config{}).Execute(
					ctx, auth,
					cliproxyexecutor.Request{Model: "kimi-k3", Payload: []byte(`{"input":"test"}`)},
					cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse},
				)
				failed := test.status != 0
				if (err != nil) != failed || (len(out.Payload) == 0) != failed || calls != 1 {
					t.Fatalf("calls = %d, response = %s, error = %v", calls, out.Payload, err)
				}
				if failed {
					assertOpenAICompatAcceptedError(t, err, cliproxyexecutor.ExecutionOutcomeFailed)
					if statusErrCode(err) != test.status {
						t.Fatalf("unexpected status: %v", err)
					}
				}
				records := finish()
				if len(records) != 1 || records[0].Failed != failed || records[0].Completed == failed ||
					records[0].Detail.InputTokens != 7 || records[0].Detail.OutputTokens != 3 ||
					records[0].Detail.TotalTokens != 10 {
					t.Fatalf("unexpected usage: %+v", records)
				}
			},
		)
	}
}
