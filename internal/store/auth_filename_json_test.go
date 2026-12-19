package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	"github.com/go-git/go-git/v5"
)

func TestStoresReloadLargeIntegerIdentity(t *testing.T) {
	for _, test := range []struct {
		name      string
		makeStore func(*testing.T) cliproxyauth.Store
	}{
		{
			"git", func(t *testing.T) cliproxyauth.Store {
				remote := filepath.Join(t.TempDir(), "remote.git")
				if _, err := initBareTestRemote(remote); err != nil {
					t.Fatal(err)
				}
				store := NewGitTokenStore(remote, "", "", "")
				store.SetBaseDir(filepath.Join(t.TempDir(), "auths"))
				return store
			},
		},
		{
			"postgres", func(t *testing.T) cliproxyauth.Store {
				store, _ := newPostgresStoreForTest(t)
				return store
			},
		},
		{
			"object", func(t *testing.T) cliproxyauth.Store {
				return newObjectStoreForTest(t, http.HandlerFunc(successfulObjectPut))
			},
		},
	} {
		t.Run(
			test.name, func(t *testing.T) {
				store := test.makeStore(t)
				record := &cliproxyauth.Auth{
					ID: "account.json", Provider: "provider", Metadata: map[string]any{
						"type": "provider", "account_id": json.Number("9007199254740993"), "access_token": "synthetic",
					},
				}
				if _, err := store.Save(t.Context(), record); err != nil {
					t.Fatal(err)
				}
				listed, err := store.List(t.Context())
				if err != nil || len(listed) != 1 ||
					listed[0].Metadata["account_id"] != json.Number("9007199254740993") {
					t.Fatalf("large integer reload = %#v, %v", listed, err)
				}
			},
		)
	}
}

func TestStoresCanonicalJSONPaths(t *testing.T) {
	dir := t.TempDir()
	gitStore := NewGitTokenStore("", "", "", "")
	gitStore.SetBaseDir(dir)
	postgres := &PostgresStore{authDir: dir}
	object := &ObjectTokenStore{authDir: dir}
	for _, resolve := range []struct {
		name string
		path func(*cliproxyauth.Auth) (string, error)
	}{
		{"git", gitStore.resolveAuthPath}, {"postgres", postgres.resolveAuthPath}, {"object", object.resolveAuthPath},
	} {
		t.Run(
			resolve.name, func(t *testing.T) {
				for _, name := range []string{"7", "step-4dfe33e3", "team/account", "mixed.JSON"} {
					record := &cliproxyauth.Auth{ID: name}
					got, err := resolve.path(record)
					want := filepath.Join(dir, cliproxyauth.EnsureAuthJSONFileName(name))
					if err != nil || got != want || record.ID != name {
						t.Fatalf("%q path = %q, %v", name, got, err)
					}
				}
				explicit := filepath.Join(dir, "explicit")
				if got, err := resolve.path(
					&cliproxyauth.Auth{
						ID: "7", Attributes: map[string]string{"path": explicit},
					},
				); err != nil || got != explicit {
					t.Fatalf("explicit path = %q, %v", got, err)
				}
				absolute := filepath.Join(dir, "absolute")
				if got, err := resolve.path(&cliproxyauth.Auth{ID: absolute}); err != nil || got != absolute+".json" {
					t.Fatalf("absolute id = %q, %v", got, err)
				}
				if _, err := resolve.path(&cliproxyauth.Auth{ID: "../escape"}); err == nil {
					t.Fatal("relative traversal accepted")
				}
			},
		)
	}
}

func TestGitMissingDisabledAuthDoesNotOpenRepository(t *testing.T) {
	store := NewGitTokenStore(filepath.Join(t.TempDir(), "missing.git"), "", "", "")
	dir := filepath.Join(t.TempDir(), "auths")
	store.SetBaseDir(dir)
	path, err := store.Save(t.Context(), &cliproxyauth.Auth{ID: "disabled.json", Disabled: true})
	if err != nil || path != "" {
		t.Fatalf("late disabled update = %q, %v", path, err)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(dir), ".git")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("late disabled update opened a repository: %v", err)
	}
}

func TestGitCanonicalMigrationPreservesWorkingFileAndRollsBack(t *testing.T) {
	for _, failPush := range []bool{false, true} {
		t.Run(
			fmt.Sprint(failPush), func(t *testing.T) {
				remoteDir := filepath.Join(t.TempDir(), "remote.git")
				if _, err := initBareTestRemote(remoteDir); err != nil {
					t.Fatal(err)
				}
				store := NewGitTokenStore(remoteDir, "", "", "")
				store.SetBaseDir(filepath.Join(t.TempDir(), "auths"))
				legacy := filepath.Join(store.AuthDir(), "7")
				if _, err := store.Save(
					t.Context(), &cliproxyauth.Auth{
						ID: "7", Provider: "provider", Attributes: map[string]string{"path": legacy},
						Metadata: map[string]any{
							"type": "provider", "account_id": "7", "access_token": "old", "note": "committed",
						},
					},
				); err != nil {
					t.Fatal(err)
				}
				working := []byte(`{"type":"provider","account_id":"7","access_token":"old","note":"working-copy"}`)
				if err := os.WriteFile(legacy, working, 0o600); err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if failPush {
					store.beforePush = cancel
				}
				record := &cliproxyauth.Auth{
					ID: "7", Provider: "provider",
					Metadata: map[string]any{"type": "provider", "account_id": "7", "access_token": "new"},
				}
				path, err := store.Save(ctx, record)
				if failPush {
					if err == nil || path != "" {
						t.Fatalf("failed push = %q, %v", path, err)
					}
					raw, errRead := os.ReadFile(legacy)
					if errRead != nil || string(raw) != string(working) {
						t.Fatalf("working legacy rollback = %s, %v", raw, errRead)
					}
					if _, errStat := os.Stat(legacy + ".json"); !errors.Is(errStat, os.ErrNotExist) {
						t.Fatalf("new file left after rollback: %v", errStat)
					}
					return
				}
				if err != nil || path != legacy+".json" || record.ID != "7" ||
					record.FileName != "7.json" || record.Metadata["note"] != "working-copy" {
					t.Fatalf("migration = %q, %#v, %v", path, record, err)
				}
				if _, errStat := os.Stat(legacy); !errors.Is(errStat, os.ErrNotExist) {
					t.Fatalf("legacy remains after publication: %v", errStat)
				}
				remote, err := git.PlainOpen(remoteDir)
				if err != nil {
					t.Fatal(err)
				}
				cleanupTestGitRepository(t, remote)
				head, err := remote.Head()
				if err != nil {
					t.Fatal(err)
				}
				commit, err := remote.CommitObject(head.Hash())
				if err != nil {
					t.Fatal(err)
				}
				tree, err := commit.Tree()
				if err != nil {
					t.Fatal(err)
				}
				relative, err := store.relativeToRepo(path)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := tree.File(relative); err != nil {
					t.Fatalf("remote lacks canonical file: %v", err)
				}
				if _, err := tree.File(strings.TrimSuffix(relative, ".json")); err == nil {
					t.Fatal("remote commit retains legacy name")
				}
			},
		)
	}
}

type filenamePostgresState struct {
	mu               sync.Mutex
	rows             map[string]string
	failDelete       bool
	deleteReplyError error
}

type filenamePostgresDriver struct{ state *filenamePostgresState }
type filenamePostgresConn struct{ state *filenamePostgresState }

func (d filenamePostgresDriver) Open(string) (driver.Conn, error) {
	return &filenamePostgresConn{state: d.state}, nil
}
func (*filenamePostgresConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("prepare is not supported")
}
func (*filenamePostgresConn) Close() error { return nil }
func (c *filenamePostgresConn) Begin() (driver.Tx, error) {
	return &postgresTestTx{state: &postgresTestState{}}, nil
}
func (c *filenamePostgresConn) QueryContext(_ context.Context, _ string, args []driver.NamedValue) (
	driver.Rows,
	error,
) {
	c.state.mu.Lock()
	defer c.state.mu.Unlock()
	payload, exists := c.state.rows[fmt.Sprint(args[0].Value)]
	return &postgresTestContentRows{payload: payload, exists: exists}, nil
}
func (c *filenamePostgresConn) ExecContext(_ context.Context, query string, args []driver.NamedValue) (
	driver.Result,
	error,
) {
	c.state.mu.Lock()
	defer c.state.mu.Unlock()
	id := fmt.Sprint(args[0].Value)
	if strings.Contains(query, "DELETE") {
		if c.state.failDelete {
			return nil, errors.New("synthetic delete failure")
		}
		_, exists := c.state.rows[id]
		delete(c.state.rows, id)
		if c.state.deleteReplyError != nil {
			return nil, c.state.deleteReplyError
		}
		if exists {
			return driver.RowsAffected(1), nil
		}
		return driver.RowsAffected(0), nil
	}
	payload, ok := args[1].Value.([]byte)
	if !ok {
		return nil, fmt.Errorf("unexpected payload type %T", args[1].Value)
	}
	c.state.rows[id] = string(payload)
	return driver.RowsAffected(1), nil
}

func filenamePostgresStore(t *testing.T) (*PostgresStore, *filenamePostgresState) {
	t.Helper()
	state := &filenamePostgresState{rows: make(map[string]string)}
	name := fmt.Sprintf("filename-postgres-%d", postgresTestDriverSeq.Add(1))
	sql.Register(name, filenamePostgresDriver{state: state})
	db, err := sql.Open(name, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return &PostgresStore{db: db, cfg: PostgresStoreConfig{AuthTable: defaultAuthTable}, authDir: t.TempDir()}, state
}

func TestPostgresDBOnlyMigrationPreservesCanonicalIdentityAndSettings(t *testing.T) {
	for _, account := range []string{"same-account", "different-account"} {
		t.Run(
			account, func(t *testing.T) {
				store, state := filenamePostgresStore(t)
				state.rows["account"] = `{"type":"provider","account_id":"same-account",` +
					`"note":"legacy","prefix":"team"}`
				canonical := filepath.Join(store.authDir, "account.json")
				original := `{"type":"provider","account_id":"` + account + `",` +
					`"note":"canonical","access_token":"old-synthetic"}`
				if err := os.WriteFile(canonical, []byte(original), 0o600); err != nil {
					t.Fatal(err)
				}
				state.rows["account.json"] = original
				record := &cliproxyauth.Auth{
					ID: "account", Provider: "provider", Metadata: map[string]any{
						"type": "provider", "account_id": "same-account", "access_token": "new-synthetic",
					},
				}
				path, err := store.Save(t.Context(), record)
				if account == "different-account" {
					if err == nil || path != "" || state.rows["account.json"] != original ||
						state.rows["account"] == "" {
						t.Fatalf("DB-only migration overwrote canonical identity: %q, %v", path, err)
					}
					return
				}
				if err != nil || path != canonical || record.Metadata["note"] != "canonical" ||
					record.Metadata["prefix"] != "team" || record.Metadata["access_token"] != "new-synthetic" {
					t.Fatalf("DB-only migration lost canonical settings: %q, %#v, %v", path, record.Metadata, err)
				}
			},
		)
	}
}

func TestPostgresDBOnlyDeletePreservesUncertain(t *testing.T) {
	store, state := filenamePostgresStore(t)
	state.rows["account"] = `{"type":"provider","account_id":"account"}`
	state.rows["account.json"] = `{"type":"provider","account_id":"account"}`
	state.deleteReplyError = io.ErrUnexpectedEOF
	err := store.Delete(t.Context(), "account")
	if !errors.Is(err, cliproxyauth.ErrAuthDurableStateUncertain) || !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("lost delete reply error = %v", err)
	}
	if _, exists := state.rows["account"]; exists {
		t.Fatal("synthetic remote delete was not applied")
	}
	if state.rows["account.json"] == "" {
		t.Fatal("uncertain exact delete attempted the canonical fallback")
	}
}

func TestPostgresCanonicalMigrationAndDBOnlyExactDelete(t *testing.T) {
	for _, failDelete := range []bool{false, true} {
		t.Run(
			fmt.Sprint(failDelete), func(t *testing.T) {
				store, state := filenamePostgresStore(t)
				state.rows["7"] = `{"type":"provider","account_id":9007199254740993,` +
					`"note":"db-only","access_token":"old"}`
				state.failDelete = failDelete
				metadata, err := cliproxyauth.DecodeCredentialMetadata(
					[]byte(`{"type":"provider","account_id":9007199254740993,"access_token":"new"}`),
				)
				if err != nil {
					t.Fatal(err)
				}
				record := &cliproxyauth.Auth{ID: "7", Provider: "provider", Metadata: metadata}
				path, err := store.Save(t.Context(), record)
				if (err != nil) != failDelete || path != filepath.Join(
					store.authDir, "7.json",
				) || record.FileName != "7.json" || record.Metadata["note"] != "db-only" {
					t.Fatalf("DB migration = %q, %#v, %v", path, record, err)
				}
				if state.rows["7.json"] == "" {
					t.Fatal("canonical row was lost")
				}
				if _, exists := state.rows["7"]; exists != failDelete {
					t.Fatalf("legacy row exists=%v, want %v", exists, failDelete)
				}
				if _, err := os.Stat(path); err != nil {
					t.Fatalf("canonical mirror missing: %v", err)
				}
			},
		)
	}
	store, state := filenamePostgresStore(t)
	state.rows["7"] = `{"type":"provider","account_id":"7"}`
	canonical := filepath.Join(store.authDir, "7.json")
	if err := os.WriteFile(canonical, []byte(`{"type":"provider","account_id":"7"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	state.rows["7.json"] = `{"type":"provider","account_id":"7"}`
	if err := store.Delete(t.Context(), "7"); err != nil {
		t.Fatal(err)
	}
	if _, exists := state.rows["7"]; exists {
		t.Fatal("exact DB-only row not deleted")
	}
	if state.rows["7.json"] == "" {
		t.Fatal("exact delete removed canonical row")
	}
	if _, err := os.Stat(canonical); err != nil {
		t.Fatalf("exact delete removed canonical mirror: %v", err)
	}
}

func TestObjectCanonicalMigrationCleanupFailurePreservesLegacy(t *testing.T) {
	for _, failDelete := range []bool{false, true} {
		t.Run(
			fmt.Sprint(failDelete), func(t *testing.T) {
				legacyRaw := []byte(`{"type":"provider","account_id":"7","access_token":"old","note":"keep"}`)
				var published, deleted atomic.Bool
				store := newObjectStoreForTest(
					t, http.HandlerFunc(
						func(w http.ResponseWriter, r *http.Request) {
							if writeObjectStoreLocation(w, r) {
								return
							}
							switch {
							case r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/7.json"):
								published.Store(true)
								w.Header().Set("ETag", `"canonical"`)
							case r.Method == http.MethodGet && r.URL.Query().Has("versioning"):
								_, _ = io.WriteString(
									w, `<VersioningConfiguration><Status>Enabled</Status></VersioningConfiguration>`,
								)
							case r.Method == http.MethodHead:
								w.Header().Set("ETag", `"legacy"`)
								w.Header().Set("X-Amz-Version-Id", "legacy-version")
								w.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
								w.Header().Set("Content-Length", fmt.Sprint(len(legacyRaw)))
							case r.Method == http.MethodGet && r.URL.Query().Get("versionId") == "legacy-version":
								w.Header().Set("ETag", `"legacy"`)
								w.Header().Set("X-Amz-Version-Id", "legacy-version")
								w.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
								w.Header().Set("Content-Length", fmt.Sprint(len(legacyRaw)))
								_, _ = w.Write(legacyRaw)
							case r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/7"):
								if !published.Load() || r.Header.Get("If-Match") != `"legacy"` {
									t.Error("legacy changed before conditional canonical publication")
								}
								if failDelete {
									http.Error(w, "synthetic cleanup failure", http.StatusForbidden)
									return
								}
								w.Header().Set("ETag", `"tombstone"`)
								w.Header().Set("X-Amz-Version-Id", "tombstone-version")
							case r.Method == http.MethodDelete && r.URL.Query().Get("versionId") == "legacy-version":
								deleted.Store(true)
								w.WriteHeader(http.StatusNoContent)
							default:
								http.Error(w, "unexpected request", http.StatusBadRequest)
							}
						},
					),
				)
				legacy := filepath.Join(store.AuthDir(), "7")
				if err := os.WriteFile(legacy, legacyRaw, 0o600); err != nil {
					t.Fatal(err)
				}
				record := &cliproxyauth.Auth{
					ID: "7", Provider: "provider",
					Metadata: map[string]any{"type": "provider", "account_id": "7", "access_token": "new"},
				}
				path, err := store.Save(t.Context(), record)
				if (err != nil) != failDelete || path != legacy+".json" || !published.Load() ||
					deleted.Load() == failDelete || record.FileName != "7.json" {
					t.Fatalf(
						"object migration = %q, %v, published=%v deleted=%v", path, err, published.Load(),
						deleted.Load(),
					)
				}
				if _, err := os.Stat(path); err != nil {
					t.Fatalf("canonical mirror lost: %v", err)
				}
				_, errStat := os.Stat(legacy)
				if failDelete && errStat != nil || !failDelete && !errors.Is(errStat, os.ErrNotExist) {
					t.Fatalf("legacy mirror cleanup = %v", errStat)
				}
			},
		)
	}
}
