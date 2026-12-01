package management

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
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
	"strings"
	"testing"
	"time"

	authfile "github.com/Pyrokine/CLIProxyAPI/v6/internal/auth"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/auth/codex"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	runtimeexecutor "github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	sdkauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/auth"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	"github.com/gin-gonic/gin"
)

const localCodexName = "codex-file-fixture.json"
const localCodexApp = "oaiapp_file_fixture"

type localCodexRejectPublication struct{}

func (localCodexRejectPublication) CommitRefresh(func() bool) bool { return false }

type localCodexRollbackExecutor struct {
	*runtimeexecutor.CodexAutoExecutor
}

func (e localCodexRollbackExecutor) Refresh(ctx context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
	next, err := e.CodexAutoExecutor.Refresh(ctx, auth)
	if next != nil {
		next.RefreshCommit = localCodexRejectPublication{}
	}
	return next, err
}

func TestLocalCodexFileWriters(t *testing.T) {
	for _, tc := range []struct {
		name, writer, outer, siwc     string
		supplemental, stale, rollback bool
	}{
		{"outer-renewal-and-bind", "bind", "issuer-next", "bound-next", false, false, false},
		{"siwc-renewal-and-store", "outer-save", "store-next", "issuer-next", true, false, false},
		{"outer-renewal-and-replacement", "replacement", "replacement-next", "", false, true, false},
		{"siwc-renewal-and-rebind", "bind", "outer-before", "bound-next", true, true, false},
		{"siwc-renewal-and-account-replacement", "account-save", "store-next", "siwc-before", true, true, false},
		{"rollback-preserves-concurrent-binding", "bind", "outer-before", "bound-next", false, false, true},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				dir, path := writeLocalCodexFixture(t, tc.supplemental)
				h, _ := newLocalCodexFixtureHandler(t, dir)
				executor := runtimeexecutor.NewCodexAutoExecutor(h.cfg)
				if tc.rollback {
					h.authManager.RegisterExecutor(localCodexRollbackExecutor{executor})
				} else {
					h.authManager.RegisterExecutor(executor)
				}
				ctx := util.WithRoundTripper(
					t.Context(), siwcTestTransport(
						func(r *http.Request) (*http.Response, error) {
							wantPath, wantGrant := "/oauth/token", "outer-grant"
							if tc.supplemental {
								wantPath, wantGrant = "/api/accounts/oauth/token", "siwc-grant"
							}
							if err := r.ParseForm(); err != nil || r.URL.Hostname() != "auth.openai.com" ||
								r.URL.Path != wantPath ||
								r.Form.Get("refresh_token") != wantGrant {
								return nil, errors.New("unexpected fixture renewal request")
							}
							if err := runLocalCodexWriter(t, dir, tc.writer); err != nil {
								return nil, err
							}
							body := fmt.Sprintf(
								(`{"access_token":"issuer-next","refresh_token":"issuer-grant-next",` +
									`"expires_in":3600,"earliest_refresh_at":%q}`),
								time.Now().Add(time.Minute).Format(time.RFC3339Nano),
							)
							return &http.Response{
								StatusCode: http.StatusOK, Header: http.Header{}, Request: r,
								Body: io.NopCloser(strings.NewReader(body)),
							}, nil
						},
					),
				)
				_, err := h.authManager.ForceRefreshAuth(ctx, localCodexName)
				switch {
				case tc.rollback:
					if err == nil || !strings.Contains(err.Error(), "owner changed after persistence") {
						t.Fatalf("renewal error = %v, want publication rejection", err)
					}
				case tc.stale:
					if !errors.Is(err, coreauth.ErrAuthGenerationConflict) {
						t.Fatalf("renewal error = %v, want generation conflict", err)
					}
				case err != nil:
					t.Fatal(err)
				}
				disk := readLocalCodexFixture(t, path)
				if disk["access_token"] != tc.outer || codex.SIWCFromMetadata(disk).AccessToken != tc.siwc {
					t.Fatal("persisted credential did not retain both owning writers' results")
				}
				if tc.writer == "outer-save" {
					if disk["custom_setting"] != "changed-by-store" || disk["obsolete_setting"] != nil ||
						codex.SIWCFromMetadata(disk).EarliestRefreshAt == "" {
						t.Fatal("renewal lost a concurrent setting update, deletion, or SIWC renewal window")
					}
					partition := disk["siwc"].(map[string]any)
					if partition["owner_note"] != "retain" {
						t.Fatal("SIWC renewal touched a field it does not own")
					}
				}
				current, _ := h.authManager.GetByID(localCodexName)
				if tc.stale || tc.rollback {
					if current.Metadata["access_token"] != "outer-before" ||
						codex.SIWCFromMetadata(current.Metadata).AccessToken == "issuer-next" {
						t.Fatal("stale result was published in memory")
					}
				} else if current.Metadata["access_token"] != tc.outer ||
					codex.SIWCFromMetadata(current.Metadata).AccessToken != tc.siwc {
					t.Fatal("runtime credential differs from the committed partitions")
				}
				info, err := os.Stat(path)
				if err != nil || runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
					t.Fatalf("credential was not kept private: %v", err)
				}
			},
		)
	}
}

func TestLocalCodexFileLockAndReplacement(t *testing.T) {
	dir, path := writeLocalCodexFixture(t, false)
	h, store := newLocalCodexFixtureHandler(t, dir)
	before, _ := h.authManager.GetByID(localCodexName)
	version, err := coreauth.ReadPersistedVersion(path)
	if err != nil {
		t.Fatal(err)
	}
	_, unlock, err := authfile.LockTokenFile(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if runtime.GOOS != "windows" {
		lockDir := filepath.Join(dir, ".auth-file-locks", localCodexName)
		dirInfo, errDir := os.Stat(lockDir)
		fileInfo, errFile := os.Stat(filepath.Join(lockDir, "lock"))
		if errDir != nil || errFile != nil || dirInfo.Mode().Perm() != 0o700 || fileInfo.Mode().Perm() != 0o600 ||
			fileInfo.Size() != 0 {
			t.Fatalf("unexpected sidecar permissions or contents: %v, %v", errDir, errFile)
		}
	}
	if err = runLocalCodexWriter(t, dir, "blocked-upload"); err != nil {
		t.Fatal(err)
	}
	if readLocalCodexFixture(t, path)["access_token"] != "outer-before" {
		t.Fatal("cancelled upload replaced the target")
	}
	unlock()
	if err = runLocalCodexWriter(t, dir, "replacement"); err != nil {
		t.Fatal(err)
	}
	if deleted, err := store.DeleteIfVersion(t.Context(), path, version); err != nil || deleted {
		t.Fatalf("store deleted a newer credential: (%t, %v)", deleted, err)
	}
	if err := h.deleteAuthFile(t.Context(), dir, path); !errors.Is(err, errAuthFileChangedDuringDeletion) {
		t.Fatalf("management deletion accepted a replaced account: %v", err)
	}
	reset := before.Clone()
	reset.Metadata["access_token"] = "late-relogin"
	options := &oauthStartOptions{
		target: &oauthReloginTarget{
			realPath: path, digest: before.Attributes[coreauth.PersistedSHA256Attribute],
		},
	}
	ctx := context.WithValue(t.Context(), oauthStartContextKey{}, options)
	if _, err := h.saveTokenRecord(ctx, dir, reset); !errors.Is(err, coreauth.ErrAuthGenerationConflict) {
		t.Fatalf("targeted relogin accepted a replaced account: %v", err)
	}
	if readLocalCodexFixture(t, path)["access_token"] != "replacement-next" {
		t.Fatal("stale relogin or deletion changed the replacement")
	}
	if err := h.authManager.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	fresh, _ := h.authManager.GetByID(localCodexName)
	relogin := &oauthStartOptions{
		target: &oauthReloginTarget{
			realPath: path, digest: fresh.Attributes[coreauth.PersistedSHA256Attribute],
		},
	}
	delete(fresh.Metadata, "custom_setting")
	fresh.Metadata["access_token"] = "new-login"
	ctx = context.WithValue(t.Context(), oauthStartContextKey{}, relogin)
	if _, err := h.saveTokenRecord(ctx, dir, fresh); err != nil {
		t.Fatal(err)
	}
	if disk := readLocalCodexFixture(
		t, path,
	); disk["access_token"] != "new-login" || disk["custom_setting"] != "replacement-setting" {
		t.Fatal("current relogin did not retain the selected file's settings")
	}
	if err := h.deleteAuthFile(t.Context(), dir, path); err != nil || !fixtureFileAbsent(path) {
		t.Fatalf("management did not remove the matching version: %v", err)
	}
}

func TestLocalCodexFileRejectsRedirect(t *testing.T) {
	dir, path := writeLocalCodexFixture(t, false)
	const aliasName = "redirected-fixture.json"
	alias := filepath.Join(dir, aliasName)
	if err := os.Symlink(path, alias); err != nil {
		t.Skipf("cannot create a symlink on this host: %v", err)
	}
	h, _ := newLocalCodexFixtureHandler(t, dir)
	h.authManager.RegisterExecutor(runtimeexecutor.NewCodexAutoExecutor(h.cfg))
	ctx := util.WithRoundTripper(
		t.Context(), siwcTestTransport(
			func(*http.Request) (*http.Response, error) {
				t.Error("redirected credential reached the synthetic issuer")
				return nil, errors.New("unexpected renewal request")
			},
		),
	)
	if _, err := h.authManager.ForceRefreshAuth(ctx, aliasName); err == nil {
		t.Fatal("renewal accepted the redirected file")
	}
	localCodexFixtureUpload(t, h, t.Context(), aliasName, http.StatusInternalServerError)
	if readLocalCodexFixture(t, path)["access_token"] != "outer-before" {
		t.Fatal("operation changed the redirected credential")
	}
}

func TestLocalCodexFileWriterProcess(t *testing.T) {
	mode := os.Getenv("CPA_CREDENTIAL_FIXTURE_WRITER")
	if mode == "" {
		t.Skip("subprocess entry")
	}
	dir := os.Getenv("CPA_CREDENTIAL_FIXTURE_DIR")
	if !filepath.IsAbs(dir) || !fixtureFileAbsent(filepath.Join(dir, "fixture-missing")) {
		t.Fatal("expected an isolated credential fixture directory")
	}
	h, store := newLocalCodexFixtureHandler(t, dir)
	path := filepath.Join(dir, localCodexName)
	target, _ := h.authManager.GetByID(localCodexName)
	if target == nil || target.Metadata["custom_setting"] != "fixture" {
		t.Fatal("unexpected credential fixture")
	}
	switch mode {
	case "bind":
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		flow := siwcBindFlow{
			owner: h, manager: h.authManager, auth: target, authDir: dir, path: path, clientID: localCodexApp,
			digest: sha256.Sum256(raw),
		}
		if err := flow.save(t.Context(), localCodexFixtureGrant("bound-next", time.Now().Add(time.Hour))); err != nil {
			t.Fatal(err)
		}
	case "outer-save", "account-save":
		owner := "fixture-owner"
		if mode == "account-save" {
			owner = "replacement-owner"
		}
		target.Metadata["access_token"] = "store-next"
		target.Metadata["id_token"] = localCodexFixtureJWT(owner, "rotated")
		target.Metadata["refresh_token"] = "store-grant"
		target.Metadata["custom_setting"] = "changed-by-store"
		delete(target.Metadata, "obsolete_setting")
		if _, err := store.Save(t.Context(), target); err != nil {
			t.Fatal(err)
		}
	case "replacement":
		localCodexFixtureUpload(t, h, t.Context(), localCodexName, http.StatusOK)
	case "blocked-upload":
		localCodexFixtureUpload(t, h, t.Context(), "unrelated.json", http.StatusOK)
		ctx, cancel := context.WithTimeout(t.Context(), 180*time.Millisecond)
		defer cancel()
		localCodexFixtureUpload(t, h, ctx, localCodexName, http.StatusInternalServerError)
		if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
			t.Fatal("same-file upload did not wait on the other process")
		}
	default:
		t.Fatal("unexpected subprocess action")
	}
}

func fixtureFileAbsent(path string) bool {
	_, err := os.Lstat(path)
	return errors.Is(err, os.ErrNotExist)
}

func runLocalCodexWriter(t *testing.T, dir, mode string) error {
	t.Helper()
	binary, err := os.Executable()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, binary, "-test.run=^TestLocalCodexFileWriterProcess$")
	command.Env = append(os.Environ(), "CPA_CREDENTIAL_FIXTURE_DIR="+dir, "CPA_CREDENTIAL_FIXTURE_WRITER="+mode)
	if out, err := command.CombinedOutput(); err != nil {
		return fmt.Errorf("fixture writer %s: %w: %s", mode, err, out)
	}
	return nil
}

func newLocalCodexFixtureHandler(t *testing.T, dir string) (*Handler, *sdkauth.FileTokenStore) {
	t.Helper()
	cfg := &config.Config{AuthDir: dir, CodexSIWCClientID: localCodexApp}
	store := sdkauth.NewFileTokenStore()
	store.SetBaseDir(dir)
	manager := coreauth.NewManager(store, nil, nil)
	if err := manager.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	return &Handler{cfg: cfg, authManager: manager, tokenStore: store}, store
}

func localCodexFixtureUpload(t *testing.T, h *Handler, ctx context.Context, name string, wantStatus int) {
	t.Helper()
	body := fmt.Sprintf(
		(`{"type":"codex","id_token":%q,"access_token":"replacement-next","refresh_token":"replacement-grant",` +
			`"custom_setting":"replacement-setting"}`),
		localCodexFixtureJWT("replacement-owner", "login"),
	)
	response := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(response)
	c.Request = httptest.NewRequestWithContext(ctx, http.MethodPost, "/auth-files?name="+name, strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	h.UploadAuthFile(c)
	if response.Code != wantStatus {
		t.Fatalf("upload status = %d, want %d: %s", response.Code, wantStatus, response.Body.String())
	}
}

func writeLocalCodexFixture(t *testing.T, supplemental bool) (string, string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, localCodexName)
	metadata := map[string]any{
		"type": "codex", "id_token": localCodexFixtureJWT("fixture-owner", "initial"), "access_token": "outer-before",
		"refresh_token": "outer-grant", "custom_setting": "fixture", "obsolete_setting": "old", "disabled": false,
	}
	if supplemental {
		metadata["use_siwc"] = true
		metadata["refresh_token"] = ""
		partition := localCodexFixtureGrant("siwc-before", time.Now().Add(-time.Minute)).Metadata()
		partition["owner_note"] = "retain"
		metadata["siwc"] = partition
	}
	raw, err := json.Marshal(metadata)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return dir, path
}

func readLocalCodexFixture(t *testing.T, path string) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	data, err := coreauth.DecodeCredentialMetadata(raw)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func localCodexFixtureJWT(owner, generation string) string {
	claims := fmt.Sprintf(`{"iss":"https://auth.openai.com","sub":%q,"nonce":%q}`, owner, generation)
	return "e30." + base64.RawURLEncoding.EncodeToString([]byte(claims)) + ".fixture"
}

func localCodexFixtureGrant(access string, expires time.Time) codex.SIWCTokenData {
	return codex.SIWCTokenData{
		AccessToken: access, RefreshToken: "siwc-grant", IDToken: localCodexFixtureJWT("fixture-owner", "siwc"),
		ClientID: localCodexApp, Scope: "chatgpt.tokens.use.direct", Resource: codex.SIWCResource,
		Expire: expires.Format(time.RFC3339Nano),
	}
}
