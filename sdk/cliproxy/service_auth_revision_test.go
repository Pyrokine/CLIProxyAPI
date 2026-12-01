package cliproxy

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/watcher"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/watcher/synthesizer"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/pluginapi"
)

func authUpdateWithRevision(update AuthUpdate, revision uint64) AuthUpdate {
	update.SetRevision(revision)
	return update
}

func TestAuthUpdateBridgePreservesRevision(t *testing.T) {
	for _, action := range []struct {
		internal watcher.AuthUpdate
		external AuthUpdateAction
	}{
		{watcher.AuthUpdate{Action: watcher.AuthUpdateActionAdd}, AuthUpdateActionAdd},
		{watcher.AuthUpdate{Action: watcher.AuthUpdateActionModify}, AuthUpdateActionModify},
		{watcher.AuthUpdate{Action: watcher.AuthUpdateActionDelete}, AuthUpdateActionDelete},
	} {
		for _, allowRecreate := range []bool{false, true} {
			synctest.Test(
				t, func(t *testing.T) {
					internal := watcher.AuthUpdate{
						Action: action.internal.Action, ID: "account",
						Auth: &coreauth.Auth{ID: "account", Provider: "test"}, AllowAuthRecreate: allowRecreate,
					}
					internal.SetRevision(7)
					output := make(chan AuthUpdate)
					bridge := newAuthUpdateBridge(output)
					defer bridge.close()
					bridge.input <- internal
					converted := <-output
					if converted.Revision() !=
						7 ||
						converted.Action !=
							action.external ||
						converted.ID !=
							internal.ID ||
						converted.Auth != internal.Auth ||
						converted.AllowAuthRecreate != allowRecreate {
						t.Fatalf("SDK forward changed update fields: %+v", converted)
					}
					roundTrip := toWatcherAuthUpdate(converted)
					if roundTrip.Revision() !=
						7 ||
						roundTrip.Action !=
							internal.Action ||
						roundTrip.ID !=
							internal.ID ||
						roundTrip.Auth != internal.Auth ||
						roundTrip.AllowAuthRecreate != allowRecreate {
						t.Fatalf("watcher round trip changed update fields: %+v", roundTrip)
					}
				},
			)
		}
	}
}

func TestAuthUpdateBridgeCloseReleasesBlockedForwarder(t *testing.T) {
	synctest.Test(
		t, func(t *testing.T) {
			bridge := newAuthUpdateBridge(make(chan AuthUpdate))
			bridge.input <- watcher.AuthUpdate{Action: watcher.AuthUpdateActionDelete, ID: "blocked-account"}
			synctest.Wait()
			bridge.close()
			bridge.close()
			select {
			case <-bridge.done:
			default:
				t.Fatal("closed bridge retained the blocked forwarder")
			}
		},
	)
}

func TestRuntimeAuthSyncHookRestoresModelsAfterRequestCancellation(t *testing.T) {
	const authID = "persisted-sync-auth"
	manager := coreauth.NewManager(nil, nil, nil)
	disabled := &coreauth.Auth{
		ID:         authID,
		Provider:   "qwen",
		Status:     coreauth.StatusDisabled,
		Disabled:   true,
		Attributes: map[string]string{coreauth.AttributePath: "/auth/qwen.json"},
	}
	registered, errRegister := manager.Register(context.Background(), disabled)
	if errRegister != nil {
		t.Fatal(errRegister)
	}
	t.Cleanup(
		func() {
			GlobalModelRegistry().UnregisterClient(authID)
			_ = manager.StopDeferredAuthRecreates(context.Background())
		},
	)

	var watcherRevision uint64
	service := &Service{
		cfg:         &config.Config{},
		coreManager: manager,
		watcher: &WatcherWrapper{
			dispatchPersistedAuthWithRev: func(update *AuthUpdate) (bool, uint64) {
				watcherRevision++
				update.SetRevision(watcherRevision)
				return true, watcherRevision
			},
		},
	}
	enabled := registered.Clone()
	enabled.Disabled = false
	enabled.Status = coreauth.StatusActive
	enabled.StatusMessage = ""
	updated, errUpdate := manager.Update(context.Background(), enabled)
	if errUpdate != nil {
		t.Fatal(errUpdate)
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if errHook := service.runtimeAuthSyncHook()(canceledCtx, updated); errHook != nil {
		t.Fatal(errHook)
	}
	current, ok := manager.GetByID(authID)
	if !ok || current == nil || current.Disabled || current.Status != coreauth.StatusActive {
		t.Fatalf("runtime auth = %#v, want enabled", current)
	}
	if watcherRevision != 1 || service.authUpdateRevisions[authID] != 1 {
		t.Fatalf(
			"watcher revision=%d processed=%d, want 1",
			watcherRevision,
			service.authUpdateRevisions[authID],
		)
	}
	if models := GlobalModelRegistry().GetModelsForClient(authID); len(models) == 0 {
		t.Fatal("enabled persisted auth did not restore models synchronously")
	}
	if _, ok = manager.Executor("qwen"); !ok {
		t.Fatal("enabled persisted auth did not restore its executor")
	}
}

func TestRuntimeAuthSyncHookIgnoresOlderStatusUpdate(t *testing.T) {
	const authID = "status-hook-order"
	manager := coreauth.NewManager(nil, nil, nil)
	registered, err := manager.Register(
		t.Context(), &coreauth.Auth{
			ID: authID, Provider: "qwen", Status: coreauth.StatusActive,
			Attributes: map[string]string{coreauth.AttributePath: "/auth/qwen.json"},
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(
		func() {
			GlobalModelRegistry().UnregisterClient(authID)
			_ = manager.StopDeferredAuthRecreates(context.Background())
		},
	)

	disabled := registered.Clone()
	disabled.Disabled = true
	disabled.Status = coreauth.StatusDisabled
	first, err := manager.Update(t.Context(), disabled)
	if err != nil {
		t.Fatal(err)
	}
	enabled := first.Clone()
	enabled.Disabled = false
	enabled.Status = coreauth.StatusActive
	latest, err := manager.Update(t.Context(), enabled)
	if err != nil {
		t.Fatal(err)
	}

	var watcherRevision uint64
	service := &Service{
		cfg: &config.Config{}, coreManager: manager,
		watcher: &WatcherWrapper{
			dispatchPersistedAuthWithRev: func(update *AuthUpdate) (bool, uint64) {
				watcherRevision++
				update.SetRevision(watcherRevision)
				return true, watcherRevision
			},
		},
	}
	hook := service.runtimeAuthSyncHook()
	if err = hook(t.Context(), latest); err != nil {
		t.Fatal(err)
	}
	if err = hook(t.Context(), first); err != nil {
		t.Fatal(err)
	}
	current, ok := manager.GetByID(authID)
	if !ok || current.Disabled || current.Status != coreauth.StatusActive {
		t.Fatalf("old status hook replaced a newer state: %#v", current)
	}
	if watcherRevision != 1 {
		t.Fatalf("stale status hook dispatched %d watcher updates, want 1", watcherRevision)
	}
}

func TestHandleAuthUpdateRejectsStaleWatcherRevision(t *testing.T) {
	const authID = "revision-auth"
	manager := coreauth.NewManager(nil, nil, nil)
	service := &Service{cfg: &config.Config{}, coreManager: manager}
	t.Cleanup(
		func() {
			GlobalModelRegistry().UnregisterClient(authID)
			_ = manager.StopDeferredAuthRecreates(context.Background())
		},
	)

	if err := service.handleAuthUpdate(
		context.Background(),
		authUpdateWithRevision(
			AuthUpdate{
				Action: AuthUpdateActionAdd,
				ID:     authID,
				Auth: &coreauth.Auth{
					ID: authID, Provider: "test", Metadata: map[string]any{"token": "new"},
				},
				AllowAuthRecreate: true,
			},
			2,
		),
	); err != nil {
		t.Error(err)
	}
	if err := service.handleAuthUpdate(
		context.Background(),
		authUpdateWithRevision(
			AuthUpdate{
				Action: AuthUpdateActionModify,
				ID:     authID,
				Auth: &coreauth.Auth{
					ID: authID, Provider: "test", Metadata: map[string]any{"token": "stale"},
				},
				AllowAuthRecreate: true,
			},
			1,
		),
	); err != nil {
		t.Error(err)
	}
	if err := service.handleAuthUpdate(
		context.Background(),
		authUpdateWithRevision(AuthUpdate{Action: AuthUpdateActionDelete, ID: authID}, 1),
	); err != nil {
		t.Error(err)
	}
	current, ok := manager.GetByID(authID)
	if !ok || current == nil || current.Metadata["token"] != "new" {
		t.Fatalf("stale updates changed auth: %#v", current)
	}

	if err := service.handleAuthUpdate(
		context.Background(),
		authUpdateWithRevision(
			AuthUpdate{
				Action: AuthUpdateActionModify,
				ID:     authID,
				Auth: &coreauth.Auth{
					ID:       authID,
					Provider: "test",
					Metadata: map[string]any{"token": "latest"},
				},
			},
			3,
		),
	); err != nil {
		t.Error(err)
	}
	if err := service.handleAuthUpdate(
		context.Background(),
		authUpdateWithRevision(AuthUpdate{Action: AuthUpdateActionDelete, ID: authID}, 3),
	); err != nil {
		t.Error(err)
	}
	current, ok = manager.GetByID(authID)
	if !ok || current == nil || current.Metadata["token"] != "latest" {
		t.Fatalf("duplicate revision changed auth: %#v", current)
	}

	if err := service.handleAuthUpdate(
		context.Background(),
		authUpdateWithRevision(AuthUpdate{Action: AuthUpdateActionDelete, ID: authID}, 4),
	); err != nil {
		t.Error(err)
	}
	if err := service.handleAuthUpdate(
		context.Background(),
		authUpdateWithRevision(
			AuthUpdate{
				Action:            AuthUpdateActionAdd,
				ID:                authID,
				Auth:              &coreauth.Auth{ID: authID, Provider: "test"},
				AllowAuthRecreate: true,
			},
			3,
		),
	); err != nil {
		t.Error(err)
	}
	if _, ok = manager.GetByID(authID); ok {
		t.Fatal("stale add restored a newer deletion")
	}
	if service.authUpdateRevisions[authID] != 4 {
		t.Fatalf("processed revision = %d, want 4", service.authUpdateRevisions[authID])
	}
}

func TestHandleAuthUpdateAcceptsUnversionedCompatibilityUpdate(t *testing.T) {
	const authID = "legacy-auth-update"
	manager := coreauth.NewManager(nil, nil, nil)
	service := &Service{cfg: &config.Config{}, coreManager: manager}
	t.Cleanup(
		func() {
			GlobalModelRegistry().UnregisterClient(authID)
			_ = manager.StopDeferredAuthRecreates(context.Background())
		},
	)

	if err := service.handleAuthUpdate(
		context.Background(),
		authUpdateWithRevision(
			AuthUpdate{
				Action: AuthUpdateActionAdd,
				ID:     authID,
				Auth: &coreauth.Auth{
					ID: authID, Provider: "test", Metadata: map[string]any{"token": "versioned"},
				},
				AllowAuthRecreate: true,
			},
			1,
		),
	); err != nil {
		t.Error(err)
	}
	if err := service.handleAuthUpdate(
		context.Background(),
		AuthUpdate{
			Action: AuthUpdateActionModify,
			ID:     authID,
			Auth:   &coreauth.Auth{ID: authID, Provider: "test", Metadata: map[string]any{"token": "legacy"}},
		},
	); err != nil {
		t.Error(err)
	}
	current, ok := manager.GetByID(authID)
	if !ok || current == nil || current.Metadata["token"] != "legacy" {
		t.Fatalf("unversioned compatibility update = %#v, want legacy token", current)
	}
}

func TestAuthRuntimePublicationKeepsNewerPersistedState(t *testing.T) {
	for _, mode := range []string{"post-persist-hook", "versioned-watcher"} {
		for _, mutation := range []string{"disable", "credentials", "delete"} {
			t.Run(
				mode+"/"+mutation, func(t *testing.T) {
					const authID = "persisted-publication-generation"
					store := &blockingModelRefreshStore{}
					manager := coreauth.NewManager(store, nil, nil)
					older, err := manager.Register(
						t.Context(), &coreauth.Auth{
							ID: authID, Provider: "qwen", Status: coreauth.StatusActive,
							Attributes: map[string]string{coreauth.AttributePath: "/synthetic/qwen.json"},
							Metadata:   map[string]any{"access_token": "synthetic-old-token"},
						},
					)
					if err != nil {
						t.Fatal(err)
					}
					service := &Service{cfg: &config.Config{}, coreManager: manager}
					t.Cleanup(
						func() {
							GlobalModelRegistry().UnregisterClient(authID)
							if err := service.stopModelRefreshWorkers(context.Background()); err != nil {
								t.Error(err)
							}
							if err := manager.StopDeferredAuthRecreates(context.Background()); err != nil {
								t.Error(err)
							}
						},
					)
					var latest *coreauth.Auth
					persistNewer := func() {
						if mutation == "delete" {
							if err := manager.Remove(t.Context(), authID); err != nil {
								t.Fatal(err)
							}
							return
						}
						next := older.Clone()
						if mutation == "disable" {
							next.Disabled = true
							next.Status = coreauth.StatusDisabled
						} else {
							next.Metadata["access_token"] = "synthetic-new-token"
						}
						var err error
						latest, err = manager.Update(t.Context(), next)
						if err != nil {
							t.Fatal(err)
						}
						if latest == nil || latest.Generation <= older.Generation {
							t.Fatal("new persisted snapshot did not advance generation")
						}
					}
					if mode == "post-persist-hook" {
						entered := make(chan struct{})
						release := make(chan struct{})
						finished := make(chan struct{})
						result := make(chan error, 1)
						var revision uint64
						service.watcher = &WatcherWrapper{
							dispatchPersistedAuthWithRev: func(update *AuthUpdate) (bool, uint64) {
								revision++
								update.SetRevision(revision)
								if revision == 1 {
									close(entered)
									<-release
								}
								return true, revision
							},
						}
						t.Cleanup(
							func() {
								select {
								case <-release:
								default:
									close(release)
								}
								<-finished
							},
						)
						go func() {
							defer close(finished)
							result <- service.runtimeAuthSyncHook()(context.Background(), older)
						}()
						<-entered
						persistNewer()
						close(release)
						if err := <-result; err != nil {
							t.Fatal(err)
						}
						if latest != nil {
							if err := service.runtimeAuthSyncHook()(t.Context(), latest); err != nil {
								t.Fatal(err)
							}
						}
					} else {
						persistNewer()
						update := AuthUpdate{Action: AuthUpdateActionModify, ID: authID, Auth: older}
						update.SetRevision(99)
						if err := service.handleAuthUpdate(coreauth.WithSkipPersist(t.Context()), update); err != nil {
							t.Error(err)
						}
					}
					current, exists := manager.GetByID(authID)
					if mutation == "delete" {
						if exists || len(GlobalModelRegistry().GetModelsForClient(authID)) != 0 {
							t.Fatal("older publication restored a newer deletion")
						}
						return
					}
					store.mu.Lock()
					persisted := store.last.Clone()
					store.mu.Unlock()
					if !exists || persisted == nil {
						t.Fatal("new persisted auth is missing")
					}
					if current.Disabled != persisted.Disabled {
						t.Fatalf(
							"runtime disabled = %v, persisted disabled = %v",
							current.Disabled,
							persisted.Disabled,
						)
					}
					if current.Metadata["access_token"] != persisted.Metadata["access_token"] {
						t.Fatal("older publication replaced the newer persisted credential")
					}
					if mutation == "disable" && len(GlobalModelRegistry().GetModelsForClient(authID)) != 0 {
						t.Fatal("disabled persisted auth retained published models")
					}
				},
			)
		}
	}
}

type watcherFileTestParser struct{}

func (p watcherFileTestParser) ParseAuth(ctx context.Context, req pluginapi.AuthParseRequest) (
	*coreauth.Auth,
	bool,
	error,
) {
	auths, handled, err := p.ParseAuths(ctx, req)
	if len(auths) == 0 {
		return nil, handled, err
	}
	return auths[0], handled, err
}

func (watcherFileTestParser) ParseAuths(_ context.Context, req pluginapi.AuthParseRequest) (
	[]*coreauth.Auth,
	bool,
	error,
) {
	if req.Provider != "fixture" {
		return nil, false, nil
	}
	var fixture struct{ IDs []string }
	if err := json.Unmarshal(req.RawJSON, &fixture); err != nil {
		return nil, true, err
	}
	auths := make([]*coreauth.Auth, 0, len(fixture.IDs))
	for _, id := range fixture.IDs {
		auths = append(auths, &coreauth.Auth{ID: id, Provider: "qwen", Status: coreauth.StatusActive})
	}
	return auths, true, nil
}

func newFileStateTestService(t *testing.T) (*Service, *WatcherWrapper, chan AuthUpdate) {
	t.Helper()
	cfg := &config.Config{AuthDir: t.TempDir()}
	configPath := filepath.Join(t.TempDir(), "config.yaml")
	writeFileStateFixture(t, configPath, "{}")
	watch, err := defaultWatcherFactory(configPath, cfg.AuthDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	watch.SetConfig(cfg)
	watch.SetPluginAuthParser(watcherFileTestParser{})
	queue := make(chan AuthUpdate, 16)
	watch.SetAuthUpdateQueue(queue)
	manager := coreauth.NewManager(nil, nil, nil)
	s := &Service{cfg: cfg, coreManager: manager, watcher: watch}
	t.Cleanup(
		func() {
			if err := watch.Stop(); err != nil {
				t.Error(err)
			}
			for _, current := range manager.List() {
				GlobalModelRegistry().UnregisterClient(current.ID)
			}
		},
	)
	return s, watch, queue
}

func writeFileStateFixture(t *testing.T, path, data string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

func nextFileStateUpdate(t *testing.T, queue chan AuthUpdate) AuthUpdate {
	t.Helper()
	select {
	case update := <-queue:
		return update
	case <-time.After(5 * time.Second):
		t.Fatal("watcher did not dispatch the expected update")
		return AuthUpdate{}
	}
}

func TestWatcherFileDeleteReconcilesOnlyItsSource(t *testing.T) {
	for _, mode := range []string{
		"absent", "same-content", "valid-subset", "content-empty", "partially-written", "empty", "no-identities",
		"other-source",
	} {
		t.Run(
			mode, func(t *testing.T) {
				s, watch, queue := newFileStateTestService(t)
				const first, second, independent = "fixture-a", "fixture-b", "independent.json"
				path := filepath.Join(s.cfg.AuthDir, "accounts.json")
				writeFileStateFixture(t, path, `{"type":"fixture","ids":["fixture-a","fixture-b"]}`)
				writeFileStateFixture(
					t, filepath.Join(s.cfg.AuthDir, independent),
					`{"type":"qwen","email":"independent@example.invalid"}`,
				)
				ctx := coreauth.WithSkipPersist(t.Context())
				if err := watch.Start(ctx); err != nil {
					t.Fatal(err)
				}
				for range 3 {
					s.handleAuthUpdates(ctx, []AuthUpdate{nextFileStateUpdate(t, queue)})
				}
				assertPresent := func(id string, want bool) {
					t.Helper()
					_, exists := s.coreManager.GetByID(id)
					models := len(GlobalModelRegistry().GetModelsForClient(id)) > 0
					if exists != want || models != want {
						t.Fatalf("%s: Manager present=%t, models present=%t, want both %t", id, exists, models, want)
					}
				}
				assertPresent(first, true)
				assertPresent(second, true)
				assertPresent(independent, true)
				wholeFile := mode != "content-empty"
				if wholeFile {
					if err := os.Remove(path); err != nil {
						t.Fatal(err)
					}
				} else {
					writeFileStateFixture(t, path, `{"type":"fixture","ids":[]}`)
				}
				deletes := []AuthUpdate{nextFileStateUpdate(t, queue), nextFileStateUpdate(t, queue)}
				for _, update := range deletes {
					if update.Action != AuthUpdateActionDelete || update.fileDeletePath != path ||
						update.fileRemoved != wholeFile ||
						update.Revision() == 0 {
						t.Fatalf(
							"unexpected source removal: action=%s id=%s path=%q revision=%d", update.Action, update.ID,
							update.fileDeletePath, update.Revision(),
						)
					}
				}
				switch mode {
				case "same-content":
					writeFileStateFixture(t, path, `{"type":"fixture","ids":["fixture-a","fixture-b"]}`)
				case "valid-subset":
					writeFileStateFixture(t, path, `{"type":"fixture","ids":["fixture-b"]}`)
				case "partially-written":
					writeFileStateFixture(t, path, `{"type":`)
				case "empty":
					writeFileStateFixture(t, path, "")
				case "no-identities":
					writeFileStateFixture(t, path, `{"type":"fixture","ids":[]}`)
				case "other-source":
					fresh, _ := s.coreManager.GetByID(first)
					fresh.Attributes[coreauth.AttributePath] = filepath.Join(s.cfg.AuthDir, independent)
					if _, err := s.coreManager.Update(ctx, fresh); err != nil {
						t.Fatal(err)
					}
				}
				s.handleAuthUpdates(ctx, deletes)
				uncertain := mode == "partially-written" || mode == "empty" || mode == "no-identities"
				assertPresent(first, uncertain || mode == "other-source" || mode == "same-content")
				assertPresent(second, uncertain || mode == "valid-subset" || mode == "same-content")
				assertPresent(independent, true)
				if mode == "content-empty" {
					if data, err := os.ReadFile(path); err != nil || string(data) != `{"type":"fixture","ids":[]}` {
						t.Fatal("content deletion changed its source file", err)
					}
				}
				if uncertain {
					if err := os.Remove(path); err != nil {
						t.Fatal(err)
					}
					for range 2 {
						s.handleAuthUpdates(ctx, []AuthUpdate{nextFileStateUpdate(t, queue)})
					}
					assertPresent(first, false)
					assertPresent(second, false)
					assertPresent(independent, true)
				}
			},
		)
	}
}

func TestWatcherFileDeleteWithLegacyWrapperKeepsExistingAuth(t *testing.T) {
	s, _, _ := newFileStateTestService(t)
	s.watcher = &WatcherWrapper{}
	id := "legacy-source.json"
	path := filepath.Join(s.cfg.AuthDir, id)
	ctx := coreauth.WithSkipPersist(t.Context())
	if err := s.handleAuthUpdate(
		ctx, AuthUpdate{
			Action: AuthUpdateActionAdd, Auth: &coreauth.Auth{
				ID: id, Provider: "qwen", Attributes: map[string]string{coreauth.AttributePath: path},
			},
		},
	); err != nil {
		t.Fatal(err)
	}
	err := s.handleAuthUpdate(ctx, AuthUpdate{Action: AuthUpdateActionDelete, ID: id, fileDeletePath: path})
	if _, present := s.coreManager.GetByID(id); err == nil || !present {
		t.Fatalf("unavailable file proof: err=%v present=%t", err, present)
	}
	if err := s.handleAuthUpdate(ctx, AuthUpdate{Action: AuthUpdateActionDelete, ID: id}); err != nil {
		t.Fatal(err)
	}
	if _, present := s.coreManager.GetByID(id); present {
		t.Fatal("unmarked compatibility update did not remove the auth")
	}
}

func TestWatcherFileRereadsManagerRejectedUpdate(t *testing.T) {
	for _, state := range []string{"replaced", "removed"} {
		t.Run(
			state, func(t *testing.T) {
				s, watch, queue := newFileStateTestService(t)
				const id, sibling = "reread.json", "unrelated.json"
				path := filepath.Join(s.cfg.AuthDir, id)
				ctx := coreauth.WithSkipPersist(t.Context())
				publish := func(path, data string) AuthUpdate {
					t.Helper()
					writeFileStateFixture(t, path, data)
					auths, err := synthesizer.SynthesizeAuthFile(
						&synthesizer.SynthesisContext{
							Config: s.cfg, AuthDir: s.cfg.AuthDir, Now: time.Now(),
						}, path, []byte(data),
					)
					if err != nil || len(auths) != 1 {
						t.Fatal("could not synthesize file fixture", err)
					}
					update := AuthUpdate{Action: AuthUpdateActionModify, Auth: auths[0], AllowAuthRecreate: true}
					if queued, _ := watch.DispatchPersistedAuthUpdateWithRevision(&update); !queued {
						t.Fatal("watcher did not enqueue file observation")
					}
					return nextFileStateUpdate(t, queue)
				}
				initial := publish(path, `{"type":"qwen","email":"initial@example.invalid"}`)
				other := publish(filepath.Join(s.cfg.AuthDir, sibling), `{"type":"qwen"}`)
				s.handleAuthUpdates(ctx, []AuthUpdate{initial, other})
				independent, _ := s.coreManager.GetByID(sibling)
				if independent == nil {
					t.Fatal("missing independent credential")
				}
				stale := publish(path, `{"type":"qwen","email":"stale@example.invalid"}`)
				if state == "removed" {
					if err := os.Remove(path); err != nil {
						t.Fatal(err)
					}
				} else {
					writeFileStateFixture(t, path, `{"type":"qwen","email":"latest@example.invalid"}`)
				}
				if err := s.handleAuthUpdate(ctx, stale); err == nil {
					t.Fatal("Manager accepted an obsolete file observation")
				}
				if state == "replaced" {
					fresh := nextFileStateUpdate(t, queue)
					if !fresh.fileReread || fresh.Revision() <= stale.Revision() || fresh.Auth == nil ||
						fresh.Auth.Label != "latest@example.invalid" {
						t.Fatalf(
							"reread did not publish the current file: id=%s revision=%d", authUpdateID(fresh),
							fresh.Revision(),
						)
					}
					if err := s.handleAuthUpdate(ctx, fresh); err != nil {
						t.Fatal(err)
					}
					current, _ := s.coreManager.GetByID(id)
					if current == nil || current.Label != "latest@example.invalid" {
						t.Fatal("Manager did not consume the fresh credential")
					}
				}
				if current, _ := s.coreManager.GetByID(sibling); current == nil ||
					current.Generation != independent.Generation {
					t.Fatal("file reread updated an independent credential")
				}
				select {
				case update := <-queue:
					t.Fatalf("unexpected additional file update for %q", authUpdateID(update))
				default:
				}
			},
		)
	}
}

func TestAuthRuntimePublicationRejectsSnapshotChangedDuringMutation(t *testing.T) {
	synctest.Test(
		t, func(t *testing.T) {
			const authID = "persisted-mutation-generation"
			store := &blockingModelRefreshStore{
				entered: make(chan struct{}, 1),
				release: make(chan struct{}),
			}
			manager := coreauth.NewManager(store, nil, nil)
			older, err := manager.Register(
				t.Context(), &coreauth.Auth{
					ID: authID, Provider: "qwen", Status: coreauth.StatusActive,
					Metadata: map[string]any{"access_token": "synthetic-old-token"},
				},
			)
			if err != nil {
				t.Fatal(err)
			}
			service := &Service{cfg: &config.Config{}, coreManager: manager}
			t.Cleanup(
				func() {
					GlobalModelRegistry().UnregisterClient(authID)
					if err := manager.StopDeferredAuthRecreates(context.Background()); err != nil {
						t.Error(err)
					}
				},
			)
			store.mu.Lock()
			store.block = true
			store.mu.Unlock()
			persistDone := make(chan error, 1)
			disabled := older.Clone()
			disabled.Disabled = true
			disabled.Status = coreauth.StatusDisabled
			go func() {
				_, err := manager.Update(t.Context(), disabled)
				persistDone <- err
			}()
			<-store.entered
			applyDone := make(chan error, 1)
			go func() {
				applyDone <- service.applyCoreAuthAddOrUpdate(coreauth.WithSkipPersist(t.Context()), older)
			}()
			synctest.Wait()
			select {
			case err := <-applyDone:
				t.Fatalf("publication bypassed the in-flight mutation: %v", err)
			default:
			}
			close(store.release)
			if err := <-persistDone; err != nil {
				t.Fatal(err)
			}
			if err := <-applyDone; err != nil {
				t.Fatal(err)
			}
			current, ok := manager.GetByID(authID)
			if !ok || !current.Disabled {
				t.Fatal("older publication replaced the state committed while waiting for the mutation lock")
			}
			if len(GlobalModelRegistry().GetModelsForClient(authID)) != 0 {
				t.Fatal("newer disabled auth retained published models")
			}
		},
	)
}
