package store

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"sync/atomic"
	"testing"

	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
)

func TestRemoteStoresSaveDoesNotDeleteOnEmptyOrCancelledInput(t *testing.T) {
	type authFileStore interface {
		cliproxyauth.Store
		PersistAuthFiles(context.Context, string, ...string) error
	}
	for _, test := range []struct {
		name string
		open func(*testing.T) (authFileStore, func() int)
	}{
		{
			name: "object",
			open: func(t *testing.T) (authFileStore, func() int) {
				var writes atomic.Int32
				store := newObjectStoreForTest(
					t, http.HandlerFunc(
						func(w http.ResponseWriter, r *http.Request) {
							switch r.Method {
							case http.MethodPut:
								writes.Add(1)
							case http.MethodDelete:
								writes.Add(1)
								w.WriteHeader(http.StatusNoContent)
								return
							}
							successfulObjectPut(w, r)
						},
					),
				)
				return store, func() int { return int(writes.Load()) }
			},
		},
		{
			name: "postgres",
			open: func(t *testing.T) (authFileStore, func() int) {
				store, state := newPostgresStoreForTest(t)
				return store, func() int {
					state.mu.Lock()
					defer state.mu.Unlock()
					return state.execCalls
				}
			},
		},
	} {
		t.Run(
			test.name, func(t *testing.T) {
				store, writes := test.open(t)
				auth := &cliproxyauth.Auth{
					ID:       "codex.json",
					FileName: "codex.json",
					Provider: "codex",
					Metadata: map[string]any{"type": "codex", "access_token": "synthetic-original"},
				}
				path, err := store.Save(t.Context(), auth)
				if err != nil || path == "" {
					t.Fatalf("initial Save() = (%q, %v)", path, err)
				}
				before, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				beforeWrites := writes()
				for _, cancelled := range []bool{false, true} {
					ctx, cancel := context.WithCancel(t.Context())
					if cancelled {
						cancel()
					}
					serializerCalled := false
					candidate := auth.Clone()
					candidate.Storage = &callbackTokenStorage{
						save: func(path string) error {
							serializerCalled = true
							return os.WriteFile(path, nil, 0o600)
						},
					}
					savedPath, errSave := store.Save(ctx, candidate)
					cancel()
					if savedPath != "" || errSave == nil || cancelled && !errors.Is(errSave, context.Canceled) {
						t.Fatalf("Save(cancelled=%v) = (%q, %v), want a failed save", cancelled, savedPath, errSave)
					}
					if serializerCalled == cancelled {
						t.Fatalf("Save(cancelled=%v) called serializer = %v", cancelled, serializerCalled)
					}
					after, errRead := os.ReadFile(path)
					if errRead != nil || !bytes.Equal(before, after) || writes() != beforeWrites {
						t.Fatalf(
							"failed save changed local or remote credential: read=%v, writes=%d", errRead, writes(),
						)
					}
				}
				if errRemove := os.Remove(path); errRemove != nil {
					t.Fatal(errRemove)
				}
				errSync := store.PersistAuthFiles(t.Context(), "watcher removal", path)
				if errSync != nil || writes() != beforeWrites+1 {
					t.Fatalf("removed file sync = %v, writes = %d", errSync, writes())
				}
			},
		)
	}
}
