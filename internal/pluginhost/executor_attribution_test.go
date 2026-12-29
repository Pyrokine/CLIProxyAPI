package pluginhost

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/redisqueue"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	coreexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	coreusage "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/usage"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/pluginabi"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/pluginapi"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
)

func TestPluginRPC429KeepsThreeCooldownScopes(t *testing.T) {
	const provider, model, pluginID = "rate-limit-fixture", "fixture-model", "fixture-plugin"
	for _, tc := range []struct {
		name, code, scope, reason string
		credential                bool
	}{
		{
			name: "transient", code: pluginabi.ErrorCodeTransientRateLimit, scope: "model",
			reason: "transient_rate_limit",
		},
		{
			name: "credential", code: pluginabi.ErrorCodeTransientRateLimit, scope: "credential", reason: "quota",
			credential: true,
		},
		{name: "ordinary", code: "unrecognized", scope: "model", reason: "quota"},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				host := newHostWithRecords(
					capabilityRecord{
						id: pluginID, plugin: pluginapi.Plugin{SchemaVersion: pluginabi.SchemaVersion},
					},
				)
				client := newTestSymbolLookup(&testPlugin{})
				client.methodHandlers = map[string]func(context.Context, []byte) ([]byte, error){
					pluginabi.MethodExecutorExecute: func(context.Context, []byte) ([]byte, error) {
						return json.Marshal(
							pluginabi.Envelope{
								Error: &pluginabi.Error{
									Code: tc.code, Message: "synthetic 429", HTTPStatus: http.StatusTooManyRequests,
									RetryAfterSeconds: 2, CredentialScoped: tc.credential,
								},
							},
						)
					},
				}
				format := sdktranslator.FormatOpenAI
				manager := coreauth.NewManager(nil, nil, nil)
				manager.SetRetryConfig(0, 0, 1)
				manager.RegisterExecutor(
					&executorAdapter{
						host: host, pluginID: pluginID, provider: provider, schemaVersion: pluginabi.SchemaVersion,
						executor:     rpcProviderExecutor{&rpcPluginAdapter{host: host, id: pluginID, client: client}},
						inputFormats: []sdktranslator.Format{format}, outputFormats: []sdktranslator.Format{format},
					},
				)
				auth := &coreauth.Auth{ID: "rate-limit-" + tc.name, Provider: provider}
				registry.GetGlobalRegistry().RegisterClient(auth.ID, provider, []*registry.ModelInfo{{ID: model}})
				t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })
				if _, err := manager.Register(t.Context(), auth); err != nil {
					t.Fatal(err)
				}
				_, err := manager.Execute(
					t.Context(), []string{provider}, coreexecutor.Request{
						Model: model, Format: format, Payload: []byte(`{"model":"fixture-model"}`),
					}, coreexecutor.Options{SourceFormat: format, ResponseFormat: format},
				)
				if err == nil || !strings.Contains(err.Error(), "synthetic 429") {
					t.Fatalf("execution error = %v, want original plugin message", err)
				}
				current, _ := manager.GetByID(auth.ID)
				views := coreauth.CooldownSnapshotForAuth(current, time.Now())
				if len(views) != 1 || views[0].Scope != tc.scope || views[0].Reason != tc.reason ||
					views[0].HTTPStatus != http.StatusTooManyRequests {
					t.Fatalf("cooldowns = %+v, want %s/%s", views, tc.scope, tc.reason)
				}
			},
		)
	}
}

func TestPluginExecutorAttributionReachesUsageQueueOnce(t *testing.T) {
	const pluginID, provider, model = "billing-fixture", "billing-provider", "billing-model"
	const rawSource = "Bearer synthetic-only-credential"
	const forgedIndex = "unselected-index"
	attribution := pluginapi.UsageAttribution{AuthIndex: forgedIndex, AuthType: "apikey", Source: rawSource}
	measurements := []pluginapi.UsageMeasurement{
		{Name: "credits", Value: new(0.25), Unit: "units"},
		{Name: pluginID + ":free", Value: new(0.0)},
		{Name: "somebody:credits", Value: new(1.0)},
	}
	usageJSON := []byte(`{"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`)
	content := []byte("data: {\"choices\":[{\"delta\":{\"content\":\"test\"}}]}\n\n")
	usageEvent := append(append([]byte("data: "), usageJSON...), '\n', '\n')
	done := []byte("data: [DONE]\n\n")
	for _, mode := range []string{
		"normal", "inline-stream", "callback-stream", "legacy", "execute-error", "stream-error",
	} {
		t.Run(
			mode, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
				defer cancel()
				queue := redisqueue.NewQueue()
				queue.SetEnabled(true)
				t.Cleanup(queue.Close)
				usageManager := coreusage.NewManager(8)
				usageManager.Register(redisqueue.NewUsagePluginForQueue(queue))
				var records []coreusage.Record
				usageManager.Register(
					coreUsagePluginFunc(
						func(
							_ context.Context,
							record coreusage.Record,
						) {
							records = append(records, record)
						},
					),
				)
				t.Cleanup(usageManager.Stop)
				ctx = coreusage.WithManager(ctx, usageManager)

				auth := &coreauth.Auth{
					ID: "selected-" + mode, Index: "host-selected", Provider: provider,
					Status: coreauth.StatusActive, Metadata: map[string]any{"email": "selected-account"},
				}
				registry.GetGlobalRegistry().RegisterClient(auth.ID, provider, []*registry.ModelInfo{{ID: model}})
				t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })
				var selectionID string
				schema := uint32(10)
				if mode == "legacy" {
					schema = 6
				}
				host := newHostWithRecords(
					capabilityRecord{
						id: pluginID, plugin: pluginapi.Plugin{
							SchemaVersion: schema,
							Capabilities: pluginapi.Capabilities{
								Scheduler: schedulerFunc(
									func(
										_ context.Context,
										req pluginapi.SchedulerPickRequest,
									) (pluginapi.SchedulerPickResponse, error) {
										selectionID, _ = req.Options.Metadata[pluginapi.SelectionIDMetadataKey].(string)
										return pluginapi.SchedulerPickResponse{AuthID: auth.ID, Handled: true}, nil
									},
								),
							},
						},
					},
				)
				calls := 0
				client := newTestSymbolLookup(&testPlugin{})
				client.methodHandlers = map[string]func(context.Context, []byte) ([]byte, error){
					pluginabi.MethodExecutorExecute: func(_ context.Context, raw []byte) ([]byte, error) {
						calls++
						var request rpcExecutorRequest
						if err := json.Unmarshal(raw, &request); err != nil {
							return nil, err
						}
						if request.AuthID != auth.ID {
							t.Errorf("executor received credential %q", request.AuthID)
						}
						if mode == "execute-error" {
							return marshalRPCError("server_error", "synthetic executor failure"), nil
						}
						response := pluginapi.ExecutorResponse{Payload: usageJSON}
						if mode != "legacy" {
							response.Attribution = &attribution
							response.UsageMeasurements = measurements
						}
						return marshalRPCResult(response)
					},
					pluginabi.MethodExecutorExecuteStream: func(ctx context.Context, raw []byte) ([]byte, error) {
						calls++
						var request rpcExecutorRequest
						if err := json.Unmarshal(raw, &request); err != nil {
							return nil, err
						}
						if request.AuthID != auth.ID {
							t.Errorf("stream executor received credential %q", request.AuthID)
						}
						response := rpcExecutorStreamResponse{
							Attribution:       &attribution,
							UsageMeasurements: []pluginapi.UsageMeasurement{{Name: "credits", Value: new(0.0)}},
						}
						if mode == "inline-stream" {
							response.Chunks = []pluginapi.ExecutorStreamChunk{
								{Payload: content}, {UsageMeasurements: measurements},
								{Payload: usageEvent}, {Payload: done},
							}
							return marshalRPCResult(response)
						}
						emit, err := json.Marshal(
							rpcStreamEmitRequest{
								StreamID: request.StreamID, UsageMeasurements: measurements[1:],
							},
						)
						if err != nil {
							return nil, err
						}
						if _, err = host.callHostStreamEmit(ctx, emit); err != nil {
							return nil, err
						}
						for _, payload := range [][]byte{content, usageEvent} {
							if err := host.streams.emit(
								ctx, request.StreamID, pluginapi.ExecutorStreamChunk{Payload: payload},
							); err != nil {
								return nil, err
							}
						}
						finish := rpcStreamCloseRequest{StreamID: request.StreamID, UsageMeasurements: measurements[:1]}
						if mode == "stream-error" {
							finish.Error = "synthetic stream failure"
						} else if err := host.streams.emit(
							ctx, request.StreamID, pluginapi.ExecutorStreamChunk{Payload: done},
						); err != nil {
							return nil, err
						}
						closeBody, err := json.Marshal(finish)
						if err != nil {
							return nil, err
						}
						if _, err = host.callHostStreamCloseOwned(ctx, closeBody); err != nil {
							return nil, err
						}
						return marshalRPCResult(response)
					},
				}
				format := sdktranslator.FormatOpenAI
				adapter := &executorAdapter{
					host: host, pluginID: pluginID, provider: provider, schemaVersion: schema,
					executor:     rpcProviderExecutor{&rpcPluginAdapter{host: host, id: pluginID, client: client}},
					inputFormats: []sdktranslator.Format{format}, outputFormats: []sdktranslator.Format{format},
				}
				manager := coreauth.NewManager(nil, nil, nil)
				manager.RegisterExecutor(adapter)
				manager.SetPluginScheduler(host)
				if _, err := manager.Register(ctx, auth); err != nil {
					t.Fatal(err)
				}
				stream := mode == "inline-stream" || mode == "callback-stream" || mode == "stream-error"
				wantFailure := mode == "execute-error" || mode == "stream-error"
				req := coreexecutor.Request{Model: model, Format: format, Payload: []byte(`{"model":"billing-model"}`)}
				opts := coreexecutor.Options{SourceFormat: format, ResponseFormat: format, Stream: stream}
				var err error
				if stream {
					var result *coreexecutor.StreamResult
					result, err = manager.ExecuteStream(ctx, []string{provider}, req, opts)
					if err == nil {
						for chunk := range result.Chunks {
							if chunk.Err != nil {
								err = chunk.Err
							}
						}
					}
				} else {
					_, err = manager.Execute(ctx, []string{provider}, req, opts)
				}
				if (err != nil) != wantFailure {
					t.Fatalf("executor error = %v, want failure %t", err, wantFailure)
				}
				if err := usageManager.StopContext(ctx); err != nil {
					t.Fatal(err)
				}
				items := queue.PopOldest(2)
				if calls != 1 || len(records) != 1 || len(items) != 1 {
					t.Fatalf("executor calls=%d usage records=%d queue items=%d", calls, len(records), len(items))
				}
				record := records[0]
				if selectionID == "" || record.SelectionID != selectionID || record.AuthID != auth.ID ||
					record.AuthIndex != auth.Index ||
					record.AuthType != "oauth" {
					t.Fatal("usage did not retain the host selection and credential type")
				}
				item := gjson.ParseBytes(items[0])
				if item.Get("selection_id").String() != selectionID ||
					item.Get("execution_id").String() != record.ExecutionID || record.ExecutionID == "" ||
					item.Get("auth_index").String() != auth.Index ||
					item.Get("auth_type").String() != "oauth" ||
					item.Get("failed").Bool() != wantFailure {
					t.Fatal("queued usage did not retain the selected credential and outcome")
				}
				if bytes.Contains(items[0], []byte(rawSource)) || bytes.Contains(items[0], []byte(forgedIndex)) {
					t.Fatal("plugin attribution leaked a raw source or changed credential identity")
				}
				executorType, source := item.Get("executor_type").String(), item.Get("source").String()
				if mode == "legacy" || mode == "execute-error" {
					if executorType != "executorAdapter" || record.Source != "selected-account" ||
						record.SourceRedacted ||
						record.SourceKind != coreusage.CredentialSourceKindIdentity ||
						source != auth.Index ||
						bytes.Contains(items[0], []byte(record.Source)) {
						t.Fatal(
							"host attribution must keep the selected identity locally and queue only its auth index",
						)
					}
				} else if executorType != "plugin:"+pluginID || source != record.Source || !bytes.HasPrefix(
					[]byte(source), []byte("plugin-source:"),
				) || !record.SourceRedacted {
					t.Fatal("observed plugin executor/source did not reach the queue in redacted form")
				}
				if mode == "legacy" || mode == "execute-error" {
					if item.Get("measurements").Exists() || record.Detail.Measurements != nil {
						t.Fatal("execution without measurements published an extra field")
					}
				} else {
					values := make(map[string]float64)
					for _, measurement := range item.Get("measurements").Array() {
						values[measurement.Get("name").String()] = measurement.Get("value").Float()
					}
					free, present := values[pluginID+":free"]
					if !present || free != 0 || len(values) != 2 || values[pluginID+":credits"] != 0.25 ||
						len(record.Detail.MeasurementSlice()) != 2 {
						t.Fatalf("reported quantities: %v", values)
					}
				}
				if mode != "execute-error" && item.Get("tokens.total_tokens").Int() != 5 {
					t.Fatal("observed token counts were lost")
				}
			},
		)
	}
}
