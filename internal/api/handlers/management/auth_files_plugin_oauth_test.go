package management

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/auth/claude"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/pluginhost"
	tokenstore "github.com/Pyrokine/CLIProxyAPI/v6/internal/store"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/watcher/synthesizer"
	sdkAuth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/auth"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/pluginapi"
	"github.com/gin-gonic/gin"
)

type managementPluginOAuthHost struct {
	provider      string
	start         func(context.Context, string, string, map[string]any) (pluginapi.AuthLoginStartResponse, error)
	poll          func(context.Context, string, string, map[string]any) (pluginapi.AuthLoginPollResponse, error)
	startMetadata map[string]any
	pollMetadata  map[string]any
}

func (h *managementPluginOAuthHost) RegisteredPlugins() []pluginhost.RegisteredPluginInfo {
	return nil
}

func (h *managementPluginOAuthHost) PluginBusy(string) bool {
	return false
}

func (h *managementPluginOAuthHost) PluginRuntimeIdentity(string) pluginhost.PluginRuntimeIdentity {
	return pluginhost.PluginRuntimeIdentity{}
}

func (h *managementPluginOAuthHost) UnloadPluginWithError(string) (bool, error) {
	return false, nil
}

func (h *managementPluginOAuthHost) UnloadPluginIfCurrentWithError(
	pluginhost.PluginRuntimeIdentity,
) (bool, error) {
	return false, nil
}

func (h *managementPluginOAuthHost) HasAuthProvider(provider string) bool {
	return strings.EqualFold(strings.TrimSpace(provider), h.provider)
}

func (h *managementPluginOAuthHost) StartLogin(
	ctx context.Context,
	provider,
	baseURL string,
	metadata ...map[string]any,
) (pluginapi.AuthLoginStartResponse, bool, error) {
	if !h.HasAuthProvider(provider) {
		return pluginapi.AuthLoginStartResponse{}, false, nil
	}
	if len(metadata) > 0 {
		h.startMetadata = cloneOAuthSessionMetadata(metadata[0])
	}
	if h.start == nil {
		return pluginapi.AuthLoginStartResponse{}, true, nil
	}
	response, err := h.start(ctx, provider, baseURL, h.startMetadata)
	return response, true, err
}

func (h *managementPluginOAuthHost) PollLogin(
	ctx context.Context,
	provider,
	state string,
	metadata ...map[string]any,
) (pluginapi.AuthLoginPollResponse, bool, error) {
	if !h.HasAuthProvider(provider) {
		return pluginapi.AuthLoginPollResponse{}, false, nil
	}
	if len(metadata) > 0 {
		h.pollMetadata = cloneOAuthSessionMetadata(metadata[0])
	}
	if h.poll == nil {
		return pluginapi.AuthLoginPollResponse{Status: pluginapi.AuthLoginStatusPending}, true, nil
	}
	response, err := h.poll(ctx, provider, state, h.pollMetadata)
	return response, true, err
}

func (h *managementPluginOAuthHost) AuthDataToCoreAuth(
	data pluginapi.AuthData,
	path,
	fileName string,
) *coreauth.Auth {
	return pluginhost.New().AuthDataToCoreAuth(data, path, fileName)
}

type pluginOAuthFileStore struct {
	mu        sync.Mutex
	failAt    int
	saves     int
	persisted map[string][]byte
}

func (s *pluginOAuthFileStore) List(context.Context) ([]*coreauth.Auth, error) {
	return nil, nil
}

func (s *pluginOAuthFileStore) Save(_ context.Context, auth *coreauth.Auth) (string, error) {
	if auth == nil {
		return "", errors.New("auth is nil")
	}
	path := strings.TrimSpace(auth.Attributes[coreauth.AttributePath])
	if path == "" {
		return "", errors.New("auth path is empty")
	}
	payload := []byte(`{"type":"` + auth.Provider + `"}`)
	if rawStorage, ok := auth.Storage.(interface{ RawJSON() []byte }); ok && len(rawStorage.RawJSON()) > 0 {
		payload = rawStorage.RawJSON()
	} else if auth.Metadata != nil {
		encoded, errMarshal := json.Marshal(auth.Metadata)
		if errMarshal != nil {
			return "", errMarshal
		}
		payload = encoded
	}
	if errWrite := os.WriteFile(path, payload, 0o600); errWrite != nil {
		return path, errWrite
	}
	s.mu.Lock()
	s.saves++
	if s.persisted != nil {
		s.persisted[path] = bytes.Clone(payload)
	}
	shouldFail := s.failAt > 0 && s.saves == s.failAt
	s.mu.Unlock()
	if shouldFail {
		return path, errors.New("injected save failure")
	}
	return path, nil
}

func (s *pluginOAuthFileStore) Delete(_ context.Context, id string) error {
	if errRemove := os.Remove(id); errRemove != nil && !errors.Is(errRemove, os.ErrNotExist) {
		return errRemove
	}
	s.mu.Lock()
	delete(s.persisted, id)
	s.mu.Unlock()
	return nil
}

type versionedPluginOAuthStore struct {
	*pluginOAuthFileStore
	deleteVersion func(context.Context, string, coreauth.PersistedVersion) (bool, error)
}

func (s *versionedPluginOAuthStore) DeleteIfVersion(
	ctx context.Context,
	path string,
	version coreauth.PersistedVersion,
) (bool, error) {
	return s.deleteVersion(ctx, path, version)
}

func TestPluginOAuthRollbackDeletesCapturedRemoteVersion(t *testing.T) {
	for _, withManager := range []bool{false, true} {
		for _, mode := range []string{"success", "version-conflict", "uncertain"} {
			t.Run(
				fmt.Sprintf("runtime-%t/%s", withManager, mode), func(t *testing.T) {
					dir := t.TempDir()
					path := filepath.Join(dir, "account.json")
					store := &versionedPluginOAuthStore{pluginOAuthFileStore: &pluginOAuthFileStore{persisted: make(map[string][]byte)}}
					calls := 0
					store.deleteVersion = func(_ context.Context, id string, version coreauth.PersistedVersion) (
						bool,
						error,
					) {
						calls++
						if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
							t.Fatalf("local file was not captured before remote deletion: %v", err)
						}
						digest, err := coreauth.DigestPersistedJSON(store.persisted[path])
						if err != nil || id != path || version.Path != path || digest != version.SHA256 {
							t.Fatalf("remote deletion did not use saved version: %q, %#v, %v", id, version, err)
						}
						switch mode {
						case "version-conflict":
							store.persisted[path] = []byte(`{"type":"provider","access_token":"concurrent-synthetic"}`)
							return false, nil
						case "uncertain":
							delete(store.persisted, path)
							return false, errors.Join(coreauth.ErrAuthDurableStateUncertain, io.ErrUnexpectedEOF)
						default:
							delete(store.persisted, path)
							return true, nil
						}
					}
					h := &Handler{cfg: &config.Config{AuthDir: dir}, tokenStore: store}
					if withManager {
						h.authManager = coreauth.NewManager(store, nil, nil)
					}
					publicationErr := errors.New("synthetic runtime publication failure")
					h.postAuthPersistHook = func(context.Context, *coreauth.Auth) error { return publicationErr }
					err := h.saveClaimedPluginLoginRecords(
						t.Context(), dir, []*coreauth.Auth{
							{
								ID: "account", Provider: "provider",
								Metadata: map[string]any{"type": "provider", "access_token": "new-synthetic"},
							},
						},
					)
					if calls != 1 || !errors.Is(err, publicationErr) {
						t.Fatalf("remote deletion calls = %d, result = %v", calls, err)
					}
					if mode == "uncertain" && (!errors.Is(err, coreauth.ErrAuthDurableStateUncertain) || !errors.Is(
						err, io.ErrUnexpectedEOF,
					)) {
						t.Fatalf("rollback lost uncertain durable error: %v", err)
					}
					_, localErr := os.Stat(path)
					if mode == "success" {
						if !errors.Is(localErr, os.ErrNotExist) || len(store.persisted) != 0 {
							t.Fatalf("rolled back canonical remains locally or remotely: %v", localErr)
						}
					} else if localErr != nil {
						t.Fatalf("failed remote deletion lost captured local credential: %v", localErr)
					}
					if mode == "version-conflict" && !bytes.Contains(
						store.persisted[path], []byte("concurrent-synthetic"),
					) {
						t.Fatal("rollback removed concurrently replaced remote credential")
					}
				},
			)
		}
	}
}

type emptyPluginOAuthStore struct{ coreauth.Store }

func (*emptyPluginOAuthStore) Save(context.Context, *coreauth.Auth) (string, error) {
	return "", nil
}

func TestPluginOAuthPublicationFailureNeverReportsSuccess(t *testing.T) {
	for _, mode := range []string{"empty-save", "cleanup-conflict"} {
		t.Run(
			mode, func(t *testing.T) {
				previous := oauthSessions
				oauthSessions = newOAuthSessionStore(time.Minute)
				t.Cleanup(func() { oauthSessions = previous })
				dir := t.TempDir()
				legacy := filepath.Join(dir, "7")
				if err := os.WriteFile(
					legacy, []byte(`{"type":"provider","account_id":"7","access_token":"old"}`), 0o600,
				); err != nil {
					t.Fatal(err)
				}
				fileStore := sdkAuth.NewFileTokenStore()
				fileStore.SetBaseDir(dir)
				var store coreauth.Store = fileStore
				if mode == "empty-save" {
					store = &emptyPluginOAuthStore{Store: fileStore}
				}
				host := &managementPluginOAuthHost{provider: "provider"}
				host.poll = func(context.Context, string, string, map[string]any) (
					pluginapi.AuthLoginPollResponse,
					error,
				) {
					return pluginapi.AuthLoginPollResponse{
						Status: pluginapi.AuthLoginStatusSuccess, Auth: pluginapi.AuthData{
							ID: "7", Provider: "provider",
							StorageJSON: []byte(`{"type":"provider","account_id":"7","access_token":"new"}`),
						},
					}, nil
				}
				h := &Handler{cfg: &config.Config{AuthDir: dir}, tokenStore: store, pluginHost: host}
				if mode == "cleanup-conflict" {
					h.postAuthPersistHook = func(context.Context, *coreauth.Auth) error {
						return os.WriteFile(
							legacy, []byte(`{"type":"provider","account_id":"7","access_token":"concurrent"}`), 0o600,
						)
					}
				}
				state := "publication-" + mode
				var session oauthSession
				if err := oauthSessions.registerPlugin(
					state, "provider", "", dir, nil, SessionID(t.Context()), false, nil, &session,
				); err != nil {
					t.Fatal(err)
				}
				ctx := withOAuthSessionContext(t.Context(), state, "provider")
				if h.pollPluginOAuthSession(ctx, state, session, oauthSessions) {
					t.Fatal("completed poll remained pending")
				}
				request, response := newArtifactCacheTestContext(
					http.MethodGet, "/v0/management/get-auth-status?state="+state, "",
				)
				h.GetAuthStatus(request)
				var payload map[string]any
				if err := json.Unmarshal(
					response.Body.Bytes(), &payload,
				); err != nil || payload["status"] != "error" || payload["phase"] != "error" {
					t.Fatalf("failed publication response = %s, %v", response.Body, err)
				}
				if mode == "cleanup-conflict" {
					if !strings.Contains(fmt.Sprint(payload["error"]), "Credentials saved") {
						t.Fatalf("partial publication receipt = %#v", payload)
					}
					if _, err := os.Stat(legacy + ".json"); err != nil {
						t.Fatalf("published credential lost: %v", err)
					}
				}
				if _, err := os.Stat(legacy); err != nil {
					t.Fatalf("failed publication removed legacy credential: %v", err)
				}
			},
		)
	}
}

func TestPluginOAuthClaudeBatchDefersLegacyCleanup(t *testing.T) {
	for _, withManager := range []bool{false, true} {
		for _, mode := range []string{"success", "publication-failure", "version-conflict"} {
			t.Run(
				fmt.Sprintf("runtime-%t/%s", withManager, mode), func(t *testing.T) {
					dir := t.TempDir()
					legacy := filepath.Join(dir, claude.CredentialFileName("synthetic@example.invalid", "", ""))
					old := []byte(`{"type":"claude","email":"synthetic@example.invalid","organization_uuid":"org-a","account_uuid":"account-a","access_token":"old-synthetic"}`)
					concurrent := []byte(`{"type":"claude","email":"synthetic@example.invalid","organization_uuid":"org-a","account_uuid":"account-a","access_token":"concurrent-synthetic"}`)
					if err := os.WriteFile(legacy, old, 0o600); err != nil {
						t.Fatal(err)
					}
					store := sdkAuth.NewFileTokenStore()
					store.SetBaseDir(dir)
					h := &Handler{cfg: &config.Config{AuthDir: dir}, tokenStore: store}
					if withManager {
						h.authManager = coreauth.NewManager(store, nil, nil)
						previous, _, err := authFromFile(dir, legacy, old)
						if err != nil {
							t.Fatal(err)
						}
						if _, err := h.authManager.Register(
							coreauth.WithSkipPersist(t.Context()), previous,
						); err != nil {
							t.Fatal(err)
						}
					}
					h.postAuthPersistHook = func(_ context.Context, auth *coreauth.Auth) error {
						if _, err := os.Stat(legacy); err != nil {
							t.Fatalf("Claude legacy removed before the whole batch was published: %v", err)
						}
						if auth.FileName == "second.json" {
							if mode == "publication-failure" {
								return errors.New("synthetic second credential publication failure")
							}
							if mode == "version-conflict" {
								return os.WriteFile(legacy, concurrent, 0o600)
							}
						}
						return nil
					}
					name := claude.CredentialFileName("synthetic@example.invalid", "org-a", "account-a")
					err := h.saveClaimedPluginLoginRecords(
						t.Context(), dir, []*coreauth.Auth{
							{
								ID: name, FileName: name, Provider: "claude", Metadata: map[string]any{
									"type": "claude", "email": "synthetic@example.invalid", "organization_uuid": "org-a",
									"account_uuid": "account-a", "access_token": "new-synthetic",
								},
							},
							{
								ID: "second.json", FileName: "second.json", Provider: "provider",
								Metadata: map[string]any{
									"type": "provider", "account_id": "second", "access_token": "second-synthetic",
								},
							},
						},
					)
					if (err != nil) != (mode != "success") {
						t.Fatalf("batch result = %v", err)
					}
					_, canonicalErr := os.Stat(filepath.Join(dir, name))
					if mode == "publication-failure" {
						if !errors.Is(canonicalErr, os.ErrNotExist) {
							t.Fatalf("failed batch canonical remains: %v", canonicalErr)
						}
					} else if canonicalErr != nil {
						t.Fatalf("published canonical missing: %v", canonicalErr)
					}
					raw, legacyErr := os.ReadFile(legacy)
					if mode == "success" {
						if !errors.Is(legacyErr, os.ErrNotExist) {
							t.Fatalf("legacy remains after batch success: %v", legacyErr)
						}
					} else {
						want := old
						if mode == "version-conflict" {
							want = concurrent
						}
						if legacyErr != nil || !bytes.Equal(raw, want) {
							t.Fatalf("batch lost legacy credential: %s, %v", raw, legacyErr)
						}
					}
					if withManager {
						_, exists := h.authManager.GetByID(filepath.Base(legacy))
						if exists != (mode != "success") {
							t.Fatalf("legacy runtime exists = %t", exists)
						}
					}
				},
			)
		}
	}
}

func TestPluginOAuthGitBatchFailureRestoresLegacyWorkingFile(t *testing.T) {
	remote := filepath.Join(t.TempDir(), "remote.git")
	if output, err := exec.Command("git", "init", "--bare", remote).CombinedOutput(); err != nil {
		t.Fatalf("initialize synthetic Git remote: %s, %v", output, err)
	}
	dir := filepath.Join(t.TempDir(), "auths")
	store := tokenstore.NewGitTokenStore(remote, "", "", "")
	store.SetBaseDir(dir)
	legacy := filepath.Join(dir, "7")
	if _, err := store.Save(
		t.Context(), &coreauth.Auth{
			ID: "7", Provider: "provider", Attributes: map[string]string{"path": legacy},
			Metadata: map[string]any{"type": "provider", "account_id": "7", "access_token": "old", "note": "committed"},
		},
	); err != nil {
		t.Fatal(err)
	}
	working := []byte(`{"type":"provider","account_id":"7","access_token":"old","note":"working-copy"}`)
	if err := os.WriteFile(legacy, working, 0o600); err != nil {
		t.Fatal(err)
	}
	h := &Handler{cfg: &config.Config{AuthDir: dir}, tokenStore: store}
	err := h.saveClaimedPluginLoginRecords(
		t.Context(), dir, []*coreauth.Auth{
			{
				ID: "7", Provider: "provider",
				Metadata: map[string]any{"type": "provider", "account_id": "7", "access_token": "new"},
			},
			{
				ID: "other", Provider: "provider",
				Metadata: map[string]any{"type": "provider", "account_id": "8", "unsupported": make(chan int)},
			},
		},
	)
	if err == nil {
		t.Fatal("injected batch failure was not reported")
	}
	raw, err := os.ReadFile(legacy)
	if err != nil || string(raw) != string(working) {
		t.Fatalf("working legacy rollback = %s, %v", raw, err)
	}
	if _, err := os.Stat(legacy + ".json"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("canonical file remains after failed batch: %v", err)
	}
	output, err := exec.Command("git", "--git-dir", remote, "show", "HEAD:auths/7").Output()
	if err != nil || string(output) != string(working) {
		t.Fatalf("remote rollback = %s, %v", output, err)
	}
	if output, err := exec.Command(
		"git", "--git-dir", remote, "ls-tree", "--name-only", "HEAD", "auths/7.json",
	).Output(); err != nil || len(output) != 0 {
		t.Fatalf("new canonical remains in remote after rollback: %s, %v", output, err)
	}
}

func TestPluginOAuthCanonicalFileNameAndLegacyRollback(t *testing.T) {
	for _, failSecond := range []bool{false, true} {
		t.Run(
			fmt.Sprint(failSecond), func(t *testing.T) {
				dir := t.TempDir()
				legacy := filepath.Join(dir, "7")
				legacyRaw := []byte(`{"type":"provider","account_id":"7","access_token":"old","note":"legacy","prefix":"team"}`)
				canonical := filepath.Join(dir, "provider-7.json")
				canonicalRaw := []byte(`{"type":"provider","account_id":"7","access_token":"stale","note":"canonical"}`)
				for path, raw := range map[string][]byte{legacy: legacyRaw, canonical: canonicalRaw} {
					if err := os.WriteFile(path, raw, 0o600); err != nil {
						t.Fatal(err)
					}
				}
				store := sdkAuth.NewFileTokenStore()
				store.SetBaseDir(dir)
				h := &Handler{cfg: &config.Config{AuthDir: dir}, tokenStore: store}
				record := &coreauth.Auth{
					ID: "7", Provider: "provider",
					Metadata: map[string]any{"type": "provider", "account_id": "7", "access_token": "new"},
				}
				records := []*coreauth.Auth{record}
				if failSecond {
					records = append(
						records, &coreauth.Auth{
							ID: "other", Provider: "provider", Metadata: map[string]any{
								"type": "provider", "account_id": "8", "unsupported": make(chan int),
							},
						},
					)
				}
				err := h.saveClaimedPluginLoginRecords(t.Context(), dir, records)
				if (err != nil) != failSecond {
					t.Fatalf("batch result = %v, failSecond=%v", err, failSecond)
				}
				raw, errRead := os.ReadFile(canonical)
				if errRead != nil {
					t.Fatal(errRead)
				}
				if failSecond {
					if string(raw) != string(canonicalRaw) {
						t.Fatalf("canonical rollback = %s", raw)
					}
					legacyAfter, err := os.ReadFile(legacy)
					if err != nil || string(legacyAfter) != string(legacyRaw) {
						t.Fatalf("legacy rollback = %s, %v", legacyAfter, err)
					}
					return
				}
				metadata, err := coreauth.DecodeCredentialMetadata(raw)
				if err != nil || metadata["access_token"] != "new" || metadata["note"] != "canonical" || metadata["prefix"] != "team" || record.ID != "7" || record.FileName != "provider-7.json" {
					t.Fatalf("canonical batch = %#v, %#v, %v", metadata, record, err)
				}
				if _, err := os.Stat(legacy); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("legacy remains after completed batch: %v", err)
				}
				listed, err := store.List(sdkAuth.WithPluginAuthParser(t.Context(), nil))
				if err != nil || len(listed) != 1 || listed[0].FileName != "provider-7.json" {
					t.Fatalf("reloaded plugin login = %#v, %v", listed, err)
				}
			},
		)
	}
}

func TestServePluginAuthURLPreservesQueryMetadataAndSessionNonce(t *testing.T) {
	previousSessions := oauthSessions
	oauthSessions = newOAuthSessionStore(time.Minute)
	t.Cleanup(func() { cancelOAuthSession("custom-state"); oauthSessions = previousSessions })

	authDir := t.TempDir()
	host := &managementPluginOAuthHost{provider: "custom-sso"}
	host.start = func(
		_ context.Context,
		provider,
		baseURL string,
		metadata map[string]any,
	) (pluginapi.AuthLoginStartResponse, error) {
		if provider != "custom-sso" {
			t.Fatalf("provider = %q", provider)
		}
		if baseURL != "http://127.0.0.1:8317/v0/management/oauth-callback" {
			t.Fatalf("baseURL = %q", baseURL)
		}
		return pluginapi.AuthLoginStartResponse{
			Provider: "custom-sso",
			URL:      "https://login.example.test",
			State:    "custom-state",
			Metadata: map[string]any{
				"exchange": "poll-token",
				"nested":   map[string]any{"step": "one"},
			},
		}, nil
	}
	handler := NewHandlerWithoutConfigFilePath(
		&config.Config{AuthDir: authDir, Port: 8317},
		nil,
		WithPluginHost(nil),
	)
	t.Cleanup(func() { _ = handler.Close() })
	handler.pluginHost = host

	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(
		http.MethodGet,
		"/v0/management/custom-sso-auth-url?nonce=browser-nonce&single=one&scopes=read&scopes=write",
		nil,
	)
	if !handler.ServePluginAuthURL(ctx) {
		t.Fatal("ServePluginAuthURL() = false")
	}
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", recorder.Code, recorder.Body.String())
	}
	if got := host.startMetadata["single"]; got != "one" {
		t.Fatalf("caller metadata single mutated: %#v", got)
	}
	if got, ok := host.startMetadata["scopes"].([]string); !ok || len(got) != 2 || got[0] != "read" ||
		got[1] != "write" {
		t.Fatalf("caller metadata scopes = %#v", host.startMetadata["scopes"])
	}
	session, okSession := getOAuthSessionIntegrationDetails("custom-state")
	if !okSession || session.Source != oauthSessionSourcePlugin || session.AuthDir != authDir {
		t.Fatalf("session = %#v ok=%t", session, okSession)
	}
	if session.Metadata["exchange"] != "poll-token" || !verifyOAuthNonce("custom-state", "browser-nonce") {
		t.Fatalf("session metadata/nonce = %#v", session)
	}
	nested := session.Metadata["nested"].(map[string]any)
	nested["step"] = "mutated"
	fresh, _ := getOAuthSessionIntegrationDetails("custom-state")
	if fresh.Metadata["nested"].(map[string]any)["step"] != "one" {
		t.Fatalf("session metadata was not defensively copied: %#v", fresh.Metadata)
	}
}

func TestPluginOAuthPortalPersistsRegisteredCredentialProvider(t *testing.T) {
	if runtime.GOOS != "linux" || pluginhost.SupportPluginHeaderValue() != "1" {
		t.Skip("fixture requires the Linux native plugin loader")
	}
	compiler, err := exec.LookPath("cc")
	if err != nil {
		t.Skip("C compiler unavailable")
	}
	isolateDevinOAuthSessions(t)
	const portal = "claude"
	const startPath = "/v0/management/oauth/start"
	const callbackRoute = "/v0/management/oauth-callback"
	pluginDir, authDir := t.TempDir(), t.TempDir()
	const code = `#include <stddef.h>
#include <stdint.h>
#include <string.h>
#include <unistd.h>
typedef struct { void *data; size_t size; } buffer;
typedef struct {
    uint32_t version;
    int (*call)(const char *, const uint8_t *, size_t, buffer *);
    void (*release)(void *, size_t);
    void (*shutdown)(void);
} abi;
static int invoke(const char *method, const uint8_t *in, size_t size, buffer *out) {
    const char *json = "{\"ok\":true,\"result\":{}}";
    if (strcmp(method, "plugin.register") == 0) {
        json = "{\"ok\":true,\"result\":{\"schema_version\":10,\"metadata\":{\"Name\":\"Synthetic ` +
		`OAuth portal\",\"Version\":\"1.0.0\",\"Author\":\"fixture\",\"GitHubRepository\":\"https://` +
		`fixture.invalid/portal\"},\"capabilities\":{\"auth_provider\":true}}}";
    } else if (strcmp(method, "auth.identifier") == 0) {
        json = %s;
    } else if (strcmp(method, "auth.parse") == 0) {
        json = %s;
    } else if (strcmp(method, "auth.login.start") == 0) {
        json = %s;
    } else if (strcmp(method, "auth.login.poll") == 0) {
        json = access(%s, F_OK) == 0 && unlink(%s) == 0 ? %s : "{\"ok\":true,\"result\":{\"Status\":\"pending\"}}";
    }
    out->data = (void *)json; out->size = strlen(json); return 0;
}
static void release(void *ptr, size_t len) {}
int cliproxy_plugin_init(const void *host, abi *out) {
    out->version = 1; out->call = invoke; out->release = release; out->shutdown = 0; return 0;
}`
	callbackPath := func(id string) string {
		return filepath.Join(authDir, ".oauth-"+portal+"-"+id+".oauth")
	}
	readyPath := func(id string) string { return filepath.Join(authDir, id+".ready") }
	cfg := &config.Config{
		AuthDir: authDir, Port: 8317, Plugins: config.PluginsConfig{
			Enabled: true, Dir: pluginDir, Configs: make(map[string]config.PluginInstanceConfig),
		},
	}
	for index, id := range []string{"fixture-alpha", "fixture-beta"} {
		// Both binaries advertise the same login portal and a distinct stored credential type.
		declaration := fmt.Sprintf(
			`{"ok":true,"result":{"identifier":"other-portal","identifiers":[%q],"credential_providers":[%q]}}`, portal,
			id+"-data",
		)
		parse := fmt.Sprintf(
			`{"ok":true,"result":{"Handled":true,"Auth":{"Provider":%q,"Metadata":{`+
				`"plugin_oauth_portal":"plugin-reported"}}}}`,
			id+"-data",
		)
		start := fmt.Sprintf(
			`{"ok":true,"result":{"Provider":%q,"State":%q,"URL":"https://fixture.invalid/login"}}`, portal, id,
		)
		success := fmt.Sprintf(
			`{"ok":true,"result":{"Status":"success","Auth":{"Provider":%q,"FileName":%q}}}`, id+"-data", id+".json",
		)
		cmd := exec.CommandContext(
			t.Context(), compiler, "-shared", "-fPIC", "-x", "c", "-", "-o", filepath.Join(pluginDir, id+".so"),
		)
		cmd.Stdin = strings.NewReader(
			fmt.Sprintf(
				code, strconv.Quote(declaration), strconv.Quote(parse), strconv.Quote(start),
				strconv.Quote(readyPath(id)), strconv.Quote(callbackPath(id)), strconv.Quote(success),
			),
		)
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("compile synthetic OAuth fixture: %v: %s", err, output)
		}
		cfg.Plugins.Configs[id] = pluginConfigFromYAML(t, fmt.Sprintf("enabled: true\npriority: %d\n", 20-index))
	}
	host := pluginhost.New()
	t.Cleanup(
		func() {
			if err := host.ShutdownAllContext(context.Background()); err != nil {
				t.Error(err)
			}
		},
	)
	if err := host.ApplyConfig(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
	if fallback, handled, err := host.StartLogin(
		t.Context(), portal, "https://fixture.invalid/callback",
	); err != nil || !handled || fallback.State != "fixture-alpha" {
		t.Fatalf("default plugin route: %+v, handled=%t, err=%v", fallback, handled, err)
	}
	store := sdkAuth.NewFileTokenStore()
	manager := coreauth.NewManager(store, nil, nil)
	h := &Handler{cfg: cfg, pluginHost: host, tokenStore: store, authManager: manager}
	engine := pluginMutationEngine(t, h)
	engine.POST(startPath, h.StartOAuth)
	engine.GET("/v0/management/plugins", h.ListPlugins)
	request := func(method, path, body, nonce string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.RemoteAddr = "127.0.0.1:12345"
		req.Header.Set("Content-Type", "application/json")
		if nonce != "" {
			req.Header.Set(oauthNonceHeader, nonce)
		}
		out := httptest.NewRecorder()
		engine.ServeHTTP(out, req)
		return out
	}
	listed := request(http.MethodGet, "/v0/management/plugins", "", "")
	var listing pluginListResponse
	if err := json.Unmarshal(
		listed.Body.Bytes(), &listing,
	); err != nil || listed.Code != http.StatusOK || !listing.OAuthPluginSelection || len(listing.Plugins) != 2 {
		t.Fatalf("plugin selection capability: %d %+v (%v)", listed.Code, listing, err)
	}
	for _, plugin := range listing.Plugins {
		if len(plugin.OAuthProviderEntries) != 2 || plugin.OAuthProviderEntries[1].Identifier != portal {
			t.Fatalf("portal declaration missing: %+v", plugin)
		}
	}
	for _, invalid := range []struct {
		id, provider string
		code         int
	}{
		{"null", portal, http.StatusBadRequest},
		{`"missing-plugin"`, portal, http.StatusConflict},
		{`"fixture-beta"`, "unknown-portal", http.StatusConflict},
	} {
		out := request(
			http.MethodPost, startPath,
			fmt.Sprintf(`{"plugin_id":%s,"provider":%q,"nonce":"invalid-nonce"}`, invalid.id, invalid.provider), "",
		)
		if out.Code != invalid.code {
			t.Fatalf("invalid plugin selection: %d %s", out.Code, out.Body)
		}
	}
	start := func(id string) {
		t.Helper()
		out := request(
			http.MethodPost, startPath,
			fmt.Sprintf(`{"plugin_id":%q,"provider":%q,"nonce":"fixture-nonce"}`, id, portal), "fixture-nonce",
		)
		var result struct{ State string }
		if err := json.Unmarshal(
			out.Body.Bytes(), &result,
		); err != nil || out.Code != http.StatusOK || result.State != id {
			t.Fatalf("explicit portal start: %d %s", out.Code, out.Body)
		}
		session, ok := oauthSessions.get(id)
		if !ok || session.Source != oauthSessionSourcePlugin || session.Provider != portal ||
			session.pluginLogin == nil {
			t.Fatalf("selected plugin session was not bound: %+v", session)
		}
	}
	callback := func(id, provider, nonce string, status int) {
		t.Helper()
		out := request(
			http.MethodPost, callbackRoute,
			fmt.Sprintf(`{"provider":%q,"state":%q,"code":"fixture-code"}`, provider, id), nonce,
		)
		if out.Code != status {
			t.Fatalf("plugin callback: %d %s, want %d", out.Code, out.Body, status)
		}
	}
	start("fixture-beta")
	callback("fixture-beta", "anthropic", "fixture-nonce", http.StatusBadRequest)
	callback("fixture-beta", portal, "different-nonce", http.StatusForbidden)
	callback("fixture-beta", portal, "fixture-nonce", http.StatusOK)
	if err := os.WriteFile(readyPath("fixture-beta"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if terminal := waitPluginOAuthTerminal(
		t, oauthSessions, "fixture-beta",
	); !terminal.Completed || terminal.pluginLogin != nil {
		t.Fatalf("selected plugin did not complete: %+v", terminal)
	}
	path := filepath.Join(authDir, "fixture-beta.json")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var metadata map[string]any
	if err := json.Unmarshal(data, &metadata); err != nil {
		t.Fatal(err)
	}
	if metadata["type"] != "fixture-beta-data" || metadata["plugin_oauth_portal"] != portal {
		t.Fatalf("wrong provider or portal in saved credential: %#v", metadata)
	}
	record, ok := manager.GetByID("fixture-beta.json")
	if !ok || record.Provider != "fixture-beta-data" || record.Attributes[coreauth.AttributePath] != path {
		t.Fatalf("unexpected registered auth: %+v", record)
	}

	reopened := sdkAuth.NewFileTokenStore()
	reopened.SetBaseDir(authDir)
	reloaded, err := reopened.List(sdkAuth.WithPluginAuthParser(t.Context(), host))
	if err != nil || len(reloaded) != 1 || reloaded[0].ID != record.ID ||
		reloaded[0].Provider != record.Provider || reloaded[0].Metadata["plugin_oauth_portal"] != portal {
		t.Fatalf("file store did not reload the persisted identity: %+v (%v)", reloaded, err)
	}
	if entry := h.buildAuthFileEntry(reloaded[0]); entry["oauth_provider"] != portal ||
		entry["provider"] != record.Provider {
		t.Fatal("credential readback did not distinguish the actual OAuth portal from the credential provider")
	}
	observed, err := synthesizer.NewFileSynthesizer().Synthesize(
		&synthesizer.SynthesisContext{
			Context: t.Context(), Config: cfg, AuthDir: authDir, Now: time.Now(), PluginAuthParser: host,
		},
	)
	if err != nil || len(observed) != 1 || observed[0].ID != record.ID ||
		observed[0].Provider != record.Provider || observed[0].Metadata["plugin_oauth_portal"] != portal {
		t.Fatalf("file watcher did not reload the persisted identity: %+v (%v)", observed, err)
	}

	start("fixture-alpha")
	if !host.UnloadPlugin("fixture-alpha") || !host.HasAuthProvider(portal) {
		t.Fatal("the original owner should retire while the other login portal stays active")
	}
	callback("fixture-alpha", portal, "fixture-nonce", http.StatusConflict)
	if terminal := waitPluginOAuthTerminal(
		t, oauthSessions, "fixture-alpha",
	); terminal.Completed || terminal.Status != "Authentication provider unavailable" {
		t.Fatalf("retired plugin did not stop its own login: %+v", terminal)
	}
	for _, path := range []string{callbackPath("fixture-alpha"), filepath.Join(authDir, "fixture-alpha.json")} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("retired OAuth flow published %s: %v", filepath.Base(path), err)
		}
	}
}

func TestPluginOAuthLegacyHostRejectsDifferentCredentialProvider(t *testing.T) {
	host := &managementPluginOAuthHost{provider: "legacy-login"}
	response := pluginapi.AuthLoginPollResponse{
		Auth: pluginapi.AuthData{
			Provider: "other-provider", FileName: "fixture-auth.json",
		},
	}
	if records, err := pluginLoginPollRecords(host, host.provider, response, nil); err == nil || len(records) != 0 {
		t.Fatalf("legacy host accepted a different provider: %v", err)
	}
}

func TestPluginOAuthPollPersistsMultipleRecordsOnce(t *testing.T) {
	previousSessions := oauthSessions
	oauthSessions = newOAuthSessionStore(time.Minute)
	t.Cleanup(func() { oauthSessions = previousSessions })

	authDir := t.TempDir()
	pollCalls := 0
	host := &managementPluginOAuthHost{provider: "custom-sso"}
	host.poll = func(
		_ context.Context,
		provider,
		state string,
		metadata map[string]any,
	) (pluginapi.AuthLoginPollResponse, error) {
		pollCalls++
		if provider != "custom-sso" || state != "custom-state" || metadata["exchange"] != "poll-token" {
			t.Fatalf("poll request provider=%q state=%q metadata=%#v", provider, state, metadata)
		}
		return pluginapi.AuthLoginPollResponse{
			Status: pluginapi.AuthLoginStatusSuccess,
			Auths: []pluginapi.AuthData{
				{
					FileName:    "custom-a.json",
					StorageJSON: []byte(`{"type":"custom-sso","account":"a"}`),
				},
				{
					Provider:    "custom-sso",
					FileName:    "custom-b.json",
					StorageJSON: []byte(`{"type":"custom-sso","account":"b"}`),
				},
			},
		}, nil
	}
	handler := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: authDir}, nil)
	t.Cleanup(func() { _ = handler.Close() })
	handler.pluginHost = host
	handler.tokenStore = &pluginOAuthFileStore{}
	if errRegister := registerPluginOAuthSession(
		"custom-state",
		"custom-sso",
		"browser-nonce",
		authDir,
		map[string]any{"exchange": "poll-token"},
	); errRegister != nil {
		t.Fatalf("registerPluginOAuthSession() error = %v", errRegister)
	}

	wrongNonce := performOAuthSessionRequest(
		t,
		http.MethodGet,
		"/?state=custom-state&nonce=wrong",
		handler.GetAuthStatus,
	)
	if wrongNonce.Code != http.StatusUnauthorized || pollCalls != 0 {
		t.Fatalf("wrong nonce status=%d pollCalls=%d", wrongNonce.Code, pollCalls)
	}

	session, _ := getOAuthSessionIntegrationDetails("custom-state")
	workerCtx := withOAuthSessionContext(context.Background(), "custom-state", "custom-sso")
	handler.pollPluginOAuthSession(workerCtx, "custom-state", session, oauthSessions)
	response := performOAuthSessionRequest(
		t,
		http.MethodGet,
		"/?state=custom-state&nonce=browser-nonce",
		handler.GetAuthStatus,
	)
	payload := decodeOAuthSessionResponse(t, response)
	if payload["status"] != "ok" || payload["phase"] != "success" || pollCalls != 1 {
		t.Fatalf("response=%#v pollCalls=%d", payload, pollCalls)
	}
	for _, fileName := range []string{"custom-a.json", "custom-b.json"} {
		if _, errStat := os.Stat(filepath.Join(authDir, fileName)); errStat != nil {
			t.Fatalf("credential %s was not persisted: %v", fileName, errStat)
		}
	}

	response = performOAuthSessionRequest(
		t,
		http.MethodGet,
		"/?state=custom-state&nonce=browser-nonce",
		handler.GetAuthStatus,
	)
	payload = decodeOAuthSessionResponse(t, response)
	if payload["status"] != "ok" || pollCalls != 1 {
		t.Fatalf("completed response=%#v pollCalls=%d", payload, pollCalls)
	}
}

func TestPluginLoginPollAuthsExpandsMultipleAuths(t *testing.T) {
	host := &managementPluginOAuthHost{provider: "gemini-cli"}
	auths := []pluginapi.AuthData{
		{
			Provider: "gemini-cli", ID: "geminicli.json", FileName: "geminicli.json",
			StorageJSON: []byte(`{"type":"gemini-cli"}`),
		},
		{
			Provider: "gemini-cli", ID: "geminicli-project-a.json", FileName: "geminicli-project-a.json",
			StorageJSON: []byte(`{"type":"gemini-cli","project_id":"project-a"}`),
			Metadata:    map[string]any{"project_id": "project-a"},
		},
	}
	for _, tc := range []struct {
		name     string
		response pluginapi.AuthLoginPollResponse
		want     int
	}{
		{"multiple", pluginapi.AuthLoginPollResponse{Status: pluginapi.AuthLoginStatusSuccess, Auths: auths}, 2},
		{
			"plural overrides legacy", pluginapi.AuthLoginPollResponse{
				Status: pluginapi.AuthLoginStatusSuccess, Auth: pluginapi.AuthData{ID: "must-not-fallback"},
				Auths: auths,
			}, 2,
		},
		{"legacy single", pluginapi.AuthLoginPollResponse{Status: pluginapi.AuthLoginStatusSuccess, Auth: auths[0]}, 1},
		{
			"explicit empty", pluginapi.AuthLoginPollResponse{
				Status: pluginapi.AuthLoginStatusSuccess, Auth: auths[0], Auths: []pluginapi.AuthData{},
			}, 0,
		},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				records, err := pluginLoginPollRecords(host, "gemini-cli", tc.response, nil)
				if tc.want == 0 {
					if err == nil || len(records) != 0 {
						t.Fatalf("empty login records = %#v, error = %v", records, err)
					}
					return
				}
				if err != nil || len(records) != tc.want {
					t.Fatalf("login records = %#v, error = %v", records, err)
				}
				for index, record := range records {
					if record.ID != auths[index].ID || record.FileName != auths[index].FileName {
						t.Fatalf("record %d identity = %q/%q", index, record.ID, record.FileName)
					}
				}
				if len(records) == 2 && records[1].Metadata["project_id"] != "project-a" {
					t.Fatalf("project metadata = %#v", records[1].Metadata)
				}
			},
		)
	}
}

func TestSavePluginLoginRecordsRollsBackSavedAuthsOnFailure(t *testing.T) {
	authDir := t.TempDir()
	store := &pluginOAuthFileStore{failAt: 2, persisted: make(map[string][]byte)}
	handler := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: authDir}, nil)
	t.Cleanup(func() { _ = handler.Close() })
	handler.tokenStore = store
	records := []*coreauth.Auth{
		{
			ID: "geminicli.json", FileName: "geminicli.json", Provider: "gemini-cli",
			Metadata: map[string]any{"type": "gemini-cli"},
		},
		{
			ID: "geminicli-project-a.json", FileName: "geminicli-project-a.json", Provider: "gemini-cli",
			Metadata: map[string]any{"type": "gemini-cli", "project_id": "project-a"},
		},
	}
	if err := handler.saveClaimedPluginLoginRecords(t.Context(), authDir, records); err == nil {
		t.Fatal("expected the second save to fail after writing")
	}
	if store.saves != 2 || len(store.persisted) != 0 {
		t.Fatalf("save attempts = %d, remaining durable records = %d", store.saves, len(store.persisted))
	}
	for _, record := range records {
		if _, err := os.Stat(filepath.Join(authDir, record.FileName)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("rolled back record %s: %v", record.FileName, err)
		}
	}
}

func TestPluginOAuthSaveFailureRestoresAllTargets(t *testing.T) {
	authDir := t.TempDir()
	firstPath := filepath.Join(authDir, "first.json")
	oldPayload := []byte(`{"type":"custom-sso","value":"old"}`)
	if errWrite := os.WriteFile(firstPath, oldPayload, 0o600); errWrite != nil {
		t.Fatalf("write old credential: %v", errWrite)
	}

	handler := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: authDir}, nil)
	t.Cleanup(func() { _ = handler.Close() })
	store := &pluginOAuthFileStore{
		failAt:    2,
		persisted: map[string][]byte{firstPath: bytes.Clone(oldPayload)},
	}
	handler.tokenStore = store
	records := []*coreauth.Auth{
		{
			Provider: "custom-sso",
			FileName: "first.json",
			Metadata: map[string]any{"type": "custom-sso", "value": "new"},
		},
		{
			Provider: "custom-sso",
			FileName: "second.json",
			Metadata: map[string]any{"type": "custom-sso", "value": "new"},
		},
	}
	if errSave := handler.saveClaimedPluginLoginRecords(context.Background(), authDir, records); errSave == nil {
		t.Fatal("saveClaimedPluginLoginRecords() error = nil")
	}
	gotFirst, errRead := os.ReadFile(firstPath)
	if errRead != nil {
		t.Fatalf("read restored credential: %v", errRead)
	}
	if string(gotFirst) != string(oldPayload) {
		t.Fatalf("restored first credential = %s, want %s", gotFirst, oldPayload)
	}
	secondPath := filepath.Join(authDir, "second.json")
	if _, errStat := os.Stat(secondPath); !errors.Is(errStat, os.ErrNotExist) {
		t.Fatalf("second credential remains after rollback: %v", errStat)
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if !bytes.Equal(store.persisted[firstPath], oldPayload) {
		t.Fatalf("durable first credential = %s, want restored payload", store.persisted[firstPath])
	}
	if _, exists := store.persisted[secondPath]; exists {
		t.Fatal("second credential remains in durable store after rollback")
	}
}

func newPluginOAuthRollbackHandler(
	t *testing.T, store *pluginOAuthFileStore, authDir, firstPath string, oldPayload []byte,
) (*Handler, string) {
	t.Helper()
	manager := coreauth.NewManager(store, nil, nil)
	previous, _, errLoad := authFromFile(authDir, firstPath, oldPayload)
	if errLoad != nil {
		t.Fatal(errLoad)
	}
	if _, errRegister := manager.Register(
		coreauth.WithSkipPersist(context.Background()), previous,
	); errRegister != nil {
		t.Fatal(errRegister)
	}
	handler := NewHandler(&config.Config{AuthDir: authDir}, "", manager, withTokenStore(store))
	t.Cleanup(func() { _ = handler.Close() })
	return handler, previous.ID
}

func TestPluginOAuthSaveFailureRestoresRuntimeAndDurableStore(t *testing.T) {
	authDir := t.TempDir()
	firstPath := filepath.Join(authDir, "first.json")
	oldPayload := []byte(`{"type":"custom-sso","value":"old"}`)
	if errWrite := os.WriteFile(firstPath, oldPayload, 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}
	store := &pluginOAuthFileStore{
		failAt:    2,
		persisted: map[string][]byte{firstPath: bytes.Clone(oldPayload)},
	}
	handler, previousID := newPluginOAuthRollbackHandler(t, store, authDir, firstPath, oldPayload)
	records := []*coreauth.Auth{
		{
			Provider: "custom-sso", FileName: "first.json",
			Metadata: map[string]any{"type": "custom-sso", "value": "new"},
		},
		{
			Provider: "custom-sso", FileName: "second.json",
			Metadata: map[string]any{"type": "custom-sso", "value": "new"},
		},
	}
	if errSave := handler.saveClaimedPluginLoginRecords(context.Background(), authDir, records); errSave == nil ||
		!strings.Contains(errSave.Error(), "injected save failure") ||
		strings.Contains(
			errSave.Error(), "runtime auth",
		) ||
		strings.Contains(errSave.Error(), "ignored watcher mutation") {
		t.Fatalf("saveClaimedPluginLoginRecords() error = %v", errSave)
	}
	current, exists := handler.authManager.GetByID(previousID)
	if !exists || current == nil || current.Metadata["value"] != "old" {
		t.Fatalf("runtime credential was not restored: exists=%t", exists)
	}
	first, errRead := os.ReadFile(firstPath)
	if errRead != nil || !bytes.Equal(first, oldPayload) {
		t.Fatalf("local credential = %s, err=%v", first, errRead)
	}
	secondPath := filepath.Join(authDir, "second.json")
	if _, errStat := os.Stat(secondPath); !errors.Is(errStat, os.ErrNotExist) {
		t.Fatalf("second credential remains locally: %v", errStat)
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if !bytes.Equal(store.persisted[firstPath], oldPayload) {
		t.Fatal("durable credential was not restored")
	}
	if _, exists := store.persisted[secondPath]; exists {
		t.Fatal("second credential remains in durable store")
	}
}

func TestPluginOAuthRuntimeFailureRemovesNewCredential(t *testing.T) {
	authDir := t.TempDir()
	firstPath := filepath.Join(authDir, "first.json")
	oldPayload := []byte(`{"type":"custom-sso","value":"old"}`)
	if errWrite := os.WriteFile(firstPath, oldPayload, 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}
	store := &pluginOAuthFileStore{persisted: map[string][]byte{firstPath: bytes.Clone(oldPayload)}}
	handler, previousID := newPluginOAuthRollbackHandler(t, store, authDir, firstPath, oldPayload)
	handler.SetPostAuthPersistHook(
		func(_ context.Context, auth *coreauth.Auth) error {
			if auth.FileName == "second.json" {
				return errors.New("injected runtime failure")
			}
			return nil
		},
	)
	records := []*coreauth.Auth{
		{
			Provider: "custom-sso", FileName: "first.json",
			Metadata: map[string]any{"type": "custom-sso", "value": "new"},
		},
		{
			Provider: "custom-sso", FileName: "second.json",
			Metadata: map[string]any{"type": "custom-sso", "value": "new"},
		},
	}
	if errSave := handler.saveClaimedPluginLoginRecords(context.Background(), authDir, records); errSave == nil ||
		!strings.Contains(errSave.Error(), "injected runtime failure") ||
		strings.Contains(
			errSave.Error(), "runtime auth",
		) {
		t.Fatalf("saveClaimedPluginLoginRecords() error = %v", errSave)
	}
	current, exists := handler.authManager.GetByID(previousID)
	if !exists || current == nil || current.Metadata["value"] != "old" {
		t.Fatalf("previous runtime auth was not restored: exists=%t", exists)
	}
	if current, exists := handler.authManager.GetByID("second.json"); exists || current != nil {
		t.Fatalf("new runtime auth remains: %#v", current)
	}
	first, errRead := os.ReadFile(firstPath)
	if errRead != nil || !bytes.Equal(first, oldPayload) {
		t.Fatalf("local credential = %s, err=%v", first, errRead)
	}
	secondPath := filepath.Join(authDir, "second.json")
	if _, errStat := os.Stat(secondPath); !errors.Is(errStat, os.ErrNotExist) {
		t.Fatalf("new local credential remains: %v", errStat)
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if !bytes.Equal(store.persisted[firstPath], oldPayload) {
		t.Fatal("durable credential was not restored")
	}
	if _, exists := store.persisted[secondPath]; exists {
		t.Fatal("new durable credential remains")
	}
}

func TestPostOAuthCallbackAcceptsPluginProviderAndCancellationRemovesFile(t *testing.T) {
	previousSessions := oauthSessions
	oauthSessions = newOAuthSessionStore(time.Minute)
	t.Cleanup(func() { oauthSessions = previousSessions })

	authDir := t.TempDir()
	if errRegister := registerPluginOAuthSession("custom-state", "custom-sso", "", authDir, nil); errRegister != nil {
		t.Fatalf("registerPluginOAuthSession() error = %v", errRegister)
	}
	body := strings.NewReader(`{"provider":"custom-sso","state":"custom-state","code":"code-1"}`)
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/oauth-callback", body)
	ctx.Request.Header.Set("Content-Type", "application/json")
	handler := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: t.TempDir()}, nil)
	t.Cleanup(func() { _ = handler.Close() })
	handler.PostOAuthCallback(ctx)
	if recorder.Code != http.StatusOK {
		t.Fatalf("PostOAuthCallback() status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	callbackPath := filepath.Join(authDir, ".oauth-custom-sso-custom-state.oauth")
	if _, errStat := os.Stat(callbackPath); errStat != nil {
		t.Fatalf("plugin callback file missing: %v", errStat)
	}
	if !cancelOAuthSession("custom-state") {
		t.Fatal("cancelOAuthSession() = false")
	}
	if _, errStat := os.Stat(callbackPath); !errors.Is(errStat, os.ErrNotExist) {
		t.Fatalf("plugin callback file remains after cancellation: %v", errStat)
	}
}

var _ pluginRuntimeHost = (*managementPluginOAuthHost)(nil)
var _ pluginOAuthHost = (*managementPluginOAuthHost)(nil)
