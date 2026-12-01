package auth

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	coreusage "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/usage"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/pluginapi"
)

type selectionUsageSink chan coreusage.Record

func (sink selectionUsageSink) HandleUsage(_ context.Context, record coreusage.Record) {
	sink <- record
}

func selectionUsageContext(t *testing.T) (context.Context, selectionUsageSink) {
	t.Helper()
	usage := coreusage.NewManager(8)
	sink := make(selectionUsageSink, 8)
	usage.Register(sink)
	t.Cleanup(usage.Stop)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	t.Cleanup(cancel)
	return coreusage.WithManager(WithSkipPersist(ctx), usage), sink
}

func requireSelectionUsage(t *testing.T, ctx context.Context, sink selectionUsageSink, authID, selectionID string) {
	t.Helper()
	select {
	case record := <-sink:
		if record.AuthID != authID || record.SelectionID != selectionID || record.ExecutionID == "" {
			t.Fatalf("usage event = %+v, want auth=%q selection=%q", record, authID, selectionID)
		}
	case <-ctx.Done():
		t.Fatalf("usage event was not delivered: %v", ctx.Err())
	}
}

func TestExecutionSelectionIDsFollowAcceptedRoutes(t *testing.T) {
	for _, tc := range []struct {
		name     string
		response pluginapi.SchedulerPickResponse
		chosen   bool
		retry    bool
	}{
		{name: "selected", chosen: true, response: pluginapi.SchedulerPickResponse{Handled: true}},
		{
			name: "delegated", chosen: true, response: pluginapi.SchedulerPickResponse{
				Handled: true, DelegateBuiltin: pluginapi.SchedulerBuiltinFillFirst,
			},
		},
		{name: "unhandled"},
		{name: "rejected", response: pluginapi.SchedulerPickResponse{Handled: true, Reject: true}},
		{name: "next credential", chosen: true, retry: true, response: pluginapi.SchedulerPickResponse{Handled: true}},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				ctx, sink := selectionUsageContext(t)
				const provider, model = "selection-fixture", "selection-model"
				first, second := t.Name()+"-a", t.Name()+"-b"
				manager := NewManager(nil, &FillFirstSelector{}, nil)
				manager.SetHomeClientProvider(func() HomeClient { return nil })
				scheduler := &priorityPluginScheduler{response: tc.response}
				if tc.chosen && scheduler.response.DelegateBuiltin == "" {
					scheduler.response.AuthID = first
				}
				manager.SetPluginScheduler(scheduler)
				var dispatched []string
				manager.RegisterExecutor(
					&homeExecutionExecutor{
						id: provider, execute: func(
							ctx context.Context, auth *Auth, _ executor.Request, opts executor.Options,
						) error {
							selectionID := coreusage.SelectionIDFromContext(ctx)
							dispatched = append(dispatched, auth.ID)
							value, present := opts.Metadata[pluginapi.SelectionIDMetadataKey]
							if tc.chosen {
								if selectionID == "" || value != selectionID ||
									selectionID != scheduler.selectionIDs[len(scheduler.selectionIDs)-1] {
									t.Fatalf(
										"dispatch context=%q options=%v callbacks=%v", selectionID, value,
										scheduler.selectionIDs,
									)
								}
							} else if present || selectionID != "" {
								t.Fatalf("built-in path retained a tentative selection: %v %q", value, selectionID)
							}
							if err := coreusage.PublishRecord(
								ctx, coreusage.Record{
									Provider: provider, Model: model, AuthID: auth.ID, SelectionID: "stale record ID",
								},
							); err != nil {
								return err
							}
							if tc.retry && auth.ID == first {
								scheduler.response.AuthID = second
								return reservationContextRetryError{directive: executor.RetryDirectiveNextAuth}
							}
							return nil
						},
					},
				)
				registerSchedulerModels(t, provider, model, first, second)
				for _, id := range []string{first, second} {
					if _, err := manager.Register(
						ctx, &Auth{ID: id, Provider: provider, Status: StatusActive},
					); err != nil {
						t.Fatal(err)
					}
				}
				opts := executor.Options{Metadata: map[string]any{pluginapi.SelectionIDMetadataKey: "caller ID"}}
				opts.RequestAfterAuthInterceptor = func(
					_ context.Context,
					req executor.RequestAfterAuthInterceptRequest,
				) executor.RequestAfterAuthInterceptResponse {
					return executor.RequestAfterAuthInterceptResponse{
						Handled: true, Request: req.Request,
						Options: executor.Options{
							Metadata: map[string]any{pluginapi.SelectionIDMetadataKey: "interceptor ID"},
						},
					}
				}
				_, err := manager.Execute(
					coreusage.WithSelectionID(ctx, "parent ID"), []string{provider}, executor.Request{Model: model},
					opts,
				)
				if tc.response.Reject {
					if err == nil || len(dispatched) != 0 {
						t.Fatalf("rejected route dispatched %v with error=%v", dispatched, err)
					}
					return
				}
				if err != nil || len(dispatched) == 0 || dispatched[0] != first {
					t.Fatalf("dispatches=%v error=%v", dispatched, err)
				}
				id := ""
				if tc.chosen {
					id = scheduler.selectionIDs[0]
				}
				requireSelectionUsage(t, ctx, sink, first, id)
				if tc.retry {
					if len(dispatched) != 2 || dispatched[1] != second || len(scheduler.selectionIDs) != 2 ||
						scheduler.selectionIDs[1] == id {
						t.Fatalf("retry dispatches=%v selections=%v", dispatched, scheduler.selectionIDs)
					}
					requireSelectionUsage(t, ctx, sink, second, scheduler.selectionIDs[1])
				}
				if opts.Metadata[pluginapi.SelectionIDMetadataKey] != "caller ID" {
					t.Fatal("selection mutated caller metadata")
				}
			},
		)
	}
}

func TestHomeSelectionIDFromDispatch(t *testing.T) {
	for _, kind := range []string{"execute", "count", "stream"} {
		t.Run(
			kind, func(t *testing.T) {
				ctx, sink := selectionUsageContext(t)
				credential := Auth{ID: "home-selection-fixture", Provider: "test", Status: StatusActive}
				dispatcher := &fixtureHomeDispatcher{}
				manager := newHomeSelectionTestManager(t, dispatcher)
				manager.SetConfig(&config.Config{Home: config.HomeConfig{Enabled: true}})
				var expectedID string
				manager.RegisterExecutor(
					&homeExecutionExecutor{
						id: "test", execute: func(
							ctx context.Context, auth *Auth, _ executor.Request, opts executor.Options,
						) error {
							id, present := opts.Metadata[pluginapi.SelectionIDMetadataKey]
							if coreusage.SelectionIDFromContext(ctx) != expectedID || present != (expectedID != "") ||
								(present && id != expectedID) {
								t.Fatalf(
									"dispatch context=%q options=%v want=%q", coreusage.SelectionIDFromContext(ctx), id,
									expectedID,
								)
							}
							return coreusage.PublishRecord(
								ctx, coreusage.Record{AuthID: auth.ID, SelectionID: "prior selection"},
							)
						},
					},
				)
				for _, id := range []string{"home-selection", ""} {
					expectedID = id
					var err error
					dispatcher.payload, err = json.Marshal(homeAuthDispatchResponse{Auth: credential, SelectionID: id})
					if err != nil {
						t.Fatal(err)
					}
					requestCtx := coreusage.WithSelectionID(ctx, "parent selection")
					opts := executor.Options{
						Metadata: map[string]any{pluginapi.SelectionIDMetadataKey: "caller selection"},
					}
					if kind == "stream" {
						var result *executor.StreamResult
						result, err = manager.ExecuteStream(
							requestCtx, []string{"test"}, executor.Request{Model: "round-model"}, opts,
						)
						if err == nil {
							readOpenAICompatStreamPayload(t, result)
						}
					} else {
						err = invokeRetryRound(manager, kind, requestCtx, opts)
					}
					if err != nil {
						t.Fatal(err)
					}
					requireSelectionUsage(t, ctx, sink, credential.ID, id)
				}
			},
		)
	}
}

func TestWeightedDispatchRemainsValidAfterPeerChangeAndSkipsCancellation(t *testing.T) {
	ctx := WithSkipPersist(t.Context())
	const provider, model = "weighted-dispatch-test", "weighted-dispatch-model"
	const first, second = "weighted-dispatch-a", "weighted-dispatch-b"
	manager := NewManager(nil, &WeightedRoundRobinSelector{}, nil)
	manager.SetHomeClientProvider(func() HomeClient { return nil })
	var executed []string
	manager.RegisterExecutor(
		&homeExecutionExecutor{
			id: provider, execute: func(
				_ context.Context, auth *Auth, _ executor.Request, _ executor.Options,
			) error {
				executed = append(executed, auth.ID)
				return nil
			},
		},
	)
	registerSchedulerModels(t, provider, model, first, second)
	for _, id := range []string{first, second} {
		if _, err := manager.Register(
			ctx, &Auth{
				ID: id, Provider: provider, Status: StatusActive, Attributes: map[string]string{"weight": "1"},
			},
		); err != nil {
			t.Fatal(err)
		}
	}
	req := executor.Request{Model: model}
	canceled, cancel := context.WithCancel(ctx)
	defer cancel()
	opts := executor.Options{
		RequestAfterAuthInterceptor: func(
			_ context.Context,
			_ executor.RequestAfterAuthInterceptRequest,
		) executor.RequestAfterAuthInterceptResponse {
			cancel()
			return executor.RequestAfterAuthInterceptResponse{}
		},
	}
	if _, err := manager.Execute(canceled, []string{provider}, req, opts); !errors.Is(
		err, context.Canceled,
	) || len(executed) != 0 {
		t.Fatalf("cancellation dispatched %v with error=%v", executed, err)
	}
	opts.RequestAfterAuthInterceptor = func(
		_ context.Context,
		req executor.RequestAfterAuthInterceptRequest,
	) executor.RequestAfterAuthInterceptResponse {
		if req.AuthID != first {
			t.Fatalf("canceled attempt counted as a choice: selected %s", req.AuthID)
		}
		peer, _ := manager.GetByID(second)
		peer.Attributes["weight"] = "2"
		if _, err := manager.Update(ctx, peer); err != nil {
			t.Fatal(err)
		}
		manager.RegisterExecutor(affinityRecordingExecutor{id: "weighted-dispatch-peer-provider"})
		return executor.RequestAfterAuthInterceptResponse{}
	}
	if _, err := manager.Execute(
		ctx, []string{provider}, req, opts,
	); err != nil || len(executed) != 1 || executed[0] != first {
		t.Fatalf("peer update dispatched %v with error=%v", executed, err)
	}

	opts.Metadata = map[string]any{executor.PinnedAuthMetadataKey: first}
	var replacementCalls int
	opts.RequestAfterAuthInterceptor = func(
		context.Context,
		executor.RequestAfterAuthInterceptRequest,
	) executor.RequestAfterAuthInterceptResponse {
		manager.RegisterExecutor(
			affinityRecordingExecutor{
				id: provider, before: func(*Auth) { replacementCalls++ },
			},
		)
		return executor.RequestAfterAuthInterceptResponse{}
	}
	if _, err := manager.Execute(
		ctx, []string{provider}, req, opts,
	); err == nil || len(executed) != 1 || replacementCalls != 0 {
		t.Fatalf(
			"executor changed after preparation: old dispatches %v; new calls=%d; err=%v", executed, replacementCalls,
			err,
		)
	}
	opts.RequestAfterAuthInterceptor = nil
	if _, err := manager.Execute(ctx, []string{provider}, req, opts); err != nil || replacementCalls != 1 {
		t.Fatalf("next request did not use the replacement: calls=%d err=%v", replacementCalls, err)
	}
}
