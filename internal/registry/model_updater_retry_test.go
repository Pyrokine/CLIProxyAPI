package registry

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

func TestCatalogUpdaterStartupRetries(t *testing.T) {
	for _, test := range []struct {
		name        string
		success     int
		wantMinutes []int
	}{
		{"immediate", 1, []int{0, 180, 360}},
		{"second retry", 3, []int{0, 1, 6, 186, 366}},
		{"exhausted", 0, []int{0, 1, 6, 21, 201, 381}},
	} {
		t.Run(
			test.name, func(t *testing.T) {
				synctest.Test(
					t, func(t *testing.T) {
						var updater catalogUpdater
						var attempts []int
						start := time.Now()
						refresh := func(context.Context, string) (string, error) {
							attempts = append(attempts, int(time.Since(start)/time.Minute))
							if len(attempts) == test.success {
								return "fixture", nil
							}
							return "", errors.New("unavailable")
						}
						ctx, cancel := context.WithCancel(t.Context())
						defer cancel()
						updater.start(ctx, 3, "fixture", refresh)
						updater.start(ctx, 3, "fixture", refresh)
						time.Sleep(400 * time.Minute)
						cancel()
						synctest.Wait()
						if !slices.Equal(
							attempts, test.wantMinutes,
						) || updater.active != nil || !updater.next.IsZero() {
							t.Fatalf("attempts=%v, want %v, next=%v", attempts, test.wantMinutes, updater.next)
						}
					},
				)
			},
		)
	}
}

func TestCatalogUpdaterDisableAndCancel(t *testing.T) {
	synctest.Test(
		t, func(t *testing.T) {
			var updater catalogUpdater
			calls := 0
			refresh := func(context.Context, string) (string, error) {
				calls++
				return "", errors.New("unavailable")
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			updater.start(ctx, 0, "fixture", refresh)
			updater.start(ctx, -1, "fixture", refresh)
			synctest.Wait()
			if calls != 0 {
				t.Fatal("disabled updater started")
			}
			updater.start(ctx, 1, "fixture", refresh)
			synctest.Wait()
			updater.start(ctx, 0, "fixture", refresh)
			time.Sleep(2 * time.Hour)
			if calls != 1 || !updater.next.IsZero() {
				t.Fatalf("disable during backoff: calls=%d next=%v", calls, updater.next)
			}
			updater.start(ctx, 1, "fixture", refresh)
			synctest.Wait()
			cancel()
			synctest.Wait()
			updater.start(ctx, 1, "fixture", refresh)
			time.Sleep(2 * time.Hour)
			if calls != 2 || updater.active != nil {
				t.Fatalf("cancel during backoff: calls=%d", calls)
			}
		},
	)
}

func TestCatalogUpdaterPreservesSnapshotUntilValidRetry(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "catalog.json")
	before, meta := getModels(), GetCatalogMeta()
	beforeDevin, devinRevision := getDevinModelsSnapshot()
	codexRevision := GetCodexClientModelsRevision()
	refreshCallbackMu.Lock()
	callback, pending := refreshCallback, pendingRefreshChanges
	refreshCallback, pendingRefreshChanges = nil, nil
	refreshCallbackMu.Unlock()
	t.Cleanup(
		func() {
			modelsCatalogStore.mu.Lock()
			modelsCatalogStore.data = before
			modelsCatalogStore.mu.Unlock()
			modelsCatalogMetaStore.mu.Lock()
			modelsCatalogMetaStore.meta = meta
			modelsCatalogMetaStore.mu.Unlock()
			refreshCallbackMu.Lock()
			refreshCallback, pendingRefreshChanges = callback, pending
			refreshCallbackMu.Unlock()
		},
	)
	synctest.Test(
		t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			sources := CatalogSources{Models: path, Codex: path, Devin: path}
			ctx = context.WithValue(ctx, catalogSourcesKey{}, sources)
			StartModelsUpdater(ctx, 3)
			StartCodexClientModelsUpdater(ctx, 3)
			synctest.Wait()
			for _, delay := range []time.Duration{time.Minute, 5 * time.Minute} {
				state := GetCatalogMeta()
				if getModels() != before || state.LastError == "" || state.Source != meta.Source ||
					state.IntervalHours != 3 || time.Until(state.NextRefreshAt) != delay {
					t.Fatalf("failed startup changed the snapshot or retry time: %+v", state)
				}
				if time.Until(devinModelsUpdater.next) != delay || time.Until(codexClientModelsUpdater.next) != delay {
					t.Fatalf("client catalog retries not scheduled in %s", delay)
				}
				if data, rev := getDevinModelsSnapshot(); rev != devinRevision || !slices.Equal(data, beforeDevin) ||
					GetCodexClientModelsRevision() != codexRevision {
					t.Fatal("invalid input replaced a client catalog")
				}
				body := `{"gemini":[]}`
				if delay != time.Minute {
					body = `{"gemini":[{"id":"startup-retry-fixture"}]}`
				}
				if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
				time.Sleep(delay)
				synctest.Wait()
			}
			assertOnlyModelID(t, getModels().Gemini, "startup-retry-fixture")
			if state := GetCatalogMeta(); state.LastError != "" || state.Source != path ||
				time.Until(state.NextRefreshAt) != 3*time.Hour {
				t.Fatalf("successful refresh did not restore regular interval: %+v", state)
			}
			StartModelsUpdater(ctx, 0)
			cancel()
			synctest.Wait()
			if state := GetCatalogMeta(); state.IntervalHours != 0 || !state.NextRefreshAt.IsZero() ||
				devinModelsUpdater.active != nil || codexClientModelsUpdater.active != nil {
				t.Fatalf("stopped catalog still scheduled: %+v", state)
			}
		},
	)
}
