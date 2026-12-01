package store

import (
	"errors"
	"io"
	"net/http"
	"net/http/httputil"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"golang.org/x/crypto/bcrypt"
)

const fixtureSeedSecret = "fixture-seed-management-key"

func configSeedTemplate(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.example.yaml")
	data := []byte("# fixture comment\nport: 8317\nremote-management: {secret-key: " + fixtureSeedSecret + "}\n")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func assertProtectedConfigSeed(t *testing.T, remote, local, hash string) {
	t.Helper()
	if strings.Contains(remote, fixtureSeedSecret) || remote != local || !strings.Contains(remote, hash) ||
		!strings.Contains(remote, "# fixture comment") || bcrypt.CompareHashAndPassword(
		[]byte(hash), []byte(fixtureSeedSecret),
	) != nil {
		t.Fatal("remote and local configuration do not share the exact protected bytes")
	}
}

func writeManagementFixture(path, contents string) error {
	base, err := config.ReadConfigFile(path)
	if err != nil {
		return err
	}
	_, err = config.WriteConfigFile(path, []byte(contents), &base)
	return err
}

func TestGitBootstrapPublishesValidatedConfigSeed(t *testing.T) {
	remoteDir := filepath.Join(t.TempDir(), "origin.git")
	remote, err := git.PlainInit(remoteDir, true)
	if err != nil {
		t.Fatal(err)
	}
	cleanupTestGitRepository(t, remote)
	store := NewGitTokenStore(remoteDir, "", "", "")
	store.SetBaseDir(filepath.Join(t.TempDir(), "auths"))
	template := configSeedTemplate(t)
	cfg, err := store.Bootstrap(t.Context(), template, false)
	if err != nil || cfg.Port != 8317 {
		t.Fatalf("Git bootstrap: %v", err)
	}
	tree, err := repositoryHeadTree(remote)
	if err != nil || tree == nil {
		t.Fatalf("read initialized Git tree: %v", err)
	}
	file, err := tree.File("config/config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	remoteData, err := file.Contents()
	if err != nil {
		t.Fatal(err)
	}
	localData, err := os.ReadFile(store.ConfigPath())
	if err != nil {
		t.Fatal(err)
	}
	assertProtectedConfigSeed(t, remoteData, string(localData), cfg.RemoteManagement.SecretKey)
	if _, err := store.Bootstrap(t.Context(), "", false); err != nil {
		t.Fatalf("read initialized Git configuration: %v", err)
	}
}

func TestObjectBootstrapPublishesConditionedConfigSeed(t *testing.T) {
	var mu sync.Mutex
	var remote string
	var createMatch, updateMatch string
	store := newObjectStoreForTest(
		t, http.HandlerFunc(
			func(w http.ResponseWriter, r *http.Request) {
				if writeObjectStoreLocation(w, r) {
					return
				}
				switch r.Method + " " + r.URL.Path {
				case "HEAD /test-bucket/":
					w.WriteHeader(http.StatusOK)
				case "HEAD /test-bucket/config/config.yaml":
					w.WriteHeader(http.StatusNotFound)
				case "PUT /test-bucket/config/config.yaml":
					mu.Lock()
					defer mu.Unlock()
					if remote != "" {
						updateMatch = r.Header.Get("If-Match")
						w.WriteHeader(http.StatusPreconditionFailed)
						return
					}
					createMatch = r.Header.Get("If-None-Match")
					var reader io.Reader = r.Body
					if strings.HasPrefix(
						r.Header.Get("X-Amz-Content-Sha256"), "STREAMING-",
					) || strings.Contains(r.Header.Get("Content-Encoding"), "aws-chunked") {
						reader = httputil.NewChunkedReader(reader)
					}
					data, err := io.ReadAll(reader)
					if err != nil {
						t.Error(err)
						w.WriteHeader(http.StatusInternalServerError)
						return
					}
					remote = string(data)
					w.Header().Set("ETag", `"fixture-seed-version"`)
				case "GET /test-bucket/":
					w.Header().Set("Content-Type", "application/xml")
					_, _ = io.WriteString(w, `<ListBucketResult><IsTruncated>false</IsTruncated></ListBucketResult>`)
				default:
					t.Errorf("unexpected S3 operation %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusBadRequest)
				}
			},
		),
	)
	cfg, err := store.Bootstrap(t.Context(), configSeedTemplate(t), false)
	if err != nil {
		t.Fatal(err)
	}
	local, err := os.ReadFile(store.ConfigPath())
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	stored := remote
	mu.Unlock()
	assertProtectedConfigSeed(t, stored, string(local), cfg.RemoteManagement.SecretKey)
	updated := []byte("port: 9191\n")
	if err := os.WriteFile(store.ConfigPath(), updated, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := store.PersistConfig(t.Context()); !errors.Is(err, errConfigMirrorChanged) {
		t.Fatalf("conditional S3 update = %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if createMatch != "*" || updateMatch != `"fixture-seed-version"` {
		t.Fatalf("config conditions = %q, %q", createMatch, updateMatch)
	}
	after, err := os.ReadFile(store.ConfigPath())
	if err != nil || string(after) != string(updated) {
		t.Fatalf("local edit after stale write: %v", err)
	}
}

func TestPostgresBootstrapPublishesConditionedConfigSeed(t *testing.T) {
	store, state := newPostgresStoreForTest(t)
	store.configPath = filepath.Join(t.TempDir(), "config.yaml")
	store.cfg.ConfigTable = defaultConfigTable
	cfg, err := store.syncConfigFromDatabase(t.Context(), configSeedTemplate(t), false)
	if err != nil {
		t.Fatal(err)
	}
	localData, err := os.ReadFile(store.ConfigPath())
	if err != nil {
		t.Fatal(err)
	}
	assertProtectedConfigSeed(t, state.payload, string(localData), cfg.RemoteManagement.SecretKey)
	state.payload = "port: 9191\n"
	const localEdit = "port: 7272\n"
	if err := os.WriteFile(store.ConfigPath(), []byte(localEdit), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := store.PersistConfig(t.Context()); !errors.Is(err, errConfigMirrorChanged) {
		t.Fatalf("conditional PostgreSQL update = %v", err)
	}
	after, err := os.ReadFile(store.ConfigPath())
	if err != nil || string(after) != localEdit || state.payload != "port: 9191\n" {
		t.Fatalf("stale update changed the local or remote config: %v", err)
	}
}

func TestPostgresBootstrapDistinguishesExistingRowsAndFailures(t *testing.T) {
	for _, name := range []string{
		"empty row", "existing row", "read error", "other replica wins", "mirror changed", "database write error",
		"invalid encoding",
	} {
		t.Run(
			name, func(t *testing.T) {
				s, state := newPostgresStoreForTest(t)
				s.configPath = filepath.Join(t.TempDir(), "config.yaml")
				s.cfg.ConfigTable = defaultConfigTable
				const local = "port: 7272\n"
				const winner = "port: 9595\n"
				if err := os.WriteFile(s.configPath, []byte(local), 0o600); err != nil {
					t.Fatal(err)
				}
				var wantContent string
				var wantPort int
				wantMirror := local
				switch name {
				case "empty row":
					state.id = defaultConfigKey
					wantMirror = ""
				case "existing row":
					state.id, state.payload = defaultConfigKey, winner
					wantContent, wantPort, wantMirror = winner, 9595, winner
				case "read error":
					state.failConfigQuery = true
				case "other replica wins":
					state.beforeConfigWrite = func() { state.id, state.payload = defaultConfigKey, winner }
					wantContent = winner
				case "mirror changed":
					state.beforeConfigWrite = func() {
						if err := writeManagementFixture(s.configPath, winner); err != nil {
							t.Fatal(err)
						}
					}
					wantContent, wantMirror = local, winner
				case "database write error":
					state.failExec = true
				case "invalid encoding":
					state.id, state.payload = defaultConfigKey, "port: 7272\n\x00"
					wantContent = state.payload
				}
				cfg, err := s.syncConfigFromDatabase(t.Context(), configSeedTemplate(t), true)
				if name == "empty row" || name == "existing row" {
					if err != nil || cfg.Port != wantPort || state.execCalls != 0 {
						t.Fatalf("read existing row: %v, writes=%d", err, state.execCalls)
					}
				} else if name == "other replica wins" || name == "mirror changed" {
					if !errors.Is(err, errConfigMirrorChanged) {
						t.Fatalf("config conflict = %v", err)
					}
				} else if err == nil {
					t.Fatal("configuration synchronization reported success")
				}
				actual, err := os.ReadFile(s.configPath)
				if err != nil || string(actual) != wantMirror || state.payload != wantContent {
					t.Fatalf("unexpected local or remote change: %v", err)
				}
			},
		)
	}
}

func TestObjectBootstrapDistinguishesExistingObjectsAndFailures(t *testing.T) {
	for _, name := range []string{
		"empty object", "existing object", "delete marker", "denied read", "missing bucket", "missing ETag",
		"ETag changed", "other replica wins", "mirror changed",
	} {
		t.Run(
			name, func(t *testing.T) {
				var puts atomic.Int32
				var mirrorPath atomic.Pointer[string]
				const local = "port: 7272\n"
				const winner = "port: 9595\n"
				s := newObjectStoreForTest(
					t, http.HandlerFunc(
						func(w http.ResponseWriter, r *http.Request) {
							if writeObjectStoreLocation(w, r) {
								return
							}
							if r.Method == http.MethodGet && r.URL.Path == "/test-bucket/" {
								_, _ = io.WriteString(
									w, `<ListBucketResult><IsTruncated>false</IsTruncated></ListBucketResult>`,
								)
								return
							}
							if r.Method == http.MethodHead && r.URL.Path == "/test-bucket/" {
								return
							}
							if r.URL.Path != "/test-bucket/config/config.yaml" {
								t.Errorf("unexpected config request: %s %s", r.Method, r.URL.Path)
								w.WriteHeader(http.StatusBadRequest)
								return
							}
							w.Header().Set("Last-Modified", "Wed, 25 Nov 2026 00:00:00 GMT")
							switch r.Method {
							case http.MethodHead:
								switch name {
								case "delete marker":
									w.Header().Set("X-Amz-Delete-Marker", "true")
									w.WriteHeader(http.StatusNotFound)
								case "denied read":
									w.WriteHeader(http.StatusForbidden)
								case "missing bucket":
									w.Header().Set("X-Minio-Error-Code", "NoSuchBucket")
									w.WriteHeader(http.StatusNotFound)
								case "other replica wins", "mirror changed":
									w.WriteHeader(http.StatusNotFound)
								default:
									w.Header().Set("Content-Length", "0")
									if name != "missing ETag" {
										w.Header().Set("ETag", `"observed"`)
									}
								}
							case http.MethodGet:
								if r.Header.Get("If-Match") != `"observed"` {
									t.Error("GET did not require the observed config ETag")
								}
								if name == "ETag changed" {
									w.Header().Set("ETag", `"different"`)
								} else {
									w.Header().Set("ETag", `"observed"`)
								}
								if name != "empty object" {
									_, _ = io.WriteString(w, winner)
								}
							case http.MethodPut:
								puts.Add(1)
								if r.Header.Get("If-None-Match") != "*" {
									t.Error("first write did not require object absence")
								}
								switch name {
								case "other replica wins":
									w.WriteHeader(http.StatusPreconditionFailed)
								case "mirror changed":
									if err := writeManagementFixture(*mirrorPath.Load(), winner); err != nil {
										t.Error(err)
									}
									w.Header().Set("ETag", `"created"`)
								default:
									t.Error("unexpected object write")
									w.WriteHeader(http.StatusForbidden)
								}
							default:
								t.Errorf("unexpected S3 method %s", r.Method)
							}
						},
					),
				)
				mirror := s.ConfigPath()
				mirrorPath.Store(&mirror)
				if err := os.WriteFile(mirror, []byte(local), 0o600); err != nil {
					t.Fatal(err)
				}
				cfg, err := s.Bootstrap(t.Context(), configSeedTemplate(t), true)
				wantMirror, wantPuts := local, int32(0)
				switch name {
				case "empty object", "existing object":
					wantPort := 0
					wantMirror = ""
					if name == "existing object" {
						wantMirror, wantPort = winner, 9595
					}
					if err != nil || cfg.Port != wantPort {
						t.Fatalf("read existing config: %v", err)
					}
				case "other replica wins", "mirror changed":
					wantPuts = 1
					if name == "mirror changed" {
						wantMirror = winner
					}
					if !errors.Is(err, errConfigMirrorChanged) {
						t.Fatalf("config conflict = %v", err)
					}
				default:
					if err == nil {
						t.Fatal("configuration read failure was treated as a seed opportunity")
					}
				}
				actual, err := os.ReadFile(mirror)
				if err != nil || string(actual) != wantMirror || puts.Load() != wantPuts {
					t.Fatalf("unexpected mirror or S3 PUT count: %v, PUTs=%d", err, puts.Load())
				}
			},
		)
	}
}

func TestGitConfigKeepsBothEditsWhenTheRemoteChanges(t *testing.T) {
	remoteDir := filepath.Join(t.TempDir(), "origin.git")
	remote, err := git.PlainInit(remoteDir, true)
	if err != nil {
		t.Fatal(err)
	}
	cleanupTestGitRepository(t, remote)
	primary := NewGitTokenStore(remoteDir, "", "", "")
	primary.SetBaseDir(filepath.Join(t.TempDir(), "auths"))
	if _, err := primary.Bootstrap(t.Context(), configSeedTemplate(t), false); err != nil {
		t.Fatal(err)
	}
	stale := NewGitTokenStore(remoteDir, "", "", "")
	stale.SetBaseDir(filepath.Join(t.TempDir(), "auths"))
	if _, err := stale.Bootstrap(t.Context(), "", false); err != nil {
		t.Fatal(err)
	}
	const localEdit = "port: 7272\n"
	const remoteEdit = "port: 9595\n"
	if err := os.WriteFile(stale.ConfigPath(), []byte(localEdit), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(primary.ConfigPath(), []byte(remoteEdit), 0o600); err != nil {
		t.Fatal(err)
	}
	stale.beforePush = func() {
		if err := primary.PersistConfig(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if err := stale.PersistConfig(t.Context()); err == nil {
		t.Fatal("stale Git candidate was published")
	}
	contents, err := os.ReadFile(stale.ConfigPath())
	if err != nil || string(contents) != localEdit {
		t.Fatalf("local edit changed on failed publish: %v", err)
	}
	tree, err := repositoryHeadTree(remote)
	if err != nil {
		t.Fatal(err)
	}
	f, err := tree.File(gitConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	published, err := f.Contents()
	if err != nil || published != remoteEdit {
		t.Fatalf("other writer's Git config was replaced: %v", err)
	}
}

func TestGitConfigKeepsManagementEditAfterRemoteWrite(t *testing.T) {
	remoteDir := filepath.Join(t.TempDir(), "origin.git")
	remote, err := git.PlainInit(remoteDir, true)
	if err != nil {
		t.Fatal(err)
	}
	cleanupTestGitRepository(t, remote)
	store := NewGitTokenStore(remoteDir, "", "", "")
	store.SetBaseDir(filepath.Join(t.TempDir(), "auths"))
	if _, err := store.Bootstrap(t.Context(), configSeedTemplate(t), false); err != nil {
		t.Fatal(err)
	}
	path := store.ConfigPath()
	const prepared, newer = "port: 7272\n", "port: 9595\n"
	if err := writeManagementFixture(path, prepared); err != nil {
		t.Fatal(err)
	}
	store.beforePush = func() {
		if err := writeManagementFixture(path, newer); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.PersistConfig(t.Context()); !errors.Is(err, errConfigMirrorChanged) {
		t.Fatalf("stale Git mirror publish: %v", err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != newer {
		t.Fatalf("Git overwrote the newer management file: %v", err)
	}
	tree, err := repositoryHeadTree(remote)
	if err != nil || tree == nil {
		t.Fatalf("open published Git tree: %v", err)
	}
	file, err := tree.File(gitConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	if data, err := file.Contents(); err != nil || data != prepared {
		t.Fatalf("Git did not publish the validated config revision: %v", err)
	}
}

func TestGitConfigWorktreeExcludesOnlyOwnedLockFiles(t *testing.T) {
	remoteDir := filepath.Join(t.TempDir(), "origin.git")
	remote, err := git.PlainInit(remoteDir, true)
	if err != nil {
		t.Fatal(err)
	}
	cleanupTestGitRepository(t, remote)
	repoDir := t.TempDir()
	store := NewGitTokenStore(remoteDir, "", "", "")
	store.SetBaseDir(filepath.Join(repoDir, "auths"))
	if _, err := store.Bootstrap(t.Context(), configSeedTemplate(t), false); err != nil {
		t.Fatal(err)
	}
	backup := config.LastGoodPath(store.ConfigPath())
	base, err := config.ReadConfigFile(backup)
	if err != nil {
		t.Fatal(err)
	}
	release, err := base.LockIfUnchanged(backup)
	if err != nil {
		t.Fatal(err)
	}
	release()
	original, err := remote.Head()
	if err != nil {
		t.Fatal(err)
	}
	branch := plumbing.NewBranchReferenceName("new-default")
	if err := remote.Storer.SetReference(plumbing.NewHashReference(branch, original.Hash())); err != nil {
		t.Fatal(err)
	}
	if err := remote.Storer.SetReference(plumbing.NewSymbolicReference(plumbing.HEAD, branch)); err != nil {
		t.Fatal(err)
	}
	const lookalike = "config/.cpa-config-notes.lock"
	lookalikePath := filepath.Join(repoDir, filepath.FromSlash(lookalike))
	if err := os.WriteFile(lookalikePath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := store.ensureRepositoryContext(t.Context()); !errors.Is(err, git.ErrUnstagedChanges) {
		t.Fatalf("branch switch ignored an unrelated file: %v", err)
	}
	if err := os.Remove(lookalikePath); err != nil {
		t.Fatal(err)
	}
	if err := store.ensureRepositoryContext(t.Context()); err != nil {
		t.Fatalf("owned lock files blocked a clean branch switch: %v", err)
	}
	if err := os.WriteFile(lookalikePath, []byte("fixture note\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := store.PersistAuthFiles(t.Context(), "Sync fixture worktree", repoDir); err != nil {
		t.Fatal(err)
	}
	tree, err := repositoryHeadTree(remote)
	if err != nil || tree == nil {
		t.Fatalf("open published Git tree: %v", err)
	}
	if _, err := tree.File(lookalike); err != nil {
		t.Fatalf("unrelated file was skipped: %v", err)
	}
	for _, target := range []string{gitConfigPath, config.LastGoodPath(gitConfigPath)} {
		lock := filepath.ToSlash(config.FileLockPath(target))
		if _, err := tree.File(lock); !errors.Is(err, object.ErrFileNotFound) {
			t.Fatalf("config lock reached the remote tree: %v", err)
		}
	}
}

func TestGitBootstrapPreservesOverlappingLocalFiles(t *testing.T) {
	remoteDir := filepath.Join(t.TempDir(), "origin.git")
	remote, err := git.PlainInit(remoteDir, true)
	if err != nil {
		t.Fatal(err)
	}
	cleanupTestGitRepository(t, remote)
	primary := NewGitTokenStore(remoteDir, "", "", "")
	primary.SetBaseDir(filepath.Join(t.TempDir(), "auths"))
	if _, err := primary.Bootstrap(t.Context(), configSeedTemplate(t), false); err != nil {
		t.Fatal(err)
	}
	incoming := NewGitTokenStore(remoteDir, "", "", "")
	incoming.SetBaseDir(filepath.Join(t.TempDir(), "auths"))
	if err := os.MkdirAll(incoming.AuthDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	localFile := filepath.Join(incoming.AuthDir(), ".gitkeep")
	const localContents = "locally maintained fixture"
	if err := os.WriteFile(localFile, []byte(localContents), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := incoming.Bootstrap(t.Context(), "", false); !errors.Is(err, errConfigMirrorChanged) {
		t.Fatalf("expected clone to refuse an overlapping path: %v", err)
	}
	data, err := os.ReadFile(localFile)
	if err != nil || string(data) != localContents {
		t.Fatalf("clone changed the overlapping local file: %v", err)
	}
}
